package cmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// A scan reads a whole range in the background for the dashboard. The API can't
// filter or count by namespace, and a busy subaccount has about 14,000 records per
// hour, so listing every namespace of two days means reading ~700,000 records
// (about 20 minutes). The dashboard polls the scan: records show up as they arrive
// (up to maxDashboardRecords matching ones), and namespace counts keep growing until
// the end of the range.

// maxFinishedScans is how many completed scans are kept for polling.
const maxFinishedScans = 2

type scanState string

const (
	scanRunning  scanState = "running"
	scanDone     scanState = "done"
	scanFailed   scanState = "error"
	scanCanceled scanState = "canceled"
)

type scanJob struct {
	id, key  string
	from, to string // to is "" for "until now"
	filter   namespaceFilter
	limit    int // maxDashboardRecords when the scan started
	cancel   context.CancelFunc

	mu        sync.Mutex
	state     scanState
	err       string
	scanned   int
	records   []json.RawMessage // annotated with "namespace", at most maxDashboardRecords
	truncated bool              // matching records beyond the cap were left out
	counts    namespaceCounts   // every namespace of the range read so far
	progress  float64           // 0..1, from the time of the last record read
	started   time.Time
	finished  time.Time
}

// scanStatus is the poll response.
type scanStatus struct {
	ID        string         `json:"id"`
	State     scanState      `json:"state"`
	Error     string         `json:"error,omitempty"`
	Progress  float64        `json:"progress"`
	Scanned   int            `json:"scanned"`
	Matched   int            `json:"matched"`
	Limit     int            `json:"limit"`
	Truncated bool           `json:"truncated"`
	Counts    map[string]int `json:"counts"` // "-" = records without a namespace
	Elapsed   float64        `json:"elapsedSeconds"`
	// Records holds the records after the requested offset; Next is the offset to ask for next.
	Records []json.RawMessage `json:"records"`
	Next    int               `json:"next"`
}

type scanManager struct {
	mu       sync.Mutex
	jobs     map[string]*scanJob
	finished []string
	active   *scanJob
	running  sync.WaitGroup // scans still reading pages, including canceled ones
}

var scans = &scanManager{jobs: map[string]*scanJob{}}

func newScanID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// start returns the running or finished scan for the same range and filter, or
// starts a new one. Starting a new scan cancels the previous running one: the
// dashboard shows one range at a time, and reading two ranges at once only
// competes for the API rate limit.
func (m *scanManager) start(client *http.Client, from, to string, filter namespaceFilter) *scanJob {
	key := from + "|" + to + "|" + filter.String()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		j.mu.Lock()
		reusable := j.key == key && (j.state == scanRunning || j.state == scanDone) && to != ""
		j.mu.Unlock()
		if reusable {
			return j
		}
	}
	if m.active != nil {
		m.active.cancel()
	}

	ctx, cancel := context.WithCancel(context.Background())
	j := &scanJob{
		id: newScanID(), key: key, from: from, to: to, filter: filter, limit: maxDashboardRecords, cancel: cancel,
		state: scanRunning, counts: namespaceCounts{}, started: time.Now(),
	}
	m.jobs[j.id] = j
	m.active = j
	m.running.Add(1)
	go m.run(ctx, client, j)
	return j
}

// stop cancels every scan and waits until none is reading pages.
func (m *scanManager) stop() {
	m.mu.Lock()
	for _, j := range m.jobs {
		j.cancel()
	}
	m.mu.Unlock()
	m.running.Wait()
}

func (m *scanManager) get(id string) *scanJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jobs[id]
}

func (m *scanManager) run(ctx context.Context, client *http.Client, j *scanJob) {
	defer m.running.Done()
	start, _ := time.Parse(timeLayout, j.from)
	end := j.started.UTC()
	if j.to != "" {
		end, _ = time.Parse(timeLayout, j.to)
	}

	err := forEachPage(ctx, client, j.from, j.to, func(page []json.RawMessage, hasMore bool) error {
		annotated := withNamespace(page)
		j.mu.Lock()
		defer j.mu.Unlock()
		for i, rec := range page {
			ns := recordNamespace(rec)
			j.counts[ns]++
			if !j.filter.matches(ns) {
				continue
			}
			if len(j.records) < j.limit {
				j.records = append(j.records, annotated[i])
			} else {
				j.truncated = true
			}
		}
		j.scanned += len(page)
		if len(page) > 0 {
			j.progress = rangeProgress(page[len(page)-1], start, end)
		}
		return nil
	})

	j.mu.Lock()
	switch {
	case ctx.Err() != nil:
		j.state = scanCanceled
	case err != nil:
		j.state, j.err = scanFailed, err.Error()
	default:
		j.state, j.progress = scanDone, 1
	}
	j.finished = time.Now()
	j.mu.Unlock()
	j.cancel()

	m.mu.Lock()
	if m.active == j {
		m.active = nil
	}
	m.finished = append(m.finished, j.id)
	for len(m.finished) > maxFinishedScans {
		delete(m.jobs, m.finished[0])
		m.finished = m.finished[1:]
	}
	m.mu.Unlock()
}

// rangeProgress estimates how much of [start, end] was read from the time of the
// last record: the API returns records oldest first, page by page.
func rangeProgress(rec json.RawMessage, start, end time.Time) float64 {
	var r struct {
		Time string `json:"time"`
	}
	if json.Unmarshal(rec, &r) != nil {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, r.Time)
	if err != nil || !end.After(start) {
		return 0
	}
	p := float64(t.Sub(start)) / float64(end.Sub(start))
	switch {
	case p < 0:
		return 0
	case p > 0.99:
		return 0.99 // 1 only once the last page was read
	}
	return p
}

// status returns the scan state and the records after offset.
func (j *scanJob) status(offset int) scanStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	counts := make(map[string]int, len(j.counts))
	for ns, n := range j.counts {
		if ns == "" {
			ns = noNamespace
		}
		counts[ns] = n
	}
	if offset < 0 || offset > len(j.records) {
		offset = len(j.records)
	}
	end := time.Now()
	if !j.finished.IsZero() {
		end = j.finished
	}
	return scanStatus{
		ID: j.id, State: j.state, Error: j.err, Progress: j.progress,
		Scanned: j.scanned, Matched: len(j.records), Limit: j.limit, Truncated: j.truncated,
		Counts: counts, Elapsed: end.Sub(j.started).Seconds(),
		Records: append([]json.RawMessage{}, j.records[offset:]...), Next: len(j.records),
	}
}

// handleScanStart starts (or reuses) a background scan and returns its first status.
// Query params: time_from, time_to, namespace (as for /api/logs).
func handleScanStart(w http.ResponseWriter, r *http.Request) {
	timeFrom := r.URL.Query().Get("time_from")
	timeTo := r.URL.Query().Get("time_to")
	filter := newNamespaceFilter(r.URL.Query()["namespace"])
	if err := validateTimeRange(timeFrom, timeTo, nowFunc()); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	timeFrom = applyDefaultRange(timeFrom, timeTo, nowFunc())

	client, err := clientFactory()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to create OAuth2 client: "+err.Error())
		return
	}
	j := scans.start(client, timeFrom, timeTo, filter)
	writeScanStatus(w, j.status(0))
}

// handleScanPoll returns a scan's status and the records after ?offset=.
func handleScanPoll(w http.ResponseWriter, r *http.Request) {
	j := scans.get(r.URL.Query().Get("id"))
	if j == nil {
		writeJSONError(w, http.StatusNotFound, "unknown or expired scan; fetch the logs again")
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	writeScanStatus(w, j.status(offset))
}

func writeScanStatus(w http.ResponseWriter, s scanStatus) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s)
}
