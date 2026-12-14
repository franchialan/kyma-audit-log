package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.Parse(timeLayout, s)
	if err != nil {
		panic(err)
	}
	return t
}

func iv(from, to string) interval { return interval{at(from), at(to)} }

func TestMergeIntervalsAndGaps(t *testing.T) {
	merged := mergeIntervals([]interval{
		iv("2026-12-10T05:00:00", "2026-12-10T06:00:00"),
		iv("2026-12-10T00:00:00", "2026-12-10T02:00:00"),
		iv("2026-12-10T02:00:00", "2026-12-10T03:00:00"), // touches the previous one
		iv("2026-12-10T05:30:00", "2026-12-10T05:45:00"), // inside another
		iv("2026-12-10T08:00:00", "2026-12-10T08:00:00"), // empty
	})
	if fmt.Sprint(merged) != fmt.Sprint([]interval{iv("2026-12-10T00:00:00", "2026-12-10T03:00:00"), iv("2026-12-10T05:00:00", "2026-12-10T06:00:00")}) {
		t.Errorf("merged = %v", merged)
	}
	got := gaps(iv("2026-12-09T22:00:00", "2026-12-10T07:00:00"), merged)
	want := []interval{
		iv("2026-12-09T22:00:00", "2026-12-10T00:00:00"),
		iv("2026-12-10T03:00:00", "2026-12-10T05:00:00"),
		iv("2026-12-10T06:00:00", "2026-12-10T07:00:00"),
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("gaps = %v, want %v", got, want)
	}
	if g := gaps(iv("2026-12-10T00:30:00", "2026-12-10T01:00:00"), merged); len(g) != 0 {
		t.Errorf("a covered window has no gaps, got %v", g)
	}
	if g := gaps(iv("2026-12-10T00:00:00", "2026-12-10T01:00:00"), nil); len(g) != 1 {
		t.Errorf("without coverage the whole window is a gap, got %v", g)
	}
}

func TestSyncChunks(t *testing.T) {
	got := syncChunks([]interval{iv("2026-12-08T20:30:00", "2026-12-09T13:15:00")})
	want := []interval{
		iv("2026-12-08T20:30:00", "2026-12-09T00:00:00"),
		iv("2026-12-09T00:00:00", "2026-12-09T06:00:00"),
		iv("2026-12-09T06:00:00", "2026-12-09T12:00:00"),
		iv("2026-12-09T12:00:00", "2026-12-09T13:15:00"),
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("chunks = %v, want %v", got, want)
	}
}

func TestExtractFields(t *testing.T) {
	r := newK8sRecord("tmlp", "/api/v1/namespaces/tmlp/serviceaccounts/sa-vso/token")
	r.MessageUUID, r.Time = "uuid-1", "2026-12-13T11:30:00.123Z"
	r.User = `{"username":"system:serviceaccount:northstar-system:vso"}`
	f, err := extractFields(rawRecord(t, r))
	if err != nil {
		t.Fatal(err)
	}
	if f.UUID != "uuid-1" || !f.Time.Equal(time.Date(2026, 12, 13, 11, 30, 0, 123e6, time.UTC)) || f.Namespace != "tmlp" ||
		f.Username != "system:serviceaccount:northstar-system:vso" || f.Verb != "create" || f.Resource != "serviceaccounts" ||
		f.ObjectName != "sa-vso" || !strings.HasPrefix(f.RequestURI, "/api/v1/namespaces/tmlp") {
		t.Errorf("fields = %+v", f)
	}
	sec := newTestRecord("audit.security-events", "2026-12-13T11:30:00.000Z")
	sec.User = "plain-user"
	if f, err := extractFields(rawRecord(t, sec)); err != nil || f.Namespace != "" || f.Username != "plain-user" || f.Category != "audit.security-events" {
		t.Errorf("security event fields = %+v, %v", f, err)
	}
	bad := newTestRecord("x", "not a time")
	if _, err := extractFields(rawRecord(t, bad)); err == nil {
		t.Error("a record without a valid time must be rejected")
	}
}

// --- Postgres integration tests (AUDITLOG_TEST_DB_URL) ---

// testStore opens a store in a fresh schema, dropped after the test.
func testStore(t *testing.T) *store {
	t.Helper()
	base := os.Getenv("AUDITLOG_TEST_DB_URL")
	if base == "" {
		t.Skip("set AUDITLOG_TEST_DB_URL to run the Postgres tests")
	}
	ctx := context.Background()
	admin, err := openStore(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("test_%d", time.Now().UnixNano())
	if _, err := admin.pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	st, err := openStore(ctx, base+sep+"search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		st.close()
		admin.pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.close()
	})
	return st
}

// k8sAt is a Kubernetes record with its own id and time.
func k8sAt(id, ts, namespace, user string) json.RawMessage {
	uri := "/api/v1/nodes/node-1/status"
	if namespace != "" {
		uri = "/api/v1/namespaces/" + namespace + "/configmaps/cm"
	}
	r := newK8sRecord(namespace, uri)
	r.MessageUUID, r.Time, r.User = id, ts, `{"username":"`+user+`"}`
	b, _ := json.Marshal(r)
	return b
}

func TestStore_InsertIsIdempotentAndPartitioned(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	recs := []json.RawMessage{
		k8sAt("a", "2026-12-11T23:59:59.000Z", "tmlp", "alice"),
		k8sAt("b", "2026-12-12T00:00:00.000Z", "kyma-system", "bob"),
		k8sAt("c", "2026-12-12T10:00:00.000Z", "", "kubelet"),
	}
	if n, err := st.insert(ctx, recs); err != nil || n != 3 {
		t.Fatalf("first insert: %d, %v", n, err)
	}
	if n, err := st.insert(ctx, recs); err != nil || n != 0 {
		t.Fatalf("re-inserting the same records must be a no-op, got %d, %v", n, err)
	}
	var parts []string
	rows, _ := st.pool.Query(ctx, `SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = 'audit_records'::regclass`)
	for rows.Next() {
		var n string
		rows.Scan(&n)
		parts = append(parts, n)
	}
	sort.Strings(parts)
	if fmt.Sprint(parts) != "[audit_records_20261211 audit_records_20261212]" {
		t.Errorf("partitions = %v", parts)
	}
	// Records come back with the fields the API sent.
	_, page, err := st.query(ctx, dbQuery{From: at("2026-12-11T00:00:00"), To: at("2026-12-13T00:00:00"), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var first map[string]any
	json.Unmarshal(page[0], &first)
	if first["message_uuid"] != "c" || first["namespace"] != "" || first["message"] == nil {
		t.Errorf("newest record = %v", first)
	}
}

func TestStore_QueryFiltersSortsAndPages(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	var recs []json.RawMessage
	for i := 0; i < 25; i++ {
		ns, user := "kyma-system", "kyverno"
		switch {
		case i%5 == 0:
			ns, user = "tmlp", "alice"
		case i%5 == 1:
			ns, user = "", "kubelet"
		}
		recs = append(recs, k8sAt(fmt.Sprintf("id-%02d", i), fmt.Sprintf("2026-12-12T10:%02d:00.000Z", i), ns, user))
	}
	if _, err := st.insert(ctx, recs); err != nil {
		t.Fatal(err)
	}
	day := dbQuery{From: at("2026-12-12T00:00:00"), To: at("2026-12-13T00:00:00"), Limit: 10}

	total, page, _ := st.query(ctx, day)
	if total != 25 || len(page) != 10 || !strings.Contains(string(page[0]), `"id-24"`) {
		t.Errorf("first page: total %d, %d records, newest first? %s", total, len(page), page[0][:40])
	}
	q := day
	q.Offset = 20
	if _, page, _ := st.query(ctx, q); len(page) != 5 || !strings.Contains(string(page[4]), `"id-00"`) {
		t.Errorf("last page: %d records", len(page))
	}
	q = day
	q.Namespaces = newNamespaceFilter([]string{"tmlp"})
	if total, _, _ := st.query(ctx, q); total != 5 {
		t.Errorf("tmlp: %d, want 5", total)
	}
	q.Namespaces = newNamespaceFilter([]string{"-"})
	if total, _, _ := st.query(ctx, q); total != 5 {
		t.Errorf("no namespace: %d, want 5", total)
	}
	q = day
	q.Search = "alice"
	if total, _, _ := st.query(ctx, q); total != 5 {
		t.Errorf("search alice: %d, want 5", total)
	}
	q.Search = "configmaps tmlp"
	if total, _, _ := st.query(ctx, q); total != 5 {
		t.Errorf("search 'configmaps tmlp': %d, want 5", total)
	}
	q = day
	q.From = at("2026-12-12T10:10:00")
	q.To = at("2026-12-12T10:20:00")
	q.Ascending = true
	if total, page, _ := st.query(ctx, q); total != 10 || !strings.Contains(string(page[0]), `"id-10"`) {
		t.Errorf("time window ascending: total %d", total)
	}

	// Sorting by a column: ties are newest first, with or without a filter.
	ids := func(page []json.RawMessage) string {
		var out []string
		for _, r := range page {
			var m map[string]any
			json.Unmarshal(r, &m)
			out = append(out, m["message_uuid"].(string))
		}
		return strings.Join(out, " ")
	}
	q = day
	q.Sort, q.Ascending, q.Limit = "username", true, 7
	if _, page, _ := st.query(ctx, q); ids(page) != "id-20 id-15 id-10 id-05 id-00 id-21 id-16" {
		t.Errorf("by user ascending = %s, want alice's newest first, then kubelet's", ids(page))
	}
	q.Ascending = false
	q.Namespaces = newNamespaceFilter([]string{"tmlp", "-"})
	if _, page, _ := st.query(ctx, q); ids(page) != "id-21 id-16 id-11 id-06 id-01 id-20 id-15" {
		t.Errorf("filtered, by user descending = %s, want kubelet's newest first, then alice's", ids(page))
	}

	q = day
	q.Namespaces = newNamespaceFilter([]string{"tmlp"})
	nsCounts, cats, err := st.facets(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if nsCounts["kyma-system"] != 15 || nsCounts["tmlp"] != 5 || nsCounts["-"] != 5 {
		t.Errorf("namespace counts must ignore the namespace filter: %v", nsCounts)
	}
	if cats["audit.configuration"] != 5 {
		t.Errorf("category counts must apply the namespace filter: %v", cats)
	}

	var exported []string
	q = day
	q.Namespaces = newNamespaceFilter([]string{"tmlp"})
	st.each(ctx, q, func(r json.RawMessage) error {
		var m map[string]any
		json.Unmarshal(r, &m)
		exported = append(exported, m["message_uuid"].(string))
		return nil
	})
	if fmt.Sprint(exported) != "[id-00 id-05 id-10 id-15 id-20]" {
		t.Errorf("export (oldest first) = %v", exported)
	}
}

func TestStore_PruneDropsOldDaysAndTrimsCoverage(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	st.insert(ctx, []json.RawMessage{
		k8sAt("old", "2026-12-01T12:00:00.000Z", "tmlp", "a"),
		k8sAt("edge", "2026-12-05T01:00:00.000Z", "tmlp", "a"),
		k8sAt("new", "2026-12-12T12:00:00.000Z", "tmlp", "a"),
	})
	st.setCoverage(ctx, []interval{iv("2026-12-01T00:00:00", "2026-12-13T00:00:00")})

	dropped, err := st.prune(ctx, at("2026-12-05T06:00:00"))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(dropped) != "[audit_records_20261201]" {
		t.Errorf("dropped = %v", dropped)
	}
	stats, _ := st.stats(ctx)
	if stats.Records != 2 {
		t.Errorf("records left = %d, want 2 (the cutoff day stays until it is a whole day old)", stats.Records)
	}
	if fmt.Sprint(stats.Coverage) != fmt.Sprint([]interval{iv("2026-12-05T00:00:00", "2026-12-13T00:00:00")}) {
		t.Errorf("coverage = %v", stats.Coverage)
	}
}

// rangeAPI serves a fixed dataset, honoring time_from/time_to like the real API,
// three records per page.
func rangeAPI(t *testing.T, data []json.RawMessage) (*httptest.Server, *int32) {
	t.Helper()
	type rec struct {
		raw json.RawMessage
		t   time.Time
	}
	var all []rec
	for _, r := range data {
		f, _ := extractFields(r)
		all = append(all, rec{r, f.Time})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		q := r.URL.Query()
		from, _ := time.Parse(timeLayout, q.Get("time_from"))
		to, _ := time.Parse(timeLayout, q.Get("time_to"))
		var page []json.RawMessage
		for _, x := range all {
			if !x.t.Before(from) && x.t.Before(to) {
				page = append(page, x.raw)
			}
		}
		start := 0
		fmt.Sscanf(q.Get("handle"), "%d", &start)
		end := start + 3
		if end < len(page) {
			w.Header().Set("Paging", fmt.Sprintf("handle=%d", end))
		} else {
			end = len(page)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(page[start:end])
	}))
	t.Cleanup(srv.Close)
	config.serviceBinding.URL = srv.URL
	return srv, &calls
}

func quietSyncer(cfg syncConfig, st *store, client *http.Client) *syncer {
	s := newSyncer(cfg, st, client)
	s.logf = func(string, ...any) {}
	return s
}

func TestSyncer_InitialLoadThenIncremental(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	now := at("2026-12-13T12:00:00")
	var data []json.RawMessage
	for i := 0; i < 40; i++ { // one record every 3 hours over 5 days
		ts := now.Add(-time.Duration(i*3) * time.Hour).Add(-time.Minute)
		data = append(data, k8sAt(fmt.Sprintf("r%02d", i), ts.Format("2006-01-02T15:04:05.000Z"), "tmlp", "a"))
	}
	srv, calls := rangeAPI(t, data)
	s := quietSyncer(syncConfig{RetentionDays: 3, Overlap: 15 * time.Minute, Concurrency: 2, Interval: time.Minute}, st, srv.Client())

	if err := s.runOnce(ctx, now); err != nil {
		t.Fatal(err)
	}
	stats, _ := st.stats(ctx)
	if stats.Records != 24 { // records within the last 3 days
		t.Errorf("records after the initial load = %d, want 24", stats.Records)
	}
	snap := s.snapshot()
	if snap.ChunksTotal != 12 || snap.ChunksDone != 12 || snap.Inserted != 24 {
		t.Errorf("status = %+v, want 12 six-hour chunks and 24 records", snap)
	}
	if fmt.Sprint(stats.Coverage) != fmt.Sprint([]interval{{now.Add(-72 * time.Hour), now.Add(-15 * time.Minute)}}) {
		t.Errorf("coverage = %v, want the window up to now-overlap", stats.Coverage)
	}

	// Five minutes later only the overlap tail is read again.
	before := atomic.LoadInt32(calls)
	late := k8sAt("late", now.Add(-5*time.Minute).Format("2006-01-02T15:04:05.000Z"), "kyma-system", "b")
	srv2, calls2 := rangeAPI(t, append(data, late))
	s.client = srv2.Client()
	if err := s.runOnce(ctx, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// The re-read tail (11:45 → 12:05) crosses the 12:00 chunk boundary: two small reads.
	if got := atomic.LoadInt32(calls2); got != 2 || before == 0 {
		t.Errorf("incremental run made %d API calls, want 2", got)
	}
	stats, _ = st.stats(ctx)
	if stats.Records != 25 {
		t.Errorf("records after the incremental run = %d, want 25 (the late record)", stats.Records)
	}
}

func TestSyncer_ResumesAfterAFailedChunk(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	now := at("2026-12-13T12:00:00")
	data := []json.RawMessage{
		k8sAt("d1", "2026-12-11T14:00:00.000Z", "tmlp", "a"), // inside the 2-day window (from 12-11T12:00)
		k8sAt("d2", "2026-12-12T10:00:00.000Z", "tmlp", "a"),
		k8sAt("d3", "2026-12-13T10:00:00.000Z", "tmlp", "a"),
	}
	srv, _ := rangeAPI(t, data)
	// The API fails for 2026-12-12; the other days must still be covered.
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Query().Get("time_from"), "2026-12-12") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		u, _ := url.Parse(srv.URL + r.URL.String())
		resp, err := http.Get(u.String())
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		var body []json.RawMessage
		json.NewDecoder(resp.Body).Decode(&body)
		json.NewEncoder(w).Encode(body)
	}))
	defer failing.Close()
	config.serviceBinding.URL = failing.URL
	s := quietSyncer(syncConfig{RetentionDays: 2, Overlap: 15 * time.Minute, Concurrency: 1, Interval: time.Minute}, st, failing.Client())

	if err := s.runOnce(ctx, now); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("runOnce error = %v, want the failing day's 500", err)
	}
	stats, _ := st.stats(ctx)
	if stats.Records != 2 || len(stats.Coverage) != 2 {
		t.Errorf("after the failure: %d records, coverage %v; want the two good days", stats.Records, stats.Coverage)
	}

	config.serviceBinding.URL = srv.URL
	s.client = srv.Client()
	if err := s.runOnce(ctx, now); err != nil {
		t.Fatal(err)
	}
	stats, _ = st.stats(ctx)
	if stats.Records != 3 || len(stats.Coverage) != 1 {
		t.Errorf("after the retry: %d records, coverage %v; want 3 records, one interval", stats.Records, stats.Coverage)
	}
}
