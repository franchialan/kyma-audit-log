package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"
)

// timeLayout is the UTC timestamp format accepted by the Audit Log API.
const timeLayout = "2006-01-02T15:04:05"

// retentionDays is how far back audit logs can be retrieved.
const retentionDays = 90

// nowFunc returns the current time; overridden in tests.
var nowFunc = time.Now

// defaultRange is used when no start time is given. Busy subaccounts produce more
// than 10,000 records per hour, so the default stays small.
const defaultRange = time.Hour

// largeRange is the span above which fetching can take minutes and produce large files.
const largeRange = 24 * time.Hour

// applyDefaultRange returns from, or one hour before to (or now) when from is empty.
// The inputs must already be validated.
func applyDefaultRange(from, to string, now time.Time) string {
	if from != "" {
		return from
	}
	end := now.UTC().Truncate(time.Second)
	if to != "" {
		if t, err := time.Parse(timeLayout, to); err == nil {
			end = t
		}
	}
	return end.Add(-defaultRange).Format(timeLayout)
}

// rangeWarning explains the cost of ranges longer than largeRange; it returns "" otherwise.
func rangeWarning(from, to string, now time.Time) string {
	start, err := time.Parse(timeLayout, from)
	if err != nil {
		return ""
	}
	end := now.UTC()
	if to != "" {
		if end, err = time.Parse(timeLayout, to); err != nil {
			return ""
		}
	}
	span := end.Sub(start)
	if span <= largeRange {
		return ""
	}
	return fmt.Sprintf("Warning: this range covers %.1f days. Busy subaccounts can have more than 10,000 records "+
		"per hour, so this can take several minutes and produce large files.", span.Hours()/24)
}

// earliestAllowed is the oldest timestamp that can still be retrieved.
func earliestAllowed(now time.Time) time.Time {
	return now.UTC().Add(-retentionDays * 24 * time.Hour).Truncate(time.Second)
}

// checkRetention rejects timestamps older than the retention window.
func checkRetention(label string, t, now time.Time) error {
	if earliest := earliestAllowed(now); t.Before(earliest) {
		return fmt.Errorf("%s %s is older than the %d-day retention limit (earliest allowed: %s UTC)",
			label, t.Format(timeLayout), retentionDays, earliest.Format(timeLayout))
	}
	return nil
}

// validateTimeRange checks that the optional UTC bounds are well-formed,
// within the retention window, and ordered.
func validateTimeRange(from, to string, now time.Time) error {
	var fromT, toT time.Time
	var err error
	if from != "" {
		if fromT, err = time.Parse(timeLayout, from); err != nil {
			return fmt.Errorf("invalid --time-from %q: expected UTC format %s", from, timeLayout)
		}
		if err := checkRetention("--time-from", fromT, now); err != nil {
			return err
		}
	}
	if to != "" {
		if toT, err = time.Parse(timeLayout, to); err != nil {
			return fmt.Errorf("invalid --time-to %q: expected UTC format %s", to, timeLayout)
		}
		if err := checkRetention("--time-to", toT, now); err != nil {
			return err
		}
	}
	if from != "" && to != "" && fromT.After(toT) {
		return fmt.Errorf("--time-from (%s) must not be after --time-to (%s)", from, to)
	}
	return nil
}

// parsePromptTime accepts YYYY-MM-DD or YYYY-MM-DDTHH:MM:SS (a space instead of T
// also works). A bare date means the start of that day, or its end when endOfDay is set.
func parsePromptTime(input string, endOfDay bool) (time.Time, error) {
	s := strings.Replace(strings.TrimSpace(input), " ", "T", 1)
	if t, err := time.Parse("2006-01-02", s); err == nil {
		if endOfDay {
			return t.Add(24*time.Hour - time.Second), nil
		}
		return t, nil
	}
	if t, err := time.Parse(timeLayout, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid date %q: use YYYY-MM-DD or YYYY-MM-DDTHH:MM:SS (UTC)", strings.TrimSpace(input))
}

// isInteractive reports whether stdin is a real terminal (not a pipe, file, or
// /dev/null, which is also a character device); overridden in tests.
var isInteractive = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// promptTimeRange asks for the time range on out and reads the answers from in.
// An empty From means one hour before To (or now); an empty To means now.
// Invalid answers are explained and asked again.
func promptTimeRange(in io.Reader, out io.Writer, now time.Time) (from, to string, err error) {
	scanner := bufio.NewScanner(in)
	earliest := earliestAllowed(now)

	fmt.Fprintf(out, "Audit logs are retained for %d days (earliest: %s UTC).\n", retentionDays, earliest.Format(timeLayout))
	fmt.Fprintln(out, "Enter the range in UTC as YYYY-MM-DD or YYYY-MM-DDTHH:MM:SS. Press Enter for the default (the last hour).")

	var fromT time.Time
	for {
		answer, ok := ask(scanner, out, "From [1 hour before To]: ")
		if !ok {
			return "", "", errNoInput(scanner)
		}
		if answer == "" {
			break
		}
		t, err := parsePromptTime(answer, false)
		if err == nil {
			err = checkRetention("From", t, now)
		}
		if err != nil {
			fmt.Fprintf(out, "  ✗ %v\n", err)
			continue
		}
		fromT, from = t, t.Format(timeLayout)
		break
	}

	for {
		answer, ok := ask(scanner, out, "To   [now]: ")
		if !ok {
			return "", "", errNoInput(scanner)
		}
		if answer == "" {
			break
		}
		t, err := parsePromptTime(answer, true)
		if err == nil {
			err = checkRetention("To", t, now)
		}
		if err == nil && from != "" && t.Before(fromT) {
			err = fmt.Errorf("To (%s) must not be before From (%s)", t.Format(timeLayout), from)
		}
		if err != nil {
			fmt.Fprintf(out, "  ✗ %v\n", err)
			continue
		}
		to = t.Format(timeLayout)
		break
	}

	from = applyDefaultRange(from, to, now)
	fmt.Fprintf(out, "Fetching %s → %s (UTC)\n", from, orDefault(to, "now"))
	return from, to, nil
}

func ask(scanner *bufio.Scanner, out io.Writer, label string) (string, bool) {
	fmt.Fprint(out, label)
	if !scanner.Scan() {
		fmt.Fprintln(out)
		return "", false
	}
	return strings.TrimSpace(scanner.Text()), true
}

func errNoInput(scanner *bufio.Scanner) error {
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("reading time range: %w", err)
	}
	return errors.New("no time range entered (input closed)")
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
