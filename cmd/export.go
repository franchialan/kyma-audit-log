package cmd

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// auditRecord represents a single audit log entry with its top-level fields.
type auditRecord struct {
	MessageUUID    string `json:"message_uuid"`
	Time           string `json:"time"`
	Tenant         string `json:"tenant"`
	OrgID          string `json:"org_id"`
	SpaceID        string `json:"space_id"`
	AppOrServiceID string `json:"app_or_service_id"`
	AlsServiceID   string `json:"als_service_id"`
	User           string `json:"user"`
	Category       string `json:"category"`
	FormatVersion  string `json:"format_version"`
	Message        string `json:"message"`
	// Namespace is derived from Message (see messageNamespace), not sent by the API.
	Namespace string `json:"-"`
}

// supportedFormats lists the valid --format values.
var supportedFormats = []string{"json", "csv", "html"}

// detectFormat determines the output format from the --format flag or file extension.
// Returns the format string or an error if the format is unsupported.
func detectFormat(format, outputFile string) (string, error) {
	if format != "" {
		f := strings.ToLower(format)
		for _, s := range supportedFormats {
			if f == s {
				return f, nil
			}
		}
		return "", fmt.Errorf("unsupported format %q (supported: %s)", format, strings.Join(supportedFormats, ", "))
	}

	if outputFile != "" {
		switch strings.ToLower(filepath.Ext(outputFile)) {
		case ".csv":
			return "csv", nil
		case ".html", ".htm":
			return "html", nil
		}
	}

	return "json", nil
}

// exportJSON writes records as a pretty-printed JSON array.
func exportJSON(records []json.RawMessage, outputFile string) error {
	data, err := json.MarshalIndent(records, "", "\t")
	if err != nil {
		return fmt.Errorf("formatting JSON: %w", err)
	}
	return os.WriteFile(outputFile, data, 0644)
}

// exportCSV writes records as a CSV file with headers.
func exportCSV(records []json.RawMessage, outputFile string) error {
	f, err := os.Create(outputFile)
	if err != nil {
		return fmt.Errorf("creating file %s: %w", outputFile, err)
	}
	defer f.Close()
	return writeCSVRecords(f, records)
}

// writeCSVRecords writes records as standard CSV (RFC 4180) with a header row.
// Used by both "auditlog get -o file.csv" and the dashboard download.
func writeCSVRecords(out io.Writer, records []json.RawMessage) error {
	cw, err := newCSVRecordWriter(out)
	if err != nil {
		return err
	}
	for _, raw := range records {
		if err := cw.write(raw); err != nil {
			return err
		}
	}
	return cw.close()
}

// csvRecordWriter writes records one at a time, for streamed downloads.
type csvRecordWriter struct{ w *csv.Writer }

func newCSVRecordWriter(out io.Writer) (*csvRecordWriter, error) {
	w := csv.NewWriter(out)
	headers := []string{
		"message_uuid", "time", "tenant", "org_id", "space_id",
		"app_or_service_id", "als_service_id", "user", "category",
		"namespace", "format_version", "message",
	}
	if err := w.Write(headers); err != nil {
		return nil, fmt.Errorf("writing CSV headers: %w", err)
	}
	return &csvRecordWriter{w: w}, nil
}

func (c *csvRecordWriter) write(raw json.RawMessage) error {
	var r auditRecord
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("parsing record: %w", err)
	}
	row := []string{
		r.MessageUUID, r.Time, r.Tenant, r.OrgID, r.SpaceID,
		r.AppOrServiceID, r.AlsServiceID, r.User, r.Category,
		messageNamespace(r.Message), r.FormatVersion, r.Message,
	}
	if err := c.w.Write(row); err != nil {
		return fmt.Errorf("writing CSV row: %w", err)
	}
	return nil
}

func (c *csvRecordWriter) close() error {
	c.w.Flush()
	if err := c.w.Error(); err != nil {
		return fmt.Errorf("writing CSV: %w", err)
	}
	return nil
}

// exportHTML writes records as an interactive HTML page with filtering and search.
func exportHTML(records []json.RawMessage, outputFile string) error {
	var parsed []auditRecord
	for _, raw := range records {
		var r auditRecord
		if err := json.Unmarshal(raw, &r); err != nil {
			return fmt.Errorf("parsing record: %w", err)
		}
		r.Namespace = messageNamespace(r.Message)
		parsed = append(parsed, r)
	}

	f, err := os.Create(outputFile)
	if err != nil {
		return fmt.Errorf("creating file %s: %w", outputFile, err)
	}
	defer f.Close()

	tmpl, err := template.New("report").Funcs(template.FuncMap{
		"categoryBadge": categoryBadge,
		"shortUser":     shortUser,
	}).Parse(htmlTemplate)
	if err != nil {
		return fmt.Errorf("parsing HTML template: %w", err)
	}

	data := struct {
		Records    []auditRecord
		TotalCount int
		Namespaces []namespaceOption
	}{
		Records:    parsed,
		TotalCount: len(parsed),
		Namespaces: namespaceOptions(parsed),
	}

	return tmpl.Execute(f, data)
}

// namespaceOption is an entry of the report's namespace filter.
type namespaceOption struct {
	Value, Label string
	Count        int
}

// namespaceOptions lists the namespaces in records, most frequent first; records
// without a namespace come last as "(no namespace)".
func namespaceOptions(records []auditRecord) []namespaceOption {
	counts := map[string]int{}
	for _, r := range records {
		counts[r.Namespace]++
	}
	var opts []namespaceOption
	for ns, n := range counts {
		if ns != "" {
			opts = append(opts, namespaceOption{Value: ns, Label: ns, Count: n})
		}
	}
	sort.Slice(opts, func(i, j int) bool {
		if opts[i].Count != opts[j].Count {
			return opts[i].Count > opts[j].Count
		}
		return opts[i].Label < opts[j].Label
	})
	if n := counts[""]; n > 0 {
		opts = append(opts, namespaceOption{Value: noNamespace, Label: "(no namespace)", Count: n})
	}
	return opts
}

const htmlTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>SAP BTP Audit Log Report</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif; background: #f5f6fa; color: #2d3436; }
  .header { background: linear-gradient(135deg, #0a1628 0%, #1a365d 100%); color: white; padding: 24px 32px; }
  .header h1 { font-size: 22px; font-weight: 600; }
  .header .subtitle { font-size: 13px; opacity: 0.7; margin-top: 4px; }
  .toolbar { display: flex; gap: 12px; align-items: center; padding: 16px 32px; background: white; border-bottom: 1px solid #e2e8f0; flex-wrap: wrap; }
  .toolbar input, .toolbar select { padding: 8px 12px; border: 1px solid #cbd5e0; border-radius: 6px; font-size: 13px; outline: none; }
  .toolbar input:focus, .toolbar select:focus { border-color: #3182ce; box-shadow: 0 0 0 2px rgba(49,130,206,0.15); }
  .toolbar input[type="text"] { min-width: 280px; }
  .stats { font-size: 13px; color: #718096; margin-left: auto; }
  .container { padding: 16px 32px 32px; overflow-x: auto; }
  table { width: 100%; border-collapse: collapse; background: white; border-radius: 8px; overflow: hidden; box-shadow: 0 1px 3px rgba(0,0,0,0.08); font-size: 13px; }
  thead { background: #edf2f7; }
  th { padding: 10px 14px; text-align: left; font-weight: 600; color: #4a5568; white-space: nowrap; cursor: pointer; user-select: none; position: relative; }
  th:hover { background: #e2e8f0; }
  th .sort-icon { margin-left: 4px; opacity: 0.4; }
  th.sorted-asc .sort-icon, th.sorted-desc .sort-icon { opacity: 1; }
  td { padding: 10px 14px; border-top: 1px solid #edf2f7; vertical-align: top; }
  tr:hover td { background: #f7fafc; }
  tr.hidden { display: none; }
  .badge { display: inline-block; padding: 2px 8px; border-radius: 10px; font-size: 11px; font-weight: 500; }
  .badge-security { background: #fed7d7; color: #c53030; }
  .badge-configuration { background: #fefcbf; color: #975a16; }
  .badge-data-access { background: #c6f6d5; color: #276749; }
  .badge-data-modification { background: #bee3f8; color: #2a4365; }
  .badge-default { background: #e2e8f0; color: #4a5568; }
  .msg-cell { max-width: 400px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; cursor: pointer; }
  .msg-cell:hover { white-space: normal; word-break: break-all; }
  .user-cell { max-width: 220px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .user-cell:hover { white-space: normal; word-break: break-all; }

  .modal-overlay { display: none; position: fixed; inset: 0; background: rgba(0,0,0,0.5); z-index: 1000; justify-content: center; align-items: center; }
  .modal-overlay.active { display: flex; }
  .modal { background: white; border-radius: 8px; max-width: 80vw; max-height: 80vh; overflow: auto; padding: 24px; }
  .modal pre { font-size: 12px; white-space: pre-wrap; word-break: break-all; }
  .modal .close-btn { float: right; cursor: pointer; font-size: 18px; color: #718096; border: none; background: none; }
  .modal .close-btn:hover { color: #2d3436; }
</style>
</head>
<body>

<div class="header">
  <h1>SAP BTP Audit Log Report</h1>
  <div class="subtitle">{{.TotalCount}} records</div>
</div>

<div class="toolbar">
  <input type="text" id="search" placeholder="Search across all fields..." oninput="filterTable()">
  <select id="categoryFilter" onchange="filterTable()">
    <option value="">All categories</option>
    <option value="audit.security-events">security-events</option>
    <option value="audit.configuration">configuration</option>
    <option value="audit.data-access">data-access</option>
    <option value="audit.data-modification">data-modification</option>
  </select>
  <select id="namespaceFilter" onchange="filterTable()">
    <option value="">All namespaces</option>
    {{range .Namespaces}}<option value="{{.Value}}">{{.Label}} ({{.Count}})</option>
    {{end}}
  </select>
  <div class="stats" id="stats">Showing {{.TotalCount}} of {{.TotalCount}} records</div>
</div>

<div class="container">
<table id="logTable">
  <thead>
    <tr>
      <th onclick="sortTable(0)">Time <span class="sort-icon">⇅</span></th>
      <th onclick="sortTable(1)">Category <span class="sort-icon">⇅</span></th>
      <th onclick="sortTable(2)">Namespace <span class="sort-icon">⇅</span></th>
      <th onclick="sortTable(3)">User <span class="sort-icon">⇅</span></th>
      <th onclick="sortTable(4)">Tenant <span class="sort-icon">⇅</span></th>
      <th onclick="sortTable(5)">Message UUID <span class="sort-icon">⇅</span></th>
      <th onclick="sortTable(6)">Message <span class="sort-icon">⇅</span></th>
    </tr>
  </thead>
  <tbody>
    {{range .Records}}
    <tr data-ns="{{.Namespace}}">
      <td style="white-space:nowrap">{{.Time}}</td>
      <td>{{.Category | categoryBadge}}</td>
      <td>{{if .Namespace}}{{.Namespace}}{{else}}<span style="color:#a0aec0">—</span>{{end}}</td>
      <td class="user-cell" title="{{.User}}">{{.User | shortUser}}</td>
      <td>{{.Tenant}}</td>
      <td style="font-family:monospace;font-size:11px">{{.MessageUUID}}</td>
      <td class="msg-cell" onclick="showMessage(this)" title="Click to expand">{{.Message}}</td>
    </tr>
    {{end}}
  </tbody>
</table>
</div>

<div class="modal-overlay" id="modalOverlay" onclick="closeModal(event)">
  <div class="modal">
    <button class="close-btn" onclick="document.getElementById('modalOverlay').classList.remove('active')">✕</button>
    <pre id="modalContent"></pre>
  </div>
</div>

<script>
function filterTable() {
  const search = document.getElementById('search').value.toLowerCase();
  const category = document.getElementById('categoryFilter').value;
  const namespace = document.getElementById('namespaceFilter').value;
  const rows = document.querySelectorAll('#logTable tbody tr');
  let visible = 0;

  rows.forEach(row => {
    const text = row.textContent.toLowerCase();
    const cat = row.cells[1].textContent.trim();
    const matchSearch = !search || text.includes(search);
    const matchCategory = !category || cat === category;
    // "-" selects records without a namespace
    const matchNamespace = !namespace || row.dataset.ns === (namespace === '-' ? '' : namespace);
    const show = matchSearch && matchCategory && matchNamespace;
    row.classList.toggle('hidden', !show);
    if (show) visible++;
  });

  document.getElementById('stats').textContent = 'Showing ' + visible + ' of ' + rows.length + ' records';
}

let sortCol = -1, sortAsc = true;
function sortTable(col) {
  const table = document.getElementById('logTable');
  const tbody = table.querySelector('tbody');
  const rows = Array.from(tbody.querySelectorAll('tr'));
  const ths = table.querySelectorAll('th');

  if (sortCol === col) { sortAsc = !sortAsc; } else { sortCol = col; sortAsc = true; }

  ths.forEach((th, i) => {
    th.classList.remove('sorted-asc', 'sorted-desc');
    if (i === col) th.classList.add(sortAsc ? 'sorted-asc' : 'sorted-desc');
  });

  rows.sort((a, b) => {
    const va = a.cells[col].textContent.trim();
    const vb = b.cells[col].textContent.trim();
    return sortAsc ? va.localeCompare(vb) : vb.localeCompare(va);
  });

  rows.forEach(row => tbody.appendChild(row));
}

function showMessage(cell) {
  try {
    const obj = JSON.parse(cell.textContent);
    document.getElementById('modalContent').textContent = JSON.stringify(obj, null, 2);
  } catch(e) {
    document.getElementById('modalContent').textContent = cell.textContent;
  }
  document.getElementById('modalOverlay').classList.add('active');
}

function closeModal(e) {
  if (e.target === document.getElementById('modalOverlay')) {
    e.target.classList.remove('active');
  }
}

document.addEventListener('keydown', e => {
  if (e.key === 'Escape') document.getElementById('modalOverlay').classList.remove('active');
});
</script>
</body>
</html>`

func categoryBadge(cat string) template.HTML {
	cls := "badge-default"
	switch {
	case strings.Contains(cat, "security"):
		cls = "badge-security"
	case strings.Contains(cat, "configuration"):
		cls = "badge-configuration"
	case strings.Contains(cat, "data-access"):
		cls = "badge-data-access"
	case strings.Contains(cat, "data-modification"):
		cls = "badge-data-modification"
	}
	return template.HTML(fmt.Sprintf(`<span class="badge %s">%s</span>`, cls, template.HTMLEscapeString(cat)))
}

func shortUser(user string) string {
	var obj struct {
		Username string `json:"username"`
	}
	if err := json.Unmarshal([]byte(user), &obj); err == nil && obj.Username != "" {
		return obj.Username
	}
	if len(user) > 60 {
		return user[:57] + "..."
	}
	return user
}
