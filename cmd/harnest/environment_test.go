package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/runtimewheel"
)

func TestEnvironmentSyncIsIsolatedLockedAndCached(t *testing.T) {
	root := t.TempDir()
	agent := filepath.Join(root, "sync-agent")
	if err := createScaffold(agent, "sync-agent"); err != nil {
		t.Fatal(err)
	}
	resolvedAgent, err := filepath.EvalSymlinks(agent)
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)
	sys := environmentTestSystem(t, root)

	firstOutput := mustSyncAgentEnvironment(t, sys, agent)
	assertContainsAll(t, "sync output", firstOutput, []string{
		"Agent environment ready:", "IDE environment ready:",
	})
	firstCalls := string(mustReadTestFile(t, calls))
	assertContainsAll(t, "uv calls", firstCalls, []string{
		"venv --python 3.14 --python-preference system --clear",
		"pip compile --python",
		filepath.Join(resolvedAgent, "pyproject.toml"),
		"pip sync --python",
		"--require-hashes",
	})
	if strings.Contains(firstCalls, procrastinateRequirement) {
		t.Fatalf("task-free agent installed optional task dependencies:\n%s", firstCalls)
	}
	assertFilesExist(t, agent, []string{runtimeRequirementsLockFile, ".harnest/environment.json"})
	assertVSCodeInterpreter(t, agent)
	lock := string(mustReadTestFile(t, filepath.Join(agent, runtimeRequirementsLockFile)))
	assertContainsAll(t, "committed runtime lock", lock, []string{
		runtimeLockFormatLine,
		runtimeLockDigest,
		runtimeWheelMarker,
		"--hash=sha256:",
	})
	if strings.Contains(lock, root) {
		t.Fatalf("committed runtime lock retained a machine-local path:\n%s", lock)
	}
	idePath := filepath.Join(agent, ".venv")
	firstTarget := mustReadIDEEnvironmentLink(t, idePath)
	mustRecreateCachedIDEEnvironment(t, sys, agent, idePath, calls, firstCalls, firstTarget)

	pyproject := filepath.Join(agent, "pyproject.toml")
	mustWriteEnvironmentFixture(
		t,
		pyproject,
		string(mustReadTestFile(t, pyproject))+"# dependency change\n",
	)
	assertFrozenSyncPreservesIDEEnvironment(t, sys, agent, idePath, calls, firstCalls, firstTarget)
	mustRetargetIDEEnvironment(t, sys, agent, idePath, firstTarget)
}

// TestEnvironmentSyncRepairsMissingCLI exercises a cache hit after an external sync removed Harnest.
func TestEnvironmentSyncRepairsMissingCLI(t *testing.T) {
	root, agent := scaffoldIDEEnvironmentTestAgent(t)
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)
	sys := environmentTestSystem(t, root)
	mustSyncAgentEnvironment(t, sys, agent)
	before := string(mustReadTestFile(t, calls))

	// Keep the environment state and interpreter path intact, but replace the
	// installed packages with an empty venv, as a project-only sync can do.
	slot := testAgentEnvironment(agent, "agent")
	create := exec.Command("python3", "-m", "venv", "--clear", "--without-pip", slot)
	if out, err := create.CombinedOutput(); err != nil {
		t.Fatalf("create empty venv: %v: %s", err, out)
	}
	mustSyncAgentEnvironment(t, sys, agent)
	repair := string(mustReadTestFile(t, calls))[len(before):]
	if !strings.Contains(repair, "pip sync --python") || strings.Contains(repair, "pip compile") {
		t.Fatalf("expected repair from the existing lock: %s", repair)
	}
}

func TestEnvironmentPruningPreservesCurrentAndLeasedRuntimes(t *testing.T) {
	project := t.TempDir()
	current := "1111111111111111"
	leased := "2222222222222222"
	stale := "3333333333333333"
	developmentCurrent := "4444444444444444"
	for _, name := range []string{current, leased, stale, developmentCurrent} {
		writeTestAgentEnvironment(t, project, name)
	}
	state := filepath.Join(project, ".harnest", environmentStateFile)
	if err := writeEnvironmentState(state, environmentState{
		Fingerprint: current,
		Directory:   filepath.ToSlash(filepath.Join("environments", current)),
	}); err != nil {
		t.Fatal(err)
	}
	developmentState := filepath.Join(
		project, ".harnest", developmentEnvironmentProfile.stateFile(),
	)
	if err := writeEnvironmentState(developmentState, environmentState{
		Fingerprint: developmentCurrent,
		Directory:   filepath.ToSlash(filepath.Join("environments", developmentCurrent)),
	}); err != nil {
		t.Fatal(err)
	}
	selection, err := leaseAgentPython(
		project,
		pythonSelection{
			Executable: runtimePythonPath(testAgentEnvironment(project, leased)),
			Source:     "agent environment",
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	overlapping, err := leaseAgentPython(
		project,
		pythonSelection{
			Executable: runtimePythonPath(testAgentEnvironment(project, leased)),
			Source:     "agent environment",
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	assertTestEnvironmentRemoved(t, project, stale)
	assertTestEnvironmentExists(t, project, current)
	assertTestEnvironmentExists(t, project, leased)
	assertTestEnvironmentExists(t, project, developmentCurrent)

	selection.releaseLease()
	assertTestEnvironmentExists(t, project, leased)
	overlapping.releaseLease()
	assertTestEnvironmentRemoved(t, project, leased)
	assertTestEnvironmentExists(t, project, current)
	assertTestEnvironmentExists(t, project, developmentCurrent)
}

// TestEnvironmentPruningKeepsEditorLinkUntilRetargeted protects automatic-sync IDE use.
func TestEnvironmentPruningKeepsEditorLinkUntilRetargeted(t *testing.T) {
	project := t.TempDir()
	current := "1111111111111111"
	previous := "2222222222222222"
	writeTestAgentEnvironment(t, project, current)
	writeTestAgentEnvironment(t, project, previous)
	state := filepath.Join(project, ".harnest", environmentStateFile)
	if err := writeEnvironmentState(state, environmentState{
		Fingerprint: current,
		Directory:   filepath.ToSlash(filepath.Join("environments", current)),
	}); err != nil {
		t.Fatal(err)
	}
	idePath := filepath.Join(project, ".venv")
	oldTarget := filepath.Join(".harnest", "environments", previous)
	if err := os.Symlink(oldTarget, idePath); err != nil {
		t.Fatal(err)
	}
	pruneAgentEnvironments(project)
	assertTestEnvironmentExists(t, project, previous)
	if err := replaceIDEEnvironmentLink(idePath, filepath.Join(".harnest", "environments", current)); err != nil {
		t.Fatal(err)
	}
	pruneAgentEnvironments(project)
	assertTestEnvironmentRemoved(t, project, previous)
}

// writeTestAgentEnvironment creates the interpreter shape recognized as managed.
func writeTestAgentEnvironment(t *testing.T, project, name string) {
	t.Helper()
	environment := testAgentEnvironment(project, name)
	if err := os.MkdirAll(filepath.Join(environment, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runtimePythonPath(environment), []byte("python\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// testAgentEnvironment returns one cache-owned fingerprint directory.
func testAgentEnvironment(project, name string) string {
	return filepath.Join(project, ".harnest", "environments", name)
}

// assertTestEnvironmentExists verifies pruning retained an owned runtime.
func assertTestEnvironmentExists(t *testing.T, project, name string) {
	t.Helper()
	if _, err := os.Stat(runtimePythonPath(testAgentEnvironment(project, name))); err != nil {
		t.Fatalf("environment %s is unavailable: %v", name, err)
	}
}

// assertTestEnvironmentRemoved verifies cleanup completed before the caller returned.
func assertTestEnvironmentRemoved(t *testing.T, project, name string) {
	t.Helper()
	if _, err := os.Lstat(testAgentEnvironment(project, name)); !os.IsNotExist(err) {
		t.Fatalf("stale environment %s was not removed: %v", name, err)
	}
}

// assertVSCodeInterpreter checks that the editor directly selects the synchronized agent environment.
func assertVSCodeInterpreter(t *testing.T, agent string) {
	t.Helper()
	assertVSCodeProfileInterpreter(t, agent, runtimeEnvironmentProfile)
}

// assertVSCodeProfileInterpreter verifies that profile switches update the concrete interpreter path.
func assertVSCodeProfileInterpreter(t *testing.T, agent string, profile environmentProfile) {
	t.Helper()
	contents := mustReadTestFile(t, filepath.Join(agent, ".vscode", "settings.json"))
	var settings map[string]string
	if err := json.Unmarshal(contents, &settings); err != nil {
		t.Fatal(err)
	}
	expected := "${workspaceFolder}/" + filepath.ToSlash(runtimePythonPath(filepath.Join(".harnest", "environments", profile.directoryName())))
	if settings[vscodeInterpreterKey] != expected {
		t.Fatalf("VS Code interpreter is %q", settings[vscodeInterpreterKey])
	}
}

// mustRecreateCachedIDEEnvironment proves editor setup does not invalidate dependency caching.
func mustRecreateCachedIDEEnvironment(
	t *testing.T,
	sys system,
	agent, idePath, calls, firstCalls, firstTarget string,
) {
	t.Helper()
	if err := os.Remove(idePath); err != nil {
		t.Fatal(err)
	}
	mustSyncAgentEnvironment(t, sys, agent)
	if secondCalls := string(mustReadTestFile(t, calls)); strings.Contains(secondCalls[len(firstCalls):], "UV ") {
		t.Fatalf("cached sync invoked uv again:\n%s", secondCalls)
	}
	if cachedTarget := mustReadIDEEnvironmentLink(t, idePath); cachedTarget != firstTarget {
		t.Fatalf("cached sync linked %q, want %q", cachedTarget, firstTarget)
	}
}

// assertFrozenSyncPreservesIDEEnvironment keeps failed resolution from changing editor state.
func assertFrozenSyncPreservesIDEEnvironment(
	t *testing.T,
	sys system,
	agent, idePath, calls, firstCalls, firstTarget string,
) {
	t.Helper()
	_, _, err := executeForTest(t, sys, "env", "sync", agent, "--frozen")
	if err == nil || !strings.Contains(err.Error(), "runtime dependency lock is stale") {
		t.Fatalf("expected stale frozen lock, got %v", err)
	}
	updatedCalls := string(mustReadTestFile(t, calls))
	if strings.Contains(updatedCalls[len(firstCalls):], "pip sync") {
		t.Fatalf("stale frozen lock reached dependency installation:\n%s", updatedCalls)
	}
	if frozenTarget := mustReadIDEEnvironmentLink(t, idePath); frozenTarget != firstTarget {
		t.Fatalf("failed frozen sync changed IDE link from %q to %q", firstTarget, frozenTarget)
	}
}

// mustRetargetIDEEnvironment checks that dependency changes reuse the stable editor target.
func mustRetargetIDEEnvironment(
	t *testing.T, sys system, agent, idePath, firstTarget string,
) {
	t.Helper()
	mustSyncAgentEnvironment(t, sys, agent)
	if updatedTarget := mustReadIDEEnvironmentLink(t, idePath); updatedTarget != firstTarget {
		t.Fatalf("dependency change moved the stable IDE link %q", updatedTarget)
	}
	assertTestEnvironmentExists(t, agent, filepath.Base(firstTarget))
	assertVSCodeInterpreter(t, agent)
}

// TestEnvironmentSyncUpdatesInterpreterAndPreservesVSCodeJSONC refreshes stale interpreter choices.
func TestEnvironmentSyncUpdatesInterpreterAndPreservesVSCodeJSONC(t *testing.T) {
	root, agent := scaffoldIDEEnvironmentTestAgent(t)
	settingsPath := filepath.Join(agent, ".vscode", "settings.json")
	if err := os.Mkdir(filepath.Dir(settingsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	original := "{\n  // Keep this editor choice.\n  \"editor.tabSize\": 4,\n}\n"
	mustWriteEnvironmentFixture(t, settingsPath, original)
	t.Setenv("HARNEST_ENV_TEST_CALLS", filepath.Join(root, "calls.txt"))
	mustSyncAgentEnvironment(t, environmentTestSystem(t, root), agent)
	updated := string(mustReadTestFile(t, settingsPath))
	if !strings.Contains(updated, "// Keep this editor choice.") || !strings.Contains(updated, `"editor.tabSize": 4`) {
		t.Fatalf("sync discarded VS Code JSONC settings: %s", updated)
	}
	if strings.Count(updated, vscodeInterpreterKey) != 1 {
		t.Fatalf("sync did not add exactly one VS Code interpreter: %s", updated)
	}
	masked, err := maskVSCodeComments([]byte(updated))
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(maskVSCodeTrailingCommas(masked), &parsed); err != nil {
		t.Fatalf("updated VS Code settings are invalid JSONC: %v", err)
	}
	mustWriteEnvironmentFixture(t, settingsPath,
		"{\n  \"python.defaultInterpreterPath\": \"/user/python\"\n}\n")
	mustSyncAgentEnvironment(t, environmentTestSystem(t, root), agent)
	assertVSCodeInterpreter(t, agent)
}

// mustSyncAgentEnvironment keeps command plumbing out of cache-policy assertions.
func mustSyncAgentEnvironment(
	t *testing.T, sys system, agent string, arguments ...string,
) string {
	t.Helper()
	command := append([]string{"env", "sync", agent}, arguments...)
	stdout, _, err := executeForTest(t, sys, command...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "Agent environment ready:") {
		t.Fatalf("unexpected sync output %q", stdout)
	}
	if !strings.Contains(stdout, "VS Code-compatible editor settings:") {
		t.Fatalf("sync did not report shared editor settings: %q", stdout)
	}
	return stdout
}

// mustReadIDEEnvironmentLink verifies that editors see a relative, usable .venv link.
func mustReadIDEEnvironmentLink(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("IDE environment %s is not a symlink", path)
	}
	target, err := os.Readlink(path)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.IsAbs(target) || !strings.HasPrefix(
		target,
		filepath.Join(".harnest", "environments")+string(os.PathSeparator),
	) {
		t.Fatalf("IDE environment has unsafe target %q", target)
	}
	if info, err := os.Stat(filepath.Join(path, "bin", "python")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("IDE Python is unavailable through %s: %v", path, err)
	}
	return target
}

// TestEnvironmentSyncPreservesUserOwnedIDEDirectory keeps local virtual environments intact.
func TestEnvironmentSyncPreservesUserOwnedIDEDirectory(t *testing.T) {
	root, agent := scaffoldIDEEnvironmentTestAgent(t)
	idePath := filepath.Join(agent, ".venv")
	if err := os.Mkdir(idePath, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteEnvironmentFixture(t, filepath.Join(idePath, "owned.txt"), "keep\n")
	mustSyncWithUserOwnedIDEEnvironment(t, root, agent)
	if contents := string(mustReadTestFile(t, filepath.Join(idePath, "owned.txt"))); contents != "keep\n" {
		t.Fatalf("user-owned IDE environment changed: %q", contents)
	}
}

// TestEnvironmentSyncPreservesExternalIDEEnvironmentLink avoids claiming arbitrary links.
func TestEnvironmentSyncPreservesExternalIDEEnvironmentLink(t *testing.T) {
	root, agent := scaffoldIDEEnvironmentTestAgent(t)
	external := filepath.Join(root, "external-environment")
	if err := os.Mkdir(external, 0o755); err != nil {
		t.Fatal(err)
	}
	idePath := filepath.Join(agent, ".venv")
	if err := os.Symlink(external, idePath); err != nil {
		t.Fatal(err)
	}
	mustSyncWithUserOwnedIDEEnvironment(t, root, agent)
	if target, err := os.Readlink(idePath); err != nil || target != external {
		t.Fatalf("user-owned IDE link changed to %q: %v", target, err)
	}
}

// scaffoldIDEEnvironmentTestAgent creates an isolated project for link ownership tests.
func scaffoldIDEEnvironmentTestAgent(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	agent := filepath.Join(root, "owned-agent")
	if err := createScaffold(agent, "owned-agent"); err != nil {
		t.Fatal(err)
	}
	return root, agent
}

// mustSyncWithUserOwnedIDEEnvironment verifies the non-fatal fallback contract.
func mustSyncWithUserOwnedIDEEnvironment(t *testing.T, root, agent string) {
	t.Helper()
	t.Setenv("HARNEST_ENV_TEST_CALLS", filepath.Join(root, "calls.txt"))
	stdout, stderr, err := executeForTest(
		t, environmentTestSystem(t, root), "env", "sync", agent,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "Agent environment ready:") ||
		strings.Contains(stdout, "IDE environment ready:") {
		t.Fatalf("unexpected sync output %q", stdout)
	}
	assertContainsAll(t, "IDE warning", stderr, []string{
		"IDE environment unchanged:",
		"is not managed by Harnest",
		"select ",
		" manually",
	})
	assertVSCodeInterpreter(t, agent)
}

func TestFrozenEnvironmentSyncRejectsMissingRuntimeLockBeforeUV(t *testing.T) {
	root := t.TempDir()
	agent := filepath.Join(root, "missing-lock-agent")
	if err := createScaffold(agent, "missing-lock-agent"); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)
	_, _, err := executeForTest(
		t, environmentTestSystem(t, root), "env", "sync", agent, "--frozen",
	)
	if err == nil || !strings.Contains(err.Error(), "frozen runtime dependency lock is unavailable") {
		t.Fatalf("expected missing frozen lock error, got %v", err)
	}
	if _, statErr := os.Stat(calls); !os.IsNotExist(statErr) {
		t.Fatalf("uv ran before frozen lock validation: %v", statErr)
	}
}

func TestRuntimeLockNormalizesMachineLocalWheelAndProjectPaths(t *testing.T) {
	root := t.TempDir()
	agent := filepath.Join(root, "portable-lock-agent")
	if err := createScaffold(agent, "portable-lock-agent"); err != nil {
		t.Fatal(err)
	}
	bundle, err := loadAgentBundle(agent)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := inspectRuntimeDependencyPlan(bundle)
	if err != nil {
		t.Fatal(err)
	}
	wheelPath := filepath.Join(root, "release", "harnest-test.whl")
	candidate := filepath.Join(agent, "candidate.lock")
	mustWriteEnvironmentFixture(t, candidate, fmt.Sprintf(
		"harnest @ %s --hash=sha256:00\nhelper @ %s/vendor/helper.whl --hash=sha256:11\n",
		runtimeWheelURI(wheelPath), strings.TrimSuffix(runtimeWheelURI(bundle.Directory), "/"),
	))
	document, err := normalizeRuntimeLock(
		bundle, runtimewheel.Artifact{Name: "harnest-test.whl", Contents: []byte("wheel")},
		plan, runtimeEnvironmentProfile, candidate, wheelPath,
	)
	if err != nil {
		t.Fatal(err)
	}
	text := string(document)
	assertContainsAll(t, "portable runtime lock", text, []string{
		runtimeWheelMarker, runtimeProjectMarker + "/vendor/helper.whl",
	})
	if strings.Contains(text, runtimeWheelURI(wheelPath)) || strings.Contains(text, runtimeWheelURI(bundle.Directory)) {
		t.Fatalf("runtime lock retained machine-local paths:\n%s", text)
	}
}

// TestEnvironmentSyncResolvesExtensionDependenciesWithoutAssumingTaskBackend
// keeps source discovery from selecting an undeclared queue engine.
func TestEnvironmentSyncResolvesExtensionDependenciesWithoutAssumingTaskBackend(t *testing.T) {
	root := t.TempDir()
	agent := filepath.Join(root, "joint-agent")
	if err := createScaffold(agent, "joint-agent"); err != nil {
		t.Fatal(err)
	}
	resolvedAgent, err := filepath.EvalSymlinks(agent)
	if err != nil {
		t.Fatal(err)
	}
	extension := filepath.Join(agent, "extensions", "clock")
	if err := os.MkdirAll(extension, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteEnvironmentFixture(t, filepath.Join(extension, "extension.yaml"), "kind: Extension\n")
	mustWriteEnvironmentFixture(t, filepath.Join(extension, "pyproject.toml"), `[project]
name = "harnest-extension-clock"
version = "1.0.0"
dependencies = ["httpx>=0.28,<1"]
`)
	tasks := filepath.Join(agent, "tasks")
	if err := os.MkdirAll(tasks, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteEnvironmentFixture(t, filepath.Join(tasks, "notify.py"), "# compiler validates @task after sync\n")
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)

	if _, _, err := executeForTest(t, environmentTestSystem(t, root), "env", "sync", agent); err != nil {
		t.Fatal(err)
	}
	contents := string(mustReadTestFile(t, calls))
	assertContainsAll(t, "joint dependency calls", contents, []string{
		"pip compile --python",
		filepath.Join(resolvedAgent, "extensions", "clock", "pyproject.toml"),
		"pip sync --python",
		"--require-hashes",
	})
	if strings.Contains(contents, procrastinateRequirement) {
		t.Fatal("task discovery injected an undeclared queue backend")
	}
	lock := string(mustReadTestFile(t, filepath.Join(agent, runtimeRequirementsLockFile)))
	if !strings.Contains(lock, "resolved-runtime-dependencies") {
		t.Fatalf("unexpected generated runtime lock %q", lock)
	}
}

func TestEnvironmentProfilesResolveIndependentMinimalLocks(t *testing.T) {
	root := t.TempDir()
	agent := filepath.Join(root, "profile-agent")
	if err := createScaffold(agent, "profile-agent"); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)
	sys := environmentTestSystem(t, root)

	for _, profile := range environmentProfiles {
		if _, _, err := executeForTest(
			t, sys, "env", "sync", agent, "--profile", string(profile),
		); err != nil {
			t.Fatal(err)
		}
		assertFilesExist(t, agent, []string{
			profile.requirementsLockFile(),
			filepath.Join(".harnest", profile.stateFile()),
		})
	}

	contents := string(mustReadTestFile(t, calls))
	assertContainsAll(t, "profile dependency inputs", contents, []string{
		"harnest[adk] @",
		"harnest[adk,test] @",
		"harnest[adk,eval] @",
	})
}

func TestEnvironmentProfileAddsMCPOnlyForAuthoredMCP(t *testing.T) {
	root := t.TempDir()
	agent := filepath.Join(root, "mcp-profile-agent")
	if err := createScaffold(agent, "mcp-profile-agent"); err != nil {
		t.Fatal(err)
	}
	mustWriteEnvironmentFixture(
		t,
		filepath.Join(agent, "mcp", "catalog.py"),
		"from harnest.mcp import MCPClient\n",
	)
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)
	if _, _, err := executeForTest(
		t, environmentTestSystem(t, root), "env", "sync", agent,
	); err != nil {
		t.Fatal(err)
	}
	if contents := string(mustReadTestFile(t, calls)); !strings.Contains(
		contents, "harnest[adk,adk-mcp] @",
	) {
		t.Fatalf("MCP capability extra missing:\n%s", contents)
	}
}

func TestTestCommandSelectsDevelopmentAndEvalProfiles(t *testing.T) {
	root := t.TempDir()
	agent := filepath.Join(root, "development-profile-agent")
	if err := createScaffold(agent, "development-profile-agent"); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)
	sys := environmentTestSystem(t, root)

	if _, _, err := executeForTest(t, sys, "test", agent); err != nil {
		t.Fatal(err)
	}
	assertFilesExist(t, agent, []string{
		developmentEnvironmentProfile.requirementsLockFile(),
		filepath.Join(".harnest", developmentEnvironmentProfile.stateFile()),
	})
	if _, _, err := executeForTest(t, sys, "test", agent, "--evals"); err != nil {
		t.Fatal(err)
	}
	assertFilesExist(t, agent, []string{
		evalEnvironmentProfile.requirementsLockFile(),
		filepath.Join(".harnest", evalEnvironmentProfile.stateFile()),
	})
}

// TestServeSelectsProfileForActiveSuites covers restarting after a chat capture.
func TestServeSelectsProfileForActiveSuites(t *testing.T) {
	root := t.TempDir()
	agent := filepath.Join(root, "serve-profile-agent")
	if err := createScaffold(agent, "serve-profile-agent"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNEST_ENV_TEST_CALLS", filepath.Join(root, "calls.txt"))
	app := &application{system: environmentTestSystem(t, root), version: "test-version"}
	command := &cobra.Command{}
	command.SetContext(context.Background())
	mustWriteEnvironmentFixture(t, filepath.Join(agent, "tests", "evals", "_example.evalset.json"), "{}")
	bundle, python, err := app.reloadBundleAndPython(command, agent)
	if err != nil {
		t.Fatal(err)
	}
	python.releaseLease()
	if bundle.Directory == "" {
		t.Fatal("serve dependency preparation returned an empty bundle")
	}
	assertFilesExist(t, agent, []string{
		runtimeEnvironmentProfile.requirementsLockFile(),
		filepath.Join(".harnest", runtimeEnvironmentProfile.stateFile()),
	})
	if _, err := os.Stat(filepath.Join(agent, developmentEnvironmentProfile.requirementsLockFile())); !os.IsNotExist(err) {
		t.Fatalf("serve unexpectedly selected the test profile: %v", err)
	}
	mustWriteEnvironmentFixture(t, filepath.Join(agent, "tests", "evals", "chat.evalset.json"), "{}")
	_, python, err = app.reloadBundleAndPython(command, agent)
	if err != nil {
		t.Fatal(err)
	}
	defer python.releaseLease()
	if python.Executable != runtimePythonPath(testAgentEnvironment(bundle.Directory, "eval")) {
		t.Fatalf("serve did not select the eval interpreter for the saved suite: %s", python.Executable)
	}
	assertFilesExist(t, agent, []string{evalEnvironmentProfile.requirementsLockFile()})
}

// TestEnvironmentSyncRejectsUnknownProfile lists every supported isolated environment.
func TestEnvironmentSyncRejectsUnknownProfile(t *testing.T) {
	agent := filepath.Join(t.TempDir(), "invalid-profile-agent")
	if err := createScaffold(agent, "invalid-profile-agent"); err != nil {
		t.Fatal(err)
	}
	_, _, err := executeForTest(
		t, defaultSystem(), "env", "sync", agent, "--profile", "production",
	)
	if err == nil || !strings.Contains(err.Error(), "runtime, compile, development, or eval") {
		t.Fatalf("got error %v, want profile choices", err)
	}
}

func mustWriteEnvironmentFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCompileUsesSynchronizedAgentPython(t *testing.T) {
	root := t.TempDir()
	agent := filepath.Join(root, "compile-agent")
	if err := createScaffold(agent, "compile-agent"); err != nil {
		t.Fatal(err)
	}
	resolvedAgent, err := filepath.EvalSymlinks(agent)
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)
	sys := environmentTestSystem(t, root)
	output := filepath.Join(root, "artifact")

	if _, _, err := executeForTest(
		t, sys, "compile", agent, "--output", output,
	); err != nil {
		t.Fatal(err)
	}

	contents := string(mustReadTestFile(t, calls))
	assertContainsAll(t, "environment compile calls", contents, []string{
		"venv --python 3.14 --python-preference system",
		filepath.Join(resolvedAgent, "pyproject.toml"),
		"pip sync --python",
		"PYTHON -m harnest.cli compile " + resolvedAgent,
	})
	assertFilesExist(t, agent, []string{
		runtimeEnvironmentProfile.requirementsLockFile(),
		filepath.Join(".harnest", runtimeEnvironmentProfile.stateFile()),
	})
	if _, err := os.Stat(filepath.Join(
		agent, developmentEnvironmentProfile.requirementsLockFile(),
	)); !os.IsNotExist(err) {
		t.Fatalf("compile unexpectedly selected the development profile: %v", err)
	}
}

// environmentTestSystem configures a hermetic CLI test system backed by a recording uv stub and embedded wheel.
func environmentTestSystem(t *testing.T, root string) system {
	t.Helper()
	script := `#!/bin/sh
printf 'UV %s\n' "$*" >> "$HARNEST_ENV_TEST_CALLS"
if [ "$1" = "venv" ]; then
	for directory in "$@"; do :; done
	mkdir -p "$directory/bin"
	rm -f "$directory/bin/python"
	printf '#!/bin/sh\nprintf '\''PYTHON %%s\\n'\'' "$*" >> "$HARNEST_ENV_TEST_CALLS"\n' > "$directory/bin/python"
	chmod +x "$directory/bin/python"
fi
if [ "$1" = "pip" ] && [ "$2" = "compile" ]; then
	input=""
	while [ "$#" -gt 0 ]; do
		if [ "$1" = "--output-file" ]; then output="$2"; input="$3"; shift 2; continue; fi
		shift
	done
	wheel_uri=$(sed -n 's/^harnest\(\[[^]]*\]\)\{0,1\} @ //p' "$input")
	printf 'INPUT ' >> "$HARNEST_ENV_TEST_CALLS"
	tr '\n' ' ' < "$input" >> "$HARNEST_ENV_TEST_CALLS"
	printf '\n' >> "$HARNEST_ENV_TEST_CALLS"
	printf 'harnest @ %s \\\n    --hash=sha256:0000000000000000000000000000000000000000000000000000000000000000\nresolved-runtime-dependencies\n' "$wheel_uri" > "$output"
fi
`
	uvPath := writeNamedExecutable(t, t.TempDir(), "uv", script)
	sys := defaultSystem()
	sys.userHomeDir = func() (string, error) { return root, nil }
	// Isolate environment sync tests from host executables by exposing only the hermetic uv stub.
	sys.lookPath = func(name string) (string, error) {
		// Return the hermetic uv stub when resolved by command name or explicit path.
		if name == "uv" || name == uvPath {
			return uvPath, nil
		}
		return "", os.ErrNotExist
	}
	sys.commandContext = exec.CommandContext
	sys.embeddedWheel = func(string) (runtimewheel.Artifact, error) {
		return runtimewheel.Artifact{Name: "harnest-test.whl", Contents: []byte("wheel")}, nil
	}
	return sys
}

// TestEnvironmentSyncPinsWorkingDirectoryFromUnlinkedCWD verifies agent env sync never inherits an unlinked shell CWD.
func TestEnvironmentSyncPinsWorkingDirectoryFromUnlinkedCWD(t *testing.T) {
	root, agent := scaffoldIDEEnvironmentTestAgent(t)
	resolvedAgent, err := filepath.EvalSymlinks(agent)
	// Resolve symlinked temp paths so comparisons with bundle.Directory match consistently on macOS.
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)

	var recorded []*exec.Cmd
	sys := environmentTestSystem(t, root)
	sys.commandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, name, args...)
		recorded = append(recorded, cmd)
		return cmd
	}

	staleDir := enterUnlinkedWorkingDirectory(t)
	mustSyncAgentEnvironment(t, sys, agent)
	// Sync must run at least venv, pip compile, pip sync, pip check, and project_lock subprocesses.
	if len(recorded) < 4 {
		t.Fatalf("expected at least 4 subprocess invocations, got %d", len(recorded))
	}
	clearedTarget := filepath.Join(resolvedAgent, ".harnest", "environments", "agent")
	for index, cmd := range recorded {
		// Every uv and bootstrap command must set Dir away from the unlinked caller CWD and cleared venv target.
		if cmd.Dir == "" || cmd.Dir == staleDir || cmd.Dir == clearedTarget {
			t.Fatalf("command %d (%v) used invalid Dir=%q (stale=%q clearedTarget=%q)", index, cmd.Args, cmd.Dir, staleDir, clearedTarget)
		}
	}
}
