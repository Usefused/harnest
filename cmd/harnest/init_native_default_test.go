// Tests that `harnest init` defaults directly to the native Go Harnest loop engine (zero-code or --lang go).
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInitDefaultsToNativeLoopAndSupportsGo verifies `harnest init` creates zero-code loop agents by default.
func TestInitDefaultsToNativeLoopAndSupportsGo(t *testing.T) {
	for _, flags := range [][]string{nil, {"--minimal"}, {"--example"}, {"--framework", "harnest"}} {
		project := filepath.Join(t.TempDir(), "loop-agent")
		args := append([]string{"init", project}, flags...)
		stdout, _, err := executeForTest(t, defaultSystem(), args...)
		if err != nil {
			t.Fatalf("init %v failed: %v", flags, err)
		}
		assertContainsAll(t, "loop init output", stdout, []string{"Initialized native agent loop-agent"})
		assertRequiredFilesExist(t, project, []string{"config.yaml", "instructions.md", "agent-card.yaml"})
		assertForbiddenFilesAbsent(t, project, []string{"agent.yaml", "agent.py", "pyproject.toml", "agent.go"})
		cfg := string(mustReadTestFile(t, filepath.Join(project, "config.yaml")))
		if !containsLine(cfg, "name: harnest") || containsLine(cfg, "entrypoint:") {
			t.Fatalf("init %v: config.yaml must set name: harnest and omit entrypoint, got:\n%s", flags, cfg)
		}
	}
}

// TestInitNativeLangGoScaffoldsAgentGoAndOfflineSDK verifies `harnest init --lang go` creates agent.go, go.mod, and .harnest/sdk/go.
func TestInitNativeLangGoScaffoldsAgentGoAndOfflineSDK(t *testing.T) {
	for _, flags := range [][]string{
		{"--lang", "go"},
		{"--lang", "go", "--minimal"},
		{"--lang", "go", "--example"},
		{"--framework", "harnest", "--lang", "go"},
	} {
		project := filepath.Join(t.TempDir(), "go-starter")
		args := append([]string{"init", project}, flags...)
		stdout, _, err := executeForTest(t, defaultSystem(), args...)
		if err != nil {
			t.Fatalf("init %v failed: %v", flags, err)
		}
		assertContainsAll(t, "go init output", stdout, []string{"Initialized native agent go-starter"})
		assertRequiredFilesExist(t, project, []string{
			"config.yaml", "agent.go", "go.mod", "instructions.md", "agent-card.yaml",
			".harnest/sdk/go/go.mod", ".harnest/sdk/go/harnest/agent.go",
		})
		assertForbiddenFilesAbsent(t, project, []string{"agent.yaml", "agent.py", "pyproject.toml"})
		cfg := string(mustReadTestFile(t, filepath.Join(project, "config.yaml")))
		if !containsLine(cfg, "name: harnest") || !containsLine(cfg, "entrypoint: agent:RootAgent") {
			t.Fatalf("init %v: expected name: harnest and entrypoint: agent:RootAgent in config.yaml, got:\n%s", flags, cfg)
		}
	}
}

// TestInitRejectsLegacyPythonFrameworks verifies removed Python framework names fail with clear guidance.
func TestInitRejectsLegacyPythonFrameworks(t *testing.T) {
	for _, name := range []string{"adk", "langgraph", "crewai"} {
		project := filepath.Join(t.TempDir(), "bad-fw")
		_, _, err := executeForTest(t, defaultSystem(), "init", project, "--framework", name)
		if err == nil || !strings.Contains(err.Error(), "unsupported framework") {
			t.Fatalf("expected unsupported framework error for %q, got %v", name, err)
		}
	}
}

// TestLoopCompileRejectsAgentPy verifies loop bundles reject Python-authored agent.py with a clear error message.
func TestLoopCompileRejectsAgentPy(t *testing.T) {
	project := filepath.Join(t.TempDir(), "loop-with-agent-py")
	if _, _, err := executeForTest(t, defaultSystem(), "init", project, "--minimal"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "agent.py"), []byte("root_agent = object()\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := executeForTest(t, defaultSystem(), "compile", project, "--output", filepath.Join(t.TempDir(), "out"))
	if err == nil || !strings.Contains(err.Error(), "does not support agent.py") {
		t.Fatalf("expected clear agent.py rejection error, got %v", err)
	}
}

// assertRequiredFilesExist checks that every relative file path exists inside project.
func assertRequiredFilesExist(t *testing.T, project string, paths []string) {
	t.Helper()
	for _, rel := range paths {
		if _, err := os.Stat(filepath.Join(project, rel)); err != nil {
			t.Fatalf("expected %s in %s: %v", rel, project, err)
		}
	}
}

// assertForbiddenFilesAbsent checks that none of the relative file paths exist inside project.
func assertForbiddenFilesAbsent(t *testing.T, project string, paths []string) {
	t.Helper()
	for _, rel := range paths {
		if _, err := os.Stat(filepath.Join(project, rel)); err == nil {
			t.Fatalf("unexpected %s in %s", rel, project)
		}
	}
}

// containsLine reports whether any line of text, ignoring leading spaces, starts with prefix.
func containsLine(text, prefix string) bool {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}
