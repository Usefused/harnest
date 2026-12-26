// Verifies that lifecycle features work in a different language than the project's agent.
package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestLifecycleFeaturesMixLanguages verifies that a feature compiles to the same IR in another language than the agent.
func TestLifecycleFeaturesMixLanguages(t *testing.T) {
	requireTool(t, "go")
	requireTool(t, "python3")
	for _, mix := range []struct{ agent, feature, own string }{{"python", "go", ".py"}, {"go", "python", ".go"}} {
		t.Run(mix.agent+" agent with "+mix.feature+" memory", func(t *testing.T) {
			project := initProjectForTest(t, "agent", "--lang", mix.agent)
			want := compileProjectForTest(t, project).Runtime.Features
			if err := os.Remove(filepath.Join(project, "lifecycle", "memory"+mix.own)); err != nil {
				t.Fatal(err)
			}
			stdout, stderr, err := executeForTest(t, defaultSystem(), "add", "lifecycle", "memory", "--lang", mix.feature, "--project", project)
			// The models file exists in the project's own language, so no hint may ask for another one.
			if err != nil || strings.Contains(stdout, "add lifecycle models") {
				t.Fatalf("add lifecycle memory: %v\n%s%s", err, stdout, stderr)
			}
			if got := compileProjectForTest(t, project).Runtime.Features; !reflect.DeepEqual(got, want) {
				t.Fatalf("features = %+v, want %+v", got, want)
			}
		})
	}
}

// TestLifecycleFeatureInTwoLanguagesIsRefused verifies that no registration is dropped silently.
func TestLifecycleFeatureInTwoLanguagesIsRefused(t *testing.T) {
	requireTool(t, "go")
	requireTool(t, "python3")
	project := initProjectForTest(t, "agent")
	writeTestFile(t, project, "lifecycle/notes.py", renderLifecycleDefault("memory", "python"))
	_, stderr, err := executeForTest(t, defaultSystem(), "compile", project, "--output", filepath.Join(t.TempDir(), "out"))
	if err == nil || !strings.Contains(err.Error()+stderr, "runtime.features.memory is registered more than once") {
		t.Fatalf("expected a conflict error, got %v\n%s", err, stderr)
	}
}
