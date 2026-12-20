// Tests that `harnest init` defaults to the v0.5.1 Python framework (adk) and
// that the Go harnest-loop engine (beta) is strictly opt-in via --framework harnest.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInitDefaultsToPythonADKAndLoopIsOptIn verifies `harnest init` (no --framework) creates
// the v0.5.1 Python ADK scaffold, while --framework harnest writes explicit spec.framework.name: harnest.
func TestInitDefaultsToPythonADKAndLoopIsOptIn(t *testing.T) {
	defaultProject := filepath.Join(t.TempDir(), "default-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", defaultProject); err != nil {
		t.Fatalf("default init failed: %v", err)
	}
	assertRequiredFilesExist(t, defaultProject, []string{"config.yaml", "agent.py", "pyproject.toml", "instructions.md", "agent-card.yaml"})
	assertForbiddenFilesAbsent(t, defaultProject, []string{"agent.go", "go.mod"})
	defaultCfg := string(mustReadTestFile(t, filepath.Join(defaultProject, "config.yaml")))
	// Default init must select the v0.5.1 Python framework (adk).
	if !containsLine(defaultCfg, "name: adk") {
		t.Fatalf("default init config.yaml must select name: adk, got:\n%s", defaultCfg)
	}

	for _, flags := range [][]string{{"--framework", "harnest"}, {"--framework", "harnest", "--minimal"}, {"--framework", "harnest", "--example"}} {
		project := filepath.Join(t.TempDir(), "loop-agent")
		args := append([]string{"init", project}, flags...)
		stdout, _, err := executeForTest(t, defaultSystem(), args...)
		// Every loop scaffold profile must succeed with explicit --framework harnest.
		if err != nil {
			t.Fatalf("init %v failed: %v", flags, err)
		}
		assertContainsAll(t, "loop init output", stdout, []string{"Initialized native agent loop-agent"})
		assertRequiredFilesExist(t, project, []string{"config.yaml", "instructions.md", "agent-card.yaml"})
		assertForbiddenFilesAbsent(t, project, []string{"agent.yaml", "agent.py", "pyproject.toml", "agent.go"})
		cfg := string(mustReadTestFile(t, filepath.Join(project, "config.yaml")))
		// Explicit loop selection must be persisted in config.yaml so omitted framework stays Python.
		if !containsLine(cfg, "name: harnest") || containsLine(cfg, "entrypoint:") {
			t.Fatalf("init %v: loop config.yaml must set name: harnest and omit entrypoint, got:\n%s", flags, cfg)
		}
	}
}

// TestInitNativeLangGoScaffoldsAgentGoAndOfflineSDK verifies `harnest init --framework harnest --lang go` creates agent.go, go.mod, and offline .harnest/sdk/go.
func TestInitNativeLangGoScaffoldsAgentGoAndOfflineSDK(t *testing.T) {
	for _, flags := range [][]string{
		{"--framework", "harnest", "--lang", "go"},
		{"--framework", "harnest", "--lang", "go", "--minimal"},
		{"--framework", "harnest", "--lang", "go", "--example"},
	} {
		project := filepath.Join(t.TempDir(), "go-starter")
		args := append([]string{"init", project}, flags...)
		stdout, _, err := executeForTest(t, defaultSystem(), args...)
		// Every Go scaffold profile must succeed offline.
		if err != nil {
			t.Fatalf("init %v failed: %v", flags, err)
		}
		assertContainsAll(t, "go init output", stdout, []string{"Initialized native agent go-starter"})
		assertRequiredFilesExist(t, project, []string{
			"config.yaml",
			"agent.go",
			"go.mod",
			"instructions.md",
			"agent-card.yaml",
			".harnest/sdk/go/go.mod",
			".harnest/sdk/go/harnest/agent.go",
		})
		assertForbiddenFilesAbsent(t, project, []string{"agent.yaml", "agent.py", "pyproject.toml"})
		cfg := string(mustReadTestFile(t, filepath.Join(project, "config.yaml")))
		// Programmable Go projects declare both explicit loop framework and spec.entrypoint: agent:RootAgent.
		if !containsLine(cfg, "name: harnest") || !containsLine(cfg, "entrypoint: agent:RootAgent") {
			t.Fatalf("init %v: expected name: harnest and entrypoint: agent:RootAgent in config.yaml, got:\n%s", flags, cfg)
		}
	}
}

// TestInitRejectsLangGoWithoutHarnestFramework verifies `--lang go` fails fast unless `--framework harnest` is selected.
func TestInitRejectsLangGoWithoutHarnestFramework(t *testing.T) {
	for _, args := range [][]string{
		{"--lang", "go"},
		{"--framework", "adk", "--lang", "go"},
		{"--framework", "langgraph", "--lang", "go"},
	} {
		project := filepath.Join(t.TempDir(), "bad-go")
		cmdArgs := append([]string{"init", project}, args...)
		_, _, err := executeForTest(t, defaultSystem(), cmdArgs...)
		// Reject `--lang go` on default and explicit Python frameworks.
		if err == nil {
			t.Fatalf("expected init %v to fail", args)
		}
	}
}

// TestInitNativeRejectsAdvancedMode verifies --framework harnest --mode advanced points users at Python frameworks.
func TestInitNativeRejectsAdvancedMode(t *testing.T) {
	project := filepath.Join(t.TempDir(), "advanced-agent")
	_, _, err := executeForTest(t, defaultSystem(), "init", project, "--framework", "harnest", "--mode", "advanced")
	// Advanced mode only exists for hand-written Python framework code.
	if err == nil {
		t.Fatal("expected --framework harnest --mode advanced to be rejected")
	}
}

// TestLoopCompileRejectsAgentPy verifies loop bundles reject Python-authored agent.py with a clear error message.
func TestLoopCompileRejectsAgentPy(t *testing.T) {
	project := filepath.Join(t.TempDir(), "loop-with-agent-py")
	if _, _, err := executeForTest(t, defaultSystem(), "init", project, "--framework", "harnest", "--minimal"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "agent.py"), []byte("root_agent = object()\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := executeForTest(t, defaultSystem(), "compile", project, "--output", filepath.Join(t.TempDir(), "out"))
	// Both bundle loading and IR compilation must explain that agent.py is unsupported on the loop engine.
	if err == nil || !strings.Contains(err.Error(), "does not support agent.py") {
		t.Fatalf("expected clear agent.py rejection error, got %v", err)
	}
}

// assertRequiredFilesExist checks that every relative file path exists inside project.
func assertRequiredFilesExist(t *testing.T, project string, paths []string) {
	t.Helper()
	for _, rel := range paths {
		// Fail with the missing relative path when any expected file is absent.
		if _, err := os.Stat(filepath.Join(project, rel)); err != nil {
			t.Fatalf("expected %s in %s: %v", rel, project, err)
		}
	}
}

// assertForbiddenFilesAbsent checks that none of the relative file paths exist inside project.
func assertForbiddenFilesAbsent(t *testing.T, project string, paths []string) {
	t.Helper()
	for _, rel := range paths {
		// Fail immediately if a forbidden file was written into project.
		if _, err := os.Stat(filepath.Join(project, rel)); err == nil {
			t.Fatalf("unexpected %s in %s", rel, project)
		}
	}
}

// containsLine reports whether any line of text, ignoring leading spaces, starts with prefix.
func containsLine(text, prefix string) bool {
	for _, line := range splitLines(text) {
		trimmed := trimLeadingSpaces(line)
		// Match YAML keys at any indentation level.
		if len(trimmed) >= len(prefix) && trimmed[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

// splitLines splits text on newlines without allocating regexp machinery.
func splitLines(text string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(text); i++ {
		// Cut a line at each newline byte.
		if text[i] == '\n' {
			lines = append(lines, text[start:i])
			start = i + 1
		}
	}
	return append(lines, text[start:])
}

// trimLeadingSpaces drops leading spaces and tabs so indented YAML keys compare equal.
func trimLeadingSpaces(line string) string {
	i := 0
	// Advance past indentation characters only.
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	return line[i:]
}
