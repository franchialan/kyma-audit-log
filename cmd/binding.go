package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// bindingEnvVar overrides the binding file location (also used by docker-compose.yml).
const bindingEnvVar = "AUDITLOG_BINDING"

// localBindingFile is looked up in the current directory.
const localBindingFile = "servicebinding.json"

// userBindingFile is the per-user binding file: $XDG_CONFIG_HOME/auditlog/servicebinding.json,
// or ~/.config/auditlog/servicebinding.json when XDG_CONFIG_HOME is unset.
func userBindingFile() string {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "auditlog", localBindingFile)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "auditlog", localBindingFile)
}

// resolveBindingFile picks the binding file, in order: the -b flag when given,
// $AUDITLOG_BINDING, ./servicebinding.json, then the per-user config file.
func resolveBindingFile(flagValue string, flagSet bool) (string, error) {
	if flagSet {
		return flagValue, nil
	}
	if env := os.Getenv(bindingEnvVar); env != "" {
		return env, nil
	}
	candidates := []string{localBindingFile}
	if user := userBindingFile(); user != "" {
		candidates = append(candidates, user)
	}
	for _, path := range candidates {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path, nil
		}
	}
	return "", fmt.Errorf("no service binding file found (looked for %s); create one from servicebinding.example.json or pass -b /path/to/servicebinding.json",
		strings.Join(candidates, " and "))
}

// readServiceBinding resolves, reads, and parses the binding file into the global config.
func readServiceBinding(flagSet bool) error {
	path, err := resolveBindingFile(config.ServiceBindingFile, flagSet)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("service binding file %s: %w", path, err)
		}
		return fmt.Errorf("reading service binding file %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &config.serviceBinding); err != nil {
		return fmt.Errorf("parsing service binding file %s: %w", path, err)
	}
	config.ServiceBindingFile = path
	return nil
}
