// Package main is the entry point for the auditlog CLI tool.
package main

import "github.com/franchialan/kyma-audit-log/cmd"

// Set via -ldflags at build time.
var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	cmd.SetVersionInfo(version, commit, date)
	cmd.Execute()
}
