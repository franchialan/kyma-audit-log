package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// syncConfig controls how the database is kept up to date.
type syncConfig struct {
	DBURL         string
	RetentionDays int
	Interval      time.Duration
	Overlap       time.Duration
	Concurrency   int
	Exclude       []string // --exclude rules, parsed by validate into rules
	rules         excludeRules
}

// registerSyncFlags adds the database and sync flags; environment variables set the
// defaults so containers can be configured without arguments.
func registerSyncFlags(cmd *cobra.Command, cfg *syncConfig) {
	cmd.Flags().StringVar(&cfg.DBURL, "db-url", os.Getenv("AUDITLOG_DB_URL"),
		"Postgres URL, e.g. postgres://user:pass@localhost:5432/auditlog (default: $AUDITLOG_DB_URL)")
	cmd.Flags().IntVar(&cfg.RetentionDays, "retention-days", envInt("AUDITLOG_RETENTION_DAYS", 7),
		"Days of audit logs to keep in the database, 1-90 (default: $AUDITLOG_RETENTION_DAYS or 7)")
	cmd.Flags().DurationVar(&cfg.Interval, "interval", 5*time.Minute, "How often to fetch new records")
	cmd.Flags().DurationVar(&cfg.Overlap, "overlap", 15*time.Minute,
		"Re-read this much of the most recent synced time each run, for records the API publishes late")
	cmd.Flags().IntVar(&cfg.Concurrency, "concurrency", 3,
		"Time chunks read in parallel during the initial load (the API allows 4-8 requests per second)")
	var exclude []string
	if env := os.Getenv("AUDITLOG_EXCLUDE"); env != "" {
		exclude = []string{env}
	}
	cmd.Flags().StringArrayVar(&cfg.Exclude, "exclude", exclude,
		"Don't store records matching field=value[,field=value...] (* is a wildcard; repeatable; default: $AUDITLOG_EXCLUDE, rules separated by ;)")
}

func envBool(name string) bool {
	b, _ := strconv.ParseBool(os.Getenv(name))
	return b
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return n
	}
	return def
}

func (c *syncConfig) validate() error {
	rules, err := parseExcludeRules(c.Exclude)
	if err != nil {
		return err
	}
	c.rules = rules
	if c.RetentionDays < 1 || c.RetentionDays > retentionDays {
		return fmt.Errorf("--retention-days must be between 1 and %d (the Audit Log Service keeps %d days)", retentionDays, retentionDays)
	}
	if c.Concurrency < 1 || c.Concurrency > 8 {
		return fmt.Errorf("--concurrency must be between 1 and 8")
	}
	if c.Interval < time.Minute {
		return fmt.Errorf("--interval must be at least 1m")
	}
	return nil
}

// syncStatus is shown by the dashboard while it syncs in the same process.
type syncStatus struct {
	Running      bool      `json:"running"`
	ChunksTotal  int       `json:"chunksTotal"`
	ChunksDone   int       `json:"chunksDone"`
	Inserted     int       `json:"inserted"`
	Excluded     int       `json:"excluded"`
	Scanned      int       `json:"scanned"`
	LastRun      time.Time `json:"lastRun,omitempty"`
	LastError    string    `json:"lastError,omitempty"`
	NextRun      time.Time `json:"nextRun,omitempty"`
	RetentionDay int       `json:"retentionDays"`
}

type syncer struct {
	cfg    syncConfig
	store  *store
	client *http.Client
	logf   func(format string, args ...any)

	mu     sync.Mutex
	status syncStatus
}

func newSyncer(cfg syncConfig, st *store, client *http.Client) *syncer {
	return &syncer{cfg: cfg, store: st, client: client, logf: log.Printf,
		status: syncStatus{RetentionDay: cfg.RetentionDays}}
}

func (s *syncer) snapshot() syncStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// chunkSize is how much time one sync worker reads at a time. Each chunk is read
// sequentially (the API pages oldest first), so several chunks in parallel are what
// speeds up a long initial load; 6 hours also lets a 1-day retention use 4 workers.
const chunkSize = 6 * time.Hour

// syncChunks splits intervals at 6-hour UTC boundaries (00, 06, 12, 18), so a
// chunk never spans two daily partitions.
func syncChunks(ivs []interval) []interval {
	var out []interval
	for _, iv := range ivs {
		for from := iv.From; from.Before(iv.To); {
			to := from.Truncate(chunkSize).Add(chunkSize)
			if to.After(iv.To) {
				to = iv.To
			}
			out = append(out, interval{from, to})
			from = to
		}
	}
	return out
}

// runOnce drops days beyond the retention, then reads every part of the retention
// window that isn't covered yet. Chunks run in parallel, newest first, so recent
// records are available soonest during a long initial load.
func (s *syncer) runOnce(ctx context.Context, now time.Time) error {
	now = now.UTC().Truncate(time.Second)
	// Saved so the dashboard can tell which records the database leaves out.
	for key, value := range map[string]string{"exclude": s.cfg.rules.String(), "retention_days": strconv.Itoa(s.cfg.RetentionDays)} {
		if err := s.store.setSetting(ctx, key, value); err != nil {
			return fmt.Errorf("saving sync settings: %w", err)
		}
	}
	window := interval{From: now.Add(-time.Duration(s.cfg.RetentionDays) * 24 * time.Hour), To: now}
	if dropped, err := s.store.prune(ctx, window.From); err != nil {
		return fmt.Errorf("dropping old days: %w", err)
	} else if len(dropped) > 0 {
		s.logf("sync: dropped %d day(s) older than %d days: %v", len(dropped), s.cfg.RetentionDays, dropped)
	}

	cov, err := s.store.coverage(ctx)
	if err != nil {
		return fmt.Errorf("reading sync coverage: %w", err)
	}
	// The most recent part of the coverage is always re-read: the API can publish
	// records some minutes after they happened.
	safe := now.Add(-s.cfg.Overlap)
	for i := range cov {
		if cov[i].To.After(safe) {
			cov[i].To = safe
		}
	}
	chunks := syncChunks(gaps(window, cov))
	for i, j := 0, len(chunks)-1; i < j; i, j = i+1, j-1 {
		chunks[i], chunks[j] = chunks[j], chunks[i]
	}

	s.mu.Lock()
	s.status.Running, s.status.ChunksTotal, s.status.ChunksDone = true, len(chunks), 0
	s.status.Inserted, s.status.Excluded, s.status.Scanned, s.status.LastError = 0, 0, 0, ""
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.status.Running, s.status.LastRun = false, time.Now()
		s.mu.Unlock()
	}()
	if len(chunks) > 1 {
		s.logf("sync: reading %d chunk(s) from %s to %s with %d worker(s)", len(chunks),
			chunks[len(chunks)-1].From.Format(timeLayout), chunks[0].To.Format(timeLayout), s.cfg.Concurrency)
	}

	work := make(chan interval)
	errs := make(chan error, len(chunks))
	var wg sync.WaitGroup
	for w := 0; w < s.cfg.Concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for chunk := range work {
				errs <- s.syncChunk(ctx, chunk, safe)
			}
		}()
	}
	for _, c := range chunks {
		select {
		case work <- c:
		case <-ctx.Done():
		}
	}
	close(work)
	wg.Wait()
	close(errs)
	var firstErr error
	for err := range errs {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = ctx.Err()
	}
	if firstErr != nil {
		s.mu.Lock()
		s.status.LastError = firstErr.Error()
		s.mu.Unlock()
	}
	return firstErr
}

// syncChunk stores every record of chunk and then marks it covered, up to safe.
func (s *syncer) syncChunk(ctx context.Context, chunk interval, safe time.Time) error {
	started := time.Now()
	scanned, inserted, excluded := 0, 0, 0
	from, to := chunk.From.Format(timeLayout), chunk.To.Format(timeLayout)
	err := forEachPage(ctx, s.client, from, to, func(page []json.RawMessage, hasMore bool) error {
		n, x, err := s.store.insertExcluding(ctx, page, s.cfg.rules)
		if err != nil {
			return err
		}
		scanned += len(page)
		inserted += n
		excluded += x
		s.mu.Lock()
		s.status.Scanned += len(page)
		s.status.Inserted += n
		s.status.Excluded += x
		s.mu.Unlock()
		return nil
	})
	if err != nil {
		return fmt.Errorf("syncing %s → %s: %w", from, to, err)
	}
	covered := chunk
	if covered.To.After(safe) {
		covered.To = safe
	}
	if covered.To.After(covered.From) {
		if err := s.store.addCoverage(ctx, covered); err != nil {
			return fmt.Errorf("saving sync coverage: %w", err)
		}
	}
	s.mu.Lock()
	s.status.ChunksDone++
	done, total := s.status.ChunksDone, s.status.ChunksTotal
	s.mu.Unlock()
	excludedNote := ""
	if excluded > 0 {
		excludedNote = fmt.Sprintf(", %d excluded", excluded)
	}
	s.logf("sync: %s → %s: %d records read, %d new%s (%s) [%d/%d]", from, to, scanned, inserted, excludedNote,
		time.Since(started).Round(time.Second), done, total)
	return nil
}

// loop runs runOnce every interval until ctx is done; failures are logged and
// retried at the next run.
func (s *syncer) loop(ctx context.Context) {
	for {
		if err := s.runOnce(ctx, nowFunc()); err != nil && ctx.Err() == nil {
			s.logf("sync: %v (retrying in %s)", err, s.cfg.Interval)
		}
		next := time.Now().Add(s.cfg.Interval)
		s.mu.Lock()
		s.status.NextRun = next
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.cfg.Interval):
		}
	}
}

func newSyncCmd() *cobra.Command {
	var cfg syncConfig
	var once bool
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Keep a Postgres database up to date with the audit logs",
		Long: `Copy audit log records into Postgres and keep them up to date, so the
dashboard ("auditlog serve --db-url ...") can page, filter, and count any range
of the retention window instantly.

The first run loads the whole retention window, reading several 6-hour chunks
in parallel (--concurrency); it can be stopped and resumed. Later runs, every
--interval, only read what is new, plus the last --overlap of time because the
API can publish records some minutes late. Days older than --retention-days are
dropped.

--exclude leaves out records matching all the given fields, e.g. noisy
permission checks of a controller. Fields: user, namespace, verb, resource,
subresource, name, category, tenant, status; * matches any text. Rules apply to
records synced from then on; records already stored stay until their day is
dropped. The dashboard shows the rules in its status line.

Example:
  auditlog sync --db-url postgres://auditlog:secret@localhost:5432/auditlog
  auditlog sync --retention-days 90 --once
  auditlog sync --exclude 'user=system:serviceaccount:*:kyverno-*,resource=selfsubjectaccessreviews'`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cfg.validate(); err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			st, err := openStore(ctx, cfg.DBURL)
			if err != nil {
				return err
			}
			defer st.close()
			client, err := newClient()
			if err != nil {
				return fmt.Errorf("creating OAuth2 client: %w", err)
			}
			s := newSyncer(cfg, st, client)
			if once {
				if err := s.runOnce(ctx, nowFunc()); err != nil {
					return err
				}
				stats, err := st.stats(ctx)
				if err == nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "Database has %d records\n", stats.Records)
				}
				return err
			}
			log.Printf("sync: keeping %d day(s) of audit logs, checking every %s", cfg.RetentionDays, cfg.Interval)
			logExcludeRules(cfg.rules)
			s.loop(ctx)
			return nil
		},
	}
	registerSyncFlags(cmd, &cfg)
	cmd.Flags().BoolVar(&once, "once", false, "Sync once and exit instead of running continuously")
	return cmd
}

func logExcludeRules(rules excludeRules) {
	if len(rules) > 0 {
		log.Printf("sync: not storing records matching: %s", rules)
	}
}
