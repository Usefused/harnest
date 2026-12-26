// Tests that the retired learning block names its replacement.
package engine

import (
	"strings"
	"testing"
)

// TestRetiredLearningNamesUpgrade keeps older projects from silently losing the feature.
func TestRetiredLearningNamesUpgrade(t *testing.T) {
	var absent *AgentLearning
	if err := absent.validate(); err != nil {
		t.Fatalf("a project without the block must load: %v", err)
	}
	for _, value := range []any{true, false, map[string]any{"enabled": true}} {
		err := (&AgentLearning{Skills: value}).validate()
		if err == nil || !strings.Contains(err.Error(), "harnest upgrade") {
			t.Errorf("skills %v: expected the upgrade command, got %v", value, err)
		}
	}
}
