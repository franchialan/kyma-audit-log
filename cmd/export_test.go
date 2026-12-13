package cmd

import (
	"encoding/csv"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestDetectFormat_ExplicitFlag(t *testing.T) {
	tests := []struct {
		format, file, want string
	}{
		{"json", "out.csv", "json"},
		{"csv", "out.json", "csv"},
		{"html", "out.json", "html"},
		{"HTML", "", "html"},
	}
	for _, tt := range tests {
		got, err := detectFormat(tt.format, tt.file)
		if err != nil {
			t.Fatalf("detectFormat(%q, %q) error: %v", tt.format, tt.file, err)
		}
		if got != tt.want {
			t.Errorf("detectFormat(%q, %q) = %q, want %q", tt.format, tt.file, got, tt.want)
		}
	}
}

func TestDetectFormat_FromExtension(t *testing.T) {
	tests := []struct {
		file, want string
	}{
		{"logs.json", "json"},
		{"logs.csv", "csv"},
		{"report.html", "html"},
		{"report.htm", "html"},
		{"data.CSV", "csv"},
		{"noext", "json"},
		{"", "json"},
	}
	for _, tt := range tests {
		got, err := detectFormat("", tt.file)
		if err != nil {
			t.Fatalf("detectFormat('', %q) error: %v", tt.file, err)
		}
		if got != tt.want {
			t.Errorf("detectFormat('', %q) = %q, want %q", tt.file, got, tt.want)
		}
	}
}

func TestDetectFormat_UnsupportedFormat(t *testing.T) {
	_, err := detectFormat("xml", "out.xml")
	if err == nil {
		t.Fatal("expected error for unsupported format, got nil")
	}
}

func testRecordsRaw(t *testing.T) []json.RawMessage {
	t.Helper()
	records := []auditLogRecord{
		newTestRecord("audit.security-events", "2024-01-10T08:00:00.000Z"),
		newTestRecord("audit.configuration", "2024-01-15T12:30:00.000Z"),
	}
	var raw []json.RawMessage
	for _, r := range records {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("marshal record: %v", err)
		}
		raw = append(raw, b)
	}
	return raw
}

func TestExportJSON(t *testing.T) {
	raw := testRecordsRaw(t)
	out := t.TempDir() + "/export.json"

	if err := exportJSON(raw, out); err != nil {
		t.Fatalf("exportJSON error: %v", err)
	}

	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	var parsed []auditLogRecord
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(parsed) != 2 {
		t.Errorf("expected 2 records, got %d", len(parsed))
	}
}

func TestExportCSV(t *testing.T) {
	raw := testRecordsRaw(t)
	out := t.TempDir() + "/export.csv"

	if err := exportCSV(raw, out); err != nil {
		t.Fatalf("exportCSV error: %v", err)
	}

	f, err := os.Open(out)
	if err != nil {
		t.Fatalf("open file: %v", err)
	}
	defer f.Close()

	reader := csv.NewReader(f)
	rows, err := reader.ReadAll()
	if err != nil {
		t.Fatalf("read CSV: %v", err)
	}

	// 1 header + 2 data rows
	if len(rows) != 3 {
		t.Fatalf("expected 3 rows (1 header + 2 data), got %d", len(rows))
	}

	headers := rows[0]
	if headers[0] != "message_uuid" {
		t.Errorf("first header = %q, want %q", headers[0], "message_uuid")
	}
	if headers[8] != "category" {
		t.Errorf("category header = %q, want %q", headers[8], "category")
	}

	if rows[1][8] != "audit.security-events" {
		t.Errorf("first record category = %q, want %q", rows[1][8], "audit.security-events")
	}
	if rows[2][8] != "audit.configuration" {
		t.Errorf("second record category = %q, want %q", rows[2][8], "audit.configuration")
	}
}

func TestExportHTML(t *testing.T) {
	raw := testRecordsRaw(t)
	out := t.TempDir() + "/export.html"

	if err := exportHTML(raw, out); err != nil {
		t.Fatalf("exportHTML error: %v", err)
	}

	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	content := string(data)

	if !strings.Contains(content, "<!DOCTYPE html>") {
		t.Error("HTML output missing DOCTYPE")
	}
	if !strings.Contains(content, "Audit Log Report") {
		t.Error("HTML output missing title")
	}
	if !strings.Contains(content, "audit.security-events") {
		t.Error("HTML output missing security-events category")
	}
	if !strings.Contains(content, "audit.configuration") {
		t.Error("HTML output missing configuration category")
	}
	if !strings.Contains(content, "2 records") {
		t.Error("HTML output missing record count")
	}
}

func TestShortUser_JSONUser(t *testing.T) {
	user := `{"username":"system:serviceaccount:test","uid":"abc-123","groups":["system:authenticated"]}`
	got := shortUser(user)
	if got != "system:serviceaccount:test" {
		t.Errorf("shortUser = %q, want %q", got, "system:serviceaccount:test")
	}
}

func TestShortUser_PlainString(t *testing.T) {
	got := shortUser("admin@example.com")
	if got != "admin@example.com" {
		t.Errorf("shortUser = %q, want %q", got, "admin@example.com")
	}
}

func TestShortUser_LongString(t *testing.T) {
	long := strings.Repeat("a", 100)
	got := shortUser(long)
	if len(got) != 60 {
		t.Errorf("shortUser length = %d, want 60", len(got))
	}
	if !strings.HasSuffix(got, "...") {
		t.Error("truncated shortUser should end with ...")
	}
}

func TestCategoryBadge(t *testing.T) {
	tests := []struct {
		input    string
		wantCSS  string
	}{
		{"audit.security-events", "badge-security"},
		{"audit.configuration", "badge-configuration"},
		{"audit.data-access", "badge-data-access"},
		{"audit.data-modification", "badge-data-modification"},
		{"unknown", "badge-default"},
	}
	for _, tt := range tests {
		got := string(categoryBadge(tt.input))
		if !strings.Contains(got, tt.wantCSS) {
			t.Errorf("categoryBadge(%q) = %q, want to contain %q", tt.input, got, tt.wantCSS)
		}
		if !strings.Contains(got, tt.input) {
			t.Errorf("categoryBadge(%q) = %q, want to contain the category text", tt.input, got)
		}
	}
}

func TestExportCSV_AutoDetectFromExtension(t *testing.T) {
	raw := testRecordsRaw(t)
	out := t.TempDir() + "/export.csv"

	format, err := detectFormat("", out)
	if err != nil {
		t.Fatalf("detectFormat error: %v", err)
	}
	if format != "csv" {
		t.Fatalf("expected csv format, got %q", format)
	}

	if err := exportCSV(raw, out); err != nil {
		t.Fatalf("exportCSV error: %v", err)
	}

	info, err := os.Stat(out)
	if err != nil {
		t.Fatalf("stat file: %v", err)
	}
	if info.Size() == 0 {
		t.Error("CSV file is empty")
	}
}
