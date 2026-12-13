// Package cmd implements the CLI commands for the auditlog tool.
package cmd

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// Version info set by main via SetVersionInfo.
var (
	appVersion = "dev"
	appCommit  = "unknown"
	appDate    = "unknown"
)

// SetVersionInfo is called by main to inject build-time values.
func SetVersionInfo(version, commit, date string) {
	appVersion = version
	appCommit = commit
	appDate = date
}

// config holds the global CLI configuration shared across all commands.
var config = struct {
	ServiceBindingFile string
	serviceBinding     serviceBinding
}{}

// newRootCmd creates and returns the root cobra command.
// It registers the --bindingFile flag and loads the service binding before any subcommand runs.
func newRootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:     "auditlog",
		Short:   "Access audit logs from SAP Audit Log Service v2",
		Version: appVersion,
		// Runtime errors (e.g. missing binding file) should not dump the help text.
		SilenceUsage: true,
		Long: `This CLI tool helps you to access
	audit logs from SAP Audit Log Service v2.
	You can use it to query and retrieve audit logs based on various criteria.`,
	}
	rootCmd.SetVersionTemplate(fmt.Sprintf("auditlog %s (commit: %s, built: %s)\n", appVersion, appCommit, appDate))
	rootCmd.PersistentFlags().StringVarP(&config.ServiceBindingFile, "bindingFile", "b", "./servicebinding.json", "Path to the service binding file")

	// Load the service binding file before executing any subcommand.
	rootCmd.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if cmd.Name() == "version" {
			return nil
		}
		return readServiceBinding()
	}

	rootCmd.AddCommand(newGetCmd())
	rootCmd.AddCommand(newServeCmd())
	return rootCmd
}

// Execute is the entry point called by main. It builds the command tree and runs the CLI.
func Execute() {
	err := newRootCmd().Execute()
	if err != nil {
		os.Exit(1)
	}
}

// readServiceBinding reads and parses the JSON service binding file into the global config.
func readServiceBinding() error {
	data, err := os.ReadFile(config.ServiceBindingFile)
	if err != nil {
		return err
	}

	if err := json.Unmarshal(data, &config.serviceBinding); err != nil {
		return err
	}
	return err
}
