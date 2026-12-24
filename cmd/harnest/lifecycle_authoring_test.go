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

// TestAddLifecycleFollowsProjectLanguage verifies the generated hook compiles into the IR of each kind of project.
func TestAddLifecycleFollowsProjectLanguage(t *testing.T) {
	cases := []struct {
		name, tool, extension string
		init, add             []string
	}{
		{"python root", "python3", ".py", []string{"--lang", "python", "--minimal"}, nil},
		{"config only python", "python3", ".py", []string{"--minimal"}, []string{"--lang", "python"}},
		{"config only default", "go", ".go", []string{"--minimal"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireTool(t, tc.tool)
			project := initProjectForTest(t, "agent", tc.init...)
			args := append([]string{"add", "lifecycle", "audit", "--project", project}, tc.add...)
			if _, stderr, err := executeForTest(t, defaultSystem(), args...); err != nil {
				t.Fatalf("add lifecycle: %v\n%s", err, stderr)
			}
			assertRequiredFilesExist(t, project, []string{"lifecycle/audit" + tc.extension})
			compileProjectForTest(t, project)
		})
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
	if doc := compileProjectForTest(t, project); len(doc.Runtime.Hooks["after_invoke"]) != 1 {
		t.Fatalf("expected one after_invoke hook, got %+v", doc.Runtime.Hooks)
	}
}

// TestAddLifecycleRefusesAnotherLanguage verifies an explicit language cannot break or be ignored by the build.
func TestAddLifecycleRefusesAnotherLanguage(t *testing.T) {
	project := initProjectForTest(t, "agent", "--lang", "python", "--minimal")
	for _, language := range []string{"go", "ts", "ruby"} {
		_, _, err := executeForTest(t, defaultSystem(), "add", "lifecycle", "audit", "--project", project, "--lang", language)
		if err == nil || !strings.Contains(err.Error(), "--lang") {
			t.Fatalf("expected --lang %s to be refused, got %v", language, err)
		}
	}
	assertForbiddenFilesAbsent(t, project, []string{"lifecycle/audit.go", "lifecycle/audit.ts", "go.mod"})
}

// TestLifecycleRuntimeSettingsReachIR verifies Go settings survive with and without an agent.go root.
func TestLifecycleRuntimeSettingsReachIR(t *testing.T) {
	requireTool(t, "go")
	source := `package lifecycle

import "github.com/usefused/harnest/sdk/go/harnest"

func init() {
	harnest.RegisterSkillLearning(harnest.SkillLearningConfig{Enabled: true, MinSuccesses: 4})
	harnest.RegisterServerConfig(harnest.ServerConfig{A2A: true, MaxConcurrentRequests: 7})
}
`
	for _, flags := range [][]string{{"--minimal"}, {"--lang", "go", "--minimal"}} {
		project := initProjectForTest(t, "agent", flags...)
		writeE2EFile(t, filepath.Join(project, "lifecycle", "settings.go"), source, 0o644)
		runtime := compileProjectForTest(t, project).Runtime
		if runtime.Learning == nil || !runtime.Learning.SkillsEnabled || runtime.Learning.MinSuccessfulRuns != 4 {
			t.Fatalf("init %v: skill learning was dropped: %+v", flags, runtime.Learning)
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
