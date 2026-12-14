package cmd

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Dashboard endpoints backed by the Postgres store (auditlog serve --db-url).

const (
	defaultPageSize = 200
	maxPageSize     = 1000
)

// parseDBQuery reads the filters shared by the database endpoints. The part of the
// range older than the database retention (days) is cut off and reported in
// q.Older: the limit moves with the clock, so a start picked at the limit a minute
// ago must still work.
func parseDBQuery(r *http.Request, days int) (dbQuery, error) {
	v := r.URL.Query()
	now := nowFunc()
	from, to := v.Get("time_from"), v.Get("time_to")
	if err := validateTimeRange(from, to, now); err != nil {
		return dbQuery{}, err
	}
	from = applyDefaultRange(from, to, now)
	q := dbQuery{
		Namespaces: newNamespaceFilter(v["namespace"]),
		Category:   v.Get("category"),
		Search:     strings.TrimSpace(v.Get("q")),
		Sort:       v.Get("sort"),
		Ascending:  v.Get("order") == "asc",
		Limit:      defaultPageSize,
	}
	q.From, _ = time.Parse(timeLayout, from)
	q.To = now.UTC()
	if to != "" {
		q.To, _ = time.Parse(timeLayout, to)
	}
	earliest := now.UTC().Add(-time.Duration(days) * 24 * time.Hour).Truncate(time.Second)
	if q.From.Before(earliest) {
		q.Older = &interval{q.From, earliest}
		if q.To.Before(earliest) {
			q.Older.To = q.To
			q.To = earliest // nothing of the range is in the database
		}
		q.From = earliest
	}
	if n, err := strconv.Atoi(v.Get("limit")); err == nil && n > 0 {
		q.Limit = min(n, maxPageSize)
	}
	if n, err := strconv.Atoi(v.Get("offset")); err == nil && n > 0 {
		q.Offset = n
	}
	return q, nil
}

// dbHandlers serves the dashboard from the database; sync is set when the same
// process keeps the database up to date (auditlog serve --sync).
type dbHandlers struct {
	store *store
	sync  *syncer
	// retentionDays is used until a sync has saved its own --retention-days.
	retentionDays int
}

// days returns the retention of the sync that fills the database, so a dashboard
// started with other flags still offers exactly the stored range.
func (h *dbHandlers) days(r *http.Request) int {
	if v, err := h.store.setting(r.Context(), "retention_days"); err == nil {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= retentionDays {
			return n
		}
	}
	return h.retentionDays
}

func (h *dbHandlers) register(mux *http.ServeMux) {
	mux.HandleFunc("/api/db/query", h.query)
	mux.HandleFunc("/api/db/facets", h.facets)
	mux.HandleFunc("/api/db/status", h.status)
	mux.HandleFunc("/api/db/export", h.export)
}

type dbQueryResponse struct {
	Total   int               `json:"total"`
	Offset  int               `json:"offset"`
	Limit   int               `json:"limit"`
	Records []json.RawMessage `json:"records"`
	// Missing lists parts of the range the database doesn't hold yet (initial load
	// still running, or older than the retention).
	Missing []interval `json:"missing"`
	// Older is the part of the requested range before the database retention,
	// left out of the results (read it from the API).
	Older *interval `json:"older,omitempty"`
	// RetentionDays is the database retention that Older refers to.
	RetentionDays int `json:"retentionDays"`
}

func (h *dbHandlers) query(w http.ResponseWriter, r *http.Request) {
	q, err := parseDBQuery(r, h.days(r))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	total, records, err := h.store.query(r.Context(), q)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	missing, err := h.missing(r, q)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, dbQueryResponse{Total: total, Offset: q.Offset, Limit: q.Limit, Records: records, Missing: missing,
		Older: q.Older, RetentionDays: h.days(r)})
}

// coverageSlack is how far past the coverage a range may end without being
// reported as missing: sync marks coverage only up to its last run minus --overlap
// and re-reads that tail every run, so the newest minutes are always "uncovered".
const coverageSlack = 30 * time.Minute

// missing returns the parts of the query range without coverage, ignoring the
// tail that sync re-reads on every run anyway.
func (h *dbHandlers) missing(r *http.Request, q dbQuery) ([]interval, error) {
	cov, err := h.store.coverage(r.Context())
	if err != nil {
		return nil, err
	}
	return missingParts(interval{q.From, q.To}, cov), nil
}

func missingParts(rng interval, cov []interval) []interval {
	if len(cov) > 0 {
		last := cov[len(cov)-1].To
		if rng.To.After(last) && !rng.To.After(last.Add(coverageSlack)) {
			rng.To = last
		}
	}
	out := gaps(rng, cov)
	if out == nil {
		out = []interval{}
	}
	return out
}

func (h *dbHandlers) facets(w http.ResponseWriter, r *http.Request) {
	q, err := parseDBQuery(r, h.days(r))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	namespaces, categories, err := h.store.facets(r.Context(), q)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"namespaces": namespaces, "categories": categories})
}

func (h *dbHandlers) status(w http.ResponseWriter, r *http.Request) {
	stats, err := h.store.stats(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	exclude, err := h.store.setting(r.Context(), "exclude")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]any{"database": stats, "retentionDays": h.days(r), "exclude": exclude}
	if h.sync != nil {
		resp["sync"] = h.sync.snapshot()
	}
	writeJSON(w, resp)
}

// export streams every matching record (no page limit) as CSV or a JSON array.
func (h *dbHandlers) export(w http.ResponseWriter, r *http.Request) {
	q, err := parseDBQuery(r, h.days(r))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	filename := "audit-logs"
	if len(q.Namespaces) == 1 {
		for ns := range q.Namespaces {
			if ns == noNamespace {
				ns = "no-namespace"
			}
			filename += "-" + ns
		}
	}
	count := 0
	if strings.ToLower(r.URL.Query().Get("format")) == "csv" {
		w.Header().Set("Content-Type", "text/csv")
		w.Header().Set("Content-Disposition", "attachment; filename="+filename+".csv")
		cw, err := newCSVRecordWriter(w)
		if err == nil {
			err = h.store.each(r.Context(), q, func(raw json.RawMessage) error { count++; return cw.write(raw) })
		}
		if err == nil {
			err = cw.close()
		}
		if err != nil {
			log.Printf("CSV export failed after %d records: %v\n", count, err)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", "attachment; filename="+filename+".json")
	fmt.Fprint(w, "[")
	err = h.store.each(r.Context(), q, func(raw json.RawMessage) error {
		if count > 0 {
			fmt.Fprint(w, ",\n")
		}
		count++
		_, err := w.Write(raw)
		return err
	})
	fmt.Fprint(w, "]\n")
	if err != nil {
		log.Printf("JSON export failed after %d records: %v\n", count, err)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
