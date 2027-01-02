// Compiles generated projects end to end to protect lifecycle authoring in every supported language.
package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// initProjectForTest creates one project with harnest init and returns its directory.
func initProjectForTest(t *testing.T, name string, args ...string) string {
	t.Helper()
	project := filepath.Join(t.TempDir(), name)
	if _, stderr, err := executeForTest(t, defaultSystem(), append([]string{"init", project}, args...)...); err != nil {
		t.Fatalf("init %v: %v\n%s", args, err, stderr)
	}
	return project
}

// compileProjectForTest compiles a project and decodes the IR it produced.
func compileProjectForTest(t *testing.T, project string) *agentir.Document {
	t.Helper()
	output := filepath.Join(t.TempDir(), "out")
	if _, stderr, err := executeForTest(t, defaultSystem(), "compile", project, "--output", output); err != nil {
		t.Fatalf("compile %s: %v\n%s", project, err, stderr)
	}
	raw, err := os.ReadFile(filepath.Join(output, "agent-ir.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := agentir.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// requireTool skips a language scenario on hosts without its toolchain.
func requireTool(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s is not installed", name)
	}
}

// TestFreshPythonProjectCompiles covers an agent.py that declares no tools, which is what init writes.
func TestFreshPythonProjectCompiles(t *testing.T) {
	requireTool(t, "python3")
	doc := compileProjectForTest(t, initProjectForTest(t, "py-agent", "--lang", "python", "--minimal"))
	if doc.Entrypoint.ID != "py-agent" {
		t.Fatalf("unexpected entrypoint: %+v", doc.Entrypoint)
	}
}

// TestAddLifecycleTypeScriptCompiles verifies the TypeScript starter bundles and registers its hook.
func TestAddLifecycleTypeScriptCompiles(t *testing.T) {
	requireTool(t, "node")
	ensureTestEsbuildOnPath(t)
	requireTool(t, "esbuild")
	project := initProjectForTest(t, "ts-agent", "--lang", "ts", "--minimal")
	if _, stderr, err := executeForTest(t, defaultSystem(), "add", "lifecycle", "audit", "--project", project); err != nil {
		t.Fatalf("add lifecycle: %v\n%s", err, stderr)
	}
	assertRequiredFilesExist(t, project, []string{"lifecycle/audit.ts"})
	if doc := compileProjectForTest(t, project); len(doc.Runtime.Hooks["before_model"]) != 1 {
		t.Fatalf("expected one before_model hook, got %+v", doc.Runtime.Hooks)
	}
}

// TestLifecycleRuntimeSettingsReachIR verifies Go settings survive with and without an agent.go root.
func TestLifecycleRuntimeSettingsReachIR(t *testing.T) {
	requireTool(t, "go")
	source := `package lifecycle

import "github.com/usefused/harnest/sdk/go/harnest"

func init() {
	harnest.Lifecycle.SkillsImprovement(harnest.SkillsImprovementConfig{Decide: harnest.SameToolSequence(4)})
	harnest.Lifecycle.ServerConfig(harnest.ServerConfig{A2A: true, MaxConcurrentRequests: 7})
}
`
	for _, flags := range [][]string{{"--minimal"}, {"--lang", "go", "--minimal"}} {
		project := initProjectForTest(t, "agent", flags...)
		writeE2EFile(t, filepath.Join(project, "lifecycle", "settings.go"), source, 0o644)
		runtime := compileProjectForTest(t, project).Runtime
		if decide := runtime.Features[agentir.FeatureSkillsImprovement].Steps["decide"]; decide.With["runs"] != 4.0 {
			t.Fatalf("init %v: skill learning was dropped: %+v", flags, runtime.Features)
		}
		if limit := runtime.Server.MaxConcurrentRequests; !runtime.Server.A2A || limit == nil || *limit != 7 {
			t.Fatalf("init %v: server settings were dropped: %+v", flags, runtime.Server)
		}
	}
}

// TestExplicitZeroSettingsAreKept checks that a zero written in lifecycle code is reported instead of replaced by a default.
func TestExplicitZeroSettingsAreKept(t *testing.T) {
	doc := &agentir.Document{}
	app := `{"apiVersion":"harnest.dev/ir/v1","runtime":{"features":{"memory":{
		"settings":{"idleMinutes":0},"steps":{"when":{"builtin":"every_turns","with":{"turns":0}}}}}}}`
	if _, err := applyDescribedAppOverlay(doc, []byte(app)); err != nil {
		t.Fatal(err)
	}
	memory := doc.Runtime.Features[agentir.FeatureMemory]
	if memory.Settings["idleMinutes"] != 0.0 || memory.Steps["when"].With["turns"] != 0.0 {
		t.Fatalf("zero values were dropped: %+v", memory)
	}
}

// TestDescribedAppRejectsUnknownFields verifies a setting from a newer SDK fails instead of disappearing.
func TestDescribedAppRejectsUnknownFields(t *testing.T) {
	doc := &agentir.Document{}
	_, err := applyDescribedAppOverlay(doc, []byte(`{"apiVersion":"harnest.dev/ir/v1","runtime":{"futureFeature":{}}}`))
	if err == nil || !strings.Contains(err.Error(), "futureFeature") {
		t.Fatalf("expected the unknown field to be named, got %v", err)
	}
}
