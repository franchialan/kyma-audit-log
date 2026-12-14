package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// newGetCmd creates the "get" subcommand that fetches and prints audit log records
// from the SAP Audit Log Service v2 API as pretty-printed JSON.
//
// Supported flags:
//
//	--time-from  Start of the time range (format: 2006-01-02T15:04:05, UTC). Defaults to 30 days back.
//	--time-to    End of the time range   (format: 2006-01-02T15:04:05, UTC). Defaults to now.
//	--output     Path to export records to a file. If omitted, prints JSON to stdout.
//	--format     Output format: json, csv, or html. Auto-detected from file extension when omitted.
//
// When the result set exceeds 500 records the API paginates via a Paging response header.
// All pages are fetched automatically and printed in order.
func newGetCmd() *cobra.Command {
	var timeFrom, timeTo, outputFile, format string
	var namespaces []string

	cmd := &cobra.Command{
		Use:   "get",
		Short: "Get audit log data",
		Long: `Retrieve audit log records from the SAP Audit Log Service v2 API.

Times are in UTC using the format: 2006-01-02T15:04:05
Logs can be retrieved for the last 90 days only.

When --time-from and --time-to are both omitted and the command runs in a
terminal, it asks for the range interactively (dates like 2026-11-10 are
accepted there). In scripts (no terminal) it never asks.

Without --time-from, the range starts one hour before --time-to (or now).
Busy subaccounts produce more than 10,000 records per hour, so ranges longer
than a day print a warning and can take several minutes.

Use --namespace to keep only records of those Kubernetes namespaces (repeat
the flag or separate names with commas; "-" selects records without a
namespace, such as node status updates). The API can't filter by namespace,
so the whole range is still fetched; only the output is filtered. When no
record matches, the namespaces found in the range are listed.

Use --output to export all records to a file. The format is auto-detected
from the file extension (.json, .csv, .html) or can be set with --format.

Example:
  auditlog get -o report.html
  auditlog get --time-from 2026-11-10T00:00:00 --time-to 2026-11-11T23:59:59 -o report.html
  auditlog get --namespace tmlp -o tmlp.json
  auditlog get --namespace northstar,northstar-system -o northstar.csv
  auditlog get -o report --format html`,
		RunE: func(cmd *cobra.Command, args []string) error {
			now := nowFunc()
			if timeFrom == "" && timeTo == "" && isInteractive() {
				var err error
				timeFrom, timeTo, err = promptTimeRange(cmd.InOrStdin(), cmd.ErrOrStderr(), now)
				if err != nil {
					return err
				}
			}
			if err := validateTimeRange(timeFrom, timeTo, now); err != nil {
				return err
			}
			timeFrom = applyDefaultRange(timeFrom, timeTo, now)
			if warning := rangeWarning(timeFrom, timeTo, now); warning != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), warning)
			}
			filter := newNamespaceFilter(namespaces)

			client, err := newClient()
			if err != nil {
				return fmt.Errorf("creating OAuth2 client: %w", err)
			}

			if outputFile != "" {
				if err := fetchAndExport(client, timeFrom, timeTo, outputFile, format, filter); err != nil {
					return fmt.Errorf("exporting audit logs: %w", err)
				}
				return nil
			}
			if filter.active() {
				return printFiltered(cmd.OutOrStdout(), client, timeFrom, timeTo, filter)
			}
			if err := fetchAllPages(client, timeFrom, timeTo); err != nil {
				return fmt.Errorf("fetching audit logs: %w", err)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&timeFrom, "time-from", "", "Start of time range in UTC, within the last 90 days (format: 2006-01-02T15:04:05; default: 1 hour before --time-to)")
	cmd.Flags().StringVar(&timeTo, "time-to", "", "End of time range in UTC (format: 2006-01-02T15:04:05)")
	cmd.Flags().StringSliceVarP(&namespaces, "namespace", "n", nil, `Keep only these Kubernetes namespaces (repeatable or comma-separated; "-" = records without a namespace)`)
	cmd.Flags().StringVarP(&outputFile, "output", "o", "", "Export records to a file (supports .json, .csv, .html)")
	cmd.Flags().StringVarP(&format, "format", "f", "", "Output format: json, csv, or html (auto-detected from file extension)")

	return cmd
}

// printFiltered prints the matching records as one JSON array.
func printFiltered(out io.Writer, client *http.Client, timeFrom, timeTo string, filter namespaceFilter) error {
	records, _, counts, err := fetchRecords(client, timeFrom, timeTo, 0, filter)
	if err != nil {
		return fmt.Errorf("fetching audit logs: %w", err)
	}
	if records == nil {
		records = []json.RawMessage{}
	}
	data, err := json.MarshalIndent(records, "", "\t")
	if err != nil {
		return fmt.Errorf("formatting JSON: %w", err)
	}
	fmt.Fprintln(out, string(data))
	reportNamespaceMatches(len(records), counts, filter)
	return nil
}

// reportNamespaceMatches tells how many records matched the namespace filter and,
// when none did, which namespaces the range contains.
func reportNamespaceMatches(matched int, counts namespaceCounts, filter namespaceFilter) {
	if !filter.active() {
		return
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	if matched == 0 {
		fmt.Fprintf(os.Stderr, "No records in %s among %d records. Namespaces in this range: %s\n", filter, total, counts.summary(15))
		return
	}
	fmt.Fprintf(os.Stderr, "Kept %d of %d records (namespaces: %s)\n", matched, total, filter)
}

// fetchAndExport retrieves all pages of audit log records, keeps those matching the
// namespace filter, and writes them to the specified file in the requested format.
func fetchAndExport(client *http.Client, timeFrom, timeTo, outputFile, format string, filter namespaceFilter) error {
	resolvedFormat, err := detectFormat(format, outputFile)
	if err != nil {
		return err
	}

	allRecords, _, counts, err := fetchRecords(client, timeFrom, timeTo, 0, filter)
	if err != nil {
		return err
	}
	if allRecords == nil {
		// An empty range must be exported as [] in JSON, not null.
		allRecords = []json.RawMessage{}
	}

	switch resolvedFormat {
	case "csv":
		err = exportCSV(allRecords, outputFile)
	case "html":
		err = exportHTML(allRecords, outputFile)
	default:
		err = exportJSON(allRecords, outputFile)
	}
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "Exported %d records to %s (%s)\n", len(allRecords), outputFile, resolvedFormat)
	reportNamespaceMatches(len(allRecords), counts, filter)
	if warning := htmlSizeWarning(resolvedFormat, outputFile, len(allRecords)); warning != "" {
		fmt.Fprintln(os.Stderr, warning)
	}
	return nil
}

// htmlWarnRecords is the record count above which HTML reports get too big for browsers.
// The report renders every row and takes about 4.5 KB per record (measured: 14,000
// records 65 MB, 62,000 records 274 MB, 250,000 records 1.1 GB).
var htmlWarnRecords = 20000

// htmlSizeWarning suggests CSV or JSON when an HTML report has more than htmlWarnRecords records.
func htmlSizeWarning(format, outputFile string, records int) string {
	if format != "html" || records <= htmlWarnRecords {
		return ""
	}
	size := ""
	if info, err := os.Stat(outputFile); err == nil {
		size = " (" + humanSize(info.Size()) + ")"
	}
	base := strings.TrimSuffix(outputFile, filepath.Ext(outputFile))
	return fmt.Sprintf("Warning: %s has %d records%s; browsers usually can't open HTML files this large. Use -o %s.csv or -o %s.json instead.",
		outputFile, records, size, base, base)
}

// humanSize formats a byte count as KB, MB, or GB.
func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGT"[exp])
}

// fetchAll retrieves all pages of audit log records and returns them as raw JSON messages.
func fetchAll(client *http.Client, timeFrom, timeTo string) ([]json.RawMessage, error) {
	records, _, _, err := fetchRecords(client, timeFrom, timeTo, 0, nil)
	return records, err
}

// errStopPaging ends forEachPage early without an error.
var errStopPaging = errors.New("stop paging")

// forEachPage requests every page of the range in API order (oldest first) and
// calls fn with its records; hasMore reports whether more pages follow. fn can
// return errStopPaging to stop. Cancelling ctx stops between pages.
func forEachPage(ctx context.Context, client *http.Client, timeFrom, timeTo string, fn func(page []json.RawMessage, hasMore bool) error) error {
	baseURL := config.serviceBinding.URL + "/auditlog/v2/auditlogrecords"
	handle := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pageURL, err := buildURL(baseURL, timeFrom, timeTo, handle)
		if err != nil {
			return fmt.Errorf("building request URL: %w", err)
		}

		resp, err := getWithRetry(ctx, client, pageURL)
		if err != nil {
			return err
		}

		body, err := readResponse(resp)
		resp.Body.Close()
		if err != nil {
			return err
		}

		var pageRecords []json.RawMessage
		if err := json.Unmarshal(body, &pageRecords); err != nil {
			return fmt.Errorf("parsing page response: %w", err)
		}

		handle = extractHandle(resp.Header.Get("Paging"))
		if err := fn(pageRecords, handle != ""); err != nil {
			if errors.Is(err, errStopPaging) {
				return nil
			}
			return err
		}
		if handle == "" {
			return nil
		}
	}
}

// fetchRecords retrieves pages until there are no more or, when limit > 0, until
// limit matching records were collected; truncated reports whether records were
// left out. With an active namespace filter only matching records are kept (the
// API can't filter by namespace), and counts holds every namespace seen.
func fetchRecords(client *http.Client, timeFrom, timeTo string, limit int, filter namespaceFilter) (records []json.RawMessage, truncated bool, counts namespaceCounts, err error) {
	var allRecords []json.RawMessage
	page, fetched := 0, 0
	if filter.active() {
		counts = namespaceCounts{}
	}

	err = forEachPage(context.Background(), client, timeFrom, timeTo, func(pageRecords []json.RawMessage, hasMore bool) error {
		fetched += len(pageRecords)
		if filter.active() {
			for _, rec := range pageRecords {
				ns := recordNamespace(rec)
				counts[ns]++
				if filter.matches(ns) {
					allRecords = append(allRecords, rec)
				}
			}
		} else {
			allRecords = append(allRecords, pageRecords...)
		}
		page++
		if filter.active() {
			fmt.Fprintf(os.Stderr, "Fetched page %d (%d records so far, %d in %s)\n", page, fetched, len(allRecords), filter)
		} else {
			fmt.Fprintf(os.Stderr, "Fetched page %d (%d records so far)\n", page, len(allRecords))
		}

		if limit > 0 && len(allRecords) >= limit {
			truncated = len(allRecords) > limit || hasMore
			allRecords = allRecords[:limit]
			return errStopPaging
		}
		return nil
	})
	if err != nil {
		return nil, false, nil, err
	}
	return allRecords, truncated, counts, nil
}

// fetchAllPages retrieves all pages of audit log records, following the server-side
// paging handle returned in the Paging response header until no further pages exist.
func fetchAllPages(client *http.Client, timeFrom, timeTo string) error {
	baseURL := config.serviceBinding.URL + "/auditlog/v2/auditlogrecords"
	handle := ""

	for {
		pageURL, err := buildURL(baseURL, timeFrom, timeTo, handle)
		if err != nil {
			return fmt.Errorf("building request URL: %w", err)
		}

		resp, err := getWithRetry(context.Background(), client, pageURL)
		if err != nil {
			return err
		}

		body, err := readResponse(resp)
		resp.Body.Close()
		if err != nil {
			return err
		}

		var prettyJSON bytes.Buffer
		if err = json.Indent(&prettyJSON, body, "", "\t"); err != nil {
			log.Println("JSON formatting failed:", err)
			return err
		}
		fmt.Println(prettyJSON.String())

		// The API signals more pages via the "Paging" response header: handle=<value>.
		handle = extractHandle(resp.Header.Get("Paging"))
		if handle == "" {
			break
		}
	}
	return nil
}

// buildURL constructs the request URL with optional time_from, time_to, and handle parameters.
func buildURL(baseURL, timeFrom, timeTo, handle string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}

	q := u.Query()
	if timeFrom != "" {
		q.Set("time_from", timeFrom)
	}
	if timeTo != "" {
		q.Set("time_to", timeTo)
	}
	if handle != "" {
		q.Set("handle", handle)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// extractHandle parses the handle value from the Paging response header (e.g. "handle=abc123").
func extractHandle(pagingHeader string) string {
	const prefix = "handle="
	if len(pagingHeader) > len(prefix) && pagingHeader[:len(prefix)] == prefix {
		return pagingHeader[len(prefix):]
	}
	return ""
}

// readResponse reads and validates the HTTP response body.
// Returns an error for non-200/204 status codes.
func readResponse(resp *http.Response) ([]byte, error) {
	if resp.StatusCode == http.StatusNoContent {
		return []byte("[]"), nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}
	return body, nil
}

// newClient creates an OAuth2 HTTP client using client credentials from the service binding.
// The client automatically fetches and refreshes the bearer token as needed.
func newClient() (*http.Client, error) {
	cfg := &clientcredentials.Config{
		ClientID:     config.serviceBinding.ClientID,
		ClientSecret: config.serviceBinding.ClientSecret,
		TokenURL:     config.serviceBinding.TokenURL + "/oauth/token",
	}

	tokenSource := cfg.TokenSource(context.TODO())
	client := oauth2.NewClient(context.TODO(), tokenSource)

	return client, nil
}
