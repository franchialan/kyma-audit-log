package cmd

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestApplyDefaultRange(t *testing.T) {
	tests := []struct{ from, to, want string }{
		{from: "", to: "", want: "2026-12-13T11:00:00"},
		{from: "", to: "2026-12-01T10:00:00", want: "2026-12-01T09:00:00"},
		{from: "2026-11-10T00:00:00", to: "", want: "2026-11-10T00:00:00"},
	}
	for _, tt := range tests {
		if got := applyDefaultRange(tt.from, tt.to, testNow); got != tt.want {
			t.Errorf("applyDefaultRange(%q, %q) = %q, want %q", tt.from, tt.to, got, tt.want)
		}
	}
}

func TestRangeWarning(t *testing.T) {
	if w := rangeWarning("2026-12-12T12:00:00", "", testNow); w != "" {
		t.Errorf("exactly 24h should not warn, got %q", w)
	}
	if w := rangeWarning("2026-12-13T11:00:00", "", testNow); w != "" {
		t.Errorf("1h should not warn, got %q", w)
	}
	w := rangeWarning("2026-11-10T00:00:00", "2026-11-12T23:59:59", testNow)
	if !strings.Contains(w, "covers 3.0 days") || !strings.Contains(w, "several minutes") {
		t.Errorf("3-day range warning = %q", w)
	}
}

func TestGet_WarnsAboutLargeRange(t *testing.T) {
	stderr, _, err := runGet(t, false, "", "--time-from", "2026-11-10T00:00:00", "--time-to", "2026-11-12T23:59:59")
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if !strings.Contains(stderr, "Warning: this range covers 3.0 days") {
		t.Errorf("expected a large range warning, got:\n%s", stderr)
	}
}

// statusSequence serves the given status codes in order, then 200 with one record.
func statusSequence(t *testing.T, headers map[string]string, codes ...int) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	body, _ := json.Marshal([]auditLogRecord{newTestRecord("audit.security-events", "2026-12-13T11:30:00.000Z")})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(atomic.AddInt32(&calls, 1))
		if n <= len(codes) {
			for k, v := range headers {
				w.Header().Set(k, v)
			}
			w.WriteHeader(codes[n-1])
			fmt.Fprint(w, "slow down")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func recordSleeps(t *testing.T) *[]time.Duration {
	t.Helper()
	var sleeps []time.Duration
	orig := sleepFunc
	sleepFunc = func(d time.Duration) { sleeps = append(sleeps, d) }
	t.Cleanup(func() { sleepFunc = orig })
	return &sleeps
}

func TestFetchAll_RetriesRateLimitWithBackoff(t *testing.T) {
	srv, calls := statusSequence(t, nil, http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusTooManyRequests)
	sleeps := recordSleeps(t)
	config.serviceBinding.URL = srv.URL

	records, err := fetchAll(srv.Client(), "", "")
	if err != nil {
		t.Fatalf("fetchAll failed: %v", err)
	}
	if len(records) != 1 || *calls != 4 {
		t.Errorf("records = %d, calls = %d; want 1 record after 4 calls", len(records), *calls)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	if fmt.Sprint(*sleeps) != fmt.Sprint(want) {
		t.Errorf("sleeps = %v, want %v", *sleeps, want)
	}
}

func TestFetchAll_HonorsRetryAfter(t *testing.T) {
	srv, _ := statusSequence(t, map[string]string{"Retry-After": "7"}, http.StatusTooManyRequests)
	sleeps := recordSleeps(t)
	config.serviceBinding.URL = srv.URL

	if _, err := fetchAll(srv.Client(), "", ""); err != nil {
		t.Fatalf("fetchAll failed: %v", err)
	}
	if len(*sleeps) != 1 || (*sleeps)[0] != 7*time.Second {
		t.Errorf("sleeps = %v, want [7s]", *sleeps)
	}
}

func TestFetchAll_GivesUpAfterMaxRetries(t *testing.T) {
	codes := make([]int, maxRetries+1)
	for i := range codes {
		codes[i] = http.StatusTooManyRequests
	}
	srv, calls := statusSequence(t, nil, codes...)
	sleeps := recordSleeps(t)
	config.serviceBinding.URL = srv.URL

	_, err := fetchAll(srv.Client(), "", "")
	if err == nil || !strings.Contains(err.Error(), "unexpected status 429") {
		t.Fatalf("error = %v, want the final 429 to be reported", err)
	}
	if int(*calls) != maxRetries+1 || len(*sleeps) != maxRetries {
		t.Errorf("calls = %d, sleeps = %d; want %d calls and %d sleeps", *calls, len(*sleeps), maxRetries+1, maxRetries)
	}
}

func TestFetchAll_DoesNotRetryOtherErrors(t *testing.T) {
	srv, calls := statusSequence(t, nil, http.StatusInternalServerError)
	sleeps := recordSleeps(t)
	config.serviceBinding.URL = srv.URL

	if _, err := fetchAll(srv.Client(), "", ""); err == nil || !strings.Contains(err.Error(), "unexpected status 500") {
		t.Fatalf("error = %v, want a 500 error", err)
	}
	if *calls != 1 || len(*sleeps) != 0 {
		t.Errorf("calls = %d, sleeps = %d; a 500 must not be retried", *calls, len(*sleeps))
	}
}

func TestServe_ListensOnLoopbackByDefault(t *testing.T) {
	flag := newServeCmd().Flags().Lookup("host")
	if flag == nil || flag.DefValue != "127.0.0.1" {
		t.Fatalf("--host default = %v, want 127.0.0.1", flag)
	}
	ln, err := listen("127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if ip := ln.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
		t.Errorf("listening on %v, want a loopback address", ip)
	}
}

func TestServe_PortInUseExplainsWhatToDo(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port

	_, err = listen("127.0.0.1", port)
	if err == nil {
		t.Fatal("expected an error for a busy port")
	}
	for _, want := range []string{"port " + strconv.Itoa(port) + " is already in use", "brew services info auditlog", "docker ps", "--port"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err, want)
		}
	}
}

func TestDashboardURL(t *testing.T) {
	tests := map[string]string{
		"127.0.0.1": "http://localhost:8080",
		"0.0.0.0":   "http://localhost:8080",
		"::1":       "http://localhost:8080",
		"10.1.2.3":  "http://10.1.2.3:8080",
		"fe80::1":   "http://[fe80::1]:8080",
	}
	for host, want := range tests {
		if got := dashboardURL(host, 8080); got != want {
			t.Errorf("dashboardURL(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestAPILogs_DefaultsToLastHour(t *testing.T) {
	var got url.Values
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "[]")
	}))
	defer api.Close()
	config.serviceBinding.URL = api.URL

	origFactory, origNow := clientFactory, nowFunc
	clientFactory = func() (*http.Client, error) { return api.Client(), nil }
	nowFunc = func() time.Time { return testNow }
	defer func() { clientFactory, nowFunc = origFactory, origNow }()

	rec := httptest.NewRecorder()
	newServeMux(serverOptions{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got.Get("time_from") != "2026-12-13T11:00:00" || got.Has("time_to") {
		t.Errorf("upstream query = %v, want time_from=2026-12-13T11:00:00 and no time_to", got)
	}
}

func TestDashboard_ConfirmsLargeRanges(t *testing.T) {
	body := renderDashboard(t, serverOptions{})
	if !regexp.MustCompile(`const largeRangeHours =\s*24\s*;`).MatchString(body) {
		t.Error("dashboard should receive the 24-hour large range threshold")
	}
	if !strings.Contains(body, "if (!confirmLargeRange(timeFrom, timeTo)) return;") {
		t.Error("fetch and export should ask before loading a large range")
	}
	if !strings.Contains(body, "empty From = 1 hour before To") {
		t.Error("dashboard should explain the default range")
	}
}
