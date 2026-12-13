package cmd

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestValidateTimeRange(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) // earliest allowed: 2026-09-14T12:00:00
	tests := []struct {
		name     string
		from, to string
		wantErr  string
	}{
		{name: "both empty", from: "", to: ""},
		{name: "only from", from: "2026-11-12T00:00:00"},
		{name: "only to", to: "2026-11-13T23:59:59"},
		{name: "valid range", from: "2026-11-12T00:00:00", to: "2026-11-13T23:59:59"},
		{name: "same instant", from: "2026-11-12T00:00:00", to: "2026-11-12T00:00:00"},
		{name: "exactly 90 days back", from: "2026-09-14T12:00:00"},
		{name: "one second past the limit", from: "2026-09-14T11:59:59", wantErr: "older than the 90-day retention limit"},
		{name: "to older than the limit", to: "2026-08-01T00:00:00", wantErr: "--time-to 2026-08-01T00:00:00 is older than"},
		{name: "date only", from: "2026-11-12", wantErr: "invalid --time-from"},
		{name: "with timezone suffix", to: "2026-11-13T23:59:59Z", wantErr: "invalid --time-to"},
		{name: "impossible date", from: "2026-02-30T00:00:00", wantErr: "invalid --time-from"},
		{name: "from after to", from: "2026-11-14T00:00:00", to: "2026-11-13T00:00:00", wantErr: "must not be after"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateTimeRange(tt.from, tt.to, now)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func renderDashboard(t *testing.T, opts serverOptions) string {
	t.Helper()
	rec := httptest.NewRecorder()
	newServeMux(opts).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	return rec.Body.String()
}

func TestDashboard_PrefillsRange(t *testing.T) {
	body := renderDashboard(t, serverOptions{
		TimeFrom: "2026-11-12T00:00:00",
		TimeTo:   "2026-11-13T23:59:59",
	})

	want := `const initialRange = { from: "2026-11-12T00:00:00", to: "2026-11-13T23:59:59" };`
	if !strings.Contains(body, want) {
		t.Errorf("dashboard missing pre-filled range %q", want)
	}
}

func TestDashboard_NoRangeByDefault(t *testing.T) {
	body := renderDashboard(t, serverOptions{})

	want := `const initialRange = { from: "", to: "" };`
	if !strings.Contains(body, want) {
		t.Errorf("dashboard should have an empty initial range, want %q", want)
	}
}

func TestDashboard_EscapesRangeValues(t *testing.T) {
	body := renderDashboard(t, serverOptions{TimeFrom: `"</script><script>alert(1)</script>`})

	if strings.Contains(body, "<script>alert(1)") {
		t.Error("range value was rendered without escaping")
	}
}

func TestDashboard_UsesUTCWithoutLocalConversion(t *testing.T) {
	body := renderDashboard(t, serverOptions{})

	if !strings.Contains(body, "From (UTC):") || !strings.Contains(body, "To (UTC):") {
		t.Error("date inputs should be labelled as UTC")
	}
	if strings.Contains(body, "localToUTC") {
		t.Error("dashboard must not convert input values from local time to UTC")
	}
}
