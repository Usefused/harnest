// Test evaluation declarations against the same fixtures as the Python runtime.
package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestEvaluationConfig loads real YAML to catch coercion, omission and ordering differences.
func TestEvaluationConfig(t *testing.T) {
	var cases []struct {
		Name       string
		Evaluation json.RawMessage
		Valid      bool
		Runners    []string
	}
	raw, err := os.ReadFile("../tests/fixtures/evaluation-config.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			dir := writeAgent(t, t.TempDir(), "demo", true)
			config := filepath.Join(dir, "config.yaml")
			base, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, config, string(base)+"  evaluation: "+string(c.Evaluation)+"\n")
			bundle, err := LoadBundle(dir)
			if (err == nil) != c.Valid {
				t.Fatalf("want valid=%v, got %v", c.Valid, err)
			}
			var names []string
			if err == nil {
				for _, runner := range bundle.Config.Spec.Evaluation.EffectiveRunners() {
					names = append(names, runner.Name)
				}
			}
			if !slices.Equal(names, c.Runners) {
				t.Fatalf("got runners %v, want %v", names, c.Runners)
			}
		})
	}
}
