// Tests the lifecycle files that `harnest init` writes and `harnest add lifecycle` brings back.
package main

import (
	"errors"
	"go/format"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// lifecycleFilesFor lists the default lifecycle files with the extension of one language.
func lifecycleFilesFor(extension string) []string {
	paths := make([]string, 0, len(lifecycleDefaults))
	for _, name := range lifecycleDefaults {
		paths = append(paths, "lifecycle/"+name+extension)
	}
	return paths
}

// requireLifecycleToolchain skips a language that this host cannot compile.
func requireLifecycleToolchain(t *testing.T, language string) {
	t.Helper()
	switch language {
	case "python":
		requireTool(t, "python3")
	case "ts":
		requireTool(t, "node")
		ensureTestEsbuildOnPath(t)
		requireTool(t, "esbuild")
	default:
		requireTool(t, "go")
	}
}

// TestInitWritesTheSameLifecycleInEveryLanguage verifies the default files exist, compile and describe equal features.
func TestInitWritesTheSameLifecycleInEveryLanguage(t *testing.T) {
	cases := []struct {
		name, language, extension string
		flags                     []string
	}{
		{"default", "go", ".go", nil},
		{"go", "go", ".go", []string{"--lang", "go"}},
		{"example", "go", ".go", []string{"--example"}},
		{"python", "python", ".py", []string{"--lang", "py"}},
		{"typescript", "ts", ".ts", []string{"--lang", "ts"}},
	}
	var want *agentir.Document
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireLifecycleToolchain(t, tc.language)
			project := initProjectForTest(t, "agent", tc.flags...)
			assertRequiredFilesExist(t, project, lifecycleFilesFor(tc.extension))
			doc := compileProjectForTest(t, project)
			assertDefaultLifecycle(t, doc)
			// The first language sets the standard for the others.
			if want == nil {
				want = doc
				return
			}
			if !reflect.DeepEqual(doc.Runtime.Features, want.Runtime.Features) {
				t.Fatalf("features differ from Go:\n got %+v\nwant %+v", doc.Runtime.Features, want.Runtime.Features)
			}
			for _, role := range []string{"small", "decision"} {
				if !reflect.DeepEqual(doc.Models[role], want.Models[role]) {
					t.Fatalf("%s model differs from Go:\n got %+v\nwant %+v", role, doc.Models[role], want.Models[role])
				}
			}
		})
	}
}

// assertDefaultLifecycle checks that every feature uses only Harnest's steps and keeps its scores.
func assertDefaultLifecycle(t *testing.T, doc *agentir.Document) {
	t.Helper()
	if len(doc.Runtime.Features) != 4 {
		t.Fatalf("expected four features, got %+v", doc.Runtime.Features)
	}
	for feature, spec := range doc.Runtime.Features {
		for step, fn := range spec.Steps {
			if fn.Builtin == "" {
				t.Fatalf("%s.%s must use Harnest's version, got %+v", feature, step, fn)
			}
		}
	}
	if doc.Runtime.ModelRoles.ID("small") != "small" || doc.Runtime.ModelRoles.ID("decision") != "decision" {
		t.Fatalf("unexpected model roles: %+v", doc.Runtime.ModelRoles)
	}
	assertNoDefaultMemory(t, doc)
	if doc.Runtime.Storage.Evals.Kind != "sqlite" {
		t.Fatalf("scores must be stored in sqlite, got %+v", doc.Runtime.Storage)
	}
}

// assertNoDefaultMemory checks that Harnest neither says what a memory is nor keeps one.
func assertNoDefaultMemory(t *testing.T, doc *agentir.Document) {
	t.Helper()
	memory := doc.Runtime.Features[agentir.FeatureMemory]
	if memory.Connected(agentir.StepSave) || memory.Connected(agentir.StepLoad) || memory.Settings != nil || doc.Runtime.Storage.Memory != nil {
		t.Fatalf("what a memory is and where it goes is the project's choice, got %+v in %+v", memory, doc.Runtime.Storage)
	}
}

// TestMinimalInitHasNoLifecycle verifies --minimal needs no toolchain, store or model variables.
func TestMinimalInitHasNoLifecycle(t *testing.T) {
	project := initProjectForTest(t, "agent", "--minimal")
	assertForbiddenFilesAbsent(t, project, []string{"lifecycle", "go.mod", ".harnest"})
	config := string(mustReadTestFile(t, filepath.Join(project, "config.yaml")))
	if strings.Contains(config, "SMALL_MODEL") || strings.Contains(config, "storage:") {
		t.Fatalf("--minimal must not configure lifecycle features:\n%s", config)
	}
}

// TestDefaultLifecycleGoFilesAreFormatted keeps generated Go files unchanged by gofmt.
func TestDefaultLifecycleGoFilesAreFormatted(t *testing.T) {
	for _, name := range lifecycleDefaults {
		source := renderLifecycleDefault(name, "go")
		formatted, err := format.Source([]byte(source))
		if err != nil || string(formatted) != source {
			t.Fatalf("%s.go is not formatted (%v)", name, err)
		}
	}
}

// TestDeletedLifecycleFileTurnsTheFeatureOffAndAddBringsItBack covers the switch that a file is.
func TestDeletedLifecycleFileTurnsTheFeatureOffAndAddBringsItBack(t *testing.T) {
	cases := []struct{ language, extension, feature, argument string }{
		{"go", ".go", "memory", "memory"},
		{"python", ".py", "evals_improvement", "evals-improvement"},
		{"ts", ".ts", "skills_improvement", "skills_improvement"},
	}
	for _, tc := range cases {
		t.Run(tc.language, func(t *testing.T) {
			requireLifecycleToolchain(t, tc.language)
			project := initProjectForTest(t, "agent", "--lang", tc.language)
			path := filepath.Join(project, "lifecycle", tc.feature+tc.extension)
			original := string(mustReadTestFile(t, path))
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			doc := compileProjectForTest(t, project)
			if _, on := doc.Runtime.Features[tc.feature]; on || len(doc.Runtime.Features) != 3 {
				t.Fatalf("%s must be off without its file: %+v", tc.feature, doc.Runtime.Features)
			}
			if _, stderr, err := executeForTest(t, defaultSystem(), "add", "lifecycle", tc.argument, "--project", project); err != nil {
				t.Fatalf("add lifecycle: %v\n%s", err, stderr)
			}
			if restored := string(mustReadTestFile(t, path)); restored != original {
				t.Fatalf("add must restore the default file, got:\n%s", restored)
			}
		})
	}
}

// TestAddLifecycleDefaultExplainsWhatIsMissing verifies a project from before these files gets a useful next step.
func TestAddLifecycleDefaultExplainsWhatIsMissing(t *testing.T) {
	requireTool(t, "go")
	project := initProjectForTest(t, "agent", "--minimal")
	steps := []struct{ name, want string }{
		{"memory", "harnest add lifecycle models"},
		{"models", "set SMALL_MODEL and DECISION_MODEL"},
	}
	for _, step := range steps {
		stdout, stderr, err := executeForTest(t, defaultSystem(), "add", "lifecycle", step.name, "--project", project)
		if err != nil || !strings.Contains(stdout, step.want) {
			t.Fatalf("add lifecycle %s: %v\n%s%s", step.name, err, stdout, stderr)
		}
	}
	// The models exist now, so the project's own store is what is missing.
	if next := lifecycleDefaultNext(project, "memory", "go"); !strings.Contains(next, "connect your own Save and Load") {
		t.Fatalf("expected a hint about the project's own store, got %q", next)
	}
	if doc := compileProjectForTest(t, project); len(doc.Runtime.Features) != 1 {
		t.Fatalf("expected only memory, got %+v", doc.Runtime.Features)
	}
}

// TestInitKeepsLocalDataOutOfGit asks git itself which files of a used project it would commit.
func TestInitKeepsLocalDataOutOfGit(t *testing.T) {
	requireTool(t, "git")
	for _, flags := range [][]string{nil, {"--minimal"}, {"--lang", "py"}, {"--lang", "ts"}} {
		project := initProjectForTest(t, "agent", flags...)
		for _, name := range []string{"memory.db", "sessions.db", "evals.db", "skills.db"} {
			writeTestFile(t, project, ".harnest/"+name, "user data")
		}
		command := exec.Command("git", "init", "--quiet")
		command.Dir = project
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		command = exec.Command("git", "ls-files", "--others", "--exclude-standard")
		command.Dir = project
		out, err := command.Output()
		if err != nil {
			t.Fatal(err)
		}
		if listed := string(out); strings.Contains(listed, ".harnest/") || !strings.Contains(listed, "config.yaml") {
			t.Fatalf("init %v: git would commit:\n%s", flags, listed)
		}
	}
}

// TestInitLeavesAnExistingGitignoreAlone verifies init never replaces a file that is already there.
func TestInitLeavesAnExistingGitignoreAlone(t *testing.T) {
	project := filepath.Join(t.TempDir(), "agent")
	path := writeTestFile(t, project, ".gitignore", "mine\n")
	if _, _, err := executeForTest(t, defaultSystem(), "init", project); err == nil {
		t.Fatal("init must refuse a folder with files")
	}
	if got := string(mustReadTestFile(t, path)); got != "mine\n" {
		t.Fatalf("existing .gitignore changed to %q", got)
	}
}

// TestFreshCloneCompiles verifies that nothing in the ignored folder is needed to build.
func TestFreshCloneCompiles(t *testing.T) {
	for _, language := range []string{"go", "python", "ts"} {
		t.Run(language, func(t *testing.T) {
			requireLifecycleToolchain(t, language)
			project := initProjectForTest(t, "agent", "--lang", language)
			if err := os.RemoveAll(filepath.Join(project, ".harnest")); err != nil {
				t.Fatal(err)
			}
			assertDefaultLifecycle(t, compileProjectForTest(t, project))
		})
	}
}

// TestInitWarnsWithoutGo verifies the warning appears only for projects that contain Go code.
func TestInitWarnsWithoutGo(t *testing.T) {
	sys := defaultSystem()
	sys.lookPath = func(string) (string, error) { return "", errors.New("not found") }
	cases := []struct {
		flags []string
		warns bool
	}{
		{nil, true},
		{[]string{"--lang", "go", "--minimal"}, true},
		{[]string{"--minimal"}, false},
		{[]string{"--lang", "py"}, false},
		{[]string{"--lang", "ts"}, false},
	}
	for _, tc := range cases {
		project := filepath.Join(t.TempDir(), "agent")
		_, stderr, err := executeForTest(t, sys, append([]string{"init", project}, tc.flags...)...)
		if err != nil {
			t.Fatalf("init %v: %v", tc.flags, err)
		}
		if warned := strings.Contains(stderr, "--lang py") && strings.Contains(stderr, "--minimal"); warned != tc.warns {
			t.Fatalf("init %v: warned=%v, want %v\n%s", tc.flags, warned, tc.warns, stderr)
		}
	}
}

// TestAddLifecycleProtectsUserData adds the ignore rule to a project without one, and never edits a team's own file.
func TestAddLifecycleProtectsUserData(t *testing.T) {
	project := initProjectForTest(t, "agent", "--minimal")
	ignore := filepath.Join(project, ".gitignore")
	if err := os.RemoveAll(ignore); err != nil {
		t.Fatal(err)
	}
	add := func(name string) string {
		t.Helper()
		out, _, err := executeForTest(t, defaultSystem(), "add", "lifecycle", name, "--project", project)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := add("memory"); !strings.Contains(out, "Added .gitignore") || string(mustReadTestFile(t, ignore)) != starterGitignore {
		t.Errorf("memory without .gitignore: %s", out)
	}
	if out := add("compaction"); strings.Contains(out, ".gitignore") {
		t.Errorf("nothing was left to say: %s", out)
	}
	writeE2EFile(t, ignore, "mine\n", 0o644)
	if out := add("evals_improvement"); !strings.Contains(out, "Add .harnest/ to .gitignore") || string(mustReadTestFile(t, ignore)) != "mine\n" {
		t.Errorf("a team's own .gitignore: %s", out)
	}
}
