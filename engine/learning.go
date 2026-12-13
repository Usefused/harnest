// Validates opt-in skill learning policy before compiling an agent.
package engine

import (
	"fmt"
	"slices"
)

// AgentLearning accepts a boolean shortcut or a detailed skills policy.
type AgentLearning struct {
	Skills any `yaml:"skills" json:"skills"`
}

// validate keeps approval and evaluation from being switched off together.
func (l *AgentLearning) validate() error {
	if l == nil {
		return nil
	}
	if _, ok := l.Skills.(bool); ok {
		return nil
	}
	fields, ok := l.Skills.(map[string]any)
	if !ok {
		return fmt.Errorf("spec.learning.skills must be a boolean or policy")
	}
	for name, value := range fields {
		if !validLearningField(name, value) {
			return fmt.Errorf("invalid spec.learning.skills.%s", name)
		}
	}
	if fields["approval"] == "automatic" && fields["evaluation"] == "optional" {
		return fmt.Errorf("spec.learning.skills automatic approval requires evaluation")
	}
	return nil
}

// validLearningField checks each YAML value without coercing strings to numbers or switches.
func validLearningField(name string, value any) bool {
	switch name {
	case "enabled", "requireOutcome":
		_, ok := value.(bool)
		return ok
	case "minSuccessfulRuns":
		n, ok := value.(int)
		return ok && n >= 2 && n <= 100
	}

	choices := map[string][]string{
		"approval":   {"required", "automatic"},
		"evaluation": {"required", "optional"},
		"scope":      {"agent", "user", "team", "organization"},
	}
	text, ok := value.(string)
	return ok && slices.Contains(choices[name], text)
}
