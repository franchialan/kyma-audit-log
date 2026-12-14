package cmd

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// noNamespace selects records without a namespace (cluster-scoped Kubernetes calls
// such as node status updates, and non-Kubernetes events). "-" can't be a real
// namespace name, which must start with a letter or digit.
const noNamespace = "-"

var namespaceInURI = regexp.MustCompile(`/namespaces/([^/?]+)`)

// recordNamespace returns the Kubernetes namespace of an audit log record, or "".
// It reads objectRef.Namespace from the message and falls back to the request URI
// (/api/v1/namespaces/<namespace>/...). Both are JSON encoded inside strings.
func recordNamespace(raw json.RawMessage) string {
	var rec struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &rec) != nil || rec.Message == "" {
		return ""
	}
	return messageNamespace(rec.Message)
}

// messageNamespace extracts the namespace from a record's message field.
func messageNamespace(message string) string {
	var msg struct {
		Object struct {
			ID struct {
				ObjectRef  string `json:"objectRef"`
				RequestURI string `json:"requestURI"`
			} `json:"id"`
		} `json:"object"`
	}
	if json.Unmarshal([]byte(message), &msg) != nil {
		return ""
	}
	if ref := msg.Object.ID.ObjectRef; ref != "" {
		var objectRef struct {
			Namespace string `json:"Namespace"`
		}
		if json.Unmarshal([]byte(ref), &objectRef) == nil && objectRef.Namespace != "" {
			return objectRef.Namespace
		}
	}
	if m := namespaceInURI.FindStringSubmatch(msg.Object.ID.RequestURI); m != nil {
		return m[1]
	}
	return ""
}

// namespaceFilter keeps records whose namespace is in the set; an empty filter keeps all.
type namespaceFilter map[string]bool

// newNamespaceFilter accepts repeated and comma-separated values; "-" selects
// records without a namespace.
func newNamespaceFilter(values []string) namespaceFilter {
	f := namespaceFilter{}
	for _, v := range values {
		for _, ns := range strings.Split(v, ",") {
			if ns = strings.TrimSpace(ns); ns != "" {
				f[ns] = true
			}
		}
	}
	return f
}

func (f namespaceFilter) active() bool { return len(f) > 0 }

func (f namespaceFilter) matches(namespace string) bool {
	if !f.active() {
		return true
	}
	if namespace == "" {
		return f[noNamespace]
	}
	return f[namespace]
}

// String lists the selected namespaces, for messages.
func (f namespaceFilter) String() string {
	names := make([]string, 0, len(f))
	for ns := range f {
		if ns == noNamespace {
			ns = "(no namespace)"
		}
		names = append(names, ns)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// namespaceCounts counts records per namespace ("" = no namespace).
type namespaceCounts map[string]int

// summary lists namespaces by record count, most frequent first, for messages.
func (c namespaceCounts) summary(max int) string {
	type entry struct {
		name  string
		count int
		none  bool
	}
	entries := make([]entry, 0, len(c))
	for ns, n := range c {
		if ns == "" {
			entries = append(entries, entry{"(no namespace: " + noNamespace + ")", n, true})
			continue
		}
		entries = append(entries, entry{ns, n, false})
	}
	// Real namespaces first, by record count; records without a namespace last.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].none != entries[j].none {
			return !entries[i].none
		}
		if entries[i].count != entries[j].count {
			return entries[i].count > entries[j].count
		}
		return entries[i].name < entries[j].name
	})
	parts := []string{}
	for i, e := range entries {
		if i == max {
			parts = append(parts, "…")
			break
		}
		parts = append(parts, e.name+" "+strconv.Itoa(e.count))
	}
	return strings.Join(parts, ", ")
}
