// Writes the files behind `harnest add eval`: eval sets, custom criteria, and test_config.json updates.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/unitscaffold"
)

// addCustomEval writes a scorer to lib/ in the project's language, with the manifest its import needs.
func addCustomEval(command *cobra.Command, project, requested string) error {
	path, _, err := addUnitResource(command.OutOrStdout(), project, requested, customEvalScaffold(projectLanguage(project)))
	if err != nil {
		return err
	}
	fmt.Fprintf(command.OutOrStdout(), "Added eval %q at %s\n", requested, path)
	fmt.Fprintln(command.OutOrStdout(), "Next: implement the scorer and call it from Judge in lifecycle/evals_improvement, which scores live runs and `harnest test --evals`. "+
		"If that file is missing, run `harnest add lifecycle evals_improvement`.")
	return nil
}

// customEvalScaffold selects the scorer template of one language.
func customEvalScaffold(language string) agentResourceScaffold {
	extension := lifecycleExtension(language)
	return agentResourceScaffold{
		Kind: "eval", Directory: "lib", Extension: extension,
		Source: func(name string) string {
			return unitscaffold.Render("add/eval"+extension+".tmpl", map[string]any{"Name": name})
		},
	}
}

// addEvalResource applies the same root, naming, and no-overwrite rules as other resources.
func addEvalResource(project, requested string, choice evalScaffold, scoped bool) (string, error) {
	root, err := validatedAgentProject(project)
	if err != nil {
		return "", err
	}
	name, err := normalizedAgentResourceName(requested)
	if err != nil {
		return "", err
	}
	if err := validateAgentResourceCompatibility(root, agentResourceScaffold{Kind: "eval"}); err != nil {
		return "", err
	}
	return createEvalFiles(filepath.Join(root, "tests"), name, choice, scoped)
}

// createEvalFiles validates configuration before writing and rolls back a failed paired update.
func createEvalFiles(tests, name string, choice evalScaffold, scoped bool) (string, error) {
	// Minimal agents have no tests directory. Only roll back folders created here.
	created, err := prepareAgentResourceDirectory(tests, "tests")
	if err != nil {
		return "", err
	}
	path, err := writeEvalFiles(filepath.Join(tests, "evals"), name, choice, scoped)
	if err != nil && created {
		_ = os.Remove(tests)
	}
	return path, err
}

// writeEvalFiles publishes the suite and its criteria together without replacing a suite.
func writeEvalFiles(directory, name string, choice evalScaffold, scoped bool) (path string, returnErr error) {
	madeDirectory, err := prepareAgentResourceDirectory(directory, "tests/evals")
	if err != nil {
		return "", err
	}
	defer func() {
		if returnErr != nil && madeDirectory {
			_ = os.Remove(directory)
		}
	}()
	configName := "test_config.json"
	// Scoped eval sets write a dedicated <set>.test_config.json sidecar so their
	// criteria stay isolated from unrelated eval sets sharing tests/evals/test_config.json.
	if scoped {
		configName = name + ".test_config.json"
	}
	configPath := filepath.Join(directory, configName)
	previous, updated, err := evalConfigUpdate(configPath, choice)
	if err != nil {
		return "", err
	}
	contents, err := json.MarshalIndent(evalSetSource(name, choice), "", "  ")
	if err != nil {
		return "", err
	}
	path = filepath.Join(directory, name+".evalset.json")
	if err := createScaffoldFile(path, string(contents)+"\n"); err != nil {
		return "", err
	}
	if err := publishEvalConfig(configPath, previous, updated); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// evalConfigUpdate preserves all authored settings and never replaces an existing threshold.
func evalConfigUpdate(path string, choice evalScaffold) ([]byte, []byte, error) {
	previous, err := readRegularDependencyFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("read eval config: %w", err)
	}
	config := map[string]json.RawMessage{}
	if err == nil {
		if err := json.Unmarshal(previous, &config); err != nil {
			return nil, nil, fmt.Errorf("invalid eval config: %w", err)
		}
	}
	if config == nil {
		return nil, nil, fmt.Errorf("eval config must be a JSON object")
	}
	changed, err := addEvalCriterion(config, choice)
	if err != nil {
		return nil, nil, err
	}
	if !changed {
		return previous, previous, nil
	}
	updated, err := json.MarshalIndent(config, "", "  ")
	return previous, append(updated, '\n'), err
}

// addEvalCriterion adds only absent keys, including bounded simulator defaults when needed.
func addEvalCriterion(config map[string]json.RawMessage, choice evalScaffold) (bool, error) {
	criteria := map[string]json.RawMessage{}
	if value, ok := config["criteria"]; ok {
		if err := json.Unmarshal(value, &criteria); err != nil {
			return false, fmt.Errorf("eval criteria must be an object: %w", err)
		}
	}
	if criteria == nil {
		return false, fmt.Errorf("eval criteria must be a JSON object")
	}
	changed := false
	if _, exists := criteria[choice.ID]; !exists {
		criteria[choice.ID] = choice.Criterion
		encoded, err := json.Marshal(criteria)
		if err != nil {
			return false, err
		}
		config["criteria"] = encoded
		changed = true
	}
	_, camel := config["userSimulatorConfig"]
	_, snake := config["user_simulator_config"]
	if choice.Scenario && !camel && !snake {
		config["userSimulatorConfig"] = json.RawMessage(`{"type":"llm_backed","maxAllowedInvocations":4}`)
		changed = true
	}
	return changed, nil
}

// publishEvalConfig avoids overwrites on creation and detects edits made while scaffolding.
func publishEvalConfig(path string, previous, updated []byte) error {
	if bytes.Equal(previous, updated) {
		return nil
	}
	if previous == nil {
		return createScaffoldFile(path, string(updated))
	}
	current, err := readRegularDependencyFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, previous) {
		return fmt.Errorf("eval config changed while scaffolding; retry")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	return replaceRegularFileMode(path, updated, info.Mode().Perm())
}

// evalSetSource chooses evidence appropriate to static, multi-turn, or simulated metrics.
func evalSetSource(name string, choice evalScaffold) map[string]any {
	example := map[string]any{"evalId": name + "_case"}
	if choice.Scenario {
		example["conversationScenario"] = map[string]any{
			"startingPrompt":   "What is the capital of France?",
			"conversationPlan": "Ask for the capital of France, then ask for one landmark there. End when both questions are answered.",
		}
	} else {
		turns := []any{evalTurn("What is the capital of France?", "Paris is the capital of France.")}
		if choice.ID == "tool_trajectory_avg_score" {
			turns[0].(map[string]any)["intermediateData"] = map[string]any{
				"toolUses":      []any{map[string]any{"name": "replace_with_your_tool", "args": map[string]any{}}},
				"toolResponses": []any{},
			}
		}
		if choice.MultiTurn {
			turns = append(turns, evalTurn("Name one landmark there.", "The Eiffel Tower is in Paris."))
		}
		example["conversation"] = turns
	}
	return map[string]any{"eval_set_id": name, "name": name, "eval_cases": []any{example}}
}

// evalTurn emits native ADK content fields accepted by either framework's evaluator.
func evalTurn(prompt, answer string) map[string]any {
	return map[string]any{
		"userContent":   map[string]any{"role": "user", "parts": []any{map[string]any{"text": prompt}}},
		"finalResponse": map[string]any{"role": "model", "parts": []any{map[string]any{"text": answer}}},
	}
}
