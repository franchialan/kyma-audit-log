package cmd

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// maxRetries is how many times a rate-limited or unavailable request is retried.
const maxRetries = 5

// sleepFunc waits between retries; overridden in tests.
var sleepFunc = time.Sleep

// retryDelay returns how long to wait before retry number attempt (1-based):
// the Retry-After header when the API sends one, otherwise 1s, 2s, 4s, 8s, 16s.
func retryDelay(resp *http.Response, attempt int) time.Duration {
	if s := strings.TrimSpace(resp.Header.Get("Retry-After")); s != "" {
		if secs, err := strconv.Atoi(s); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(s); err == nil {
			if d := time.Until(t); d > 0 {
				return d
			}
			return 0
		}
	}
	return time.Duration(1<<(attempt-1)) * time.Second
}

// getWithRetry performs a GET and retries on HTTP 429 (rate limit) and 503
// (unavailable). The API allows only a few requests per second, so large
// ranges with many pages can hit the limit.
func getWithRetry(client *http.Client, url string) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		resp, err := client.Get(url)
		if err != nil {
			return nil, fmt.Errorf("making request: %w", err)
		}
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
			return resp, nil
		}
		if attempt > maxRetries {
			return resp, nil // readResponse reports the final status
		}
		delay := retryDelay(resp, attempt)
		resp.Body.Close()
		fmt.Fprintf(os.Stderr, "API returned %d (%s), retrying in %s (attempt %d/%d)\n",
			resp.StatusCode, http.StatusText(resp.StatusCode), delay, attempt, maxRetries)
		sleepFunc(delay)
	}
}
