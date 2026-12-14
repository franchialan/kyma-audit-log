package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// resetScans gives each test its own scan manager and dashboard limit.
func resetScans(t *testing.T, limit int) {
	t.Helper()
	origScans, origLimit, origNow := scans, maxDashboardRecords, nowFunc
	scans = &scanManager{jobs: map[string]*scanJob{}}
	maxDashboardRecords = limit
	nowFunc = func() time.Time { return testNow }
	t.Cleanup(func() {
		scans.stop() // background scans must not outlive the test's fake API and globals
		scans, maxDashboardRecords, nowFunc = origScans, origLimit, origNow
	})
}

func waitScan(t *testing.T, j *scanJob) scanStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := j.status(0); st.State != scanRunning {
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("scan did not finish")
	return scanStatus{}
}

func TestScan_CountsTheWholeRangeBeyondTheCap(t *testing.T) {
	resetScans(t, 4)
	srv, _ := mixedAPI(t, 6, samplePage()...) // 30 records

	st := waitScan(t, scans.start(srv.Client(), "2026-12-13T10:00:00", "2026-12-13T12:00:00", nil))

	if st.State != scanDone || st.Scanned != 30 || st.Progress != 1 {
		t.Errorf("state = %s, scanned = %d, progress = %v; want done, 30, 1", st.State, st.Scanned, st.Progress)
	}
	if st.Matched != 4 || len(st.Records) != 4 || !st.Truncated {
		t.Errorf("matched = %d, records = %d, truncated = %v; want 4, 4, true", st.Matched, len(st.Records), st.Truncated)
	}
	// Counts keep going after the cap: this is what fills the namespace dropdown.
	if st.Counts["kyma-system"] != 12 || st.Counts["tmlp"] != 6 || st.Counts["-"] != 12 {
		t.Errorf("counts = %v, want kyma-system 12, tmlp 6, - 12 over the whole range", st.Counts)
	}
}

func TestScan_NamespaceFilterKeepsCountingEveryNamespace(t *testing.T) {
	resetScans(t, 4)
	srv, _ := mixedAPI(t, 6, samplePage()...)

	st := waitScan(t, scans.start(srv.Client(), "2026-12-13T10:00:00", "2026-12-13T12:00:00", newNamespaceFilter([]string{"tmlp"})))

	if st.Matched != 4 || !st.Truncated {
		t.Errorf("matched = %d, truncated = %v; want 4 of the 6 tmlp records", st.Matched, st.Truncated)
	}
	for _, raw := range st.Records {
		var r map[string]any
		json.Unmarshal(raw, &r)
		if r["namespace"] != "tmlp" {
			t.Errorf("record namespace = %v, want tmlp", r["namespace"])
		}
	}
	if len(st.Counts) != 3 || st.Counts["kyma-system"] != 12 {
		t.Errorf("counts = %v, want all namespaces of the range", st.Counts)
	}
}

func TestScan_PollReturnsOnlyNewRecords(t *testing.T) {
	resetScans(t, 100)
	srv, _ := mixedAPI(t, 2, samplePage()...)
	j := scans.start(srv.Client(), "2026-12-13T10:00:00", "2026-12-13T12:00:00", nil)
	waitScan(t, j)

	if st := j.status(0); len(st.Records) != 10 || st.Next != 10 {
		t.Errorf("offset 0: %d records, next %d; want 10, 10", len(st.Records), st.Next)
	}
	if st := j.status(7); len(st.Records) != 3 || st.Next != 10 {
		t.Errorf("offset 7: %d records, next %d; want 3, 10", len(st.Records), st.Next)
	}
	if st := j.status(10); len(st.Records) != 0 {
		t.Errorf("offset 10: %d records, want 0", len(st.Records))
	}
	if st := j.status(99); len(st.Records) != 0 || st.Next != 10 {
		t.Errorf("offset past the end: %d records, next %d", len(st.Records), st.Next)
	}
}

func TestScan_ReusesTheSameFixedRange(t *testing.T) {
	resetScans(t, 100)
	srv, calls := mixedAPI(t, 1, samplePage()...)

	a := scans.start(srv.Client(), "2026-12-13T10:00:00", "2026-12-13T12:00:00", nil)
	waitScan(t, a)
	b := scans.start(srv.Client(), "2026-12-13T10:00:00", "2026-12-13T12:00:00", nil)
	if a != b || *calls != 1 {
		t.Errorf("same range should reuse the finished scan (calls = %d)", *calls)
	}
	// "Until now" moves, so it is always read again.
	c := scans.start(srv.Client(), "2026-12-13T10:00:00", "", nil)
	waitScan(t, c)
	d := scans.start(srv.Client(), "2026-12-13T10:00:00", "", nil)
	if c == d {
		t.Error("a range until now must not be reused")
	}
}

func TestScan_NewScanCancelsTheRunningOne(t *testing.T) {
	resetScans(t, 1000)
	var calls int32
	body, _ := json.Marshal(samplePage())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		time.Sleep(20 * time.Millisecond)
		w.Header().Set("Paging", fmt.Sprintf("handle=p%d", n)) // endless pages
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	}))
	defer srv.Close()
	config.serviceBinding.URL = srv.URL

	first := scans.start(srv.Client(), "2026-12-12T00:00:00", "2026-12-13T00:00:00", nil)
	time.Sleep(60 * time.Millisecond)
	second := scans.start(srv.Client(), "2026-12-13T00:00:00", "2026-12-13T12:00:00", nil)

	if st := waitScan(t, first); st.State != scanCanceled {
		t.Errorf("first scan state = %s, want canceled", st.State)
	}
	if st := second.status(0); st.State != scanRunning {
		t.Errorf("second scan state = %s, want running", st.State)
	}
}

func TestScan_APIErrorIsReported(t *testing.T) {
	resetScans(t, 100)
	srv, _ := statusSequence(t, nil, http.StatusInternalServerError)
	config.serviceBinding.URL = srv.URL

	st := waitScan(t, scans.start(srv.Client(), "2026-12-13T10:00:00", "2026-12-13T12:00:00", nil))
	if st.State != scanFailed || st.Error == "" {
		t.Errorf("state = %s, error = %q; want an error", st.State, st.Error)
	}
}

func TestRangeProgress(t *testing.T) {
	start := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	end := start.Add(4 * time.Hour)
	rec := func(ts string) json.RawMessage { return json.RawMessage(`{"time":"` + ts + `"}`) }
	tests := map[string]float64{
		"2026-12-13T11:00:00.000Z": 0.25,
		"2026-12-13T09:00:00.000Z": 0,
		"2026-12-13T13:59:59.999Z": 0.99,
		"2026-12-13T15:00:00.000Z": 0.99,
		"not a time":               0,
	}
	for ts, want := range tests {
		if got := rangeProgress(rec(ts), start, end); got != want {
			t.Errorf("rangeProgress(%s) = %v, want %v", ts, got, want)
		}
	}
}

func TestScanHandlers(t *testing.T) {
	resetScans(t, 100)
	srv, _ := mixedAPI(t, 3, samplePage()...)
	origFactory := clientFactory
	clientFactory = func() (*http.Client, error) { return srv.Client(), nil }
	defer func() { clientFactory = origFactory }()
	mux := newServeMux(serverOptions{})

	get := func(url string) (*httptest.ResponseRecorder, scanStatus) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
		var st scanStatus
		json.Unmarshal(rec.Body.Bytes(), &st)
		return rec, st
	}

	if rec, _ := get("/api/scan?time_from=2026-08-01T00:00:00"); rec.Code != http.StatusBadRequest {
		t.Errorf("out-of-retention range: status %d, want 400", rec.Code)
	}
	if rec, _ := get("/api/scan/poll?id=nope"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown scan: status %d, want 404", rec.Code)
	}

	rec, st := get("/api/scan?time_from=2026-12-13T10:00:00&time_to=2026-12-13T12:00:00&namespace=kyma-system")
	if rec.Code != http.StatusOK || st.ID == "" {
		t.Fatalf("start: status %d, id %q", rec.Code, st.ID)
	}
	var received int
	deadline := time.Now().Add(5 * time.Second)
	for offset := 0; time.Now().Before(deadline); {
		_, st = get(fmt.Sprintf("/api/scan/poll?id=%s&offset=%d", st.ID, offset))
		received += len(st.Records)
		offset = st.Next
		if st.State != scanRunning {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st.State != scanDone || received != 6 || st.Counts["tmlp"] != 3 {
		t.Errorf("state %s, received %d kyma-system records, counts %v; want done, 6, tmlp 3", st.State, received, st.Counts)
	}
}

func TestDashboard_UsesBackgroundScan(t *testing.T) {
	body := renderDashboard(t, serverOptions{})
	for _, want := range []string{
		"let url = '/api/scan?';",
		"'/api/scan/poll?id=' + encodeURIComponent(id) + '&offset=' + scanOffset",
		`id="scanProgress"`,
		"Namespace counts update until the end of the range.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard should contain %q", want)
		}
	}
}
