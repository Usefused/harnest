// Tests evaluation configuration validation and default runner selection for native Harnest bundles.
package engine

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestEvaluationConfig verifies strict YAML decoding, runner defaults, and validation rules for spec.evaluation.
func TestEvaluationConfig(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		valid   bool
		runners []string
	}{
		{"omitted", "", true, []string{BuiltinEvaluationRunner}},
		{"builtin runner", "  evaluation:\n    runners:\n      - name: harnest\n", true, []string{"harnest"}},
		{"builtin rejects entrypoint", "  evaluation:\n    runners:\n      - name: harnest\n        entrypoint: eval:run\n", false, nil},
		{"custom runner", "  evaluation:\n    runners:\n      - name: custom\n        entrypoint: evals.custom:run\n", true, []string{"custom"}},
		{"empty runners list", "  evaluation:\n    runners: []\n", false, nil},
		{"valid judge", "  evaluation:\n    judges:\n      quality:\n        default: primary\n        implementations:\n          primary:\n            entrypoint: judges:score\n", true, []string{"harnest"}},
		{"judge missing default", "  evaluation:\n    judges:\n      quality:\n        default: missing\n        implementations:\n          primary:\n            entrypoint: judges:score\n", false, nil},
		{"valid exporter", "  evaluation:\n    exporters:\n      - name: sink\n        entrypoint: exp:send\n        sources: [offline]\n", true, []string{"harnest"}},
		{"exporter duplicate source", "  evaluation:\n    exporters:\n      - name: sink\n        entrypoint: exp:send\n        sources: [offline, offline]\n", false, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := writeAgent(t, t.TempDir(), "demo", true)
			config := filepath.Join(dir, "config.yaml")
			base, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, config, string(base)+c.yaml)
			bundle, err := LoadBundle(dir)
			// Verify validity matches the expected outcome for each case.
			if (err == nil) != c.valid {
				t.Fatalf("want valid=%v, got %v", c.valid, err)
			}
			var names []string
			if err == nil {
				for _, runner := range bundle.Config.Spec.Evaluation.EffectiveRunners() {
					names = append(names, runner.Name)
				}
			}
			if !slices.Equal(names, c.runners) {
				t.Fatalf("got runners %v, want %v", names, c.runners)
			}
		})
	}
}
