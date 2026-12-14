package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseExcludeRules(t *testing.T) {
	kyverno := recordFields{Username: "system:serviceaccount:northstar-system:kyverno-cleanup-controller",
		Verb: "create", Resource: "selfsubjectaccessreviews"}
	tests := []struct {
		name  string
		specs []string
		rec   recordFields
		want  bool
	}{
		{"all conditions match", []string{"user=system:serviceaccount:northstar-system:kyverno-cleanup-controller,resource=selfsubjectaccessreviews"}, kyverno, true},
		{"one condition differs", []string{"user=system:serviceaccount:northstar-system:kyverno-cleanup-controller,resource=configmaps"}, kyverno, false},
		{"wildcards", []string{"user=system:serviceaccount:*:kyverno-*,resource=selfsubjectaccessreviews"}, kyverno, true},
		{"values match the whole field", []string{"user=kyverno"}, kyverno, false},
		{"regexp characters are literal", []string{"user=system.serviceaccount.*"}, kyverno, false},
		{"any rule of several", []string{"verb=delete", "resource=selfsubjectaccessreviews"}, kyverno, true},
		{"rules separated by ;", []string{"verb=delete; resource=selfsubjectaccessreviews"}, kyverno, true},
		{"empty value matches an empty field", []string{"namespace=,verb=create"}, kyverno, true},
		{"spaces and key case are ignored", []string{" Resource = selfsubjectaccessreviews "}, kyverno, true},
		{"no rules", nil, kyverno, false},
	}
	for _, tt := range tests {
		rules, err := parseExcludeRules(tt.specs)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if got := rules.match(tt.rec); got != tt.want {
			t.Errorf("%s: match = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestParseExcludeRules_Errors(t *testing.T) {
	for _, spec := range []string{"username=x", "resource", "user=*", "user=*,namespace=**", "=x"} {
		if _, err := parseExcludeRules([]string{spec}); err == nil {
			t.Errorf("--exclude %q should be rejected", spec)
		}
	}
	_, err := parseExcludeRules([]string{"usr=x"})
	if err == nil || !strings.Contains(err.Error(), "category, name, namespace, resource, status, subresource, tenant, user, verb") {
		t.Errorf("the error should list the fields: %v", err)
	}
	if err := (&syncConfig{RetentionDays: 7, Concurrency: 3, Interval: time.Minute, Exclude: []string{"usr=x"}}).validate(); err == nil {
		t.Error("validate should reject invalid --exclude rules")
	}
}

func TestSyncer_ExcludeRules(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	now := at("2026-12-13T12:00:00")
	var data []json.RawMessage
	for i := 0; i < 10; i++ {
		ts := now.Add(-time.Duration(i+1) * time.Hour).Format("2006-01-02T15:04:05.000Z")
		user := "a"
		if i%2 == 0 {
			user = "system:serviceaccount:northstar-system:kyverno-cleanup-controller"
		}
		data = append(data, k8sAt(fmt.Sprintf("x%02d", i), ts, "tmlp", user))
	}
	srv, _ := rangeAPI(t, data)
	cfg := syncConfig{RetentionDays: 1, Overlap: 15 * time.Minute, Concurrency: 2, Interval: time.Minute,
		Exclude: []string{"user=*:kyverno-*,namespace=tmlp"}}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	s := quietSyncer(cfg, st, srv.Client())
	if err := s.runOnce(ctx, now); err != nil {
		t.Fatal(err)
	}
	stats, _ := st.stats(ctx)
	if snap := s.snapshot(); stats.Records != 5 || snap.Excluded != 5 || snap.Inserted != 5 {
		t.Errorf("stored %d, status %+v; want 5 stored and 5 excluded", stats.Records, snap)
	}
	// Excluded time still counts as synced: the next run doesn't read it again.
	if len(stats.Coverage) != 1 || !stats.Coverage[0].From.Equal(now.Add(-24*time.Hour)) {
		t.Errorf("coverage = %v", stats.Coverage)
	}
	if got, _ := st.setting(ctx, "exclude"); got != "user=*:kyverno-*,namespace=tmlp" {
		t.Errorf("saved exclude setting = %q", got)
	}

	// The dashboard shows the rules; without rules the setting is cleared.
	mux := newServeMux(serverOptions{DB: &dbHandlers{store: st, retentionDays: 1}})
	var status struct {
		Exclude string `json:"exclude"`
	}
	getJSON(t, mux, "/api/db/status", &status)
	if status.Exclude != "user=*:kyverno-*,namespace=tmlp" {
		t.Errorf("/api/db/status exclude = %q", status.Exclude)
	}
	s.cfg.rules = nil
	if err := s.runOnce(ctx, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.setting(ctx, "exclude"); got != "" {
		t.Errorf("exclude setting after removing the rules = %q, want empty", got)
	}
}

// Timestamps read from the database are UTC whatever the machine's time zone:
// the dashboard shows them as UTC.
func TestStore_TimesAreUTC(t *testing.T) {
	orig := time.Local
	time.Local = time.FixedZone("BRT", -3*3600)
	t.Cleanup(func() { time.Local = orig })
	st := testStore(t)
	ctx := context.Background()
	if _, err := st.insert(ctx, []json.RawMessage{k8sAt("u1", "2026-12-12T10:00:00.000Z", "tmlp", "a")}); err != nil {
		t.Fatal(err)
	}
	st.setCoverage(ctx, []interval{iv("2026-12-12T00:00:00", "2026-12-13T00:00:00")})
	stats, err := st.stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Earliest.Location() != time.UTC || stats.Coverage[0].From.Location() != time.UTC {
		t.Errorf("earliest %v, coverage %v: want UTC", stats.Earliest, stats.Coverage[0].From)
	}
	b, _ := json.Marshal(stats)
	if !strings.Contains(string(b), `"earliest":"2026-12-12T10:00:00Z"`) {
		t.Errorf("status JSON = %s", b)
	}
}
