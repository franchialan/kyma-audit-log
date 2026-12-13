package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// testNow is the fixed "current time" used by these tests; the earliest
// retrievable timestamp is therefore 2026-09-14T12:00:00.
var testNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func TestParsePromptTime(t *testing.T) {
	tests := []struct {
		input    string
		endOfDay bool
		want     string
		wantErr  bool
	}{
		{input: "2026-11-10", want: "2026-11-10T00:00:00"},
		{input: "2026-11-11", endOfDay: true, want: "2026-11-11T23:59:59"},
		{input: "2026-11-10T08:30:00", want: "2026-11-10T08:30:00"},
		{input: "2026-11-10T08:30:00", endOfDay: true, want: "2026-11-10T08:30:00"},
		{input: "2026-11-10 08:30:00", want: "2026-11-10T08:30:00"},
		{input: "  2026-11-10  ", want: "2026-11-10T00:00:00"},
		{input: "10/11/2026", wantErr: true},
		{input: "2026-13-01", wantErr: true},
		{input: "yesterday", wantErr: true},
	}
	for _, tt := range tests {
		got, err := parsePromptTime(tt.input, tt.endOfDay)
		if tt.wantErr {
			if err == nil {
				t.Errorf("parsePromptTime(%q) expected an error, got %s", tt.input, got.Format(timeLayout))
			}
			continue
		}
		if err != nil {
			t.Errorf("parsePromptTime(%q) unexpected error: %v", tt.input, err)
			continue
		}
		if got.Format(timeLayout) != tt.want {
			t.Errorf("parsePromptTime(%q, %v) = %s, want %s", tt.input, tt.endOfDay, got.Format(timeLayout), tt.want)
		}
	}
}

func TestPromptTimeRange(t *testing.T) {
	tests := []struct {
		name               string
		input              string
		wantFrom, wantTo   string
		wantErr            string
		wantOutputContains []string
	}{
		{
			name:     "dates expand to whole days",
			input:    "2026-11-10\n2026-11-11\n",
			wantFrom: "2026-11-10T00:00:00", wantTo: "2026-11-11T23:59:59",
			wantOutputContains: []string{
				"retained for 90 days (earliest: 2026-09-14T12:00:00 UTC)",
				"Fetching 2026-11-10T00:00:00 → 2026-11-11T23:59:59 (UTC)",
			},
		},
		{
			name:               "enter keeps the defaults: the last hour",
			input:              "\n\n",
			wantFrom:           "2026-12-13T11:00:00",
			wantOutputContains: []string{"Fetching 2026-12-13T11:00:00 → now (UTC)", "From [1 hour before To]: "},
		},
		{
			name:               "only an end date: one hour before it",
			input:              "\n2026-12-01T10:00:00\n",
			wantFrom:           "2026-12-01T09:00:00",
			wantTo:             "2026-12-01T10:00:00",
			wantOutputContains: []string{"Fetching 2026-12-01T09:00:00 → 2026-12-01T10:00:00 (UTC)"},
		},
		{
			name:               "only a start date",
			input:              "2026-12-01\n\n",
			wantFrom:           "2026-12-01T00:00:00",
			wantOutputContains: []string{"Fetching 2026-12-01T00:00:00 → now (UTC)"},
		},
		{
			name:     "invalid format is asked again",
			input:    "10/11/2026\n2026-11-10\n2026-11-11\n",
			wantFrom: "2026-11-10T00:00:00", wantTo: "2026-11-11T23:59:59",
			wantOutputContains: []string{`✗ invalid date "10/11/2026"`},
		},
		{
			name:     "older than 90 days is asked again",
			input:    "2026-08-01\n2026-11-10\n\n",
			wantFrom: "2026-11-10T00:00:00",
			wantOutputContains: []string{
				"✗ From 2026-08-01T00:00:00 is older than the 90-day retention limit (earliest allowed: 2026-09-14T12:00:00 UTC)",
			},
		},
		{
			name:     "end before start is asked again",
			input:    "2026-11-10\n2026-11-09\n2026-11-11\n",
			wantFrom: "2026-11-10T00:00:00", wantTo: "2026-11-11T23:59:59",
			wantOutputContains: []string{"✗ To (2026-11-09T23:59:59) must not be before From (2026-11-10T00:00:00)"},
		},
		{
			name:    "closed input",
			input:   "2026-11-10\n",
			wantErr: "no time range entered",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			from, to, err := promptTimeRange(strings.NewReader(tt.input), &out, testNow)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if from != tt.wantFrom || to != tt.wantTo {
				t.Errorf("range = (%q, %q), want (%q, %q)", from, to, tt.wantFrom, tt.wantTo)
			}
			for _, s := range tt.wantOutputContains {
				if !strings.Contains(out.String(), s) {
					t.Errorf("prompt output missing %q\n--- output ---\n%s", s, out.String())
				}
			}
		})
	}
}

// fakeAuditLogAPI serves an OAuth token endpoint and the audit log endpoint,
// recording the query of every audit log request.
func fakeAuditLogAPI(t *testing.T) (*httptest.Server, *[]url.Values) {
	t.Helper()
	var queries []url.Values
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"test-token","token_type":"bearer","expires_in":3600}`)
	})
	mux.HandleFunc("/auditlog/v2/auditlogrecords", func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query())
		body, _ := json.Marshal([]auditLogRecord{newTestRecord("audit.security-events", "2026-11-10T08:00:00.000Z")})
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &queries
}

// runGet executes "auditlog get" against the fake API with the given stdin.
func runGet(t *testing.T, interactive bool, stdin string, args ...string) (stderr string, queries []url.Values, err error) {
	t.Helper()
	srv, recorded := fakeAuditLogAPI(t)

	dir := t.TempDir()
	binding := filepath.Join(dir, "servicebinding.json")
	data := fmt.Sprintf(`{"url":%q,"tokenUrl":%q,"clientId":"id","clientSecret":"secret"}`, srv.URL, srv.URL)
	if err := os.WriteFile(binding, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	origInteractive, origNow := isInteractive, nowFunc
	isInteractive = func() bool { return interactive }
	nowFunc = func() time.Time { return testNow }
	t.Cleanup(func() { isInteractive, nowFunc = origInteractive, origNow })

	root := newRootCmd()
	var errOut bytes.Buffer
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&errOut)
	root.SetArgs(append([]string{"get", "-b", binding, "-o", filepath.Join(dir, "report.json")}, args...))

	err = root.Execute()
	return errOut.String(), *recorded, err
}

func TestGet_InteractivePromptSendsRangeToAPI(t *testing.T) {
	stderr, queries, err := runGet(t, true, "2026-11-10\n2026-11-11\n")
	if err != nil {
		t.Fatalf("get failed: %v\n%s", err, stderr)
	}
	if len(queries) != 1 {
		t.Fatalf("expected 1 API call, got %d", len(queries))
	}
	if got := queries[0].Get("time_from"); got != "2026-11-10T00:00:00" {
		t.Errorf("time_from = %q, want 2026-11-10T00:00:00", got)
	}
	if got := queries[0].Get("time_to"); got != "2026-11-11T23:59:59" {
		t.Errorf("time_to = %q, want 2026-11-11T23:59:59", got)
	}
	if !strings.Contains(stderr, "retained for 90 days") {
		t.Errorf("prompt should mention the 90-day limit, got:\n%s", stderr)
	}
}

func TestGet_NonInteractiveDoesNotPrompt(t *testing.T) {
	stderr, queries, err := runGet(t, false, "")
	if err != nil {
		t.Fatalf("get failed: %v\n%s", err, stderr)
	}
	if strings.Contains(stderr, "From [") {
		t.Errorf("should not prompt without a terminal, got:\n%s", stderr)
	}
	// Without flags the range defaults to the last hour, not the API's 30 days.
	if len(queries) != 1 || queries[0].Get("time_from") != "2026-12-13T11:00:00" || queries[0].Has("time_to") {
		t.Errorf("expected one call for the last hour, got %v", queries)
	}
}

func TestGet_FlagsSkipThePrompt(t *testing.T) {
	stderr, queries, err := runGet(t, true, "",
		"--time-from", "2026-11-12T00:00:00", "--time-to", "2026-11-13T23:59:59")
	if err != nil {
		t.Fatalf("get failed: %v\n%s", err, stderr)
	}
	if strings.Contains(stderr, "From [") {
		t.Errorf("should not prompt when flags are given, got:\n%s", stderr)
	}
	if len(queries) != 1 || queries[0].Get("time_from") != "2026-11-12T00:00:00" {
		t.Errorf("unexpected API calls: %v", queries)
	}
}

func TestGet_RejectsRangeOlderThanRetention(t *testing.T) {
	_, queries, err := runGet(t, false, "", "--time-from", "2026-08-01T00:00:00")
	if err == nil || !strings.Contains(err.Error(), "older than the 90-day retention limit") {
		t.Fatalf("error = %v, want a retention limit error", err)
	}
	if len(queries) != 0 {
		t.Errorf("API must not be called for an out-of-range request, got %d calls", len(queries))
	}
}

func TestAPILogs_RejectsRangeOlderThanRetention(t *testing.T) {
	origNow := nowFunc
	nowFunc = func() time.Time { return testNow }
	defer func() { nowFunc = origNow }()

	for _, path := range []string{"/api/logs", "/api/logs/export"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path+"?time_from=2026-08-01T00:00:00", nil)
		newServeMux(serverOptions{}).ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "90-day retention limit") {
			t.Errorf("%s: body = %s, want the retention limit message", path, rec.Body.String())
		}
	}
}

func TestDashboard_ShowsRetentionLimit(t *testing.T) {
	body := renderDashboard(t, serverOptions{})
	// html/template pads numbers in JS context, e.g. "const retentionDays =  90 ;".
	if !regexp.MustCompile(`const retentionDays =\s*90\s*;`).MatchString(body) {
		t.Error("dashboard should receive the 90-day retention limit")
	}
	if !strings.Contains(body, `id="retentionHint"`) {
		t.Error("dashboard should show a retention hint")
	}
}
