package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"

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

Use --output to export all records to a file. The format is auto-detected
from the file extension (.json, .csv, .html) or can be set with --format.

Example:
  auditlog get -o report.html
  auditlog get --time-from 2026-11-10T00:00:00 --time-to 2026-11-11T23:59:59 -o report.html
  auditlog get -o logs.csv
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

			client, err := newClient()
			if err != nil {
				return fmt.Errorf("creating OAuth2 client: %w", err)
			}

			if outputFile != "" {
				if err := fetchAndExport(client, timeFrom, timeTo, outputFile, format); err != nil {
					return fmt.Errorf("exporting audit logs: %w", err)
				}
				return nil
			}
			if err := fetchAllPages(client, timeFrom, timeTo); err != nil {
				return fmt.Errorf("fetching audit logs: %w", err)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&timeFrom, "time-from", "", "Start of time range in UTC, within the last 90 days (format: 2006-01-02T15:04:05; default: 1 hour before --time-to)")
	cmd.Flags().StringVar(&timeTo, "time-to", "", "End of time range in UTC (format: 2006-01-02T15:04:05)")
	cmd.Flags().StringVarP(&outputFile, "output", "o", "", "Export records to a file (supports .json, .csv, .html)")
	cmd.Flags().StringVarP(&format, "format", "f", "", "Output format: json, csv, or html (auto-detected from file extension)")

	return cmd
}

// fetchAndExport retrieves all pages of audit log records, merges them into a single
// collection, and writes the result to the specified file in the requested format.
func fetchAndExport(client *http.Client, timeFrom, timeTo, outputFile, format string) error {
	resolvedFormat, err := detectFormat(format, outputFile)
	if err != nil {
		return err
	}

	allRecords, err := fetchAll(client, timeFrom, timeTo)
	if err != nil {
		return err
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
	return nil
}

// fetchAll retrieves all pages of audit log records and returns them as raw JSON messages.
func fetchAll(client *http.Client, timeFrom, timeTo string) ([]json.RawMessage, error) {
	baseURL := config.serviceBinding.URL + "/auditlog/v2/auditlogrecords"
	handle := ""
	var allRecords []json.RawMessage
	page := 0

	for {
		pageURL, err := buildURL(baseURL, timeFrom, timeTo, handle)
		if err != nil {
			return nil, fmt.Errorf("building request URL: %w", err)
		}

		resp, err := getWithRetry(client, pageURL)
		if err != nil {
			return nil, err
		}

		body, err := readResponse(resp)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}

		var pageRecords []json.RawMessage
		if err := json.Unmarshal(body, &pageRecords); err != nil {
			return nil, fmt.Errorf("parsing page response: %w", err)
		}

		allRecords = append(allRecords, pageRecords...)
		page++
		fmt.Fprintf(os.Stderr, "Fetched page %d (%d records so far)\n", page, len(allRecords))

		handle = extractHandle(resp.Header.Get("Paging"))
		if handle == "" {
			break
		}
	}

	return allRecords, nil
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

		resp, err := getWithRetry(client, pageURL)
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
