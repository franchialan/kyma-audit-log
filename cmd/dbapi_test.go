package cmd

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// dbServer fills a test store with 30 records on 2026-12-12 (10:00-10:29) and
// returns a dashboard mux in database mode.
func dbServer(t *testing.T) (*http.ServeMux, *store) {
	t.Helper()
	st := testStore(t)
	ctx := context.Background()
	var recs []json.RawMessage
	for i := 0; i < 30; i++ {
		ns := []string{"kyma-system", "tmlp", ""}[i%3]
		recs = append(recs, k8sAt(fmt.Sprintf("id-%02d", i), fmt.Sprintf("2026-12-12T10:%02d:00.000Z", i), ns, "user"))
	}
	if _, err := st.insert(ctx, recs); err != nil {
		t.Fatal(err)
	}
	st.setCoverage(ctx, []interval{iv("2026-12-12T00:00:00", "2026-12-13T00:00:00")})
	origNow := nowFunc
	nowFunc = func() time.Time { return testNow } // 2026-12-13T12:00:00
	t.Cleanup(func() { nowFunc = origNow })
	return newServeMux(serverOptions{DB: &dbHandlers{store: st, retentionDays: 7}}), st
}

func getJSON(t *testing.T, mux *http.ServeMux, url string, v any) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
	if v != nil {
		json.Unmarshal(rec.Body.Bytes(), v)
	}
	return rec
}

func TestDBAPI_QueryPagesNewestFirst(t *testing.T) {
	mux, _ := dbServer(t)
	var r dbQueryResponse
	getJSON(t, mux, "/api/db/query?time_from=2026-12-12T00:00:00&time_to=2026-12-12T23:59:59&limit=10&offset=10", &r)
	if r.Total != 30 || len(r.Records) != 10 || r.Offset != 10 {
		t.Fatalf("total %d, %d records, offset %d", r.Total, len(r.Records), r.Offset)
	}
	var first map[string]any
	json.Unmarshal(r.Records[0], &first)
	if first["message_uuid"] != "id-19" {
		t.Errorf("first record of page 2 = %v, want id-19 (newest first)", first["message_uuid"])
	}
	if len(r.Missing) != 0 {
		t.Errorf("a covered range must not report missing parts: %v", r.Missing)
	}
	getJSON(t, mux, "/api/db/query?time_from=2026-12-12T00:00:00&time_to=2026-12-12T23:59:59&namespace=-&limit=1000", &r)
	if r.Total != 10 {
		t.Errorf("no-namespace records = %d, want 10", r.Total)
	}
	getJSON(t, mux, "/api/db/query?time_from=2026-12-12T00:00:00&time_to=2026-12-12T23:59:59&q=tmlp", &r)
	if r.Total != 10 {
		t.Errorf("search tmlp = %d, want 10", r.Total)
	}
}

func TestDBAPI_ReportsMissingParts(t *testing.T) {
	mux, _ := dbServer(t)
	var r dbQueryResponse
	getJSON(t, mux, "/api/db/query?time_from=2026-12-11T12:00:00&time_to=2026-12-12T12:00:00", &r)
	if len(r.Missing) != 1 || !r.Missing[0].From.Equal(at("2026-12-11T12:00:00")) || !r.Missing[0].To.Equal(at("2026-12-12T00:00:00")) {
		t.Errorf("missing = %v, want 2026-12-11T12:00 → 2026-12-12T00:00", r.Missing)
	}
	if rec := getJSON(t, mux, "/api/db/query?time_from=2026-08-01T00:00:00", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("out-of-retention range: status %d, want 400", rec.Code)
	}
}

func TestDBAPI_FacetsAndStatus(t *testing.T) {
	mux, _ := dbServer(t)
	var f struct {
		Namespaces map[string]int `json:"namespaces"`
		Categories map[string]int `json:"categories"`
	}
	getJSON(t, mux, "/api/db/facets?time_from=2026-12-12T00:00:00&time_to=2026-12-12T23:59:59&namespace=tmlp", &f)
	if f.Namespaces["kyma-system"] != 10 || f.Namespaces["tmlp"] != 10 || f.Namespaces["-"] != 10 || f.Categories["audit.configuration"] != 10 {
		t.Errorf("facets = %+v", f)
	}
	var s struct {
		Database      dbStats `json:"database"`
		RetentionDays int     `json:"retentionDays"`
	}
	getJSON(t, mux, "/api/db/status", &s)
	if s.Database.Records != 30 || s.RetentionDays != 7 || len(s.Database.Coverage) != 1 {
		t.Errorf("status = %+v", s)
	}
}

func TestDBAPI_ExportStreamsEveryRecord(t *testing.T) {
	mux, _ := dbServer(t)
	rec := getJSON(t, mux, "/api/db/export?format=csv&time_from=2026-12-12T00:00:00&time_to=2026-12-12T23:59:59&namespace=tmlp", nil)
	rows, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil || len(rows) != 11 || rows[1][9] != "tmlp" {
		t.Errorf("CSV: %d rows (%v), first namespace %q", len(rows), err, rows[1][9])
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != "attachment; filename=audit-logs-tmlp.csv" {
		t.Errorf("Content-Disposition = %q", cd)
	}
	var all []map[string]any
	rec = getJSON(t, mux, "/api/db/export?format=json&time_from=2026-12-12T00:00:00&time_to=2026-12-12T23:59:59", &all)
	if len(all) != 30 || all[0]["message_uuid"] != "id-00" {
		t.Errorf("JSON export: %d records (oldest first? %v)", len(all), all[0]["message_uuid"])
	}
}

func TestDashboard_DatabaseMode(t *testing.T) {
	mux, _ := dbServer(t)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	// html/template pads JS values: "const DB_MODE =  true ;"
	if !regexp.MustCompile(`const DB_MODE =\s*true\s*;`).MatchString(body) {
		t.Error("database-mode dashboard should set DB_MODE")
	}
	for _, want := range []string{`id="pager"`, "'/api/db/query?' + page"} {
		if !strings.Contains(body, want) {
			t.Errorf("database-mode dashboard should contain %q", want)
		}
	}
	plain := renderDashboard(t, serverOptions{})
	if !regexp.MustCompile(`const DB_MODE =\s*false\s*;`).MatchString(plain) {
		t.Error("without a database the dashboard must stay in scan mode")
	}
}

func TestMissingParts(t *testing.T) {
	cov := []interval{iv("2026-12-12T00:00:00", "2026-12-13T11:45:00")} // synced until now-15m
	tests := []struct {
		name string
		rng  interval
		want string
	}{
		{"covered range", iv("2026-12-12T06:00:00", "2026-12-12T12:00:00"), "[]"},
		{"tail within the re-read window", iv("2026-12-13T10:00:00", "2026-12-13T12:00:00"), "[]"},
		{"sync stopped long ago", iv("2026-12-13T10:00:00", "2026-12-13T14:00:00"), "[{2026-12-13 11:45:00 +0000 UTC 2026-12-13 14:00:00 +0000 UTC}]"},
		{"older than the database", iv("2026-12-11T18:00:00", "2026-12-12T06:00:00"), "[{2026-12-11 18:00:00 +0000 UTC 2026-12-12 00:00:00 +0000 UTC}]"},
	}
	for _, tt := range tests {
		if got := fmt.Sprint(missingParts(tt.rng, cov)); got != tt.want {
			t.Errorf("%s: missing = %s, want %s", tt.name, got, tt.want)
		}
	}
	if got := missingParts(iv("2026-12-13T10:00:00", "2026-12-13T11:00:00"), nil); len(got) != 1 {
		t.Errorf("an empty database misses the whole range, got %v", got)
	}
}
