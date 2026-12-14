package cmd

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// pagedAPI serves `pages` pages of `perPage` records each, linked by Paging handles.
func pagedAPI(t *testing.T, pages, perPage int) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		page := 0
		if h := r.URL.Query().Get("handle"); h != "" {
			fmt.Sscanf(h, "p%d", &page)
		}
		var records []auditLogRecord
		for i := 0; i < perPage; i++ {
			records = append(records, newTestRecord("audit.configuration", fmt.Sprintf("2026-12-13T11:%02d:%02d.000Z", page, i)))
		}
		if page+1 < pages {
			w.Header().Set("Paging", fmt.Sprintf("handle=p%d", page+1))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(records)
	}))
	t.Cleanup(srv.Close)
	config.serviceBinding.URL = srv.URL
	return srv, &calls
}

func TestFetchRecords_Limit(t *testing.T) {
	tests := []struct {
		name          string
		limit         int
		wantRecords   int
		wantTruncated bool
		wantCalls     int32
	}{
		{name: "no limit fetches every page", limit: 0, wantRecords: 12, wantCalls: 4},
		{name: "stops early once the limit is reached", limit: 5, wantRecords: 5, wantTruncated: true, wantCalls: 2},
		{name: "limit on a page boundary with more pages", limit: 6, wantRecords: 6, wantTruncated: true, wantCalls: 2},
		{name: "limit equal to the total is not truncated", limit: 12, wantRecords: 12, wantCalls: 4},
		{name: "limit above the total", limit: 100, wantRecords: 12, wantCalls: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, calls := pagedAPI(t, 4, 3)
			records, truncated, _, err := fetchRecords(srv.Client(), "", "", tt.limit, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != tt.wantRecords || truncated != tt.wantTruncated || *calls != tt.wantCalls {
				t.Errorf("got %d records, truncated=%v, %d calls; want %d, %v, %d",
					len(records), truncated, *calls, tt.wantRecords, tt.wantTruncated, tt.wantCalls)
			}
		})
	}
}

func withDashboardLimit(t *testing.T, limit int, srv *httptest.Server) {
	t.Helper()
	origLimit, origFactory, origNow := maxDashboardRecords, clientFactory, nowFunc
	maxDashboardRecords = limit
	clientFactory = func() (*http.Client, error) { return srv.Client(), nil }
	nowFunc = func() time.Time { return testNow }
	t.Cleanup(func() { maxDashboardRecords, clientFactory, nowFunc = origLimit, origFactory, origNow })
}

func TestAPILogs_TruncatesLargeResults(t *testing.T) {
	srv, _ := pagedAPI(t, 4, 3)
	withDashboardLimit(t, 5, srv)

	rec := httptest.NewRecorder()
	newServeMux(serverOptions{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs", nil))

	var records []json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &records); err != nil {
		t.Fatalf("body is not a JSON array: %v", err)
	}
	if len(records) != 5 {
		t.Errorf("records = %d, want 5", len(records))
	}
	if rec.Header().Get("X-Auditlog-Truncated") != "true" || rec.Header().Get("X-Auditlog-Limit") != "5" {
		t.Errorf("headers = %v, want truncated=true and limit=5", rec.Header())
	}
}

func TestAPILogs_SmallResultsAreNotMarkedTruncated(t *testing.T) {
	srv, _ := pagedAPI(t, 2, 3)
	withDashboardLimit(t, 50, srv)

	rec := httptest.NewRecorder()
	newServeMux(serverOptions{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs", nil))

	if rec.Header().Get("X-Auditlog-Truncated") != "" {
		t.Errorf("6 records under a limit of 50 must not be marked truncated")
	}
}

func TestAPIExport_IsNotCapped(t *testing.T) {
	srv, _ := pagedAPI(t, 4, 3)
	withDashboardLimit(t, 5, srv)

	rec := httptest.NewRecorder()
	newServeMux(serverOptions{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs/export?format=csv", nil))

	rows, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("invalid CSV: %v", err)
	}
	if len(rows) != 13 { // header + 12 records
		t.Errorf("CSV rows = %d, want 13 (downloads must include every record)", len(rows))
	}
}

func TestAPIExport_CSVKeepsQuotedMessagesIntact(t *testing.T) {
	// Messages are JSON strings full of quotes; the download used to escape them
	// as \" (Go syntax) instead of "" (CSV), which spreadsheets split into columns.
	srv, _ := pagedAPI(t, 1, 2)
	withDashboardLimit(t, 50, srv)

	rec := httptest.NewRecorder()
	newServeMux(serverOptions{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs/export?format=csv", nil))

	rows, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("download is not valid CSV: %v", err)
	}
	want := newTestRecord("audit.configuration", "2026-12-13T11:00:00.000Z")
	if len(rows) != 3 || len(rows[1]) != 12 {
		t.Fatalf("rows = %d, columns = %d; want 3 rows of 12 columns", len(rows), len(rows[1]))
	}
	if rows[0][11] != "message" || rows[1][11] != want.Message || rows[1][7] != want.User {
		t.Errorf("message/user changed in the CSV:\n got  %q\n want %q", rows[1][11], want.Message)
	}
	if !strings.Contains(want.Message, `"`) {
		t.Fatal("test record should contain quotes to be meaningful")
	}
}

func TestHTMLSizeWarning(t *testing.T) {
	orig := htmlWarnRecords
	htmlWarnRecords = 2
	defer func() { htmlWarnRecords = orig }()

	dir := t.TempDir()
	report := filepath.Join(dir, "report-nov.html")
	if err := os.WriteFile(report, make([]byte, 1536), 0o600); err != nil {
		t.Fatal(err)
	}

	w := htmlSizeWarning("html", report, 3)
	base := strings.TrimSuffix(report, ".html")
	for _, want := range []string{"has 3 records (1.5 KB)", "can't open HTML files this large", "-o " + base + ".csv", "-o " + base + ".json"} {
		if !strings.Contains(w, want) {
			t.Errorf("warning %q should contain %q", w, want)
		}
	}
	if w := htmlSizeWarning("html", report, 2); w != "" {
		t.Errorf("at the threshold there should be no warning, got %q", w)
	}
	if w := htmlSizeWarning("csv", report, 3); w != "" {
		t.Errorf("CSV exports should not warn, got %q", w)
	}
}

func TestHumanSize(t *testing.T) {
	tests := map[int64]string{
		1023:               "1023 B",
		1536:               "1.5 KB",
		65 * 1024 * 1024:   "65.0 MB",
		1181116006:         "1.1 GB",
		3 * 1024 * 1 << 30: "3.0 TB",
	}
	for n, want := range tests {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestDashboard_CapsRenderedRows(t *testing.T) {
	body := renderDashboard(t, serverOptions{})
	if !regexp.MustCompile(`const MAX_RENDERED_ROWS = 2000;`).MatchString(body) {
		t.Error("dashboard should cap rendered rows at 2000")
	}
	for _, want := range []string{`id="truncatedBanner"`, "showTruncation(status.truncated, status.limit);", "function applyView()"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard should contain %q", want)
		}
	}
}
