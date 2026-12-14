package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// serverOptions configures the dashboard served by "auditlog serve".
type serverOptions struct {
	// TimeFrom and TimeTo pre-fill the dashboard range (UTC, 2006-01-02T15:04:05).
	TimeFrom string
	TimeTo   string
	// DB serves the dashboard from Postgres instead of reading the API on demand.
	DB *dbHandlers
}

func newServeCmd() *cobra.Command {
	var port int
	var host string
	var opts serverOptions
	var syncCfg syncConfig
	var withSync bool

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start a web server to browse audit logs",
		Long: `Start a local HTTP server that provides a web UI to browse, search,
filter, and export audit log records from the SAP Audit Log Service.

The server fetches logs on demand via the /api/logs endpoint and renders
an interactive dashboard at the root URL. All times are in UTC.

The dashboard uses your credentials and shows audit logs, so it only listens
on 127.0.0.1 by default. Use --host 0.0.0.0 only inside a container or when
you really want other machines to reach it.

Use --time-from and --time-to to open the dashboard with that range
pre-filled and loaded. The range can still be changed in the browser.
Logs can be retrieved for the last 90 days.

With --db-url (or $AUDITLOG_DB_URL) the dashboard reads from a Postgres
database kept up to date by "auditlog sync": any range in the database pages,
filters, and counts instantly, without the 20,000-record limit. Add --sync to
run the sync in the same process instead of a separate "auditlog sync".

Example:
  auditlog serve
  auditlog serve --port 8081
  auditlog serve --time-from 2026-11-12T00:00:00 --time-to 2026-11-13T23:59:59
  auditlog serve --db-url postgres://auditlog:secret@localhost:5432/auditlog --sync`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateTimeRange(opts.TimeFrom, opts.TimeTo, nowFunc()); err != nil {
				return err
			}
			if syncCfg.DBURL == "" {
				if withSync {
					return fmt.Errorf("--sync needs a database: pass --db-url or set AUDITLOG_DB_URL")
				}
				return runServer(host, port, opts)
			}
			if err := syncCfg.validate(); err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			st, err := openStore(ctx, syncCfg.DBURL)
			if err != nil {
				return err
			}
			defer st.close()
			opts.DB = &dbHandlers{store: st, retentionDays: syncCfg.RetentionDays}
			if withSync {
				client, err := clientFactory()
				if err != nil {
					return fmt.Errorf("creating OAuth2 client: %w", err)
				}
				opts.DB.sync = newSyncer(syncCfg, st, client)
				go opts.DB.sync.loop(ctx)
				log.Printf("sync: keeping %d day(s) of audit logs, checking every %s", syncCfg.RetentionDays, syncCfg.Interval)
				logExcludeRules(syncCfg.rules)
			}
			return runServer(host, port, opts)
		},
	}
	registerSyncFlags(cmd, &syncCfg)
	cmd.Flags().BoolVar(&withSync, "sync", envBool("AUDITLOG_SYNC"), "Keep the database up to date from this process (needs --db-url; default: $AUDITLOG_SYNC)")

	cmd.Flags().IntVarP(&port, "port", "p", 8080, "Port to listen on")
	cmd.Flags().StringVar(&host, "host", "127.0.0.1", "Address to listen on (0.0.0.0 exposes the dashboard to other machines)")
	cmd.Flags().StringVar(&opts.TimeFrom, "time-from", "", "Pre-fill the dashboard start time in UTC (format: 2006-01-02T15:04:05)")
	cmd.Flags().StringVar(&opts.TimeTo, "time-to", "", "Pre-fill the dashboard end time in UTC (format: 2006-01-02T15:04:05)")
	return cmd
}

// listen opens the server socket before anything is logged, so a busy port is
// reported clearly instead of after a misleading "running" message.
func listen(host string, port int) (net.Listener, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return nil, fmt.Errorf("port %d is already in use on %s: another auditlog may be running "+
				"(check \"brew services info auditlog\" and \"docker ps\"), or pick another port with --port", port, host)
		}
		return nil, fmt.Errorf("listening on %s: %w", addr, err)
	}
	return ln, nil
}

// dashboardURL is the address to open in a browser for the given listen host.
func dashboardURL(host string, port int) string {
	switch host {
	case "", "0.0.0.0", "::", "127.0.0.1", "::1", "localhost":
		return fmt.Sprintf("http://localhost:%d", port)
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

func runServer(host string, port int, opts serverOptions) error {
	ln, err := listen(host, port)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Handler:     newServeMux(opts),
		ReadTimeout: 10 * time.Second,
		// Large ranges can take several minutes to fetch before the response starts.
		WriteTimeout: 30 * time.Minute,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Println("Shutting down server...")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		scans.stop()
	}()

	log.Printf("Audit Log Viewer running at %s (listening on %s)\n", dashboardURL(host, port), ln.Addr())
	if host != "127.0.0.1" && host != "::1" && host != "localhost" {
		log.Printf("Note: listening on %s. Expected inside a container (publish the port on 127.0.0.1, as docker-compose.yml does); "+
			"outside a container, other machines that can reach this host can open the dashboard\n", host)
	}
	log.Printf("Using service binding: %s\n", config.ServiceBindingFile)
	if opts.DB != nil {
		log.Printf("Dashboard reads from the database (%d-day retention)\n", opts.DB.retentionDays)
	}
	if opts.TimeFrom != "" || opts.TimeTo != "" {
		log.Printf("Dashboard range (UTC): from=%q to=%q\n", opts.TimeFrom, opts.TimeTo)
	}
	if err := srv.Serve(ln); err != http.ErrServerClosed {
		return fmt.Errorf("server error: %w", err)
	}
	return nil
}

var dashboardTmpl = template.Must(template.New("dashboard").Parse(dashboardTemplate))

func newServeMux(opts serverOptions) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", dashboardHandler(opts))
	mux.HandleFunc("/api/logs", handleAPILogs)
	if opts.DB != nil {
		opts.DB.register(mux)
	}
	mux.HandleFunc("/api/scan", handleScanStart)
	mux.HandleFunc("/api/scan/poll", handleScanPoll)
	mux.HandleFunc("/api/logs/export", handleAPIExport)
	return mux
}

// dashboardHandler serves the interactive web UI, pre-filled with opts' range.
func dashboardHandler(opts serverOptions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		days := retentionDays
		if opts.DB != nil {
			days = opts.DB.days(r)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		dashboardTmpl.Execute(w, struct {
			TimeFrom, TimeTo string
			RetentionDays    int
			LargeRangeHours  int
			DBMode           bool
		}{opts.TimeFrom, opts.TimeTo, days, int(largeRange.Hours()), opts.DB != nil})
	}
}

// clientFactory creates the HTTP client used to call the audit log API.
// Defaults to newClient(); overridden in tests.
var clientFactory = func() (*http.Client, error) {
	return newClient()
}

// maxDashboardRecords caps what the dashboard loads into the browser. Records are
// about 3.8 KB of JSON each (50,000 measured 192 MB), and the page keeps a search
// index of the same size, so 20,000 (about 75 MB) keeps the tab responsive while
// the default one-hour range still fits. Downloads via /api/logs/export are not capped.
var maxDashboardRecords = 20000

// handleAPILogs returns audit log records as JSON, at most maxDashboardRecords, each
// with an added "namespace" field ("" when it has none). When the range holds more,
// the response carries X-Auditlog-Truncated: true and X-Auditlog-Limit.
// Query params: time_from, time_to, namespace (repeatable or comma-separated; "-"
// selects records without a namespace). The namespace filter is applied while
// fetching, so the cap counts only matching records.
func handleAPILogs(w http.ResponseWriter, r *http.Request) {
	timeFrom := r.URL.Query().Get("time_from")
	timeTo := r.URL.Query().Get("time_to")
	filter := newNamespaceFilter(r.URL.Query()["namespace"])
	if err := validateTimeRange(timeFrom, timeTo, nowFunc()); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	timeFrom = applyDefaultRange(timeFrom, timeTo, nowFunc())

	client, err := clientFactory()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to create OAuth2 client: "+err.Error())
		return
	}

	records, truncated, _, err := fetchRecords(client, timeFrom, timeTo, maxDashboardRecords, filter)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "failed to fetch audit logs: "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Auditlog-Limit", strconv.Itoa(maxDashboardRecords))
	if truncated {
		w.Header().Set("X-Auditlog-Truncated", "true")
		log.Printf("Dashboard request %s → %s truncated to %d records\n", timeFrom, orDefault(timeTo, "now"), maxDashboardRecords)
	}
	json.NewEncoder(w).Encode(withNamespace(records))
}

// withNamespace adds a "namespace" field to each record for the dashboard, so the
// browser doesn't need to parse the nested message JSON. It prepends the field to
// the raw object instead of decoding and re-encoding every record.
func withNamespace(records []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, len(records))
	for i, rec := range records {
		trimmed := bytes.TrimSpace(rec)
		if len(trimmed) < 2 || trimmed[0] != '{' {
			out[i] = rec
			continue
		}
		ns, _ := json.Marshal(recordNamespace(rec))
		rest := bytes.TrimSpace(trimmed[1:])
		buf := make([]byte, 0, len(trimmed)+len(ns)+16)
		buf = append(buf, `{"namespace":`...)
		buf = append(buf, ns...)
		if len(rest) > 0 && rest[0] != '}' {
			buf = append(buf, ',')
		}
		buf = append(buf, rest...)
		out[i] = buf
	}
	return out
}

// handleAPIExport returns every matching audit log record in the requested format.
// Query params: time_from, time_to, format (json|csv), namespace (as for /api/logs).
func handleAPIExport(w http.ResponseWriter, r *http.Request) {
	timeFrom := r.URL.Query().Get("time_from")
	timeTo := r.URL.Query().Get("time_to")
	filter := newNamespaceFilter(r.URL.Query()["namespace"])
	format := strings.ToLower(r.URL.Query().Get("format"))
	if format == "" {
		format = "json"
	}
	if err := validateTimeRange(timeFrom, timeTo, nowFunc()); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	timeFrom = applyDefaultRange(timeFrom, timeTo, nowFunc())

	client, err := clientFactory()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to create OAuth2 client: "+err.Error())
		return
	}

	records, _, _, err := fetchRecords(client, timeFrom, timeTo, 0, filter)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "failed to fetch audit logs: "+err.Error())
		return
	}
	if records == nil {
		records = []json.RawMessage{}
	}

	filename := "audit-logs"
	if len(filter) == 1 {
		for ns := range filter {
			if ns == noNamespace {
				ns = "no-namespace"
			}
			filename += "-" + ns
		}
	}

	switch format {
	case "csv":
		w.Header().Set("Content-Type", "text/csv")
		w.Header().Set("Content-Disposition", "attachment; filename="+filename+".csv")
		writeCSV(w, records)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", "attachment; filename="+filename+".json")
		data, _ := json.MarshalIndent(records, "", "\t")
		w.Write(data)
	}
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func writeCSV(w http.ResponseWriter, records []json.RawMessage) {
	// Headers are already sent, so a failure can only be logged.
	if err := writeCSVRecords(w, records); err != nil {
		log.Printf("CSV download failed: %v\n", err)
	}
}

const dashboardTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>SAP BTP Audit Log Viewer</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif; background: #f5f6fa; color: #2d3436; }

  .header { background: linear-gradient(135deg, #0a1628 0%, #1a365d 100%); color: white; padding: 20px 32px; display: flex; align-items: center; justify-content: space-between; }
  .header h1 { font-size: 20px; font-weight: 600; }
  .header .status { font-size: 12px; opacity: 0.6; }

  .controls { background: white; padding: 16px 32px; border-bottom: 1px solid #e2e8f0; display: flex; gap: 12px; align-items: center; flex-wrap: wrap; }
  .controls label { font-size: 13px; font-weight: 500; color: #4a5568; }
  .controls input, .controls select, .controls button { padding: 8px 12px; border: 1px solid #cbd5e0; border-radius: 6px; font-size: 13px; outline: none; }
  .controls input:focus, .controls select:focus { border-color: #3182ce; box-shadow: 0 0 0 2px rgba(49,130,206,0.15); }
  .btn-primary { background: #3182ce; color: white; border: none; cursor: pointer; font-weight: 500; padding: 8px 20px; }
  .btn-primary:hover { background: #2c5282; }
  .btn-primary:disabled { background: #a0aec0; cursor: not-allowed; }
  .btn-secondary { background: white; color: #4a5568; cursor: pointer; }
  .btn-secondary:hover { background: #edf2f7; }

  .toolbar { display: flex; gap: 12px; align-items: center; padding: 12px 32px; background: #edf2f7; border-bottom: 1px solid #e2e8f0; flex-wrap: wrap; }
  .toolbar input[type="text"] { min-width: 280px; padding: 8px 12px; border: 1px solid #cbd5e0; border-radius: 6px; font-size: 13px; outline: none; }
  .toolbar input:focus { border-color: #3182ce; box-shadow: 0 0 0 2px rgba(49,130,206,0.15); }
  .toolbar select { padding: 8px 12px; border: 1px solid #cbd5e0; border-radius: 6px; font-size: 13px; outline: none; }
  .stats { font-size: 13px; color: #718096; margin-left: auto; }

  .container { padding: 0 32px 32px; overflow-x: auto; }
  table { width: 100%; border-collapse: collapse; background: white; border-radius: 8px; overflow: hidden; box-shadow: 0 1px 3px rgba(0,0,0,0.08); font-size: 13px; margin-top: 16px; }
  thead { background: #edf2f7; }
  th { padding: 10px 14px; text-align: left; font-weight: 600; color: #4a5568; white-space: nowrap; cursor: pointer; user-select: none; }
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

  .msg-cell { max-width: 400px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; cursor: pointer; color: #3182ce; }
  .msg-cell:hover { text-decoration: underline; }
  .user-cell { max-width: 250px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

  .loading { text-align: center; padding: 60px 32px; color: #718096; font-size: 15px; }
  .loading .spinner { display: inline-block; width: 20px; height: 20px; border: 3px solid #cbd5e0; border-top-color: #3182ce; border-radius: 50%; animation: spin 0.8s linear infinite; margin-right: 8px; vertical-align: middle; }
  @keyframes spin { to { transform: rotate(360deg); } }
  .empty { text-align: center; padding: 60px 32px; color: #a0aec0; font-size: 15px; }
  .progress-line { margin-top: 16px; font-size: 12px; color: #4a5568; }
  .banner { margin-top: 16px; padding: 12px 16px; border-radius: 6px; background: #fffaf0; border: 1px solid #fbd38d; color: #7b341e; font-size: 13px; }

  .modal-overlay { display: none; position: fixed; inset: 0; background: rgba(0,0,0,0.5); z-index: 1000; justify-content: center; align-items: center; }
  .modal-overlay.active { display: flex; }
  .modal { background: white; border-radius: 8px; max-width: 80vw; max-height: 80vh; overflow: auto; padding: 24px; min-width: 400px; }
  .modal pre { font-size: 12px; white-space: pre-wrap; word-break: break-all; }
  .modal .close-btn { float: right; cursor: pointer; font-size: 18px; color: #718096; border: none; background: none; padding: 4px 8px; }
  .modal .close-btn:hover { color: #2d3436; }
</style>
</head>
<body>

<div class="header">
  <div>
    <h1>🔍 SAP BTP Audit Log Viewer</h1>
  </div>
  <div class="status" id="serverStatus">Connected</div>
</div>

<div class="controls">
  <label>From (UTC):</label>
  <input type="datetime-local" id="timeFrom" step="1">
  <label>To (UTC):</label>
  <input type="datetime-local" id="timeTo" step="1">
  <span id="retentionHint" style="font-size:12px;color:#718096;"></span>
  <button class="btn-primary" id="fetchBtn" onclick="fetchLogs()">Fetch Logs</button>
  <button class="btn-secondary" onclick="fetchLast15Min()">Last 15 min</button>
  <button class="btn-secondary" onclick="fetchLastHour()">Last hour</button>
  <button class="btn-secondary" onclick="fetchLast24h()">Last 24h</button>
  <button class="btn-secondary" onclick="fetchLast7d()">Last 7 days</button>
  <div style="margin-left:auto; display:flex; gap:8px;">
    <button class="btn-secondary" onclick="exportData('json')">⬇ JSON</button>
    <button class="btn-secondary" onclick="exportData('csv')">⬇ CSV</button>
  </div>
</div>

<div class="toolbar" id="toolbar" style="display:none">
  <input type="text" id="search" placeholder="Search across all fields..." oninput="filterTable()">
  <select id="categoryFilter" onchange="filterTable()">
    <option value="">All categories</option>
  </select>
  <select id="namespaceFilter" onchange="filterTable()" title="Filters the loaded records; click Fetch Logs to load only this namespace">
    <option value="">All namespaces</option>
  </select>
  <div class="stats" id="stats"></div>
  <span id="pager" style="display:none">
    <button class="btn-secondary" id="prevPage" onclick="dbPage(-1)">‹ Newer</button>
    <button class="btn-secondary" id="nextPage" onclick="dbPage(1)">Older ›</button>
  </span>
</div>

<div class="container">
  <div id="scanProgress" class="progress-line" style="display:none"></div>
  <div id="truncatedBanner" class="banner" style="display:none"></div>
  <div id="tableArea">
    <div class="empty">Click <strong>Fetch Logs</strong> or select a quick time range to load audit logs.</div>
  </div>
</div>

<div class="modal-overlay" id="modalOverlay" onclick="if(event.target===this) this.classList.remove('active')">
  <div class="modal">
    <button class="close-btn" onclick="document.getElementById('modalOverlay').classList.remove('active')">✕</button>
    <pre id="modalContent"></pre>
  </div>
</div>

<script>
let allRecords = [];
let sortCol = -1, sortAsc = true;
// Lower-cased text of each record, built once per fetch so search stays fast.
let searchIndex = [];
// The table shows at most this many rows; search, filter, and sort use every loaded record.
const MAX_RENDERED_ROWS = 2000;
// Namespace the current fetch is limited to on the server ("" = all).
let fetchedNamespace = '';
// Background scan of the range (see /api/scan): its id, how many of its records were
// received, the latest poll, and namespace counts for every record read so far.
let scanId = null;
let scanOffset = 0;
let scanState = null;
let namespaceCounts = new Map();
let tableBuilt = false;
const POLL_MS = 1000;
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));

// Range passed via "auditlog serve --time-from/--time-to" (UTC, may be empty).
const initialRange = { from: {{.TimeFrom}}, to: {{.TimeTo}} };

// In database mode ("auditlog serve --db-url") filters, sorting, and pages are
// queries to the server, so there is no record limit and no background scan.
const DB_MODE = {{.DBMode}};
const DB_SORT_KEYS = ['time', 'category', 'namespace', 'username', 'tenant', 'message_uuid', null];
let db = { offset: 0, limit: 200, total: 0, sort: 'time', asc: false, categories: new Map(), timer: null, seq: 0 };

// Logs older than the retention window cannot be retrieved (in database mode: the
// days the database keeps).
const retentionDays = {{.RetentionDays}};
const earliestUTC = new Date(Date.now() - retentionDays * 86400000).toISOString().slice(0, 19);
document.getElementById('timeFrom').min = earliestUTC;
document.getElementById('timeTo').min = earliestUTC;
document.getElementById('retentionHint').textContent = DB_MODE
  ? 'Database keeps the last ' + retentionDays + ' days (from ' + earliestUTC.replace('T', ' ') + ' UTC; older: auditlog get) · empty From = 1 hour before To'
  : 'Last ' + retentionDays + ' days only (from ' + earliestUTC.replace('T', ' ') + ' UTC) · empty From = 1 hour before To';

// Busy subaccounts have more than 10,000 records per hour; ask before fetching days of data.
const largeRangeHours = {{.LargeRangeHours}};
function confirmLargeRange(from, to) {
  if (DB_MODE) return true; // queries on the database are cheap
  if (!from) return true;
  const end = to ? new Date(to + 'Z') : new Date();
  const hours = (end - new Date(from + 'Z')) / 3600000;
  if (hours <= largeRangeHours) return true;
  return confirm('This range covers ' + (hours / 24).toFixed(1) + ' days. Busy subaccounts can have more than ' +
    '10,000 records per hour, so this can take several minutes and use a lot of memory. Continue?');
}

// The From/To inputs hold UTC values, matching the CLI and the API.
// datetime-local drops the seconds when they are :00, so add them back.
function normalizeUTC(value) {
  if (!value) return '';
  return value.length === 16 ? value + ':00' : value.slice(0, 19);
}

function setTimeRange(minutes) {
  const now = new Date();
  const from = new Date(now.getTime() - minutes * 60000);
  document.getElementById('timeFrom').value = from.toISOString().slice(0,19);
  document.getElementById('timeTo').value = now.toISOString().slice(0,19);
}

function fetchLast15Min() { setTimeRange(15); fetchLogs(); }
function fetchLastHour()  { setTimeRange(60); fetchLogs(); }
function fetchLast24h()   { setTimeRange(1440); fetchLogs(); }
function fetchLast7d()    { setTimeRange(10080); fetchLogs(); }

async function fetchLogs() {
  if (DB_MODE) {
    db.offset = 0;
    return dbLoad();
  }
  const timeFrom = normalizeUTC(document.getElementById('timeFrom').value);
  const timeTo = normalizeUTC(document.getElementById('timeTo').value);
  if (!confirmLargeRange(timeFrom, timeTo)) return;

  const namespace = document.getElementById('namespaceFilter').value;
  let url = '/api/scan?';
  if (timeFrom) url += 'time_from=' + encodeURIComponent(timeFrom) + '&';
  if (timeTo) url += 'time_to=' + encodeURIComponent(timeTo) + '&';
  if (namespace) url += 'namespace=' + encodeURIComponent(namespace) + '&';
  fetchedNamespace = namespace;

  // A new fetch replaces the current one; the server cancels the old scan.
  scanId = null;
  allRecords = [];
  searchIndex = [];
  scanOffset = 0;
  tableBuilt = false;
  sortCol = -1;
  sortAsc = true;
  namespaceCounts = new Map();
  showTruncation(false);
  showScanProgress(null);
  document.getElementById('tableArea').innerHTML = '<div class="loading"><span class="spinner"></span>Reading audit logs...</div>';

  try {
    const resp = await fetch(url);
    const status = await resp.json();
    if (!resp.ok) throw new Error(status.error || 'Request failed');
    scanId = status.id;
    await followScan(status);
  } catch (e) {
    showScanProgress(null);
    document.getElementById('tableArea').innerHTML = '<div class="empty" style="color:#c53030">Error: ' + esc(e.message) + '</div>';
  }
}

// followScan applies scan statuses until the scan ends or a newer fetch replaces it.
async function followScan(status) {
  const id = status.id;
  for (;;) {
    if (id !== scanId) return;
    applyScanStatus(status);
    if (status.state !== 'running') return;
    await sleep(POLL_MS);
    if (id !== scanId) return;
    const resp = await fetch('/api/scan/poll?id=' + encodeURIComponent(id) + '&offset=' + scanOffset);
    status = await resp.json();
    if (!resp.ok) throw new Error(status.error || 'Request failed');
  }
}

function applyScanStatus(status) {
  scanState = status;
  (status.records || []).forEach(r => {
    allRecords.push(r);
    searchIndex.push(JSON.stringify(r).toLowerCase());
  });
  scanOffset = status.next;
  namespaceCounts = new Map(Object.entries(status.counts || {}));
  if (status.state === 'error') throw new Error(status.error || 'Reading the audit logs failed');

  if (allRecords.length > 0 || status.state !== 'running' || fetchedNamespace) {
    if (!tableBuilt) renderTable();
    else refreshTable();
  } else {
    document.getElementById('tableArea').innerHTML = '<div class="loading"><span class="spinner"></span>Reading audit logs... ' +
      Math.round(status.progress * 100) + '% (' + status.scanned.toLocaleString('en-US') + ' records read)</div>';
  }
  showTruncation(status.truncated, status.limit);
  showScanProgress(status);
}

function formatDuration(seconds) {
  const s = Math.round(seconds);
  return s < 60 ? s + 's' : Math.floor(s / 60) + 'm ' + String(s % 60).padStart(2, '0') + 's';
}

// showScanProgress tells how much of the range was read: namespace counts and, with
// a namespace selected, its records keep growing until the whole range was read.
function showScanProgress(status) {
  const el = document.getElementById('scanProgress');
  if (!status || status.state === 'canceled') {
    el.style.display = 'none';
    el.textContent = '';
    return;
  }
  const fmt = n => n.toLocaleString('en-US');
  if (status.state === 'running') {
    el.textContent = 'Reading the whole range: ' + Math.round(status.progress * 100) + '% · ' + fmt(status.scanned) +
      ' records read · ' + fmt(status.matched) + (fetchedNamespace ? ' in ' + namespaceLabel(fetchedNamespace) : ' loaded') +
      ' · ' + formatDuration(status.elapsedSeconds) + '. Namespace counts update until the end of the range.';
  } else {
    el.textContent = 'Read the whole range: ' + fmt(status.scanned) + ' records in ' + formatDuration(status.elapsedSeconds) +
      '. Namespace counts cover all of them.';
  }
  el.style.display = 'block';
}

function categoryClass(cat) {
  if (cat.includes('security')) return 'badge-security';
  if (cat.includes('configuration')) return 'badge-configuration';
  if (cat.includes('data-access')) return 'badge-data-access';
  if (cat.includes('data-modification')) return 'badge-data-modification';
  return 'badge-default';
}

function extractUsername(user) {
  try {
    const obj = JSON.parse(user);
    if (obj.username) return obj.username;
  } catch(e) {}
  return user.length > 60 ? user.slice(0,57) + '...' : user;
}

function showTruncation(truncated, limit) {
  const banner = document.getElementById('truncatedBanner');
  if (!truncated) {
    banner.style.display = 'none';
    banner.textContent = '';
    return;
  }
  const n = Number(limit).toLocaleString('en-US');
  banner.textContent = (fetchedNamespace
    ? 'This namespace has more than ' + n + ' records in this range, so only the first ' + n + ' are shown'
    : 'This range has more than ' + n + ' records, so only the first ' + n + ' are shown') +
    ' to keep the browser responsive. Namespace counts still cover the whole range. ' +
    (fetchedNamespace ? '' : 'Pick a namespace and click Fetch Logs to see only its records, ') +
    'narrow the range, or use ⬇ CSV / ⬇ JSON to download all of them.';
  banner.style.display = 'block';
}

function namespaceLabel(ns) {
  return ns === '-' ? '(no namespace)' : ns;
}

// updateNamespaceOptions lists every namespace read so far in the range by record
// count, with records without a namespace last.
function updateNamespaceOptions() {
  const select = document.getElementById('namespaceFilter');
  const selected = select.value;
  const entries = [...namespaceCounts.entries()]
    .sort((a, b) => (a[0] === '-') - (b[0] === '-') || b[1] - a[1] || a[0].localeCompare(b[0]));
  if (selected && !namespaceCounts.has(selected)) entries.push([selected, 0]);
  const running = scanState && scanState.state === 'running';
  select.innerHTML = '<option value="">All namespaces' +
    (running ? ' (counting… ' + Math.round(scanState.progress * 100) + '%)' : '') + '</option>';
  entries.forEach(([ns, count]) => {
    const opt = document.createElement('option');
    opt.value = ns;
    opt.textContent = namespaceLabel(ns) + ' (' + count.toLocaleString('en-US') + (running ? '+' : '') + ')';
    select.appendChild(opt);
  });
  select.value = selected;
}

function updateCategoryOptions() {
  const select = document.getElementById('categoryFilter');
  const selected = select.value;
  const cats = DB_MODE ? [...db.categories.keys()].sort() : [...new Set(allRecords.map(r => r.category))].sort();
  if (selected && !cats.includes(selected)) cats.push(selected);
  select.innerHTML = '<option value="">All categories</option>';
  cats.forEach(c => {
    const opt = document.createElement('option');
    opt.value = c;
    opt.textContent = DB_MODE ? c + ' (' + (db.categories.get(c) || 0).toLocaleString('en-US') + ')' : c;
    select.appendChild(opt);
  });
  select.value = selected;
}

// renderTable builds the toolbar and the table (or the empty message) once per fetch;
// refreshTable updates them as the scan delivers more records.
function renderTable() {
  if (allRecords.length === 0) {
    const running = scanState && scanState.state === 'running';
    if (fetchedNamespace) {
      updateNamespaceOptions();
      document.getElementById('toolbar').style.display = 'flex';
      document.getElementById('stats').textContent = '';
      document.getElementById('tableArea').innerHTML = running
        ? '<div class="loading"><span class="spinner"></span>Looking for records in namespace <strong>' +
          esc(namespaceLabel(fetchedNamespace)) + '</strong>...</div>'
        : '<div class="empty">No records in namespace <strong>' + esc(namespaceLabel(fetchedNamespace)) +
          '</strong> for the selected time range. Pick another namespace, or All namespaces, and click Fetch Logs.</div>';
      return;
    }
    document.getElementById('tableArea').innerHTML = '<div class="empty">No records found for the selected time range.</div>';
    document.getElementById('toolbar').style.display = 'none';
    return;
  }

  updateCategoryOptions();
  updateNamespaceOptions();
  document.getElementById('toolbar').style.display = 'flex';

  let html = '<table id="logTable"><thead><tr>';
  const cols = ['Time', 'Category', 'Namespace', 'User', 'Tenant', 'Message UUID', 'Message'];
  cols.forEach((c, i) => {
    html += '<th onclick="sortTableBy(' + i + ')">' + c + ' <span class="sort-icon">⇅</span></th>';
  });
  html += '</tr></thead><tbody id="logBody"></tbody></table>';
  document.getElementById('tableArea').innerHTML = html;
  tableBuilt = true;
  applyView();
}

function refreshTable() {
  updateCategoryOptions();
  updateNamespaceOptions();
  applyView();
}

function sortValue(r, col) {
  switch (col) {
    case 0: return r.time || '';
    case 1: return r.category || '';
    case 2: return r.namespace || '';
    case 3: return extractUsername(r.user || '');
    case 4: return r.tenant || '';
    case 5: return r.message_uuid || '';
    default: return '';
  }
}

// applyView filters and sorts every loaded record, then renders at most MAX_RENDERED_ROWS rows.
function applyView() {
  const body = document.getElementById('logBody');
  if (!body) return;
  if (DB_MODE) return renderDbPage(body);
  const search = document.getElementById('search').value.toLowerCase();
  const category = document.getElementById('categoryFilter').value;
  const namespace = document.getElementById('namespaceFilter').value;

  const view = [];
  for (let i = 0; i < allRecords.length; i++) {
    if (category && allRecords[i].category !== category) continue;
    if (namespace && (allRecords[i].namespace || '-') !== namespace) continue;
    if (search && !searchIndex[i].includes(search)) continue;
    view.push(i);
  }
  if (sortCol >= 0) {
    view.sort((a, b) => {
      const va = sortValue(allRecords[a], sortCol), vb = sortValue(allRecords[b], sortCol);
      return sortAsc ? va.localeCompare(vb) : vb.localeCompare(va);
    });
  }

  const shown = view.slice(0, MAX_RENDERED_ROWS);
  let html = '';
  shown.forEach(idx => {
    const r = allRecords[idx];
    html += '<tr data-idx="' + idx + '">';
    html += '<td style="white-space:nowrap">' + esc(r.time) + '</td>';
    html += '<td><span class="badge ' + categoryClass(r.category) + '">' + esc(r.category) + '</span></td>';
    html += r.namespace ? '<td>' + esc(r.namespace) + '</td>' : '<td style="color:#a0aec0">—</td>';
    html += '<td class="user-cell" title="' + escAttr(r.user) + '">' + esc(extractUsername(r.user)) + '</td>';
    html += '<td>' + esc(r.tenant) + '</td>';
    html += '<td style="font-family:monospace;font-size:11px">' + esc(r.message_uuid) + '</td>';
    html += '<td class="msg-cell" onclick="showMsg(' + idx + ')" title="Click to expand">📋 View details</td>';
    html += '</tr>';
  });
  body.innerHTML = html;

  const fmt = n => n.toLocaleString('en-US');
  let stats = 'Showing ' + fmt(shown.length) + ' of ' + fmt(view.length) + ' matching records';
  if (view.length !== allRecords.length) stats += ' (' + fmt(allRecords.length) + ' loaded)';
  if (view.length > shown.length) stats += ' · refine the search or filter to see the rest';
  document.getElementById('stats').textContent = stats;
}

function esc(s) {
  if (!s) return '';
  const d = document.createElement('div');
  d.textContent = s;
  return d.innerHTML;
}

function escAttr(s) {
  if (!s) return '';
  return s.replace(/"/g, '&quot;').replace(/</g, '&lt;');
}

function showMsg(idx) {
  const r = allRecords[idx];
  let text;
  try {
    const obj = JSON.parse(r.message);
    text = JSON.stringify(obj, null, 2);
  } catch(e) {
    text = r.message;
  }
  document.getElementById('modalContent').textContent = text;
  document.getElementById('modalOverlay').classList.add('active');
}

function filterTable() {
  if (DB_MODE) {
    // Typing in the search box queries the server once the user pauses.
    clearTimeout(db.timer);
    db.timer = setTimeout(() => { db.offset = 0; dbLoad(); }, 300);
    return;
  }
  applyView();
}

function sortTableBy(col) {
  const table = document.getElementById('logTable');
  if (!table) return;
  if (DB_MODE) {
    const key = DB_SORT_KEYS[col];
    if (!key) return;
    if (db.sort === key) db.asc = !db.asc; else { db.sort = key; db.asc = key !== 'time'; }
    table.querySelectorAll('th').forEach((th, i) => {
      th.classList.remove('sorted-asc', 'sorted-desc');
      if (i === col) th.classList.add(db.asc ? 'sorted-asc' : 'sorted-desc');
    });
    db.offset = 0;
    return dbLoad();
  }

  if (sortCol === col) { sortAsc = !sortAsc; } else { sortCol = col; sortAsc = true; }

  table.querySelectorAll('th').forEach((th, i) => {
    th.classList.remove('sorted-asc', 'sorted-desc');
    if (i === col) th.classList.add(sortAsc ? 'sorted-asc' : 'sorted-desc');
  });

  applyView();
}

function exportData(format) {
  if (DB_MODE) {
    window.location.href = '/api/db/export?format=' + format + '&' + dbParams().toString();
    return;
  }
  const timeFrom = normalizeUTC(document.getElementById('timeFrom').value);
  const timeTo = normalizeUTC(document.getElementById('timeTo').value);
  if (!confirmLargeRange(timeFrom, timeTo)) return;
  const namespace = document.getElementById('namespaceFilter').value;
  let url = '/api/logs/export?format=' + format;
  if (timeFrom) url += '&time_from=' + encodeURIComponent(timeFrom);
  if (timeTo) url += '&time_to=' + encodeURIComponent(timeTo);
  if (namespace) url += '&namespace=' + encodeURIComponent(namespace);
  window.location.href = url;
}

document.addEventListener('keydown', e => {
  if (e.key === 'Escape') document.getElementById('modalOverlay').classList.remove('active');
});

if (initialRange.from) document.getElementById('timeFrom').value = initialRange.from;
if (initialRange.to) document.getElementById('timeTo').value = initialRange.to;
// --- database mode ---

function dbParams() {
  const p = new URLSearchParams();
  const from = normalizeUTC(document.getElementById('timeFrom').value);
  const to = normalizeUTC(document.getElementById('timeTo').value);
  if (from) p.set('time_from', from);
  if (to) p.set('time_to', to);
  const namespace = document.getElementById('namespaceFilter').value;
  if (namespace) p.set('namespace', namespace);
  const category = document.getElementById('categoryFilter').value;
  if (category) p.set('category', category);
  const search = document.getElementById('search').value.trim();
  if (search) p.set('q', search);
  return p;
}

// dbLoad fetches one page and the namespace/category counts for the current filters.
async function dbLoad() {
  const seq = ++db.seq;
  const p = dbParams();
  const page = new URLSearchParams(p);
  page.set('sort', db.sort);
  page.set('order', db.asc ? 'asc' : 'desc');
  page.set('limit', db.limit);
  page.set('offset', db.offset);
  if (!tableBuilt) {
    document.getElementById('tableArea').innerHTML = '<div class="loading"><span class="spinner"></span>Querying the database...</div>';
  }
  try {
    const [qr, fr] = await Promise.all([fetch('/api/db/query?' + page), fetch('/api/db/facets?' + p)]);
    const result = await qr.json(), facets = await fr.json();
    if (!qr.ok) throw new Error(result.error || 'Query failed');
    if (!fr.ok) throw new Error(facets.error || 'Query failed');
    if (seq !== db.seq) return; // a newer query was started
    allRecords = result.records || [];
    db.total = result.total;
    namespaceCounts = new Map(Object.entries(facets.namespaces || {}));
    db.categories = new Map(Object.entries(facets.categories || {}));
    fetchedNamespace = '';
    showMissing(result.missing || [], result.older, result.retentionDays);
    if (!tableBuilt) {
      document.getElementById('search').placeholder = 'Search user, namespace, verb, resource, path, status...';
      renderTable();
      if (!tableBuilt) { // no records yet: keep the filters usable
        document.getElementById('toolbar').style.display = 'flex';
        updateCategoryOptions();
        updateNamespaceOptions();
        document.getElementById('tableArea').innerHTML = '<div class="empty">No records match these filters in the selected time range.</div>';
      }
    } else {
      updateCategoryOptions();
      updateNamespaceOptions();
      applyView();
    }
  } catch (e) {
    document.getElementById('tableArea').innerHTML = '<div class="empty" style="color:#c53030">Error: ' + esc(e.message) + '</div>';
    tableBuilt = false;
  }
}

function dbPage(delta) {
  const next = db.offset + delta * db.limit;
  if (next < 0 || next >= db.total) return;
  db.offset = next;
  return dbLoad();
}

function renderDbPage(body) {
  let html = '';
  allRecords.forEach((r, idx) => {
    html += '<tr data-idx="' + idx + '">';
    html += '<td style="white-space:nowrap">' + esc(r.time) + '</td>';
    html += '<td><span class="badge ' + categoryClass(r.category) + '">' + esc(r.category) + '</span></td>';
    html += r.namespace ? '<td>' + esc(r.namespace) + '</td>' : '<td style="color:#a0aec0">—</td>';
    html += '<td class="user-cell" title="' + escAttr(r.user) + '">' + esc(extractUsername(r.user)) + '</td>';
    html += '<td>' + esc(r.tenant) + '</td>';
    html += '<td style="font-family:monospace;font-size:11px">' + esc(r.message_uuid) + '</td>';
    html += '<td class="msg-cell" onclick="showMsg(' + idx + ')" title="Click to expand">📋 View details</td>';
    html += '</tr>';
  });
  body.innerHTML = html;
  const fmt = n => n.toLocaleString('en-US');
  const first = db.total ? db.offset + 1 : 0, last = db.offset + allRecords.length;
  document.getElementById('stats').textContent = 'Showing ' + fmt(first) + '–' + fmt(last) + ' of ' + fmt(db.total) + ' records';
  document.getElementById('pager').style.display = db.total > db.limit ? 'inline' : 'none';
  document.getElementById('prevPage').disabled = db.offset === 0;
  document.getElementById('nextPage').disabled = last >= db.total;
}

// showMissing warns when part of the range is older than the database keeps, or
// isn't in the database yet.
function showMissing(missing, older, days) {
  const banner = document.getElementById('truncatedBanner');
  const fmt = t => t.slice(0, 16).replace('T', ' ');
  const notes = [];
  if (older) {
    notes.push('The database keeps the last ' + days + ' days: records before ' + fmt(older.to) + ' UTC are not shown' +
      ' (requested from ' + fmt(older.from) + '). For older audit logs use "auditlog get" or the dashboard without' +
      ' --db-url, which read the API (last 90 days).');
  }
  if (missing.length) {
    notes.push('Part of this range is not in the database yet: ' +
      missing.map(m => fmt(m.from) + ' → ' + fmt(m.to)).join(', ') + ' UTC. ' +
      'Records there are not shown while the initial load runs; newer days are loaded first.');
  }
  banner.textContent = notes.join(' ');
  banner.style.display = notes.length ? 'block' : 'none';
}

// dbStatusLoop shows the database size and the sync progress.
async function dbStatusLoop() {
  const el = document.getElementById('scanProgress');
  for (;;) {
    try {
      const st = await (await fetch('/api/db/status')).json();
      const d = st.database || {}, s = st.sync;
      const fmt = n => (n || 0).toLocaleString('en-US');
      const span = d.earliest ? ' from ' + d.earliest.slice(0, 16).replace('T', ' ') + ' to ' + d.latest.slice(0, 16).replace('T', ' ') + ' UTC' : '';
      let text = 'Database: ' + fmt(d.records) + ' records' + span + ' · keeps ' + st.retentionDays + ' days';
      if (s && s.running && s.chunksTotal > 1) text += ' · loading ' + s.chunksDone + '/' + s.chunksTotal + ' days (' + fmt(s.inserted) + ' new records)';
      else if (s && s.running) text += ' · syncing new records…';
      if (s && s.lastError) text += ' · last sync error: ' + s.lastError;
      if (st.exclude) text += ' · not stored (sync --exclude): ' + st.exclude;
      el.textContent = text;
      el.style.display = 'block';
    } catch (e) { /* keep the last status */ }
    await sleep(15000);
  }
}

if (DB_MODE) {
  dbStatusLoop();
  if (!initialRange.from && !initialRange.to) fetchLogs();
}
if (initialRange.from || initialRange.to) fetchLogs();
</script>
</body>
</html>`
