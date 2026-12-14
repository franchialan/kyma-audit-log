package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// store keeps audit log records in Postgres. The table is partitioned by day so
// old days can be dropped without scanning, and the extracted fields are indexed
// together with the time, which every query filters on.
type store struct {
	pool *pgxpool.Pool

	partMu sync.Mutex
	parts  map[time.Time]bool // daily partitions known to exist
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS audit_records (
	message_uuid    text        NOT NULL,
	time            timestamptz NOT NULL,
	category        text        NOT NULL DEFAULT '',
	tenant          text        NOT NULL DEFAULT '',
	username        text        NOT NULL DEFAULT '',
	namespace       text        NOT NULL DEFAULT '',
	verb            text        NOT NULL DEFAULT '',
	resource        text        NOT NULL DEFAULT '',
	subresource     text        NOT NULL DEFAULT '',
	object_name     text        NOT NULL DEFAULT '',
	request_uri     text        NOT NULL DEFAULT '',
	response_status text        NOT NULL DEFAULT '',
	record          jsonb       NOT NULL,
	-- Paths and service account names are split into words ('/', ':', '?', '=', '&'),
	-- otherwise the parser keeps /api/v1/namespaces/x/configmaps as one token.
	search          tsvector GENERATED ALWAYS AS (to_tsvector('simple',
		translate(username, ':', ' ') || ' ' || namespace || ' ' || verb || ' ' || resource || ' ' ||
		subresource || ' ' || object_name || ' ' || translate(request_uri, '/:?=&', '     ') || ' ' ||
		response_status || ' ' || category)) STORED,
	PRIMARY KEY (time, message_uuid)
) PARTITION BY RANGE (time);

CREATE INDEX IF NOT EXISTS audit_records_namespace ON audit_records (namespace, time DESC);
CREATE INDEX IF NOT EXISTS audit_records_category  ON audit_records (category, time DESC);
CREATE INDEX IF NOT EXISTS audit_records_username  ON audit_records (username, time DESC);
CREATE INDEX IF NOT EXISTS audit_records_verb      ON audit_records (verb, resource, time DESC);
CREATE INDEX IF NOT EXISTS audit_records_search    ON audit_records USING gin (search);

-- Time intervals whose records are all in audit_records.
CREATE TABLE IF NOT EXISTS sync_coverage (
	from_ts timestamptz PRIMARY KEY,
	to_ts   timestamptz NOT NULL
);

-- Settings of the last sync run that the dashboard shows (e.g. exclude rules).
CREATE TABLE IF NOT EXISTS sync_settings (
	key        text PRIMARY KEY,
	value      text NOT NULL,
	updated_at timestamptz NOT NULL DEFAULT now()
);
`

func openStore(ctx context.Context, dbURL string) (*store, error) {
	if dbURL == "" {
		return nil, errors.New("no database URL: pass --db-url or set AUDITLOG_DB_URL")
	}
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return nil, fmt.Errorf("parsing database URL: %w", err)
	}
	// Return timestamps in UTC, like the API and the dashboard, whatever the
	// time zone of the machine.
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		conn.TypeMap().RegisterType(&pgtype.Type{Name: "timestamptz", OID: pgtype.TimestamptzOID,
			Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC}})
		return nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connecting to the database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connecting to the database: %w", err)
	}
	if _, err := pool.Exec(ctx, schemaSQL); err != nil {
		pool.Close()
		return nil, fmt.Errorf("creating the database schema: %w", err)
	}
	return &store{pool: pool, parts: map[time.Time]bool{}}, nil
}

func (s *store) close() { s.pool.Close() }

func dayStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func partitionName(day time.Time) string {
	return "audit_records_" + day.Format("20060102")
}

// ensurePartitions creates the daily partitions for the given days. Sync workers
// insert into the same day at once, and CREATE TABLE IF NOT EXISTS isn't safe
// under concurrency, so creation is serialized here and "already exists" errors
// from other processes count as success.
func (s *store) ensurePartitions(ctx context.Context, days map[time.Time]bool) error {
	s.partMu.Lock()
	defer s.partMu.Unlock()
	for day := range days {
		if s.parts[day] {
			continue
		}
		sql := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s PARTITION OF audit_records FOR VALUES FROM ('%s') TO ('%s')`,
			partitionName(day), day.Format(time.RFC3339), day.AddDate(0, 0, 1).Format(time.RFC3339))
		if _, err := s.pool.Exec(ctx, sql); err != nil {
			var pgErr *pgconn.PgError
			// 42P07: relation exists; 23505: its row type was created concurrently.
			if !errors.As(err, &pgErr) || (pgErr.Code != "42P07" && pgErr.Code != "23505") {
				return fmt.Errorf("creating partition %s: %w", partitionName(day), err)
			}
		}
		s.parts[day] = true
	}
	return nil
}

// insert stores records; ones already stored (same time and message_uuid) are
// skipped, so overlapping reads of the API are harmless. It returns how many
// records were new.
func (s *store) insert(ctx context.Context, records []json.RawMessage) (int, error) {
	n, _, err := s.insertExcluding(ctx, records, nil)
	return n, err
}

// insertExcluding is insert without the records matching rules; it also returns
// how many records were dropped by the rules.
func (s *store) insertExcluding(ctx context.Context, records []json.RawMessage, rules excludeRules) (inserted, excluded int, err error) {
	if len(records) == 0 {
		return 0, 0, nil
	}
	n := len(records)
	cols := make([][]string, 12)
	for i := range cols {
		cols[i] = make([]string, 0, n)
	}
	times := make([]time.Time, 0, n)
	raws := make([]string, 0, n)
	days := map[time.Time]bool{}
	for _, raw := range records {
		f, err := extractFields(raw)
		if err != nil || f.UUID == "" {
			continue // a record without time or id can't be stored or deduplicated
		}
		if rules.match(f) {
			excluded++
			continue
		}
		days[dayStart(f.Time)] = true
		times = append(times, f.Time)
		for i, v := range []string{f.UUID, f.Category, f.Tenant, f.Username, f.Namespace, f.Verb,
			f.Resource, f.Subresource, f.ObjectName, f.RequestURI, f.Status} {
			cols[i] = append(cols[i], v)
		}
		raws = append(raws, string(raw))
	}
	if len(times) == 0 {
		return 0, excluded, nil
	}
	if err := s.ensurePartitions(ctx, days); err != nil {
		return 0, excluded, err
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO audit_records (message_uuid, time, category, tenant, username, namespace, verb,
			resource, subresource, object_name, request_uri, response_status, record)
		SELECT * FROM unnest($1::text[], $2::timestamptz[], $3::text[], $4::text[], $5::text[], $6::text[],
			$7::text[], $8::text[], $9::text[], $10::text[], $11::text[], $12::text[], $13::jsonb[])
		ON CONFLICT DO NOTHING`,
		cols[0], times, cols[1], cols[2], cols[3], cols[4], cols[5], cols[6], cols[7], cols[8], cols[9], cols[10], raws)
	if err != nil {
		return 0, excluded, fmt.Errorf("inserting records: %w", err)
	}
	return int(tag.RowsAffected()), excluded, nil
}

func (s *store) setSetting(ctx context.Context, key, value string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO sync_settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = $2, updated_at = now()`, key, value)
	return err
}

// setting returns a value saved by setSetting, or "" if there is none.
func (s *store) setting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.pool.QueryRow(ctx, `SELECT value FROM sync_settings WHERE key = $1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// interval is a half-open time range [from, to).
type interval struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// mergeIntervals sorts and joins overlapping or touching intervals.
func mergeIntervals(in []interval) []interval {
	var ivs []interval
	for _, iv := range in {
		if iv.To.After(iv.From) {
			ivs = append(ivs, iv)
		}
	}
	sort.Slice(ivs, func(i, j int) bool { return ivs[i].From.Before(ivs[j].From) })
	var out []interval
	for _, iv := range ivs {
		if len(out) > 0 && !iv.From.After(out[len(out)-1].To) {
			if iv.To.After(out[len(out)-1].To) {
				out[len(out)-1].To = iv.To
			}
			continue
		}
		out = append(out, iv)
	}
	return out
}

// gaps returns the parts of window not covered by the (merged) intervals.
func gaps(window interval, covered []interval) []interval {
	var out []interval
	cur := window.From
	for _, iv := range mergeIntervals(covered) {
		if !iv.To.After(cur) {
			continue
		}
		if !iv.From.Before(window.To) {
			break
		}
		if iv.From.After(cur) {
			out = append(out, interval{cur, iv.From})
		}
		cur = iv.To
	}
	if window.To.After(cur) {
		out = append(out, interval{cur, window.To})
	}
	return out
}

func (s *store) coverage(ctx context.Context) ([]interval, error) {
	rows, err := s.pool.Query(ctx, `SELECT from_ts, to_ts FROM sync_coverage ORDER BY from_ts`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (interval, error) {
		var iv interval
		err := r.Scan(&iv.From, &iv.To)
		iv.From, iv.To = iv.From.UTC(), iv.To.UTC()
		return iv, err
	})
}

// setCoverage replaces the coverage with the merged intervals (the table is tiny).
func (s *store) setCoverage(ctx context.Context, ivs []interval) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM sync_coverage`); err != nil {
		return err
	}
	for _, iv := range mergeIntervals(ivs) {
		if _, err := tx.Exec(ctx, `INSERT INTO sync_coverage (from_ts, to_ts) VALUES ($1, $2)`, iv.From, iv.To); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// addCoverage records that every record of iv is stored. Parallel sync workers
// (and processes) call it at once, so the read-merge-write runs in one transaction
// holding a table lock.
func (s *store) addCoverage(ctx context.Context, iv interval) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `LOCK TABLE sync_coverage IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT from_ts, to_ts FROM sync_coverage`)
	if err != nil {
		return err
	}
	cov, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (interval, error) {
		var c interval
		err := r.Scan(&c.From, &c.To)
		return c, err
	})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM sync_coverage`); err != nil {
		return err
	}
	for _, c := range mergeIntervals(append(cov, iv)) {
		if _, err := tx.Exec(ctx, `INSERT INTO sync_coverage (from_ts, to_ts) VALUES ($1, $2)`, c.From, c.To); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// prune drops the daily partitions entirely older than cutoff and trims the
// coverage. Records of the cutoff day itself stay until that day is dropped.
func (s *store) prune(ctx context.Context, cutoff time.Time) (dropped []string, err error) {
	// 'audit_records'::regclass resolves through search_path, so only this schema's
	// partitions are listed (and dropped).
	rows, err := s.pool.Query(ctx, `
		SELECT c.relname FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = 'audit_records'::regclass`)
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	cutoffDay := dayStart(cutoff)
	for _, name := range names {
		day, err := time.Parse("20060102", strings.TrimPrefix(name, "audit_records_"))
		if err != nil || day.AddDate(0, 0, 1).After(cutoffDay) {
			continue // not a daily partition, or it still holds records newer than cutoff
		}
		if _, err := s.pool.Exec(ctx, "DROP TABLE IF EXISTS "+pgx.Identifier{name}.Sanitize()); err != nil {
			return dropped, err
		}
		s.partMu.Lock()
		delete(s.parts, day)
		s.partMu.Unlock()
		dropped = append(dropped, name)
	}
	cov, err := s.coverage(ctx)
	if err != nil {
		return dropped, err
	}
	var kept []interval
	for _, iv := range cov {
		if iv.To.After(cutoffDay) {
			if iv.From.Before(cutoffDay) {
				iv.From = cutoffDay
			}
			kept = append(kept, iv)
		}
	}
	return dropped, s.setCoverage(ctx, kept)
}

// dbQuery selects records for the dashboard and exports.
type dbQuery struct {
	From, To   time.Time
	Namespaces namespaceFilter
	Category   string
	Search     string
	Sort       string // time, category, namespace, username, verb
	Ascending  bool
	Limit      int
	Offset     int
	Older      *interval // set by parseDBQuery: requested time before the database retention
}

var sortColumns = map[string]string{
	"time": "time", "category": "category", "namespace": "namespace", "username": "username",
	"verb": "verb", "resource": "resource", "tenant": "tenant", "message_uuid": "message_uuid",
}

// where builds the filter clause; the time range always comes first so the
// partitions and the (column, time) indexes are used.
func (q dbQuery) where(withCategory bool) (string, []any) {
	conds := []string{"time >= $1", "time < $2"}
	args := []any{q.From, q.To}
	add := func(cond string, arg any) {
		args = append(args, arg)
		conds = append(conds, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	if q.Namespaces.active() {
		var names []string
		for ns := range q.Namespaces {
			if ns == noNamespace {
				ns = ""
			}
			names = append(names, ns)
		}
		sort.Strings(names)
		add("namespace = ANY(?)", names)
	}
	if withCategory && q.Category != "" {
		add("category = ?", q.Category)
	}
	if q.Search != "" {
		add("search @@ websearch_to_tsquery('simple', ?)", q.Search)
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// query returns the total number of matching records and one page of them,
// each with an added "namespace" field like /api/logs.
func (s *store) query(ctx context.Context, q dbQuery) (total int, records []json.RawMessage, err error) {
	where, args := q.where(true)
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM audit_records"+where, args...).Scan(&total); err != nil {
		return 0, nil, fmt.Errorf("counting records: %w", err)
	}
	col, ok := sortColumns[q.Sort]
	if !ok {
		col = "time"
	}
	dir := "DESC"
	if q.Ascending {
		dir = "ASC"
	}
	sortExpr := col
	if col != "time" && (q.Namespaces.active() || q.Category != "" || q.Search != "") {
		// With a filter, reading the filtered rows and sorting them is fast. Postgres
		// would otherwise walk the whole sort column's index (every record of the
		// range) for the few matching rows: 7 s instead of 0.1 s for one namespace
		// over 30 days. The expression keeps the order but can't use that index.
		sortExpr = "(" + col + " || '')"
	}
	// Ties are newest first, matching the (column, time DESC) indexes: an ascending
	// time tie-break re-sorted the 1.2 million records without a namespace (30 days).
	order := fmt.Sprintf(" ORDER BY %s %s, time DESC, message_uuid", sortExpr, dir)
	if col == "time" {
		order = fmt.Sprintf(" ORDER BY time %s, message_uuid", dir)
	}
	args = append(args, q.Limit, q.Offset)
	rows, err := s.pool.Query(ctx, fmt.Sprintf("SELECT record FROM audit_records%s%s LIMIT $%d OFFSET $%d",
		where, order, len(args)-1, len(args)), args...)
	if err != nil {
		return 0, nil, fmt.Errorf("querying records: %w", err)
	}
	raws, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return 0, nil, err
	}
	records = make([]json.RawMessage, len(raws))
	for i, r := range raws {
		records[i] = r
	}
	return total, withNamespace(records), nil
}

// facets counts records per namespace and per category for the query's range
// and search. Namespace counts ignore the namespace filter and category counts
// ignore the category filter, so the dropdowns keep listing every option.
func (s *store) facets(ctx context.Context, q dbQuery) (namespaces, categories map[string]int, err error) {
	count := func(column string, q dbQuery, withCategory bool) (map[string]int, error) {
		where, args := q.where(withCategory)
		rows, err := s.pool.Query(ctx, "SELECT "+column+", count(*) FROM audit_records"+where+" GROUP BY 1", args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]int{}
		for rows.Next() {
			var k string
			var n int
			if err := rows.Scan(&k, &n); err != nil {
				return nil, err
			}
			if k == "" && column == "namespace" {
				k = noNamespace
			}
			out[k] = n
		}
		return out, rows.Err()
	}
	nsQuery := q
	nsQuery.Namespaces = nil
	if namespaces, err = count("namespace", nsQuery, true); err != nil {
		return nil, nil, fmt.Errorf("counting namespaces: %w", err)
	}
	if categories, err = count("category", q, false); err != nil {
		return nil, nil, fmt.Errorf("counting categories: %w", err)
	}
	return namespaces, categories, nil
}

// each streams every matching record, oldest first, as the API returned it.
func (s *store) each(ctx context.Context, q dbQuery, fn func(json.RawMessage) error) error {
	where, args := q.where(true)
	rows, err := s.pool.Query(ctx, "SELECT record FROM audit_records"+where+" ORDER BY time, message_uuid", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		if err := fn(raw); err != nil {
			return err
		}
	}
	return rows.Err()
}

// dbStats summarizes the database for /api/db/status and "auditlog sync".
type dbStats struct {
	Records  int        `json:"records"`
	Earliest *time.Time `json:"earliest,omitempty"`
	Latest   *time.Time `json:"latest,omitempty"`
	Coverage []interval `json:"coverage"`
}

func (s *store) stats(ctx context.Context) (dbStats, error) {
	var st dbStats
	if err := s.pool.QueryRow(ctx, `SELECT count(*), min(time), max(time) FROM audit_records`).Scan(&st.Records, &st.Earliest, &st.Latest); err != nil {
		return st, err
	}
	cov, err := s.coverage(ctx)
	st.Coverage = cov
	if st.Coverage == nil {
		st.Coverage = []interval{}
	}
	return st, err
}
