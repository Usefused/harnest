// Package skills implements an in-memory store for learned skill proposals and approvals.
package skills

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"harnest.dev/harnest/internal/agentir"
)

// Proposal status constants for skill-learning lifecycle transitions.
const (
	ProposalPending  = "pending"
	ProposalApproved = "approved"
	ProposalRejected = "rejected"
)

// SkillProposal captures a proposed skill artifact emitted by online skill learning.
type SkillProposal struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Description  string    `json:"description"`
	Body         string    `json:"body"`
	Scope        string    `json:"scope,omitempty"`
	RunID        string    `json:"run_id,omitempty"`
	Outcome      string    `json:"outcome,omitempty"`
	SuccessCount int       `json:"success_count,omitempty"`
	Status       string    `json:"status"`
	Reason       string    `json:"reason,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// LearningStore tracks skill proposals and tenant-isolated learned catalogs enforcing LearningRuntimeSpec policies.
type LearningStore struct {
	spec        agentir.LearningRuntimeSpec
	agentName   string
	persistence LearningPersistence
	permChecker func(tool string) bool
	mu          sync.RWMutex
	allowed     map[string]struct{}
	proposals   map[string]SkillProposal
	seq         atomic.Int64
}

// NewLearningStore constructs a LearningStore configured by spec with in-memory catalog persistence.
func NewLearningStore(spec *agentir.LearningRuntimeSpec) *LearningStore {
	var cfg agentir.LearningRuntimeSpec
	// Copy spec defensively when supplied so callers cannot mutate policy post-construction.
	if spec != nil {
		cfg = *spec
	}
	return &LearningStore{
		spec:        cfg,
		persistence: NewMemoryLearningPersistence(),
		proposals:   make(map[string]SkillProposal),
	}
}

// SetAgentName binds the owning root agent identifier used in hashed catalog scope keys.
func (s *LearningStore) SetAgentName(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.agentName = strings.TrimSpace(name)
}

// SetPersistence configures a durable LearningPersistence backend for learned catalogs.
func (s *LearningStore) SetPersistence(p LearningPersistence) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Fall back to an in-memory store when callers pass nil to avoid nil dereferences.
	if p == nil {
		p = NewMemoryLearningPersistence()
	}
	s.persistence = p
}

// SetAllowedTools restricts learned skill observations and activations to the specified tool names.
func (s *LearningStore) SetAllowedTools(tools []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Treat nil/empty explicitly as an empty allowlist when set so revoked tools cannot activate.
	allowed := make(map[string]struct{}, len(tools))
	for _, t := range tools {
		if trimmed := strings.TrimSpace(t); trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}
	s.allowed = allowed
}

// SetPermissionChecker attaches a dynamic callback verifying each tool referenced by a learned skill.
func (s *LearningStore) SetPermissionChecker(fn func(tool string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.permChecker = fn
}

// allToolsPermitted verifies every tool against configured allowlist and dynamic permission checker.
func (s *LearningStore) allToolsPermitted(tools []string) bool {
	s.mu.RLock()
	allowed := s.allowed
	checker := s.permChecker
	s.mu.RUnlock()
	for _, tool := range tools {
		// Reject tools missing from the explicit registered-tool allowlist when configured.
		if allowed != nil {
			if _, ok := allowed[tool]; !ok {
				return false
			}
		}
		// Enforce dynamic permission recheck callback when attached.
		if checker != nil && !checker(tool) {
			return false
		}
	}
	return true
}

// ActivateOnLoader registers the active learned skill source for subject on loader under source name "learned".
func (s *LearningStore) ActivateOnLoader(loader *Loader, subject string) (*LearnedSkillSource, error) {
	review, err := s.Review(subject)
	if err != nil {
		return nil, err
	}
	src := review.ActiveSource()
	// Attach learned source only when loader is non-nil.
	if loader != nil {
		loader.RegisterSource(LearnedSkillSourceName, src)
	}
	return src, nil
}

// Propose validates a candidate skill proposal against LearningRuntimeSpec and records it.
func (s *LearningStore) Propose(p SkillProposal) (SkillProposal, error) {
	// Reject proposals when skill learning is disabled by runtime policy.
	if !s.spec.SkillsEnabled {
		return SkillProposal{}, fmt.Errorf("skill learning is disabled")
	}
	if strings.TrimSpace(p.Name) == "" {
		return SkillProposal{}, fmt.Errorf("skill proposal name must be non-empty")
	}
	// Require an explicit run outcome when configured so unverified runs never generate skills.
	if s.spec.RequireOutcome && strings.TrimSpace(p.Outcome) == "" {
		return SkillProposal{}, fmt.Errorf("skill proposal requires outcome")
	}
	// Enforce minimum successful runs threshold when declared.
	if s.spec.MinSuccessfulRuns > 0 && p.SuccessCount < s.spec.MinSuccessfulRuns {
		return SkillProposal{}, fmt.Errorf("skill proposal requires at least %d successful runs", s.spec.MinSuccessfulRuns)
	}
	now := time.Now().UTC()
	if strings.TrimSpace(p.ID) == "" {
		p.ID = fmt.Sprintf("prop_%d", s.seq.Add(1))
	}
	if strings.TrimSpace(p.Scope) == "" {
		p.Scope = s.spec.Scope
	}
	p.Status = initialProposalStatus(s.spec.Approval)
	p.CreatedAt = now
	p.UpdatedAt = now
	s.mu.Lock()
	s.proposals[p.ID] = p
	s.mu.Unlock()
	return p, nil
}

// initialProposalStatus auto-approves only when policy explicitly sets approval mode to "automatic".
func initialProposalStatus(approvalMode string) string {
	// Match documented v0.5.1 "automatic" mode rather than legacy "auto".
	if strings.EqualFold(strings.TrimSpace(approvalMode), ApprovalAutomatic) {
		return ProposalApproved
	}
	return ProposalPending
}

// persistenceSnapshot returns the active LearningPersistence backend under lock.
func (s *LearningStore) persistenceSnapshot() LearningPersistence {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.persistence
}

// agentNameSnapshot returns the bound agent identifier under lock.
func (s *LearningStore) agentNameSnapshot() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.agentName
}

// Approve transitions a pending proposal to approved status.
func (s *LearningStore) Approve(id, reason string) (SkillProposal, error) {
	return s.transition(id, ProposalApproved, reason)
}

// Reject transitions a pending proposal to rejected status.
func (s *LearningStore) Reject(id, reason string) (SkillProposal, error) {
	return s.transition(id, ProposalRejected, reason)
}

// transition updates an existing proposal's status and audit reason under lock.
func (s *LearningStore) transition(id, status, reason string) (SkillProposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.proposals[id]
	if !ok {
		return SkillProposal{}, fmt.Errorf("unknown skill proposal %q", id)
	}
	p.Status = status
	p.Reason = reason
	p.UpdatedAt = time.Now().UTC()
	s.proposals[id] = p
	return p, nil
}

// Get retrieves a proposal by ID.
func (s *LearningStore) Get(id string) (SkillProposal, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.proposals[id]
	return p, ok
}

// List returns proposals sorted by ID, optionally filtered by status.
func (s *LearningStore) List(status string) []SkillProposal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	filter := strings.TrimSpace(status)
	out := make([]SkillProposal, 0, len(s.proposals))
	for _, p := range s.proposals {
		if filter != "" && p.Status != filter {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}
