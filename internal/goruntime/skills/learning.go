// File learning.go owns the settings shared by every view of an agent's learned skills.
package skills

import (
	"io"
	"strings"
)

// LearningStore holds the approval rule, storage, and tool check for one agent's learned skills.
type LearningStore struct {
	approval    string
	agentName   string
	persistence LearningPersistence
	permitted   func(tool string) bool
}

// LearningOptions configures a LearningStore.
type LearningOptions struct {
	// AgentName identifies the agent that owns the catalog.
	AgentName string
	// Approval is the project's rule for publishing. Empty uses the rule saved in the catalog.
	Approval string
	// Persistence stores the catalog. Nil keeps it in memory.
	Persistence LearningPersistence
	// Permitted reports whether the agent may still use a tool. Nil allows every tool.
	Permitted func(tool string) bool
}

// NewLearningStore opens the learned skills of one agent.
func NewLearningStore(opts LearningOptions) *LearningStore {
	// Tests and stateless runs do not need a database.
	if opts.Persistence == nil {
		opts.Persistence = NewMemoryLearningPersistence()
	}
	return &LearningStore{
		approval:    opts.Approval,
		agentName:   strings.TrimSpace(opts.AgentName),
		persistence: opts.Persistence,
		permitted:   opts.Permitted,
	}
}

// allToolsPermitted reports whether the agent may use every tool a skill names.
func (s *LearningStore) allToolsPermitted(tools []string) bool {
	// Without a check there is nothing to compare against.
	if s.permitted == nil {
		return true
	}
	for _, tool := range tools {
		if !s.permitted(tool) {
			return false
		}
	}
	return true
}

// ActivateOnLoader makes approved skills loadable by the agent.
func (s *LearningStore) ActivateOnLoader(loader *Loader) *LearnedSkillSource {
	src := s.Review().ActiveSource()
	// Callers without a loader only want the source.
	if loader != nil {
		loader.RegisterSource(LearnedSkillSourceName, src)
	}
	return src
}

// Release closes the database. The name differs from Close so that slim agents do not keep it for io.Closer.
func (s *LearningStore) Release() error {
	if closer, ok := s.persistence.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}
