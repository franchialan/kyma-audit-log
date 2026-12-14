package cmd

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// excludeFields are the record fields an --exclude rule can match.
var excludeFields = map[string]func(recordFields) string{
	"user":        func(f recordFields) string { return f.Username },
	"namespace":   func(f recordFields) string { return f.Namespace },
	"verb":        func(f recordFields) string { return f.Verb },
	"resource":    func(f recordFields) string { return f.Resource },
	"subresource": func(f recordFields) string { return f.Subresource },
	"name":        func(f recordFields) string { return f.ObjectName },
	"category":    func(f recordFields) string { return f.Category },
	"tenant":      func(f recordFields) string { return f.Tenant },
	"status":      func(f recordFields) string { return f.Status },
}

// excludeRule matches records whose fields all match its conditions.
type excludeRule struct {
	text  string
	conds []excludeCond
}

type excludeCond struct {
	field   func(recordFields) string
	pattern *regexp.Regexp
}

// excludeRules drops a record matching any rule.
type excludeRules []excludeRule

// parseExcludeRules parses rules like "user=system:serviceaccount:*,resource=selfsubjectaccessreviews".
// Conditions in a rule are joined by commas and must all match; values match the
// whole field, * matches any text, and an empty value matches an empty field
// (namespace= for cluster-wide calls). A rule may be given per --exclude flag or
// several separated by semicolons (as in $AUDITLOG_EXCLUDE).
func parseExcludeRules(specs []string) (excludeRules, error) {
	var rules excludeRules
	for _, spec := range specs {
		for _, text := range strings.Split(spec, ";") {
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			rule := excludeRule{text: text}
			matchesAll := true
			for _, cond := range strings.Split(text, ",") {
				key, value, ok := strings.Cut(strings.TrimSpace(cond), "=")
				key = strings.ToLower(strings.TrimSpace(key))
				field := excludeFields[key]
				if !ok || field == nil {
					return nil, fmt.Errorf("invalid --exclude condition %q in %q: use field=value with a field among %s",
						cond, text, strings.Join(excludeFieldNames(), ", "))
				}
				value = strings.TrimSpace(value) // an empty value matches an empty field
				if strings.Trim(value, "*") != "" || value == "" {
					matchesAll = false
				}
				pattern := "^" + strings.ReplaceAll(regexp.QuoteMeta(value), `\*`, ".*") + "$"
				rule.conds = append(rule.conds, excludeCond{field: field, pattern: regexp.MustCompile(pattern)})
			}
			if matchesAll {
				return nil, fmt.Errorf("--exclude %q would drop every record", text)
			}
			rules = append(rules, rule)
		}
	}
	return rules, nil
}

func excludeFieldNames() []string {
	names := make([]string, 0, len(excludeFields))
	for k := range excludeFields {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func (rules excludeRules) match(f recordFields) bool {
	for _, rule := range rules {
		all := true
		for _, c := range rule.conds {
			if !c.pattern.MatchString(c.field(f)) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// String lists the rules as given, for logs and the dashboard.
func (rules excludeRules) String() string {
	texts := make([]string, len(rules))
	for i, r := range rules {
		texts[i] = r.text
	}
	return strings.Join(texts, "; ")
}
