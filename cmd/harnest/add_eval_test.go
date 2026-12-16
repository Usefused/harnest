package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestListEvalMetrics returns the canonical JSON catalog without a project or writes.
func TestListEvalMetrics(t *testing.T) {
	root := t.TempDir()
	output, _, err := executeForTest(t, defaultSystem(), "add", "eval", "--list-metrics", "--project", root)
	if err != nil {
		t.Fatal(err)
	}
	var actual []evalScaffold
	if err := json.Unmarshal([]byte(output), &actual); err != nil {
		t.Fatal(err)
	}
	expected, _ := evalScaffolds()
	if len(actual) != len(expected) || actual[len(actual)-1].ID != "custom" {
		t.Fatalf("unexpected presets: %s", output)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("listing changed the project: %v %v", entries, err)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "eval", "unwanted", "--list-metrics"); err == nil {
		t.Fatal("listing accepted an ignored resource name")
	}
}

// TestAddEvalCreatesPresets covers every CLI choice without initializing Python dependencies.
func TestAddEvalCreatesPresets(t *testing.T) {
	choices, err := evalScaffolds()
	if err != nil {
		t.Fatal(err)
	}
	for _, choice := range choices {
		t.Run(choice.ID, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "agent")
			if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
				t.Fatal(err)
			}
			output, _, err := executeForTest(t, defaultSystem(), "add", "eval", "my-eval", "--project", root, "--metric", choice.ID)
			if err != nil {
				t.Fatal(err)
			}
			if choice.ID == "custom" {
				source := string(mustReadTestFile(t, filepath.Join(root, "lib", "my_eval.py")))
				assertContainsAll(t, "custom scorer", source, []string{"@metric", "async def my_eval", "NotImplementedError"})
				if _, err := os.Stat(filepath.Join(root, "tests", "evals")); !os.IsNotExist(err) {
					t.Fatalf("custom wrote evals: %v", err)
				}
				return
			}
			assertBuiltinEvalScaffold(t, root, output, choice)
		})
	}
}

// assertBuiltinEvalScaffold checks the file contract without requiring a model or dependency setup.
func assertBuiltinEvalScaffold(t *testing.T, root, output string, choice evalScaffold) {
	t.Helper()
	assertContainsAll(t, "eval output", output, []string{choice.ID, choice.Backend, "<set>.test_config.json"})
	path := filepath.Join(root, "tests", "evals", "my_eval.evalset.json")
	var set map[string]any
	if err := json.Unmarshal(mustReadTestFile(t, path), &set); err != nil {
		t.Fatal(err)
	}
	if set["eval_set_id"] != "my_eval" {
		t.Fatal(set)
	}
	var config map[string]any
	if err := json.Unmarshal(mustReadTestFile(t, filepath.Join(root, "tests", "evals", "test_config.json")), &config); err != nil {
		t.Fatal(err)
	}
	if config["criteria"].(map[string]any)[choice.ID] == nil {
		t.Fatal(config)
	}
	if _, err := os.Stat(filepath.Join(root, ".harnest", "environments")); !os.IsNotExist(err) {
		t.Fatalf("scaffolding created environment: %v", err)
	}
}

// TestAddEvalInteractiveAliases exercises real command input, cancellation, and script conflicts.
func TestAddEvalInteractiveAliases(t *testing.T) {
	for _, flag := range []string{"--i", "-i", "--interactive"} {
		root := filepath.Join(t.TempDir(), "agent")
		if err := createScaffold(root, "agent"); err != nil {
			t.Fatal(err)
		}
		command := newRootCommand(defaultSystem(), "test-version")
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(&output)
		command.SetIn(strings.NewReader("14\n"))
		command.SetArgs([]string{"add", "eval", "quality", flag, "--project", root})
		if err := command.ExecuteContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertContainsAll(t, "picker", output.String(), []string{"Response text similarity", "Vertex evaluation service", "Custom metric"})
		assertFilesExist(t, root, []string{"lib/quality.py"})
	}
	for _, input := range []string{"", "q\n", "99\n", "made-up\n"} {
		root := filepath.Join(t.TempDir(), "agent")
		if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
			t.Fatal(err)
		}
		command := newRootCommand(defaultSystem(), "test-version")
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		command.SetIn(strings.NewReader(input))
		command.SetArgs([]string{"add", "eval", "quality", "--i", "--project", root})
		if err := command.Execute(); err == nil {
			t.Fatalf("accepted input %q", input)
		}
		if _, err := os.Stat(filepath.Join(root, "tests", "evals")); !os.IsNotExist(err) {
			t.Fatalf("cancelled command wrote files: %v", err)
		}
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "eval", "quality", "--i", "--metric", "custom"); err == nil {
		t.Fatal("accepted conflicting options")
	}
}

// TestAddEvalPreservesConfigAndRejectsCollisions protects authored scores, custom metrics, and files.
func TestAddEvalPreservesConfigAndRejectsCollisions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agent")
	if err := createScaffold(root, "agent"); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "tests", "evals", "test_config.json")
	original := `{"criteria":{"response_match_score":0.91},"customMetrics":{"company":{"codeConfig":{"name":"harnest.lib.company.score"}}},"customField":{"keep":true}}`
	if err := os.WriteFile(configPath, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "eval", "first", "--project", root); err != nil {
		t.Fatal(err)
	}
	if string(mustReadTestFile(t, configPath)) != original {
		t.Fatal("rewrote existing criterion")
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "eval", "second", "--project", root, "--metric", "safety_v1"); err != nil {
		t.Fatal(err)
	}
	after := mustReadTestFile(t, configPath)
	assertContainsAll(t, "merged config", string(after), []string{"0.91", "harnest.lib.company.score", "customField", "safety_v1"})
	for _, name := range []string{"second", "../outside", "class"} {
		if _, _, err := executeForTest(t, defaultSystem(), "add", "eval", name, "--project", root); err == nil {
			t.Fatalf("accepted collision or invalid name %q", name)
		}
		if !bytes.Equal(after, mustReadTestFile(t, configPath)) {
			t.Fatal("failed command changed config")
		}
	}
}

// TestAddEvalRejectsInvalidConfig leaves malformed configuration untouched.
func TestAddEvalRejectsInvalidConfig(t *testing.T) {
	for _, content := range []string{"not json", "null", "[]", `{"criteria":null}`, `{"criteria":[]}`} {
		root := filepath.Join(t.TempDir(), "agent")
		if err := createScaffold(root, "agent"); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "tests", "evals", "test_config.json")
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := executeForTest(t, defaultSystem(), "add", "eval", "quality", "--project", root); err == nil {
			t.Fatalf("accepted %q", content)
		}
		if _, err := os.Stat(filepath.Join(root, "tests", "evals", "quality.evalset.json")); !os.IsNotExist(err) {
			t.Fatalf("left partial eval: %v", err)
		}
	}
}

// TestAddEvalRejectsLegacyOrLinkedParents guards against split suites and redirected writes.
func TestAddEvalRejectsLegacyOrLinkedParents(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(root, "evals")
	if err := os.Mkdir(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	add := func() error {
		_, _, err := executeForTest(t, defaultSystem(), "add", "eval", "quality", "--project", root)
		return err
	}
	if err := add(); err == nil || !strings.Contains(err.Error(), "harnest upgrade") {
		t.Fatalf("expected upgrade guidance, got %v", err)
	}
	outside := t.TempDir()
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "tests")); err != nil {
		t.Fatal(err)
	}
	if err := add(); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected linked parent rejection, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "evals")); !os.IsNotExist(err) {
		t.Fatalf("external directory changed: %v", err)
	}
}

// TestAddEvalRejectsConfigLinks prevents edits outside the project.
func TestAddEvalRejectsConfigLinks(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agent")
	if err := createScaffold(root, "agent"); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(external, []byte(`{"criteria":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "tests", "evals", "test_config.json")
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink(external, path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "add", "eval", "quality", "--project", root); err == nil {
		t.Fatal("accepted config symlink")
	}
	if string(mustReadTestFile(t, external)) != `{"criteria":{}}` {
		t.Fatal("changed external config")
	}
}

// TestAddEvalScopedWritesPerSetConfig isolates criteria in <set>.test_config.json sidecars.
func TestAddEvalScopedWritesPerSetConfig(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", root, "--minimal"); err != nil {
		t.Fatal(err)
	}
	toolOut, _, err := executeForTest(t, defaultSystem(), "add", "eval", "tool-calls", "--project", root, "--metric", "tool_trajectory_avg_score", "--scoped")
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "scoped tool eval output", toolOut, []string{"tool_trajectory_avg_score", "tests/evals/tool_calls.test_config.json"})
	if _, _, err := executeForTest(t, defaultSystem(), "add", "eval", "answer-quality", "--project", root, "--metric", "final_response_match_v2", "--scoped"); err != nil {
		t.Fatal(err)
	}
	// Shared tests/evals/test_config.json must not be created when every set is scoped.
	if _, err := os.Stat(filepath.Join(root, "tests", "evals", "test_config.json")); !os.IsNotExist(err) {
		t.Fatalf("scoped eval unexpectedly created shared test_config.json: %v", err)
	}
	assertScopedEvalCriteria(t, filepath.Join(root, "tests", "evals", "tool_calls.test_config.json"), "tool_trajectory_avg_score", "final_response_match_v2")
	assertScopedEvalCriteria(t, filepath.Join(root, "tests", "evals", "answer_quality.test_config.json"), "final_response_match_v2", "tool_trajectory_avg_score")
	if _, _, err := executeForTest(t, defaultSystem(), "add", "eval", "custom-metric", "--project", root, "--metric", "custom", "--scoped"); err == nil {
		t.Fatal("accepted --scoped with --metric custom")
	}
}

// assertScopedEvalCriteria checks that a sidecar config includes only its own metric.
func assertScopedEvalCriteria(t *testing.T, path, present, absent string) {
	t.Helper()
	var config map[string]any
	if err := json.Unmarshal(mustReadTestFile(t, path), &config); err != nil {
		t.Fatal(err)
	}
	criteria := config["criteria"].(map[string]any)
	if criteria[present] == nil || criteria[absent] != nil {
		t.Fatalf("%s criteria = %v, want %q without %q", path, criteria, present, absent)
	}
}
