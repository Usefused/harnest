// Verify that retired YAML settings never silently change recovery scope.
package engine

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestDurabilityRequiresLifecycle checks the CLI reports the replacement API.
func TestDurabilityRequiresLifecycle(t *testing.T) {
	for _, value := range []string{"{store: sqlite}", "{scope: application}", "null"} {
		decoder := yaml.NewDecoder(strings.NewReader("spec:\n  durability: " + value))
		err := decodeBundleYAMLValue(decoder, &AgentConfig{})
		if err == nil || !strings.Contains(err.Error(), "@lifecycle.storage.durability") || !strings.Contains(err.Error(), "harnest.durable") {
			t.Fatalf("durability %s: expected a lifecycle migration error, got %v", value, err)
		}
	}
}
