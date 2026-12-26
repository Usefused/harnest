// Tests that agents created with a pack cannot be built without it and that company CLIs cannot create packs.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/packbinary"
	"harnest.dev/harnest/internal/packengine"
)

const governedPackYAML = "apiVersion: harnest.dev/pack/v1\nname: acme\nversion: 1.2.0\ntitle: Acme\ncommand: acme\n" +
	"governance:\n  tools:\n    deny: [wipe_ledger]\n"

// writeGovernedPack creates a pack that has rules but no pack.go.
func writeGovernedPack(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "acme-pack")
	writePackFixtureFile(t, filepath.Join(dir, "pack.yaml"), governedPackYAML)
	return dir
}

// initMinimalAgent runs `harnest init --minimal` with extra flags and returns the agent folder.
func initMinimalAgent(t *testing.T, sys system, flags ...string) string {
	t.Helper()
	agent := filepath.Join(t.TempDir(), "sales")
	if _, _, err := executeForTest(t, sys, append([]string{"init", agent, "--minimal"}, flags...)...); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	return agent
}

// attachPack applies a pack folder to an existing agent.
func attachPack(t *testing.T, sys system, agent, pack string) {
	t.Helper()
	if _, _, err := executeForTest(t, sys, "upgrade", agent, "--governance", pack); err != nil {
		t.Fatalf("upgrade --governance failed: %v", err)
	}
}

// assertNeedsPack fails unless the command stops with an error that names the missing pack.
func assertNeedsPack(t *testing.T, sys system, args ...string) {
	t.Helper()
	_, _, err := executeForTest(t, sys, args...)
	if err == nil || !strings.Contains(err.Error(), "needs pack acme 1.2.0") {
		t.Fatalf("%v: expected a missing pack error, got %v", args, err)
	}
}

// TestAgentCannotBuildWithoutItsPack covers every command that builds an agent, using a pack without pack.go.
func TestAgentCannotBuildWithoutItsPack(t *testing.T) {
	pack := writeGovernedPack(t)
	sys := defaultSystem()
	agent := initMinimalAgent(t, sys)
	attachPack(t, sys, agent, pack)
	out := filepath.Join(t.TempDir(), "out")
	assertNeedsPack(t, sys, "compile", agent, "--output", out)
	assertNeedsPack(t, sys, "compile", agent, "--output", out+".exe", "--format", "executable")
	assertNeedsPack(t, sys, "test", agent)
	assertNeedsPack(t, sys, "run", agent, "hello")
	assertNeedsPack(t, sys, "serve", agent)
	assertNeedsPack(t, sys, "serve", agent, "--reload")
	// A refused build must not leave a folder that looks like a usable artifact.
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("refused compile created %s", out)
	}
	if _, _, err := executeForTest(t, sys, "compile", agent, "--output", out, "--governance", pack); err != nil {
		t.Fatalf("compile with the pack failed: %v", err)
	}
	ir, err := os.ReadFile(filepath.Join(out, "agent-ir.json"))
	if err != nil || !strings.Contains(string(ir), "wipe_ledger") {
		t.Fatalf("compiled agent lost the pack's rules: err=%v", err)
	}
}

// TestDifferentPackDoesNotSatisfyLock proves that any --governance is not enough; it must be the named one.
func TestDifferentPackDoesNotSatisfyLock(t *testing.T) {
	sys := defaultSystem()
	agent := initMinimalAgent(t, sys)
	attachPack(t, sys, agent, writeGovernedPack(t))
	other := filepath.Join(t.TempDir(), "other")
	writePackFixtureFile(t, filepath.Join(other, "pack.yaml"), strings.Replace(governedPackYAML, "name: acme", "name: other", 1))
	assertNeedsPack(t, sys, "compile", agent, "--output", filepath.Join(t.TempDir(), "out"), "--governance", other)
}

// TestPackWithoutRulesIsNotRecorded keeps packs that never change the agent, such as a Studio theme, optional.
func TestPackWithoutRulesIsNotRecorded(t *testing.T) {
	pack := filepath.Join(t.TempDir(), "theme")
	writePackFixtureFile(t, filepath.Join(pack, "pack.yaml"), "apiVersion: harnest.dev/pack/v1\nname: theme\nversion: 1.0.0\ntitle: Theme\n")
	agent := initMinimalAgent(t, defaultSystem())
	attachPack(t, defaultSystem(), agent, pack)
	if _, err := os.Stat(filepath.Join(agent, packengine.LockFilename)); !os.IsNotExist(err) {
		t.Fatalf("a pack without rules must not create a lock: %v", err)
	}
}

// TestUpgradeRecordsGovernancePackOnce covers agents created before packs without pack.go were recorded.
func TestUpgradeRecordsGovernancePackOnce(t *testing.T) {
	pack := writeGovernedPack(t)
	sys := defaultSystem()
	agent := initMinimalAgent(t, sys)
	out, _, err := executeForTest(t, sys, "upgrade", agent, "--governance", pack, "--dry-run")
	if err != nil || !strings.Contains(out, "Would record pack acme 1.2.0") {
		t.Fatalf("dry run: err=%v out=%q", err, out)
	}
	if _, err := os.Stat(filepath.Join(agent, packengine.LockFilename)); !os.IsNotExist(err) {
		t.Fatal("dry run wrote the lock")
	}
	out, _, err = executeForTest(t, sys, "upgrade", agent, "--governance", pack)
	if err != nil || !strings.Contains(out, "Recorded pack acme 1.2.0") {
		t.Fatalf("upgrade: err=%v out=%q", err, out)
	}
	assertNeedsPack(t, sys, "compile", agent, "--output", filepath.Join(t.TempDir(), "out"))
}

// TestUpgradeInitializesPackThatGainedPackGo proves an earlier rules-only record does not block initialization.
func TestUpgradeInitializesPackThatGainedPackGo(t *testing.T) {
	pack := writeGovernedPack(t)
	sys := defaultSystem()
	agent := initMinimalAgent(t, sys)
	attachPack(t, sys, agent, pack)
	writePackFixtureFile(t, filepath.Join(pack, "pack.go"), `package main

import hpack "github.com/usefused/harnest/sdk/go/pack"

var Pack = hpack.New(hpack.Config{SchemaVersion: 3}).Initialize(func(ctx *hpack.Context) (*hpack.ChangePlan, error) {
	return hpack.Plan(ctx.Files().WriteText("TEAM.md", "acme\n", hpack.Managed)), nil
})
`)
	if _, _, err := executeForTest(t, sys, "upgrade", agent, "--governance", pack); err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(agent, "TEAM.md")); err != nil || string(data) != "acme\n" {
		t.Fatalf("pack was not initialized: err=%v data=%q", err, data)
	}
}

// TestCompanyCLIBuildsAgentsButNotPacks checks both sides of a branded binary: its pack is implied and `pack` is absent.
func TestCompanyCLIBuildsAgentsButNotPacks(t *testing.T) {
	pack := writeGovernedPack(t)
	base := filepath.Join(t.TempDir(), "base")
	writePackFixtureFile(t, base, "STUB_BINARY_CONTENT")
	dist := t.TempDir()
	if _, _, err := executeForTest(t, defaultSystem(), "pack", "build", pack, "--output", dist, "--base-binary", base); err != nil {
		t.Fatal(err)
	}
	loaded, err := packbinary.Materialize(filepath.Join(dist, "acme"), t.TempDir())
	if err != nil || loaded == nil {
		t.Fatalf("materialize: %v", err)
	}
	branded := defaultSystem()
	branded.embeddedPack = loaded
	agent := initMinimalAgent(t, branded)
	if _, _, err := executeForTest(t, branded, "compile", agent, "--output", filepath.Join(t.TempDir(), "out")); err != nil {
		t.Fatalf("company CLI could not build its own agent: %v", err)
	}
	assertNeedsPack(t, defaultSystem(), "compile", agent, "--output", filepath.Join(t.TempDir(), "plain"))
	for _, sub := range []string{"init", "validate", "run", "build"} {
		_, _, err := executeForTest(t, branded, "pack", sub, pack)
		if err == nil || !strings.Contains(err.Error(), `unknown command "pack" for "acme"`) {
			t.Fatalf("company CLI accepted pack %s: %v", sub, err)
		}
	}
}
