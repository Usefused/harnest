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
	for _, want := range []string{"init", "upgrade", "sidecar", "sdk", "add", "mcp", "units", "compile", "test", "run", "serve", "studio", "doctor", "skills", "agent-plugins", "extensions"} {
		if !present[want] {
			t.Fatalf("missing expected subcommand %q", want)
		}
	}
	for _, removed := range []string{"wrap", "runtime", "env", "mode", "template"} {
		if present[removed] {
			t.Fatalf("removed subcommand %q is still registered", removed)
		}
	}
}

// assertStarterDirsExist verifies that every relative path in dirs exists as a directory under project.
func assertStarterDirsExist(t *testing.T, project string, dirs []string) {
	t.Helper()
	for _, dir := range dirs {
		info, err := os.Stat(filepath.Join(project, filepath.FromSlash(dir)))
		// Require every expected starter folder to exist as a directory.
		if err != nil || !info.IsDir() {
			t.Fatalf("expected directory %s in %s", dir, project)
		}
	}
}

// assertStarterPathsAbsent verifies that none of the relative paths exist under project.
func assertStarterPathsAbsent(t *testing.T, project string, relPaths []string) {
	t.Helper()
	for _, rel := range relPaths {
		// Ensure non-default directories or files are omitted unless requested.
		if _, err := os.Stat(filepath.Join(project, filepath.FromSlash(rel))); err == nil {
			t.Fatalf("unexpected path %s in %s", rel, project)
		}
	}
}

// TestInitCreatesStandardLoopFolders verifies default init creates essential folders while --full creates every standard folder.
func TestInitCreatesStandardLoopFolders(t *testing.T) {
	project := filepath.Join(t.TempDir(), "support-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", project); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	assertStarterDirsExist(t, project, defaultStarterDirectories)
	assertStarterPathsAbsent(t, project, []string{
		"lib", "models", "tasks", "cron", "subagents", "extensions",
		"agent-plugins", "sandbox", "skills", "tests/unit", "tests/smoke", "pyproject.toml",
	})

	fullProject := filepath.Join(t.TempDir(), "full-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", fullProject, "--full"); err != nil {
		t.Fatalf("init --full failed: %v", err)
	}
	assertStarterDirsExist(t, fullProject, allStarterDirectories())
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

// TestSidecarHiddenFromHelpWhileExecutable verifies `sidecar` is omitted from user-facing --help yet remains registered and callable.
func TestSidecarHiddenFromHelpWhileExecutable(t *testing.T) {
	stdout, _, err := executeForTest(t, defaultSystem(), "--help")
	// Fail if root help fails to render cleanly.
	if err != nil {
		t.Fatalf("--help failed: %v", err)
	}
	// Omit internal `sidecar` and removed `wrap` from user-facing help output while keeping `sdk` visible.
	if strings.Contains(stdout, "  sidecar ") || strings.Contains(stdout, "  wrap ") {
		t.Fatalf("expected sidecar and wrap to be absent from --help:\n%s", stdout)
	}
	if !strings.Contains(stdout, "  sdk ") {
		t.Fatalf("expected sdk to remain visible in --help:\n%s", stdout)
	}
	// Confirm `sidecar` stays registered with Hidden=true so Python and Node SDKs can still spawn it directly.
	root := newRootCommand(defaultSystem(), "0.6.0")
	sidecarCmd, _, findErr := root.Find([]string{"sidecar"})
	if findErr != nil || sidecarCmd == nil || sidecarCmd.Name() != "sidecar" || !sidecarCmd.Hidden {
		t.Fatalf("expected hidden sidecar subcommand to remain registered, got cmd=%v err=%v", sidecarCmd, findErr)
	}
}
