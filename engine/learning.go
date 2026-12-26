// Rejects the retired spec.learning setting with the command that replaces it.
package engine

import "errors"

// AgentLearning is the retired spec.learning block. It is still read so the error can name the replacement.
type AgentLearning struct {
	Skills any `yaml:"skills" json:"skills"`
}

// errLearningMoved tells the owner of an older project what to run.
var errLearningMoved = errors.New("spec.learning is now lifecycle/skills_improvement; run `harnest upgrade` to move it")

// validate fails when an older project still has the block, because ignoring it would silently stop learning.
func (l *AgentLearning) validate() error {
	if l == nil {
		return nil
	}
	return errLearningMoved
}
