// Tests moving spec.learning from config.yaml into lifecycle/ without touching the rest of the file.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/engine"
)

const learningConfigHead = `apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: old-agent # keep this comment
spec:
  framework:
    name: harnest
`

const learningConfigTail = `  # Where the agent runs.
  interfaces:
    cli: true
`

// writeLearningProject writes a project with the given block between two other settings.
func writeLearningProject(t *testing.T, block string) string {
	t.Helper()
	dir := t.TempDir()
	writeE2EFile(t, filepath.Join(dir, "config.yaml"), learningConfigHead+block+learningConfigTail, 0o644)
	writeE2EFile(t, filepath.Join(dir, "instructions.md"), "Help.\n", 0o644)
	writeE2EFile(t, filepath.Join(dir, "agent-card.yaml"), renderNativeStarterAgentCardYAML("old-agent"), 0o644)
	return dir
}

// readProjectFile returns a file, or "" when it does not exist.
func readProjectFile(dir, rel string) string {
	raw, _ := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	return string(raw)
}

// TestUpgradeMovesLearning covers each kind of block and what the generated file keeps from it.
func TestUpgradeMovesLearning(t *testing.T) {
	for name, tc := range map[string]struct {
		block   string
		wants   []string
		reports string
	}{
		"switch on":  {"  learning:\n    skills: true\n", []string{"SameToolSequence(5)", "Capture: harnest.CaptureWorkflow", "Scope: harnest.ScopeAgent"}, "SMALL_MODEL"},
		"user scope": {"  learning:\n    skills: {mode: propose, scope: user}\n", []string{"Scope: harnest.ScopeUser"}, "SMALL_MODEL"},
		"policy": {"  # Learn from good runs.\n  learning:\n    skills:\n      enabled: true\n      requireOutcome: true\n      minSuccessfulRuns: 3\n      scope: team\n      evaluation: required\n",
			[]string{"SameToolSequence(3)", `run.Outcome != "succeeded"`, "OnProposal: harnest.SaveProposal", "Scope: harnest.ScopeUser"}, "separate for each team"},
		"automatic":  {"  learning:\n    skills: {mode: automatic}\n", []string{"OnProposal: harnest.SaveProposal"}, "call ReleaseSkill from OnProposal"},
		"switch off": {"  learning: {skills: false}\n", nil, "Removed spec.learning"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := writeLearningProject(t, tc.block)
			out, _, err := executeForTest(t, defaultSystem(), "upgrade", dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := readProjectFile(dir, "config.yaml"); got != learningConfigHead+learningConfigTail {
				t.Errorf("other settings changed:\n%s", got)
			}
			source := readProjectFile(dir, "lifecycle/skills_improvement.go")
			if (source == "") != (tc.wants == nil) {
				t.Errorf("unexpected lifecycle file: %q", source)
			}
			for _, want := range tc.wants {
				if !strings.Contains(source, want) {
					t.Errorf("missing %q in:\n%s", want, source)
				}
			}
			if !strings.Contains(out, tc.reports) {
				t.Errorf("missing %q in output: %s", tc.reports, out)
			}
			if tc.wants != nil {
				if err := compileProjectForError(t, dir); err != nil {
					t.Errorf("the upgraded project does not compile: %v", err)
				}
			}
		})
	}
}

// TestUpgradeLearningDryRun previews without writing, and the old block names the command that moves it.
func TestUpgradeLearningDryRun(t *testing.T) {
	dir := writeLearningProject(t, "  learning:\n    skills: true\n")
	before := readProjectFile(dir, "config.yaml")
	out, _, err := executeForTest(t, defaultSystem(), "upgrade", dir, "--dry-run")
	if err != nil || !strings.Contains(out, "Would add lifecycle/skills_improvement.go") {
		t.Fatalf("out=%s err=%v", out, err)
	}
	if readProjectFile(dir, "config.yaml") != before || readProjectFile(dir, "lifecycle/skills_improvement.go") != "" {
		t.Error("a dry run must not write")
	}
	if _, err := engine.LoadBundle(dir); err == nil || !strings.Contains(err.Error(), "harnest upgrade") {
		t.Errorf("the old block must name the command, got %v", err)
	}
}

// TestInitWritesBackgroundFiles covers the default language, the others, and --minimal.
func TestInitWritesBackgroundFiles(t *testing.T) {
	for lang, extension := range map[string]string{"": ".go", "go": ".go", "py": ".py", "ts": ".ts"} {
		dir := filepath.Join(t.TempDir(), "agent")
		args := []string{"init", dir}
		if lang != "" {
			args = append(args, "--lang", lang)
		}
		if _, _, err := executeForTest(t, defaultSystem(), args...); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"models", "skills_improvement"} {
			if readProjectFile(dir, "lifecycle/"+name+extension) == "" {
				t.Errorf("--lang %q did not write lifecycle/%s%s", lang, name, extension)
			}
		}
	}
}

// TestMinimalInitCanAddThemLater covers --minimal, and adding the same file to an existing project.
func TestMinimalInitCanAddThemLater(t *testing.T) {
	minimal := filepath.Join(t.TempDir(), "agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", minimal, "--lang", "python", "--minimal"); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(minimal, "go.mod")) || fileExists(filepath.Join(minimal, "lifecycle")) {
		t.Error("--minimal must stay free of background files")
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "lifecycle", "skills_improvement", "--project", minimal); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readProjectFile(minimal, "lifecycle/skills_improvement.py"), "lifecycle.skills_improvement") {
		t.Error("add must write the same file init does")
	}
}
