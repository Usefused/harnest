// Tests framework pin validation, installation and managed dependency changes.
package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFrameworkPinRequirement(t *testing.T) {
	pin := []byte("apiVersion: harnest.dev/v1alpha1\nkind: ProjectLock\nprojectSchema: 6\nframework:\n  name: langgraph\n  distribution: langgraph\n  version: 1.2.11\n")
	requirement, err := parseFrameworkRequirement(pin, "langgraph")
	if err != nil || requirement != "langgraph==1.2.11" {
		t.Fatalf("pin: %q %v", requirement, err)
	}
	requirement, err = parseFrameworkRequirement(pin, "adk")
	if err != nil || requirement != "" {
		t.Fatalf("switch: %q %v", requirement, err)
	}
	for _, bad := range []string{
		"framework: {name: langgraph, distribution: other, version: 1.2.11}",
		"framework: {name: langgraph, distribution: langgraph, version: '--index-url=other'}",
		"framework: {name: Unknown, distribution: unknown, version: 1.0}",
		"framework: {name: crewai, distribution: '--index-url=other', version: 1.0}",
	} {
		if _, err := parseFrameworkRequirement([]byte(bad), "langgraph"); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	// A plugin's distribution comes from its adapter, so Go accepts any
	// well-formed one; Python checked it against the adapter when it wrote the lock.
	plugin := []byte("framework: {name: crewai, distribution: crewai, version: 0.9.1}")
	requirement, err = parseFrameworkRequirement(plugin, "crewai")
	if err != nil || requirement != "crewai==0.9.1" {
		t.Fatalf("plugin pin: %q %v", requirement, err)
	}
}

func TestEnvironmentSyncAppliesFrameworkPinAndRecordsInstalledVersion(t *testing.T) {
	root := t.TempDir()
	agent := filepath.Join(root, "pinned-agent")
	if err := createScaffold(agent, "pinned-agent"); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(agent, "harnest.lock")
	mustWriteEnvironmentFixture(t, lockPath, string(mustReadTestFile(t, lockPath))+"framework:\n  name: adk\n  distribution: google-adk\n  version: 2.8.0\n")
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)
	sys := environmentTestSystem(t, root)
	mustSyncAgentEnvironment(t, sys, agent)
	if !strings.Contains(string(mustReadTestFile(t, calls)), "google-adk==2.8.0") {
		t.Fatal("runtime resolution input omitted the committed framework pin")
	}
	if err := os.Remove(filepath.Join(agent, ".harnest", environmentStateFile)); err != nil {
		t.Fatal(err)
	}
	mustWriteEnvironmentFixture(t, calls, "")
	mustSyncAgentEnvironment(t, sys, agent, "--frozen")
	assertContainsAll(t, "framework sync process calls", string(mustReadTestFile(t, calls)), []string{
		"pip sync --python",
		"pip check --python",
		"-m harnest.project_lock",
		"adk --frozen",
	})
	if strings.Contains(string(mustReadTestFile(t, calls)), "pip compile") {
		t.Fatal("frozen sync unexpectedly resolved dependencies")
	}
}

func TestFrameworkRequirementsAreReleaseOwned(t *testing.T) {
	tests := map[string]string{
		"adk": "google-adk>=2.8,<3\n",
		"langgraph": "langgraph>=1.2,<2\n" +
			"langchain>=1.3,<2\n" +
			"langchain-litellm>=0.7,<1\n",
	}
	for framework, expected := range tests {
		framework := framework
		expected := expected
		t.Run(framework, func(t *testing.T) {
			requirements, err := frameworkRequirements(framework)
			if err != nil {
				t.Fatal(err)
			}
			if requirements != expected {
				t.Fatalf("requirements = %q, want %q", requirements, expected)
			}
		})
	}
}

func TestScaffoldKeepsFrameworkRequirementsCompilerOwned(t *testing.T) {
	for _, framework := range []string{"adk", "langgraph"} {
		framework := framework
		t.Run(framework, func(t *testing.T) {
			directory := filepath.Join(t.TempDir(), framework+"-agent")
			if err := createScaffoldForFramework(directory, framework+"-agent", framework); err != nil {
				t.Fatal(err)
			}
			contents, err := os.ReadFile(filepath.Join(directory, "pyproject.toml"))
			if err != nil {
				t.Fatal(err)
			}
			expected, err := frameworkRequirements(framework)
			if err != nil {
				t.Fatal(err)
			}
			for _, requirement := range strings.Fields(expected) {
				if strings.Contains(string(contents), requirement) {
					t.Fatalf("generated pyproject exposes compiler-owned %q:\n%s", requirement, contents)
				}
			}
			assertContainsAll(t, "generated pyproject", string(contents), []string{
				`name = "` + framework + `-agent"`,
				`requires-python = ">=3.14,<3.15"`,
				`dependencies = []`,
				`[tool.uv]`,
				`package = false`,
			})
		})
	}
}

func TestUnknownFrameworkHasNoCompatibilityContract(t *testing.T) {
	if _, err := frameworkRequirements("unknown"); err == nil {
		t.Fatal("expected unsupported framework error")
	}
}

// switchedEnvironmentFixture models the committed pin normally written by the installed Python SDK.
func switchedEnvironmentFixture(t *testing.T) (system, string) {
	t.Helper()
	root := t.TempDir()
	agent := filepath.Join(root, "switch-agent")
	if err := createScaffoldForFramework(agent, "switch-agent", "adk"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNEST_ENV_TEST_CALLS", filepath.Join(root, "calls"))
	sys := environmentTestSystem(t, root)
	lock := filepath.Join(agent, "harnest.lock")
	mustWriteEnvironmentFixture(t, lock, string(mustReadTestFile(t, lock))+"framework: {name: adk, distribution: google-adk, version: 2.8.0}\n")
	for _, profile := range []string{"runtime", "compile", "development"} {
		mustSyncAgentEnvironment(t, sys, agent, "--profile", profile)
	}
	config := filepath.Join(agent, "config.yaml")
	mustWriteEnvironmentFixture(t, config, strings.Replace(string(mustReadTestFile(t, config)), "name: adk", "name: langgraph", 1))
	return sys, agent
}

// TestFrameworkSwitchDuringTest refreshes production before the test profile and retires only managed files.
func TestFrameworkSwitchDuringTest(t *testing.T) {
	sys, agent := switchedEnvironmentFixture(t)
	userFile := filepath.Join(agent, "harnest-eval.lock")
	mustWriteEnvironmentFixture(t, userFile, "user owned")
	runtimeLock := filepath.Join(agent, runtimeRequirementsLockFile)
	before := string(mustReadTestFile(t, runtimeLock))
	if _, _, err := executeForTest(t, sys, "env", "sync", agent, "--frozen"); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected a frozen switch to fail: %v", err)
	}
	assertEnvironmentSlots(t, agent, "agent", "eval")
	if string(mustReadTestFile(t, runtimeLock)) != before {
		t.Fatal("frozen sync rewrote the runtime lock")
	}
	if _, _, err := executeForTest(t, sys, "test", agent); err != nil {
		t.Fatal(err)
	}
	if string(mustReadTestFile(t, runtimeLock)) == before || string(mustReadTestFile(t, userFile)) != "user owned" {
		t.Fatal("expected only managed locks to change")
	}
	assertFilesExist(t, agent, []string{"harnest-development.lock"})
	assertForbiddenFilesAbsent(t, agent, []string{"harnest-compile.lock"})
	assertEnvironmentSlots(t, agent, "agent-next", "eval")
	assertContainsAll(t, "IDE selection", string(mustReadTestFile(t, filepath.Join(agent, ".vscode", "settings.json"))), []string{"environments/agent-next/"})
}

// TestFrameworkSwitchDefersLeasedProfileCleanup preserves running tests until the last lease is released.
func TestFrameworkSwitchDefersLeasedProfileCleanup(t *testing.T) {
	sys, agent := switchedEnvironmentFixture(t)
	python := runtimePythonPath(filepath.Join(agent, ".harnest", "environments", "eval"))
	leased, err := leaseAgentPython(agent, pythonSelection{Executable: python})
	if err != nil {
		t.Fatal(err)
	}
	defer leased.releaseLease()
	mustSyncAgentEnvironment(t, sys, agent)
	assertEnvironmentSlots(t, agent, "agent-next", "eval")
	assertForbiddenFilesAbsent(t, agent, []string{"harnest-compile.lock", "harnest-development.lock", ".harnest/environment-eval.json"})
	leased.releaseLease()
	assertEnvironmentSlots(t, agent, "agent-next")
}

// TestFrameworkSwitchVerificationFailure keeps the old interpreter and locks until pip check succeeds.
func TestFrameworkSwitchVerificationFailure(t *testing.T) {
	sys, agent := switchedEnvironmentFixture(t)
	original := make(map[string]string)
	for _, name := range []string{"harnest.lock", runtimeRequirementsLockFile, "harnest-development.lock", ".harnest/environment.json", ".harnest/environment-eval.json", ".vscode/settings.json"} {
		path := filepath.Join(agent, name)
		original[path] = string(mustReadTestFile(t, path))
	}
	sys.commandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if len(args) >= 2 && args[0] == "pip" && args[1] == "check" {
			name = filepath.Join(agent, "missing-verifier")
		}
		return exec.CommandContext(ctx, name, args...)
	}
	if _, _, err := executeForTest(t, sys, "env", "sync", agent); err == nil || !strings.Contains(err.Error(), "verify resolved dependency compatibility") {
		t.Fatalf("expected a failed verification: %v", err)
	}
	assertEnvironmentSlots(t, agent, "agent", "eval")
	for path, before := range original {
		if string(mustReadTestFile(t, path)) != before {
			t.Errorf("failed switch changed %s", path)
		}
	}
}
