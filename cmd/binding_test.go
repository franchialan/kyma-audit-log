package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// isolateBindingLookup runs the test in an empty directory with an empty HOME
// and no binding-related environment variables. It returns the HOME path.
func isolateBindingLookup(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv(bindingEnvVar, "")
	t.Chdir(t.TempDir())
	orig := config.ServiceBindingFile
	t.Cleanup(func() { config.ServiceBindingFile = orig })
	return home
}

func writeBinding(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"url":"https://example.test","tokenUrl":"https://auth.example.test","clientId":"id","clientSecret":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResolveBindingFile(t *testing.T) {
	t.Run("explicit flag wins, even if the file is missing", func(t *testing.T) {
		home := isolateBindingLookup(t)
		writeBinding(t, filepath.Join(home, ".config", "auditlog", "servicebinding.json"))
		t.Setenv(bindingEnvVar, "/from/env.json")

		got, err := resolveBindingFile("/from/flag.json", true)
		if err != nil || got != "/from/flag.json" {
			t.Fatalf("got (%q, %v), want /from/flag.json", got, err)
		}
	})

	t.Run("environment variable is next", func(t *testing.T) {
		isolateBindingLookup(t)
		writeBinding(t, "servicebinding.json")
		t.Setenv(bindingEnvVar, "/from/env.json")

		got, err := resolveBindingFile("", false)
		if err != nil || got != "/from/env.json" {
			t.Fatalf("got (%q, %v), want /from/env.json", got, err)
		}
	})

	t.Run("current directory before the user config", func(t *testing.T) {
		home := isolateBindingLookup(t)
		writeBinding(t, "servicebinding.json")
		writeBinding(t, filepath.Join(home, ".config", "auditlog", "servicebinding.json"))

		got, err := resolveBindingFile("", false)
		if err != nil || got != "servicebinding.json" {
			t.Fatalf("got (%q, %v), want servicebinding.json", got, err)
		}
	})

	t.Run("falls back to ~/.config/auditlog", func(t *testing.T) {
		home := isolateBindingLookup(t)
		want := filepath.Join(home, ".config", "auditlog", "servicebinding.json")
		writeBinding(t, want)

		got, err := resolveBindingFile("", false)
		if err != nil || got != want {
			t.Fatalf("got (%q, %v), want %q", got, err, want)
		}
	})

	t.Run("respects XDG_CONFIG_HOME", func(t *testing.T) {
		isolateBindingLookup(t)
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		want := filepath.Join(xdg, "auditlog", "servicebinding.json")
		writeBinding(t, want)

		got, err := resolveBindingFile("", false)
		if err != nil || got != want {
			t.Fatalf("got (%q, %v), want %q", got, err, want)
		}
	})

	t.Run("ignores a directory named servicebinding.json", func(t *testing.T) {
		home := isolateBindingLookup(t)
		if err := os.Mkdir("servicebinding.json", 0o700); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(home, ".config", "auditlog", "servicebinding.json")
		writeBinding(t, want)

		got, err := resolveBindingFile("", false)
		if err != nil || got != want {
			t.Fatalf("got (%q, %v), want %q", got, err, want)
		}
	})

	t.Run("nothing found lists every location tried", func(t *testing.T) {
		home := isolateBindingLookup(t)

		_, err := resolveBindingFile("", false)
		if err == nil {
			t.Fatal("expected an error when no binding file exists")
		}
		for _, want := range []string{"servicebinding.json", filepath.Join(home, ".config", "auditlog", "servicebinding.json"), "-b /path/to/servicebinding.json"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q should mention %q", err, want)
			}
		}
	})
}

func TestReadServiceBinding_InvalidJSONNamesTheFile(t *testing.T) {
	isolateBindingLookup(t)
	if err := os.WriteFile("servicebinding.json", []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := readServiceBinding(false)
	if err == nil || !strings.Contains(err.Error(), "parsing service binding file servicebinding.json") {
		t.Fatalf("error = %v, want it to name the file being parsed", err)
	}
}

func TestGet_UsesUserConfigWithoutFlag(t *testing.T) {
	home := isolateBindingLookup(t)
	writeBinding(t, filepath.Join(home, ".config", "auditlog", "servicebinding.json"))

	root := newRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	// An out-of-range date stops the command right after the binding is loaded,
	// so no network call is made.
	root.SetArgs([]string{"get", "--time-from", "2000-01-01T00:00:00"})

	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "retention limit") {
		t.Fatalf("error = %v, want the binding to load and the range check to fail", err)
	}
	if want := filepath.Join(home, ".config", "auditlog", "servicebinding.json"); config.ServiceBindingFile != want {
		t.Errorf("binding file = %q, want %q", config.ServiceBindingFile, want)
	}
}

func TestGet_NoBindingAnywhere(t *testing.T) {
	isolateBindingLookup(t)

	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"get"})

	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "no service binding file found") {
		t.Fatalf("error = %v, want a clear 'no service binding file found' error", err)
	}
	if strings.Contains(out.String(), "Usage:") {
		t.Errorf("should not print usage, got %q", out.String())
	}
}
