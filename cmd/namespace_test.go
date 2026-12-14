package cmd

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newK8sRecord builds a Kubernetes audit record shaped like the real ones: the
// message is JSON in a string, and objectRef is JSON in a string inside it.
// An empty namespace with a node URI gives a cluster-scoped call.
func newK8sRecord(namespace, uri string) auditLogRecord {
	ref, _ := json.Marshal(map[string]string{"Resource": "serviceaccounts", "Namespace": namespace, "Name": "sa-vso"})
	msg, _ := json.Marshal(map[string]any{
		"uuid": "00000000-0000-0000-0000-00000000000a",
		"object": map[string]any{
			"type": "create",
			"id":   map[string]string{"requestURI": uri, "objectRef": string(ref), "stage": "ResponseComplete"},
		},
		"category": "audit.configuration",
	})
	r := newTestRecord("audit.configuration", "2026-12-13T11:30:00.000Z")
	r.Message = string(msg)
	return r
}

func rawRecord(t *testing.T, r auditLogRecord) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRecordNamespace(t *testing.T) {
	refOnly := newK8sRecord("tmlp", "")
	uriOnly := newK8sRecord("", "/api/v1/namespaces/northstar/serviceaccounts/sa-vso/token")
	tests := []struct {
		name string
		rec  auditLogRecord
		want string
	}{
		{"objectRef and URI", newK8sRecord("tmlp", "/api/v1/namespaces/tmlp/serviceaccounts/sa-vso/token"), "tmlp"},
		{"objectRef only", refOnly, "tmlp"},
		{"URI fallback", uriOnly, "northstar"},
		{"URI with query string", newK8sRecord("", "/api/v1/namespaces/kyma-system/pods?watch=true"), "kyma-system"},
		{"cluster-scoped node status", newK8sRecord("", "/api/v1/nodes/ip-10-250-2-112.ec2.internal/status"), ""},
		{"security event (not Kubernetes)", newTestRecord("audit.security-events", "2026-12-13T11:30:00.000Z"), ""},
		{"message is not JSON", func() auditLogRecord { r := newTestRecord("x", "t"); r.Message = "plain text"; return r }(), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recordNamespace(rawRecord(t, tt.rec)); got != tt.want {
				t.Errorf("recordNamespace = %q, want %q", got, tt.want)
			}
		})
	}
	if got := recordNamespace(json.RawMessage(`not json`)); got != "" {
		t.Errorf("invalid record: got %q", got)
	}
}

func TestNamespaceFilter(t *testing.T) {
	f := newNamespaceFilter([]string{"tmlp", " northstar , northstar-system", "", "-"})
	for ns, want := range map[string]bool{"tmlp": true, "northstar": true, "northstar-system": true, "": true, "kyma-system": false} {
		if got := f.matches(ns); got != want {
			t.Errorf("matches(%q) = %v, want %v", ns, got, want)
		}
	}
	if s := f.String(); s != "(no namespace), northstar, northstar-system, tmlp" {
		t.Errorf("String() = %q", s)
	}
	if empty := newNamespaceFilter(nil); empty.active() || !empty.matches("anything") || !empty.matches("") {
		t.Error("an empty filter must keep every record")
	}
	if only := newNamespaceFilter([]string{"tmlp"}); only.matches("") {
		t.Error("records without a namespace must be excluded unless \"-\" is selected")
	}
}

// mixedAPI serves `pages` pages, each with these records in order.
func mixedAPI(t *testing.T, pages int, perPage ...auditLogRecord) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	body, _ := json.Marshal(perPage)
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"t","token_type":"bearer","expires_in":3600}`)
	})
	mux.HandleFunc("/auditlog/v2/auditlogrecords", func(w http.ResponseWriter, r *http.Request) {
		n := int(atomic.AddInt32(&calls, 1))
		if pages == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if n < pages {
			w.Header().Set("Paging", fmt.Sprintf("handle=p%d", n))
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	config.serviceBinding.URL = srv.URL
	return srv, &calls
}

func samplePage() []auditLogRecord {
	return []auditLogRecord{
		newK8sRecord("tmlp", "/api/v1/namespaces/tmlp/serviceaccounts/sa-vso/token"),
		newK8sRecord("kyma-system", "/api/v1/namespaces/kyma-system/pods"),
		newK8sRecord("kyma-system", "/api/v1/namespaces/kyma-system/pods"),
		newK8sRecord("", "/api/v1/nodes/node-1/status"),
		newTestRecord("audit.security-events", "2026-12-13T11:30:00.000Z"),
	}
}

func TestFetchRecords_NamespaceFilterAndCounts(t *testing.T) {
	srv, _ := mixedAPI(t, 3, samplePage()...)

	records, truncated, counts, err := fetchRecords(srv.Client(), "", "", 0, newNamespaceFilter([]string{"kyma-system"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 6 || truncated {
		t.Errorf("records = %d (truncated %v), want 6 kyma-system records from 3 pages", len(records), truncated)
	}
	if counts["kyma-system"] != 6 || counts["tmlp"] != 3 || counts[""] != 6 {
		t.Errorf("counts = %v, want kyma-system 6, tmlp 3, no namespace 6", counts)
	}
}

func TestFetchRecords_LimitCountsOnlyMatchingRecords(t *testing.T) {
	// A small namespace must not be cut off by records of other namespaces.
	srv, calls := mixedAPI(t, 4, samplePage()...)

	records, truncated, _, err := fetchRecords(srv.Client(), "", "", 3, newNamespaceFilter([]string{"tmlp"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 || !truncated || *calls != 3 {
		t.Errorf("records = %d, truncated = %v, calls = %d; want 3 tmlp records after 3 pages, truncated", len(records), truncated, *calls)
	}
}

// runGetAgainst runs "auditlog get" against srv without a terminal.
func runGetAgainst(t *testing.T, srv *httptest.Server, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	dir := t.TempDir()
	binding := filepath.Join(dir, "servicebinding.json")
	os.WriteFile(binding, []byte(fmt.Sprintf(`{"url":%q,"tokenUrl":%q,"clientId":"id","clientSecret":"secret"}`, srv.URL, srv.URL)), 0o600)

	origInteractive, origNow := isInteractive, nowFunc
	isInteractive = func() bool { return false }
	nowFunc = func() time.Time { return testNow }
	t.Cleanup(func() { isInteractive, nowFunc = origInteractive, origNow })

	// fetchRecords reports progress and matches on os.Stderr.
	r, w, _ := os.Pipe()
	origStderr := os.Stderr
	os.Stderr = w
	var out, errOut bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(append([]string{"get", "-b", binding}, args...))
	err = root.Execute()
	w.Close()
	os.Stderr = origStderr
	var captured bytes.Buffer
	captured.ReadFrom(r)
	return out.String(), errOut.String() + captured.String(), err
}

func TestGet_NamespaceFilterWritesOnlyThatNamespace(t *testing.T) {
	srv, _ := mixedAPI(t, 2, samplePage()...)
	out := filepath.Join(t.TempDir(), "tmlp.json")

	_, stderr, err := runGetAgainst(t, srv, "--namespace", "tmlp", "-o", out)
	if err != nil {
		t.Fatalf("get failed: %v\n%s", err, stderr)
	}
	var records []json.RawMessage
	data, _ := os.ReadFile(out)
	if err := json.Unmarshal(data, &records); err != nil {
		t.Fatalf("output is not a JSON array: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("records = %d, want the 2 tmlp records", len(records))
	}
	for _, rec := range records {
		if ns := recordNamespace(rec); ns != "tmlp" {
			t.Errorf("record from namespace %q in the tmlp export", ns)
		}
	}
	if !strings.Contains(stderr, "Kept 2 of 10 records (namespaces: tmlp)") {
		t.Errorf("stderr should report the kept records, got:\n%s", stderr)
	}
}

func TestGet_NoNamespaceSelectsClusterScopedRecords(t *testing.T) {
	srv, _ := mixedAPI(t, 1, samplePage()...)
	out := filepath.Join(t.TempDir(), "cluster.csv")

	if _, stderr, err := runGetAgainst(t, srv, "--namespace", "-", "-o", out); err != nil {
		t.Fatalf("get failed: %v\n%s", err, stderr)
	}
	f, _ := os.Open(out)
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 { // header + node status + security event
		t.Errorf("rows = %d, want header + 2 records without a namespace", len(rows))
	}
}

func TestGet_NamespaceWithoutMatchesListsTheRangeNamespaces(t *testing.T) {
	srv, _ := mixedAPI(t, 1, samplePage()...)
	out := filepath.Join(t.TempDir(), "none.json")

	_, stderr, err := runGetAgainst(t, srv, "--namespace", "does-not-exist", "-o", out)
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if !strings.Contains(stderr, "No records in does-not-exist among 5 records. Namespaces in this range: kyma-system 2, tmlp 1, (no namespace: -) 2") {
		t.Errorf("expected the namespaces of the range, got:\n%s", stderr)
	}
	if data, _ := os.ReadFile(out); strings.TrimSpace(string(data)) != "[]" {
		t.Errorf("an empty export must be [], got %q", data)
	}
}

func TestGet_NamespaceToStdoutIsOneJSONArray(t *testing.T) {
	srv, _ := mixedAPI(t, 3, samplePage()...)

	stdout, stderr, err := runGetAgainst(t, srv, "-n", "kyma-system")
	if err != nil {
		t.Fatalf("get failed: %v\n%s", err, stderr)
	}
	var records []json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &records); err != nil {
		t.Fatalf("stdout must be a single JSON array: %v\n%s", err, stdout[:min(200, len(stdout))])
	}
	if len(records) != 6 {
		t.Errorf("records = %d, want 6", len(records))
	}
}

func TestExport_EmptyRangeIsAnEmptyArray(t *testing.T) {
	srv, _ := mixedAPI(t, 0) // API answers 204 No Content
	out := filepath.Join(t.TempDir(), "empty.json")

	if _, stderr, err := runGetAgainst(t, srv, "-o", out); err != nil {
		t.Fatalf("get failed: %v\n%s", err, stderr)
	}
	if data, _ := os.ReadFile(out); strings.TrimSpace(string(data)) != "[]" {
		t.Errorf("empty range exported as %q, want []", data)
	}
}

func TestExportCSV_HasNamespaceColumn(t *testing.T) {
	out := filepath.Join(t.TempDir(), "ns.csv")
	records := []json.RawMessage{rawRecord(t, samplePage()[0]), rawRecord(t, samplePage()[3])}
	if err := exportCSV(records, out); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(out)
	defer f.Close()
	rows, _ := csv.NewReader(f).ReadAll()
	if rows[0][9] != "namespace" || rows[1][9] != "tmlp" || rows[2][9] != "" {
		t.Errorf("namespace column = %q / %q / %q, want namespace / tmlp / empty", rows[0][9], rows[1][9], rows[2][9])
	}
}

func TestExportHTML_HasNamespaceFilter(t *testing.T) {
	out := filepath.Join(t.TempDir(), "ns.html")
	var records []json.RawMessage
	for _, r := range samplePage() {
		records = append(records, rawRecord(t, r))
	}
	if err := exportHTML(records, out); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out)
	html := string(data)
	for _, want := range []string{
		`<select id="namespaceFilter"`,
		`<option value="kyma-system">kyma-system (2)</option>`,
		`<option value="tmlp">tmlp (1)</option>`,
		`<option value="-">(no namespace) (2)</option>`,
		`<tr data-ns="tmlp">`,
		`<th onclick="sortTable(2)">Namespace`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("HTML report should contain %q", want)
		}
	}
	if i, j := strings.Index(html, `value="kyma-system"`), strings.Index(html, `value="tmlp"`); i > j {
		t.Error("namespaces should be listed by record count, most frequent first")
	}
}

func TestWithNamespace(t *testing.T) {
	in := []json.RawMessage{
		rawRecord(t, samplePage()[0]),
		rawRecord(t, samplePage()[3]),
		json.RawMessage(`{}`),
		json.RawMessage(`[1]`),
	}
	out := withNamespace(in)

	var first map[string]any
	if err := json.Unmarshal(out[0], &first); err != nil {
		t.Fatalf("annotated record is not valid JSON: %v", err)
	}
	if first["namespace"] != "tmlp" || first["message_uuid"] == nil || first["message"] != samplePage()[0].Message {
		t.Errorf("annotated record = %v, want namespace tmlp and the original fields", first)
	}
	var second map[string]any
	json.Unmarshal(out[1], &second)
	if ns, ok := second["namespace"]; !ok || ns != "" {
		t.Errorf("cluster-scoped record namespace = %v (present %v), want \"\"", ns, ok)
	}
	if string(out[2]) != `{"namespace":""}` || string(out[3]) != `[1]` {
		t.Errorf("edge cases = %s, %s", out[2], out[3])
	}
}

func withMixedDashboard(t *testing.T, limit int, srv *httptest.Server) {
	t.Helper()
	origLimit, origFactory, origNow := maxDashboardRecords, clientFactory, nowFunc
	maxDashboardRecords = limit
	clientFactory = func() (*http.Client, error) { return srv.Client(), nil }
	nowFunc = func() time.Time { return testNow }
	t.Cleanup(func() { maxDashboardRecords, clientFactory, nowFunc = origLimit, origFactory, origNow })
}

func TestAPILogs_NamespaceFilterOnTheServer(t *testing.T) {
	srv, _ := mixedAPI(t, 4, samplePage()...)
	withMixedDashboard(t, 3, srv)

	rec := httptest.NewRecorder()
	newServeMux(serverOptions{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs?namespace=tmlp", nil))

	var records []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &records); err != nil {
		t.Fatal(err)
	}
	// With a cap of 3, a client-side filter would see at most 1 tmlp record;
	// filtering on the server fills the cap with tmlp records only.
	if len(records) != 3 {
		t.Fatalf("records = %d, want 3 tmlp records", len(records))
	}
	for _, r := range records {
		if r["namespace"] != "tmlp" {
			t.Errorf("namespace = %v, want tmlp", r["namespace"])
		}
	}
}

func TestAPILogs_AnnotatesEveryRecord(t *testing.T) {
	srv, _ := mixedAPI(t, 1, samplePage()...)
	withMixedDashboard(t, 50, srv)

	rec := httptest.NewRecorder()
	newServeMux(serverOptions{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs", nil))

	var records []map[string]any
	json.Unmarshal(rec.Body.Bytes(), &records)
	got := []any{}
	for _, r := range records {
		got = append(got, r["namespace"])
	}
	if fmt.Sprint(got) != "[tmlp kyma-system kyma-system  ]" {
		t.Errorf("namespaces = %v", got)
	}
}

func TestAPIExport_NamespaceFilterAndFilename(t *testing.T) {
	srv, _ := mixedAPI(t, 2, samplePage()...)
	withMixedDashboard(t, 1, srv) // the download is never capped

	rec := httptest.NewRecorder()
	newServeMux(serverOptions{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/logs/export?format=csv&namespace=kyma-system", nil))

	rows, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 { // header + 2 pages x 2 kyma-system records
		t.Errorf("rows = %d, want header + 4 kyma-system records", len(rows))
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != "attachment; filename=audit-logs-kyma-system.csv" {
		t.Errorf("Content-Disposition = %q", cd)
	}
}

func TestDashboard_HasNamespaceFilter(t *testing.T) {
	body := renderDashboard(t, serverOptions{})
	for _, want := range []string{
		`<select id="namespaceFilter"`,
		`const cols = ['Time', 'Category', 'Namespace', 'User', 'Tenant', 'Message UUID', 'Message'];`,
		`if (namespace) url += 'namespace=' + encodeURIComponent(namespace) + '&';`,
		`if (namespace) url += '&namespace=' + encodeURIComponent(namespace);`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard should contain %q", want)
		}
	}
}
