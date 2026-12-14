# SAP BTP Audit Log Tool

A CLI and web server to retrieve and browse audit logs from the [SAP Audit Log Service](https://help.sap.com/docs/btp/sap-business-technology-platform/audit-log-retrieval-api-usage-for-subaccounts-in-cloud-foundry-environment) on SAP Business Technology Platform (BTP).

> **Based on** the [retrieve-auditlog-data](https://github.com/SAP-samples/kyma-runtime-samples/tree/main/retrieve-auditlog-data) sample from [SAP-samples/kyma-runtime-samples](https://github.com/SAP-samples/kyma-runtime-samples).

## What It Does

The SAP Audit Log Service keeps the audit trail of a BTP subaccount for 90 days: security events (logins, token issuance), configuration changes (for example, Kubernetes API calls in Kyma clusters), and data access or modification. The only way to read it is the Audit Log Retrieval API, which needs OAuth credentials and returns at most 500 records per page. `auditlog` takes care of that:

- **`auditlog get`** — fetches a time range (asked in the terminal, or passed as flags), follows every page, keeps only the Kubernetes namespaces you ask for (`--namespace`), and saves a single JSON, CSV, or HTML file. Retries when the API rate-limits requests.
- **`auditlog serve`** — a local web dashboard at http://localhost:8080 to pick a range, search, filter by category or namespace, sort, and download CSV or JSON. Runs in the background with `brew services` or `docker compose`.

It is meant for developers and operators who need to find out what happened in a subaccount ("who changed this?", "which service account called that API?"), or who need to hand an export to security or compliance teams.

Safe defaults: credentials stay in a local file (`~/.config/auditlog/servicebinding.json`), the dashboard only accepts connections from your own machine (`127.0.0.1`), and the default range is the last hour, because busy subaccounts produce more than 10,000 records per hour.

---

## Quick Start

### 1. Create your service binding file

Save your service binding as `~/.config/auditlog/servicebinding.json` (recommended — `auditlog` finds it automatically from any directory, so `-b` is optional):

```bash
mkdir -p ~/.config/auditlog
# create ~/.config/auditlog/servicebinding.json with your values, then:
chmod 600 ~/.config/auditlog/servicebinding.json
```

```json
{
  "url": "https://<your-auditlog-service>.cfapps.<region>.hana.ondemand.com",
  "tokenUrl": "https://<your-subdomain>.authentication.<region>.hana.ondemand.com",
  "clientId": "<your-client-id>",
  "clientSecret": "<your-client-secret>"
}
```

> You can get these values from your SAP BTP Cockpit → Service Instances → `auditlog-management` → Service Key.

If you cloned this repo, you can copy the example:

```bash
cp servicebinding.example.json servicebinding.json
```

### 2. Choose how to run

#### Option A: Install via Homebrew and run from anywhere

```bash
brew tap franchialan/tap https://github.com/franchialan/homebrew-tap.git
brew install franchialan/tap/auditlog

# Web UI in the background, like docker compose — open http://localhost:8080
brew services start auditlog
brew services stop auditlog

# Or in the terminal (asks for the date range)
auditlog get -o report.html
auditlog serve
```

The binding file is found automatically, in this order: `-b <file>`, `$AUDITLOG_BINDING`, `./servicebinding.json`, then `~/.config/auditlog/servicebinding.json`.

##### Filtering by time range

Use `--time-from` and `--time-to`. Times are **UTC**, format `YYYY-MM-DDTHH:MM:SS`. Logs can be retrieved for the **last 90 days** only; older dates are rejected with an error. Without the flags, `auditlog get` asks for the range when run in a terminal (see [Interactive time range](#interactive-time-range)), and uses the last hour in scripts. Ranges longer than a day print a warning: busy subaccounts produce more than 10,000 records per hour.

```bash
BINDING=~/.config/auditlog/servicebinding.json

# Fixed range
auditlog get -b $BINDING \
  --time-from 2026-11-10T00:00:00 \
  --time-to   2026-11-11T23:59:59

# Fixed range exported as an HTML report
auditlog get -b $BINDING \
  --time-from 2026-11-10T00:00:00 \
  --time-to   2026-11-11T23:59:59 \
  -o report.html

# Last 24 hours (macOS date syntax)
auditlog get -b $BINDING \
  --time-from $(date -u -v-24H '+%Y-%m-%dT%H:%M:%S') \
  --time-to   $(date -u '+%Y-%m-%dT%H:%M:%S') \
  -o last-24h.csv

# Last 24 hours (Linux date syntax)
auditlog get -b $BINDING \
  --time-from $(date -u -d '24 hours ago' '+%Y-%m-%dT%H:%M:%S') \
  --time-to   $(date -u '+%Y-%m-%dT%H:%M:%S') \
  -o last-24h.csv
```

The web UI works in UTC as well. You can pass the same range to `serve` to open the dashboard with it pre-filled and already loaded, then adjust it in the browser:

```bash
auditlog serve -b $BINDING \
  --time-from 2026-11-12T00:00:00 \
  --time-to   2026-11-13T23:59:59
```

> **Tip:** With the binding at `~/.config/auditlog/servicebinding.json`, `-b` can be dropped from every command above.

#### Option B: Run locally with Go (from the repo)

```bash
# Install dependencies
go mod download

# CLI — asks for the date range in a terminal (binding lookup: ./servicebinding.json, then ~/.config/auditlog/)
go run main.go get

# Web server — open http://localhost:8080
go run main.go serve
```

#### Option C: Run with Docker

```bash
# Postgres + sync + dashboard — open http://localhost:8080
make compose-up

# Binding file somewhere else? Point to it (use $HOME, not ~):
AUDITLOG_BINDING=$HOME/.config/auditlog/servicebinding.json make compose-up

# Stop
make compose-down
```

This starts a local Postgres that keeps the last 7 days of audit logs, a sync that fills it, and the dashboard reading from it: no 20,000-record limit, and filters and counts answer in milliseconds. The first start loads the 7 days in the background (see [Database mode](#database-mode-postgres)). See [Running with Docker](#running-with-docker) for plain `docker run` and CLI usage.

---

## Running Locally (Go)

### Prerequisites

- [Go 1.26+](https://go.dev/dl/) installed (only to build from source; Homebrew installs it for you)
- A `servicebinding.json` file (see above)

### Interactive time range

Run `auditlog get` in a terminal without `--time-from` / `--time-to` and it asks for the range. It shows the earliest date you can still retrieve (logs are kept for **90 days**), accepts `YYYY-MM-DD` (a whole day) or `YYYY-MM-DDTHH:MM:SS`, and asks again when an answer is invalid. Press Enter to keep the default: **the last hour** (busy subaccounts produce more than 10,000 records per hour, so the default stays small).

```text
$ auditlog get -b ~/.config/auditlog/servicebinding.json -o report.html
Audit logs are retained for 90 days (earliest: 2026-09-14T18:56:24 UTC).
Enter the range in UTC as YYYY-MM-DD or YYYY-MM-DDTHH:MM:SS. Press Enter for the default (the last hour).
From [1 hour before To]: 2026-08-01
  ✗ From 2026-08-01T00:00:00 is older than the 90-day retention limit (earliest allowed: 2026-09-14T18:56:24 UTC)
From [1 hour before To]: 2026-11-10
To   [now]: 2026-11-11
Fetching 2026-11-10T00:00:00 → 2026-11-11T23:59:59 (UTC)
Exported 192 records to report.html (html)
```

When the flags are given, or when the command does not run in a terminal (scripts, cron, CI), it never asks.

### Filter by Kubernetes namespace

Kubernetes audit records carry the namespace of the call (`objectRef.Namespace`, the same value as `/namespaces/<name>/` in the request URI). Use `--namespace` (`-n`) to keep only those namespaces instead of getting every namespace together in one file:

```bash
auditlog get -n tmlp -o tmlp.json                            # one namespace
auditlog get -n northstar,northstar-system -o northstar.csv  # several (or repeat -n)
auditlog get -n - -o cluster-scoped.csv                      # records without a namespace
```

```text
Exported 15 records to tmlp.json (json)
Kept 15 of 3207 records (namespaces: tmlp)
```

Records without a namespace are cluster-scoped calls (node status updates, permission checks) and events that are not Kubernetes calls, such as security events. In a busy subaccount they can be most of the traffic: in one 15-minute sample, 2,815 of 3,207 records had no namespace. When nothing matches, `auditlog` lists the namespaces it found in the range:

```text
No records in tmlp among 3207 records. Namespaces in this range: kyma-system 325, northstar 18, northstar-system 18, tmlp 15, northstar-unstable 13, istio-system 3, (no namespace: -) 2815
```

The Audit Log API can't filter by namespace, so the whole range is still fetched; only the output is filtered. CSV and HTML exports have a `namespace` column, and the HTML report has a namespace filter. JSON exports keep the records exactly as the API returns them.

### CLI Examples

```bash
# Fetch logs to stdout (asks for the date range in a terminal; the last hour in scripts)
go run main.go get

# Fetch logs for a specific time range
go run main.go get \
  --time-from 2026-11-10T00:00:00 \
  --time-to 2026-11-11T23:59:59

# Fetch last 15 minutes
go run main.go get \
  --time-from $(date -u -v-15M '+%Y-%m-%dT%H:%M:%S') \
  --time-to   $(date -u '+%Y-%m-%dT%H:%M:%S')

# Export to JSON file
go run main.go get -o audit-logs.json

# Export to CSV (open in Excel / Google Sheets)
go run main.go get -o audit-logs.csv

# Export to HTML (interactive report)
go run main.go get -o report.html

# Export with time range + format
go run main.go get \
  --time-from 2026-11-10T00:00:00 \
  --time-to 2026-11-11T23:59:59 \
  -o report.html

# Only one Kubernetes namespace (repeat -n or use commas for several; "-" = no namespace)
go run main.go get -n tmlp -o tmlp.json

# Use a different binding file
go run main.go get -b /path/to/other-binding.json

# Redirect stdout to file
go run main.go get > logs.json
```

### Web Server

```bash
# Start on default port (8080)
go run main.go serve

# Start on custom port
go run main.go serve --port 3000

# Use a different binding file
go run main.go serve -b /path/to/other-binding.json

# Open the dashboard with a range pre-filled and loaded (UTC)
go run main.go serve --time-from 2026-11-12T00:00:00 --time-to 2026-11-13T23:59:59
```

Then open **http://localhost:8080** in your browser.

---

## Running with Docker

### Prerequisites

- [Docker](https://docs.docker.com/get-docker/) installed
- A service binding file. The `docker run` examples below mount `~/.config/auditlog/servicebinding.json`; change the path if yours is elsewhere

### Docker Compose (recommended)

`docker-compose.yml` runs three containers: **Postgres** (data in the `auditlog-db` volume, not published on your machine), **sync** (keeps the last 7 days, see [Database mode](#database-mode-postgres)), and the **dashboard** reading from the database. The binding file is mounted read-only:

```bash
make compose-up      # build (with version info) and start in the background
make compose-logs    # follow the logs: the first start loads 7 days (~25 min)
make compose-down    # stop (keeps the database)
make compose-reset   # stop and delete the database
```

| Variable | Description | Default |
|---|---|---|
| `AUDITLOG_BINDING` | Path to the service binding file (use `$HOME`, not `~`) | `./servicebinding.json` |
| `AUDITLOG_PORT` | Port on your machine (published on `127.0.0.1` only) | `8080` |
| `AUDITLOG_RETENTION_DAYS` | Days of audit logs kept in the database (1–90) | `7` |
| `AUDITLOG_DB_PASSWORD` | Password of the local Postgres (only reachable by the auditlog containers) | `auditlog-local` |
| `AUDITLOG_EXCLUDE` | Records not to store, see [Leaving out noise](#leaving-out-noise) | (store everything) |

```bash
AUDITLOG_BINDING=$HOME/.config/auditlog/servicebinding.json AUDITLOG_PORT=3000 make compose-up
```

If the binding file does not exist, compose stops with `bind source path does not exist` instead of starting without credentials. `docker compose up -d` works too; `make compose-up` additionally records the version shown by `auditlog --version`.

### Build

```bash
make docker-build                      # tags audit-log-viewer:<version> and :latest, with version info
docker build -t audit-log-viewer .     # plain build (version shows as "dev")
```

### Web Server (default)

```bash
docker run -p 127.0.0.1:8080:8080 \
  -v $HOME/.config/auditlog/servicebinding.json:/home/appuser/servicebinding.json:ro \
  audit-log-viewer
```

Open **http://localhost:8080** in your browser.

#### Custom port

```bash
# The container always listens on 8080; change only the port on your machine
docker run -p 127.0.0.1:3000:8080 \
  -v $HOME/.config/auditlog/servicebinding.json:/home/appuser/servicebinding.json:ro \
  audit-log-viewer
```

#### Run in background

```bash
docker run -d --name audit-log-viewer \
  -p 127.0.0.1:8080:8080 \
  -v $HOME/.config/auditlog/servicebinding.json:/home/appuser/servicebinding.json:ro \
  audit-log-viewer

# View logs
docker logs audit-log-viewer

# Stop
docker stop audit-log-viewer && docker rm audit-log-viewer
```

### CLI via Docker

```bash
# Fetch logs to stdout
docker run --rm \
  -v $HOME/.config/auditlog/servicebinding.json:/home/appuser/servicebinding.json:ro \
  audit-log-viewer get

# Fetch with time range
docker run --rm \
  -v $HOME/.config/auditlog/servicebinding.json:/home/appuser/servicebinding.json:ro \
  audit-log-viewer get \
  --time-from 2026-11-10T00:00:00 \
  --time-to 2026-11-11T23:59:59

# Export to a local file (mount current dir as /data)
docker run --rm \
  -v $HOME/.config/auditlog/servicebinding.json:/home/appuser/servicebinding.json:ro \
  -v $(pwd):/data \
  audit-log-viewer get -o /data/audit-logs.json

# Export as CSV
docker run --rm \
  -v $HOME/.config/auditlog/servicebinding.json:/home/appuser/servicebinding.json:ro \
  -v $(pwd):/data \
  audit-log-viewer get -o /data/audit-logs.csv

# Export as HTML report
docker run --rm \
  -v $HOME/.config/auditlog/servicebinding.json:/home/appuser/servicebinding.json:ro \
  -v $(pwd):/data \
  audit-log-viewer get \
  --time-from 2026-11-10T00:00:00 \
  --time-to 2026-11-11T23:59:59 \
  -o /data/report.html
```

---

## Database mode (Postgres)

Reading the API on demand works for short ranges, but a busy subaccount has about 15,000 records per hour, so a 2-day range takes 15–20 minutes to read and the dashboard can only hold 20,000 records. With a database, `auditlog sync` reads every record **once** and the dashboard queries Postgres:

- no record limit: pages of 200, newest first, through the whole range
- filters, search, sorting, and namespace/category counts answer in well under a second, even over 30 days (measured below)
- the API is read once instead of on every dashboard request. Reading audit logs creates audit log records itself (`data read event`, 17% of one sample), so this also keeps that noise down
- the database can be shared by a team (see [Kyma](#run-on-kyma-30-days))

```text
auditlog sync   ──reads new records every 5 min──▶  Postgres  ◀──queries──  auditlog serve --db-url
(loads the retention window once, in parallel)    (one partition per day)    (dashboard)
```

**How the data is stored:** one row per record, keyed by `message_uuid` so overlapping reads never create duplicates. Each row keeps the original record and these extracted, indexed fields: time, category, namespace, user, verb (`create`, `patch`, `delete`, `data read event`, …), resource and subresource (`configmaps`, `serviceaccounts/token`, …), object name, request path, and response status. The search box uses Postgres full-text search on those fields and returns records containing every word, in any of them: on one real day, `update secrets northstar-system` found 588 records in 8 ms (583 are updates of Secrets in that namespace; the others matched a word in the request path). The table has one partition per day, so dropping days beyond the retention is instant.

**Size and load time** (measured, busy subaccount): about 362,000 records and 1.2 GB per day, so about **8 GB for 7 days** and **36 GB for 30 days**; leaving out one noisy source brings that down to **2.4 GB** and **10 GB** (see [Leaving out noise](#leaving-out-noise)). The first load reads 6-hour chunks in parallel: with the default 3 readers it got about 1,750 records per second (one reader: 710), so **about 25 minutes for 7 days** and **about 1 hour 45 minutes for 30 days**. It can be interrupted and resumes where it stopped. After that, each run only reads the last minutes.

**Run it:**

```bash
# Locally with Docker: Postgres + sync + dashboard, 7 days
make compose-up

# Or with an existing Postgres, e.g. a Homebrew install of auditlog
auditlog serve --db-url postgres://user:pass@localhost:5432/auditlog --sync   # dashboard + sync in one process
auditlog sync  --db-url postgres://user:pass@localhost:5432/auditlog          # sync only (e.g. a separate service)
```

While the first load runs, the dashboard already works; a banner lists the parts of the range not loaded yet, and the newest days are loaded first. The dashboard offers only the days the database keeps (`--retention-days` of the sync); for older dates it points to `auditlog get` or the dashboard without `--db-url`, which reads the API on demand as before (90 days).

**Query speed** (measured on 30 days, 2.3 million records): one namespace's first page 35–100 ms, sorted by user 0.3 s, namespace counts 0.4–0.6 s, full-text search 60–300 ms.

### Leaving out noise

In one busy subaccount, **76% of all records** were permission checks (`create selfsubjectaccessreviews`) of Kyverno's cleanup controller: a few per second, all day, changing nothing. `--exclude` (or `$AUDITLOG_EXCLUDE`) keeps such records out of the database:

```bash
auditlog sync --exclude 'user=system:serviceaccount:*:kyverno-cleanup-controller,resource=selfsubjectaccessreviews'
```

Measured on one day: 368,000 records read, 89,000 stored, and **336 MB instead of 1.2 GB**. The sync still reads them from the API, so it takes as long.

- A rule lists `field=value` conditions that must all match; `*` matches any text and an empty value matches an empty field (`namespace=` for cluster-wide calls). Give several rules with several `--exclude` flags or separated by `;`.
- Fields: `user`, `namespace`, `verb`, `resource`, `subresource`, `name`, `category`, `tenant`, `status`.
- Nothing is excluded by default. The dashboard's status line lists the rules in use, so the database isn't mistaken for the complete log; the excluded records stay in the Audit Log Service and `auditlog get` still reads them.
- Rules apply to records synced from then on; records already stored stay until their day leaves the retention.

To find the noisiest sources in your database: `select username, verb, resource, count(*) from audit_records group by 1, 2, 3 order by 4 desc limit 10`.

### Run on Kyma (30 days)

`k8s/` has the manifests to run Postgres, sync with a **30-day** retention (leaving out Kyverno's permission checks, ~10 GB), and the dashboard in a Kyma cluster: `kubectl apply -k k8s/`. The dashboard is only reachable with `kubectl port-forward`, since it has no login. See [k8s/README.md](k8s/README.md) for the secrets, sizing, and steps.

## Commands & Flags

### `auditlog get`

Fetch audit log records from the API.

| Flag | Description | Default |
|---|---|---|
| `--time-from` | Start of the time range (UTC, format: `2006-01-02T15:04:05`), within the last 90 days | Asked in a terminal; otherwise 1 hour before `--time-to` |
| `--time-to` | End of the time range (UTC) | Asked in a terminal; otherwise now |
| `--namespace` / `-n` | Keep only these Kubernetes namespaces (repeatable or comma-separated; `-` = records without a namespace) | _(all)_ |
| `--output` / `-o` | Export records to a file (.json, .csv, .html) | _(stdout)_ |
| `--format` / `-f` | Output format: `json`, `csv`, or `html` | Auto-detected from extension |

### `auditlog serve`

Start the web server.

| Flag | Description | Default |
|---|---|---|
| `--port` / `-p` | Port to listen on | `8080` |
| `--host` | Address to listen on. The dashboard shows audit logs with your credentials, so it only accepts connections from this machine by default; `0.0.0.0` exposes it to other machines | `127.0.0.1` |
| `--time-from` | Pre-fill the dashboard start time (UTC, format: `2006-01-02T15:04:05`) | _(empty)_ |
| `--time-to` | Pre-fill the dashboard end time (UTC) | _(empty)_ |

When `--time-from` or `--time-to` is set, the dashboard opens with that range filled in and loads it automatically. Invalid timestamps, or a start after the end, stop the server with an error.

Database flags (see [Database mode](#database-mode-postgres)):

| Flag | Description | Default |
|---|---|---|
| `--db-url` | Postgres URL; the dashboard reads from the database instead of the API | `$AUDITLOG_DB_URL` |
| `--sync` | Also keep the database up to date from this process | `$AUDITLOG_SYNC` |
| `--retention-days`, `--interval`, `--overlap`, `--concurrency` | Same as `auditlog sync` | |

### `auditlog sync`

Keep a Postgres database up to date with the audit logs.

| Flag | Description | Default |
|---|---|---|
| `--db-url` | Postgres URL | `$AUDITLOG_DB_URL` |
| `--retention-days` | Days kept in the database (1–90); older days are dropped | `$AUDITLOG_RETENTION_DAYS` or `7` |
| `--interval` | How often to read new records | `5m` |
| `--overlap` | Recent time re-read every run, for records the API publishes late | `15m` |
| `--concurrency` | 6-hour chunks read in parallel during the initial load (the API allows 4–8 requests per second) | `3` |
| `--exclude` | Don't store records matching `field=value[,field=value...]`; repeatable (see [Leaving out noise](#leaving-out-noise)) | `$AUDITLOG_EXCLUDE` |
| `--once` | Sync once and exit | `false` |

### Global Flags

| Flag | Description | Default |
|---|---|---|
| `--bindingFile` / `-b` | Path to the service binding JSON file | `$AUDITLOG_BINDING`, then `./servicebinding.json`, then `~/.config/auditlog/servicebinding.json` |

---

## Web Dashboard

The web UI at **http://localhost:8080** provides:

- ⏱ **Quick time ranges** — Buttons for Last 15 min, 1 hour, 24 hours, 7 days
- 📅 **Custom range** — Date/time pickers with second precision, in **UTC** (same as the CLI and the record timestamps); an empty From means one hour before To
- ⚠️ **Large ranges** — Ranges longer than a day ask for confirmation before fetching or downloading
- 📦 **Large results** — Loads at most 20,000 records (about 75 MB) and shows the first 2,000 rows; search, category filter, and sort cover every loaded record. When the range has more, a banner says so. ⬇ CSV / ⬇ JSON always download the whole range
- 🔒 **Local only** — Reachable from this machine only (`127.0.0.1`), since it shows audit logs with your credentials
- 🚀 **Pre-filled range** — Start with `auditlog serve --time-from ... --time-to ...` to open with that range loaded
- 🔍 **Full-text search** — Filters across all fields in real time
- 🏷️ **Category filter** — Dropdown auto-populated from results
- 🗂️ **Namespace filter** — Namespace column and a dropdown with the record count of each namespace in **the whole range**, plus "(no namespace)". Picking one filters the loaded records at once; clicking **Fetch Logs** with a namespace selected loads only that namespace, so the 20,000-record cap counts only its records. ⬇ CSV / ⬇ JSON download only the selected namespace (`audit-logs-<namespace>.csv`)
- ⏳ **Background reading** — **Fetch Logs** reads the range in the background: records show up within seconds and the table grows as they arrive, while namespace counts keep growing (`counting… 35%`) until the end of the range. The API can't count by namespace, so this means reading every record: about 700 records per second, so roughly 1.5 minutes for 4 busy hours and 15–20 minutes for 2 days. Clicking **Fetch Logs** again cancels the running read
- ⇅ **Sortable columns** — Click any column header
- 📋 **Message detail** — Click to expand full JSON in a modal
- ⬇ **Export** — Download as JSON or CSV directly from the browser

### API Endpoints

| Endpoint | Description |
|---|---|
| `GET /` | Web dashboard |
| `GET /api/logs?time_from=...&time_to=...&namespace=...` | Returns logs as JSON, each with a `namespace` field, at most 20,000 matching records (`namespace` is optional, repeatable, `-` = none); `X-Auditlog-Truncated: true` when the range has more |
| `GET /api/logs/export?format=json&time_from=...&time_to=...&namespace=...` | Download as JSON file (records as the API returns them) |
| `GET /api/scan?time_from=...&time_to=...&namespace=...` | Starts reading the range in the background (used by the dashboard); returns the scan status with its `id`. A new scan cancels the running one |
| `GET /api/scan/poll?id=...&offset=...` | Scan status: `state`, `progress` (0–1), `scanned`, `counts` per namespace over everything read so far, and the `records` after `offset` (at most 20,000 in total) |
| `GET /api/logs/export?format=csv&time_from=...&time_to=...` | Download as CSV file (every record in the range) |

---

## Output Formats

| Format | Extension | Description |
|--------|-----------|-------------|
| **JSON** | `.json` | Pretty-printed JSON array — default format |
| **CSV** | `.csv` | Comma-separated values — opens in Excel, Google Sheets, etc. Includes a `namespace` column |
| **HTML** | `.html` | Interactive report — sortable columns, search, category filter, click-to-expand messages |

> **Large ranges:** prefer CSV or JSON. In a busy subaccount one hour can hold more than 10,000 records; a 20-day HTML report of about 250,000 records came out at 1.1 GB, too big for a browser to open. `auditlog get` prints a warning with the file size when an HTML report has more than 20,000 records.

### Audit Log Categories

| Category | Description |
|---|---|
| `audit.security-events` | Login attempts, token issuance |
| `audit.configuration` | Configuration changes |
| `audit.data-access` | Data read operations |
| `audit.data-modification` | Data write or delete operations |

---

## Install

### Option 1: Homebrew (recommended for macOS)

```bash
brew tap franchialan/tap https://github.com/franchialan/homebrew-tap.git
brew install franchialan/tap/auditlog
```

After installing, the `auditlog` command is available globally. It finds `~/.config/auditlog/servicebinding.json` on its own, so no flags are needed:

```bash
auditlog get -o report.html     # asks for the date range
auditlog serve                  # web UI in this terminal

# Web UI as a background service (starts again at login), logs in $(brew --prefix)/var/log/auditlog.log
brew services start auditlog
brew services info auditlog
brew services stop auditlog

# A binding file somewhere else
auditlog get -b /path/to/servicebinding.json
```

### Option 2: make install

```bash
git clone https://github.com/franchialan/kyma-audit-log.git
cd kyma-audit-log
make install
```

### Uninstall

```bash
brew uninstall auditlog && brew untap franchialan/tap
# or
make uninstall
```

After installation:

```bash
auditlog get
auditlog serve
auditlog --version
```

---

## Makefile

All common tasks are available via `make`:

```bash
make help
```

| Command | Description |
|---|---|
| `make build` | Build the binary to `bin/auditlog` |
| `make run` | Build and fetch logs (stdout) |
| `make serve` | Build and start the web server |
| `make test` | Run all tests (verbose) |
| `make test-short` | Run tests (compact output) |
| `make lint` | Run `go vet` |
| `make clean` | Remove `bin/` |
| `make install` | Install binary to `/usr/local/bin` |
| `make uninstall` | Remove from `/usr/local/bin` |
| `make docker-build` | Build Docker image |
| `make docker-run` | Run web server in Docker |
| `make docker-get` | Fetch logs via Docker (stdout) |
| `make docker-export` | Export logs to local `audit-logs.json` via Docker |
| `make compose-up` | Build and start Postgres, sync, and the dashboard with Docker Compose |
| `make compose-reset` | Stop Docker Compose and delete the local audit log database |
| `make compose-logs` | Follow the Docker Compose logs |
| `make compose-down` | Stop and remove the Docker Compose service |
| `make release` | Cross-compile for macOS, Linux, and Windows |

### Version info

The build injects version, commit, and date into the binary:

```bash
$ make build && ./bin/auditlog --version
auditlog v1.0.6 (commit: 6e04018, built: 2026-12-13T19:42:15Z)
```

---

## Notes

- Logs can be retrieved for the last 90 days. Older dates are rejected by `get`, `serve`, and the dashboard instead of silently returning no records.
- The service returns up to 500 records per page. The tool follows pagination automatically so you always get the full result.
- Logs are not immediately available after an event occurs — there may be a short delay before they appear.
- The API rate limit is 4–8 requests per second, depending on your region. Requests rejected with HTTP 429 (rate limit) or 503 are retried up to 5 times, waiting for `Retry-After` when the API sends it, otherwise 1, 2, 4, 8, and 16 seconds.
- Listing every namespace of a range means reading the whole range, because the API can't filter or count by namespace. The dashboard does it in the background (about 700 records per second in a busy subaccount, so 15–20 minutes for 2 days) and shows records from the first seconds.
- Without a start time the range is the last hour. Busy subaccounts produce more than 10,000 records per hour (roughly 55 MB of JSON), so ranges longer than a day print a warning in the terminal and ask for confirmation in the dashboard.
- The dashboard uses your credentials and shows audit logs, so `auditlog serve`, `brew services`, and `docker compose` only accept connections from this machine (`127.0.0.1`).
- The Docker image is ~18 MB (multi-stage build, Alpine-based, non-root user).


---

## License

Licensed under the [Apache License 2.0](LICENSE).

This project is derived from the [retrieve-auditlog-data](https://github.com/SAP-samples/kyma-runtime-samples/tree/main/retrieve-auditlog-data) sample in [SAP-samples/kyma-runtime-samples](https://github.com/SAP-samples/kyma-runtime-samples), Copyright 2020 SAP SE or an SAP affiliate company and kyma-runtime-extension-samples. See [NOTICE](NOTICE) for the attribution, the list of changes, and the notice about calls to SAP APIs, which are not covered by the open source license.
