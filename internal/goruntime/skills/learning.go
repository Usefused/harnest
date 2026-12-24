// File learning.go owns the settings shared by every view of an agent's learned skills, and whose skills a run may load.
package skills

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/security"
)

// LearningStore holds the approval rule, scope, storage, and tool check for one agent's learned skills.
type LearningStore struct {
	approval    string
	scope       string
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
	// Scope is agentir.ScopeUser to keep skills separate for each user. Otherwise everyone shares them.
	Scope string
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
		scope:       opts.Scope,
		agentName:   strings.TrimSpace(opts.AgentName),
		persistence: opts.Persistence,
		permitted:   opts.Permitted,
	}
}

// ReviewFor opens the catalog that learns from a user's runs. It returns nil when skills are separate for each user
// and this one cannot be told apart from others.
func (s *LearningStore) ReviewFor(userID string) *SkillReview {
	if s.scope != agentir.ScopeUser {
		return s.Review()
	}
	if !security.IdentifiesPerson(userID) {
		return nil
	}
	return &SkillReview{store: s, owner: LearningOwner{Agent: s.agentName, User: strings.TrimSpace(userID)}}
}

// readable returns the catalogs that the current run may load, its user's own first. The user is read on every
// call, because all runs share one loader.
func (s *LearningStore) readable(ctx context.Context) []*SkillReview {
	shared := s.Review()
	own := s.ReviewFor(contract.RunUserFromContext(ctx))
	if own == nil || own.owner == shared.owner {
		return []*SkillReview{shared}
	}
	return []*SkillReview{own, shared}
}

// Catalogs opens the agent's stored catalogs for people who review skills. Without users it opens all of them, and
// an empty user stands for the skills that everyone shares.
func (s *LearningStore) Catalogs(ctx context.Context, users ...string) ([]*SkillReview, error) {
	owners, err := s.persistence.Owners(ctx)
	if err != nil {
		return nil, fmt.Errorf("list learned skills: %w", err)
	}
	var out []*SkillReview
	for _, owner := range owners {
		if owner.Agent == s.agentName && (len(users) == 0 || slices.Contains(users, owner.User)) {
			out = append(out, &SkillReview{store: s, owner: owner})
		}
	}
	return out, nil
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
	src := &LearnedSkillSource{reviews: s.readable}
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
