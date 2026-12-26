// Tests for combining Go modules and settings, which the CLI tests cover only in outline.
package packagent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTree creates files below a new folder.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// compose combines two trees and returns a reader for the result.
func compose(t *testing.T, base, project map[string]string) (func(string) string, error) {
	t.Helper()
	dest := t.TempDir()
	err := Compose(Options{Pack: "original 1.0.0", Base: writeTree(t, base), Project: writeTree(t, project), Dest: dest})
	return func(name string) string {
		data, _ := os.ReadFile(filepath.Join(dest, filepath.FromSlash(name)))
		return string(data)
	}, err
}

// TestGoModulesAreJoined proves that a team's own packages and dependencies build in the pack's module.
func TestGoModulesAreJoined(t *testing.T) {
	read, err := compose(t, map[string]string{
		"config.yaml": "pack: true\n",
		"go.mod":      "module original\n\ngo 1.22\n\nrequire example.com/shared v1.0.0\n",
		"go.sum":      "example.com/shared v1.0.0 h1:a=\n",
	}, map[string]string{
		"config.yaml":    "kind: Agent\n",
		"go.mod":         "module sales\n\ngo 1.22\n\nrequire (\n\texample.com/shared v1.9.0\n\texample.com/extra v2.0.0 // indirect\n)\n",
		"go.sum":         "example.com/shared v1.0.0 h1:a=\nexample.com/extra v2.0.0 h1:b=\n",
		"lib/money/m.go": "package money\n",
		"tools/price.go": "package tools\n\nimport (\n\t\"example.com/extra\"\n\tm \"sales/lib/money\"\n)\n\nvar text = \"sales/lib/money\"\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	mod := read("go.mod")
	if !strings.Contains(mod, "module original") || !strings.Contains(mod, "example.com/extra v2.0.0") || strings.Contains(mod, "v1.9.0") {
		t.Errorf("go.mod:\n%s", mod)
	}
	if sum := read("go.sum"); strings.Count(sum, "\n") != 2 {
		t.Errorf("go.sum:\n%s", sum)
	}
	tool := read("tools/price.go")
	if !strings.Contains(tool, `m "original/lib/money"`) || !strings.Contains(tool, `text = "sales/lib/money"`) || !strings.Contains(tool, `"example.com/extra"`) {
		t.Errorf("tool:\n%s", tool)
	}
}

// TestSettingsFillGapsOnly checks empty, equal, nested, new and changed settings.
func TestSettingsFillGapsOnly(t *testing.T) {
	base := map[string]string{"config.yaml": "pack: true\nmetadata: {name: original}\nspec:\n  environment: {SMALL_MODEL: \"\", MODEL: big}\n  storage: {evals: {kind: sqlite}}\n"}
	read, err := compose(t, base, map[string]string{"config.yaml": "metadata: {name: sales}\nspec:\n  environment: {SMALL_MODEL: tiny, MODEL: 'big', TEAM: a}\n  storage: {sessions: {kind: redis}}\n"})
	if err != nil {
		t.Fatal(err)
	}
	config := read("config.yaml")
	for _, want := range []string{"name: sales", "SMALL_MODEL: tiny", "TEAM: a", "kind: redis", "kind: sqlite"} {
		if !strings.Contains(config, want) {
			t.Errorf("missing %q in:\n%s", want, config)
		}
	}
	if strings.Contains(config, "pack:") {
		t.Errorf("the team's agent must not become a pack:\n%s", config)
	}
	_, err = compose(t, base, map[string]string{"config.yaml": "spec:\n  environment: {MODEL: small}\n  storage: {evals: {kind: postgres}}\n"})
	var conflicts *ConflictError
	if !errors.As(err, &conflicts) || len(conflicts.Parts) != 2 {
		t.Fatalf("expected two conflicts, got %v", err)
	}
}

// TestVerifyComparesTheCompiledAgent covers each kind of change that file names cannot show.
func TestVerifyComparesTheCompiledAgent(t *testing.T) {
	original := []byte(`{"entrypoint":{"id":"original"},"agents":{"original":{"name":"original","instruction":{"file":"instructions.md"},"tools":["refund"]},"helper":{"name":"helper"}},
		"tools":{"refund":{"kind":"go"}},"runtime":{"features":{"memory":{}}}}`)
	current := func(change func(agent, root, runtime map[string]any)) map[string]any {
		root := map[string]any{"name": "sales", "instruction": map[string]any{"file": "instructions.md"}, "tools": []string{"refund", "price"}, "skills": []string{"tone"}}
		runtime := map[string]any{"features": map[string]any{"memory": map[string]any{}}, "auth": map[string]any{"mode": "header"}}
		agent := map[string]any{
			"entrypoint": map[string]any{"id": "sales"}, "runtime": runtime,
			"agents": map[string]any{"sales": root, "helper": map[string]any{"name": "helper"}, "extra": map[string]any{}},
			"tools":  map[string]any{"refund": map[string]any{"kind": "go"}, "price": map[string]any{}},
		}
		change(agent, root, runtime)
		return agent
	}
	cases := map[string]func(agent, root, runtime map[string]any){
		"":                           func(_, _, _ map[string]any) {},
		`tools: "refund"`:            func(agent, _, _ map[string]any) { agent["tools"].(map[string]any)["refund"] = "other" },
		`agents: "helper"`:           func(agent, _, _ map[string]any) { delete(agent["agents"].(map[string]any), "helper") },
		"root agent: instruction":    func(_, root, _ map[string]any) { root["instruction"] = "other" },
		"root agent: tools":          func(_, root, _ map[string]any) { root["tools"] = []string{"price"} },
		"root agent: outputPolicy":   func(_, root, _ map[string]any) { root["outputPolicy"] = map[string]any{} },
		"lifecycle: this agent adds": func(_, _, runtime map[string]any) { runtime["hooks"] = map[string]any{"before_model": "x"} },
	}
	for want, change := range cases {
		err := Verify("original 1.0.0", original, current(change))
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: got %v", want, err)
		}
	}
}
