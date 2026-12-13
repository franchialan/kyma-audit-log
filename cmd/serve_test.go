package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHandleDashboard(t *testing.T) {
	mux := newServeMux(serverOptions{})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "<!DOCTYPE html>") {
		t.Error("response missing DOCTYPE")
	}
	if !strings.Contains(body, "Audit Log Viewer") {
		t.Error("response missing title")
	}
	if !strings.Contains(body, "/api/logs") {
		t.Error("response missing API endpoint reference")
	}
}

func TestHandleDashboard_NotFound(t *testing.T) {
	mux := newServeMux(serverOptions{})
	req := httptest.NewRequest(http.MethodGet, "/nonexistent", nil)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestHandleAPILogs(t *testing.T) {
	records := []auditLogRecord{
		newTestRecord("audit.security-events", "2024-01-10T08:00:00.000Z"),
	}
	body, _ := json.Marshal(records)

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}))
	defer apiServer.Close()

	config.serviceBinding.URL = apiServer.URL

	origFactory := clientFactory
	clientFactory = func() (*http.Client, error) { return apiServer.Client(), nil }
	defer func() { clientFactory = origFactory }()

	// The query below uses January 2024; keep it inside the 90-day window.
	origNow := nowFunc
	nowFunc = func() time.Time { return time.Date(2024, 2, 15, 0, 0, 0, 0, time.UTC) }
	defer func() { nowFunc = origNow }()

	mux := newServeMux(serverOptions{})
	req := httptest.NewRequest(http.MethodGet, "/api/logs?time_from=2024-01-01T00:00:00&time_to=2024-01-31T23:59:59", nil)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	ct := rec.Header().Get("Content-Type")
	if !strings.Contains(ct, "application/json") {
		t.Errorf("content-type = %q, want application/json", ct)
	}

	var result []json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}
	if len(result) != 1 {
		t.Errorf("expected 1 record, got %d", len(result))
	}
}

func TestHandleAPIExport_JSON(t *testing.T) {
	records := []auditLogRecord{
		newTestRecord("audit.configuration", "2024-01-15T12:30:00.000Z"),
	}
	body, _ := json.Marshal(records)

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}))
	defer apiServer.Close()

	config.serviceBinding.URL = apiServer.URL

	origFactory := clientFactory
	clientFactory = func() (*http.Client, error) { return apiServer.Client(), nil }
	defer func() { clientFactory = origFactory }()

	mux := newServeMux(serverOptions{})
	req := httptest.NewRequest(http.MethodGet, "/api/logs/export?format=json", nil)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	disposition := rec.Header().Get("Content-Disposition")
	if !strings.Contains(disposition, "audit-logs.json") {
		t.Errorf("Content-Disposition = %q, want to contain audit-logs.json", disposition)
	}
}

func TestHandleAPIExport_CSV(t *testing.T) {
	records := []auditLogRecord{
		newTestRecord("audit.security-events", "2024-01-10T08:00:00.000Z"),
	}
	body, _ := json.Marshal(records)

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}))
	defer apiServer.Close()

	config.serviceBinding.URL = apiServer.URL

	origFactory := clientFactory
	clientFactory = func() (*http.Client, error) { return apiServer.Client(), nil }
	defer func() { clientFactory = origFactory }()

	mux := newServeMux(serverOptions{})
	req := httptest.NewRequest(http.MethodGet, "/api/logs/export?format=csv", nil)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	ct := rec.Header().Get("Content-Type")
	if !strings.Contains(ct, "text/csv") {
		t.Errorf("content-type = %q, want text/csv", ct)
	}

	disposition := rec.Header().Get("Content-Disposition")
	if !strings.Contains(disposition, "audit-logs.csv") {
		t.Errorf("Content-Disposition = %q, want to contain audit-logs.csv", disposition)
	}

	csvBody, _ := io.ReadAll(rec.Body)
	lines := strings.Split(strings.TrimSpace(string(csvBody)), "\n")
	if len(lines) < 2 {
		t.Errorf("expected at least 2 lines (header + data), got %d", len(lines))
	}
	if !strings.HasPrefix(lines[0], "message_uuid,") {
		t.Errorf("CSV header = %q, want to start with message_uuid,", lines[0])
	}
}

func TestWriteJSONError(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSONError(rec, http.StatusBadGateway, "something failed")

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", rec.Code)
	}

	var result map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}
	if result["error"] != "something failed" {
		t.Errorf("error = %q, want %q", result["error"], "something failed")
	}
}
