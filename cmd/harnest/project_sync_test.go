// Project sync tests cover the environment published by init and applied upgrades.
package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/runtimewheel"
	"harnest.dev/harnest/internal/uvbootstrap"
)

// TestProjectSyncAfterWrite checks a release change with no Python source migrations.
func TestProjectSyncAfterWrite(t *testing.T) {
	root := t.TempDir()
	calls := filepath.Join(root, "calls.txt")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)
	sys := environmentTestSystem(t, root)
	agent := filepath.Join(root, "agent")
	out, _, err := executeForTest(t, sys, "init", agent, "--framework", "adk", "--minimal")
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "init", out, []string{"Agent environment ready:", "IDE environment ready:"})
	lock := filepath.Join(agent, runtimeRequirementsLockFile)
	before := string(mustReadTestFile(t, lock))
	assertVSCodeInterpreter(t, agent)
	python, _ := recordingPython(t)
	sys.lookPath = func(path string) (string, error) {
		if path == python {
			return path, nil
		}
		return "", os.ErrNotExist
	}
	// A different SDK changes the lock digest even when every authored byte is unchanged.
	sys.embeddedWheel = func(string) (runtimewheel.Artifact, error) {
		return runtimewheel.Artifact{Name: "harnest-next.whl", Contents: []byte("next")}, nil
	}
	args := []string{"--python", python, "upgrade", agent}
	if _, _, err = executeForTest(t, sys, args...); err != nil {
		t.Fatal(err)
	}
	if string(mustReadTestFile(t, lock)) != before {
		t.Fatal("preview modified the runtime lock")
	}
	if _, _, err = executeForTest(t, sys, append(args, "--apply")...); err != nil {
		t.Fatal(err)
	}
	if string(mustReadTestFile(t, lock)) == before {
		t.Fatal("apply did not replace the stale runtime lock")
	}
	mustSyncAgentEnvironment(t, sys, agent, "--frozen")
	if got := strings.Count(string(mustReadTestFile(t, calls)), "UV pip compile "); got != 2 {
		t.Fatalf("got %d resolutions, want one for each SDK", got)
	}
}

// TestProjectSyncSkipsStagingAndNative covers the planner's private copy and Python-free agents.
func TestProjectSyncSkipsStagingAndNative(t *testing.T) {
	root := t.TempDir()
	sys := environmentTestSystem(t, root)
	calls := filepath.Join(root, "calls")
	t.Setenv("HARNEST_ENV_TEST_CALLS", calls)
	native := filepath.Join(root, "native")
	if _, _, err := executeForTest(t, sys, "init", native, "--framework", "harnest", "--minimal"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeForTest(t, sys, "upgrade", native, "--apply"); err != nil {
		t.Fatal(err)
	}
	t.Setenv(packCoreInitEnv, "1")
	if _, _, err := executeForTest(t, sys, "init", filepath.Join(root, "stage"), "--framework", "adk"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("unexpected environment work in staging or native project")
	}
}

// TestProjectSyncPackJSON ensures a planner's machine-readable output survives automatic sync.
func TestProjectSyncPackJSON(t *testing.T) {
	root, agent := scaffoldIDEEnvironmentTestAgent(t)
	sys := environmentTestSystem(t, root)
	t.Setenv("HARNEST_ENV_TEST_CALLS", filepath.Join(root, "calls"))
	python := writeExecutable(t, "#!/bin/sh\necho '{\"changes\":[]}'\n")
	sys.lookPath = func(path string) (string, error) {
		if path == python {
			return exec.LookPath(path)
		}
		return "", os.ErrNotExist
	}
	pack := filepath.Join(root, "demo-pack")
	if err := createProjectPackScaffold(pack, "demo"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", agent, "--dry-run"}, {"upgrade", agent}, {"upgrade", agent, "--apply"}} {
		flags := append([]string{"--python", python}, args...)
		stdout, stderr, err := executeForTest(t, sys, append(flags, "--pack", pack, "--json")...)
		if err != nil || !json.Valid([]byte(stdout)) {
			t.Fatalf("invalid pack response %q, %v", stdout, err)
		}
		if strings.Contains(stderr, "Agent environment ready:") != (args[len(args)-1] == "--apply") {
			t.Fatalf("unexpected sync for %v: %s", args, stderr)
		}
	}
}

// TestProjectSyncFailureKeepsScaffold ensures a broken installer never looks like a successful init.
func TestProjectSyncFailureKeepsScaffold(t *testing.T) {
	root := t.TempDir()
	sys := environmentTestSystem(t, root)
	sys.embeddedUV = func() (uvbootstrap.Artifact, error) {
		return uvbootstrap.Artifact{}, errors.New("installer unavailable")
	}
	agent := filepath.Join(root, "retry")
	_, _, err := executeForTest(t, sys, "init", agent, "--framework", "langgraph")
	if err == nil || !strings.Contains(err.Error(), "env sync") {
		t.Fatalf("missing retry instructions: %v", err)
	}
	assertFilesExist(t, agent, []string{"config.yaml", "agent.py", "pyproject.toml"})
}
