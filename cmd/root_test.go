package cmd

import (
	"bytes"
	"strings"
	"testing"
)

func TestMissingBindingFile_DoesNotPrintUsage(t *testing.T) {
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"get", "-b", t.TempDir() + "/missing.json"})

	if err := root.Execute(); err == nil {
		t.Fatal("expected an error for a missing binding file, got nil")
	}

	output := out.String()
	if !strings.Contains(output, "no such file or directory") {
		t.Errorf("output should contain the error message, got %q", output)
	}
	if strings.Contains(output, "Usage:") {
		t.Errorf("output should not contain usage text, got %q", output)
	}
}

func TestUnknownFlag_StillPrintsError(t *testing.T) {
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"get", "--does-not-exist"})

	if err := root.Execute(); err == nil {
		t.Fatal("expected an error for an unknown flag, got nil")
	}
	if !strings.Contains(out.String(), "unknown flag") {
		t.Errorf("output should mention the unknown flag, got %q", out.String())
	}
}
