// Core CLI tests and shared executeForTest/assertContainsAll helpers for cmd/harnest.
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// executeForTest runs the root CLI command with captured stdout and stderr.
func executeForTest(t *testing.T, sys system, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	command := newRootCommand(sys, "0.5.0")
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), stderr.String(), err
}

// assertContainsAll fails unless text contains every expected substring.
func assertContainsAll(t *testing.T, label, text string, expected []string) {
	t.Helper()
	for _, want := range expected {
		if !strings.Contains(text, want) {
			t.Fatalf("%s missing %q in:\n%s", label, want, text)
		}
	}
}

// TestRootCommandRegistersNativeSubcommands confirms the pure-Go CLI exposes expected commands and omits Python-only ones.
func TestRootCommandRegistersNativeSubcommands(t *testing.T) {
	root := newRootCommand(defaultSystem(), "0.5.0")
	present := map[string]bool{}
	for _, sub := range root.Commands() {
		present[sub.Name()] = true
	}
	for _, want := range []string{"init", "sidecar", "sdk", "add", "mcp", "units", "compile", "test", "run", "serve", "studio", "doctor", "skills", "agent-plugins", "extensions", "pack"} {
		if !present[want] {
			t.Fatalf("missing expected subcommand %q", want)
		}
	}
	for _, removed := range []string{"wrap", "runtime", "env", "mode", "upgrade", "template"} {
		if present[removed] {
			t.Fatalf("removed subcommand %q is still registered", removed)
		}
	}
}

// TestInitCreatesStandardLoopFolders verifies guided init writes standard folders without Python manifests.
func TestInitCreatesStandardLoopFolders(t *testing.T) {
	project := filepath.Join(t.TempDir(), "support-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", project); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	for _, dir := range append([]string{"lib", "models", "tests/unit", "tests/smoke"}, managedResourceDirectories...) {
		info, err := os.Stat(filepath.Join(project, filepath.FromSlash(dir)))
		if err != nil || !info.IsDir() {
			t.Fatalf("expected directory %s in %s", dir, project)
		}
	}
	if _, err := os.Stat(filepath.Join(project, "pyproject.toml")); err == nil {
		t.Fatal("unexpected pyproject.toml in native loop scaffold")
	}
}

// TestServeValidateReloadConstraints verifies --reload rejects remote binds and --output.
func TestServeValidateReloadConstraints(t *testing.T) {
	if err := (serveOptions{reload: true, host: "127.0.0.1", output: "dist"}).validate(); err == nil {
		t.Fatal("expected --reload + --output to fail")
	}
	if err := (serveOptions{reload: true, host: "0.0.0.0"}).validate(); err == nil {
		t.Fatal("expected --reload on non-loopback host to fail")
	}
	if err := (serveOptions{reload: true, host: "127.0.0.1"}).validate(); err != nil {
		t.Fatalf("expected valid loopback --reload config, got %v", err)
	}
}
