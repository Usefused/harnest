// Tests the boolean shortcut and publication gates in agent configuration.
package engine

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestLearningPolicy(t *testing.T) {
	for input, valid := range map[string]bool{
		"true":  true,
		"false": true,
		"{enabled: true, requireOutcome: true, scope: user, minSuccessfulRuns: 2, approval: required, evaluation: required}": true,
		"{scope: public}":                             false,
		"{minSuccessfulRuns: 1}":                      false,
		"{enabled: 'false'}":                          false,
		"{approval: automatic, evaluation: optional}": false,
		"{unreviewed: true}":                          false,
	} {
		var policy AgentLearning
		if err := yaml.Unmarshal([]byte("skills: "+input), &policy); err != nil {
			t.Fatal(err)
		}
		if err := policy.validate(); (err == nil) != valid {
			t.Errorf("skills %s: %v", input, err)
		}
	}
}
