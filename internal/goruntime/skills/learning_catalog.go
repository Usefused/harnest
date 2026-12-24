// File learning_catalog.go implements the v0.5.1 trace-derived skill learning lifecycle, persistence, and live catalog activation.
package skills

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// Candidate lifecycle status values matching v0.5.1 skill learning semantics.
const (
	CandidateDraft      = "draft"
	CandidateActive     = "active"
	CandidateSuperseded = "superseded"
	CandidateRejected   = "rejected"
	CandidateRetired    = "retired"
)

// Scope names for tenant-isolated skill catalogs.
const (
	ScopeAgent        = "agent"
	ScopeUser         = "user"
	ScopeTeam         = "team"
	ScopeOrganization = "organization"
)

// Approval and evaluation policy modes for skill learning.
const (
	ApprovalRequired  = "required"
	ApprovalAutomatic = "automatic"
	EvalRequired      = "required"
	EvalOptional      = "optional"
)

// LearnedSkillSourceName is attached as a descriptor tag when learned skills are activated into a Loader.
const LearnedSkillSourceName = "learned"

const (
	defaultMaxStepsPerRun    = 16
	defaultMaxCatalogVersion = 256
	defaultMinSuccessfulRuns = 5
	recentRunWindow          = 512
	maxPendingPatterns       = 64
	maxCatalogUpdateRetries  = 8
)

// SkillEvaluation stores paired held-out evaluation counts without copying fixture contents.
type SkillEvaluation struct {
	Cases       int `json:"cases"`
	Baseline    int `json:"baseline"`
	Assisted    int `json:"assisted"`
	Regressions int `json:"regressions"`
}

// Passed requires measurable improvement over baseline with zero regressions.
func (e SkillEvaluation) Passed() bool {
	return e.Assisted > e.Baseline && e.Regressions == 0
}

// SkillCandidate captures one immutable-identity version of a learned workflow skill.
type SkillCandidate struct {
	Name         string           `json:"name"`
	Description  string           `json:"description,omitempty"`
	Version      string           `json:"version"`
	Tools        []string         `json:"tools"`
	Evidence     []string         `json:"evidence"`
	Verified     bool             `json:"verified"`
	Nominated    bool             `json:"nominated"`
	Instructions string           `json:"instructions"`
	Status       string           `json:"status"`
	Evaluation   *SkillEvaluation `json:"evaluation,omitempty"`
}

// Document renders a SkillCandidate into a contract.SkillDocument tagged with source="learned".
func (c SkillCandidate) Document() contract.SkillDocument {
	limit := len(c.Tools)
	// Limit generated description to the first four tool steps for compact prompt routing.
	if limit > 4 {
		limit = 4
	}
	desc := "Workflow for " + strings.Join(c.Tools[:limit], " then ") + "."
	// A drafted description says when to use the skill, which tool names cannot.
	if c.Description != "" {
		desc = c.Description
	}
	return contract.SkillDocument{
		Descriptor: contract.SkillDescriptor{
			ID:          c.Name,
			Name:        c.Name,
			Description: desc,
			Version:     c.Version,
			Tags:        []string{"source=" + LearnedSkillSourceName},
		},
		Content: c.Instructions,
	}
}

// RunObservation describes a completed agent run offered to the skill learning observer.
type RunObservation struct {
	AgentName          string
	InvocationID       string
	TraceID            string
	Subject            string
	Tools              []string
	ToolErrors         bool
	IsSubagent         bool
	HasParallelOverlap bool
	Status             string
	OutcomeVerified    *bool
	Nomination         string
}

// skillPattern accumulates repeated successful tool-sequence observations before drafting.
type skillPattern struct {
	Tools      []string `json:"tools"`
	Evidence   []string `json:"evidence"`
	Nomination string   `json:"nomination,omitempty"`
	Verified   bool     `json:"verified"`
}

// learnedCatalog stores recent dedup hashes, partial patterns, and version history atomically.
type learnedCatalog struct {
	Recent      []string                  `json:"recent"`
	PatternKeys []string                  `json:"pattern_keys,omitempty"`
	Patterns    map[string]*skillPattern  `json:"patterns"`
	Versions    map[string]SkillCandidate `json:"versions"`
}

// newLearnedCatalog initializes an empty catalog with non-nil maps.
func newLearnedCatalog() learnedCatalog {
	return learnedCatalog{
		Recent:   []string{},
		Patterns: make(map[string]*skillPattern),
		Versions: make(map[string]SkillCandidate),
	}
}

// LearningPersistence provides optimistic-concurrency durable storage for hashed catalog snapshots.
type LearningPersistence interface {
	Load(ctx context.Context, key string) (data []byte, version int64, found bool, err error)
	Save(ctx context.Context, key string, data []byte, expectedVersion int64, ifAbsent bool) (written bool, err error)
}

// versionedBlob wraps serialized catalog bytes with a monotonic CAS version.
type versionedBlob struct {
	Data    []byte `json:"data"`
	Version int64  `json:"version"`
}

// MemoryLearningPersistence is a thread-safe in-memory LearningPersistence adapter.
type MemoryLearningPersistence struct {
	mu      sync.RWMutex
	records map[string]versionedBlob
}

// NewMemoryLearningPersistence creates an empty in-memory LearningPersistence store.
func NewMemoryLearningPersistence() *MemoryLearningPersistence {
	return &MemoryLearningPersistence{records: make(map[string]versionedBlob)}
}

// Load retrieves a cloned snapshot and its CAS version for key.
func (m *MemoryLearningPersistence) Load(_ context.Context, key string) ([]byte, int64, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.records[key]
	// Signal absence explicitly so callers can initialize a fresh catalog with ifAbsent=true.
	if !ok {
		return nil, 0, false, nil
	}
	return append([]byte(nil), rec.Data...), rec.Version, true, nil
}

// Save writes data if the CAS precondition matches and bumps the stored version.
func (m *MemoryLearningPersistence) Save(_ context.Context, key string, data []byte, expectedVersion int64, ifAbsent bool) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, exists := m.records[key]
	// Enforce insert-only and exact-version preconditions to match durable tier-one stores.
	if ifAbsent && exists {
		return false, nil
	}
	if !ifAbsent && (!exists || existing.Version != expectedVersion) {
		return false, nil
	}
	m.records[key] = versionedBlob{
		Data:    append([]byte(nil), data...),
		Version: existing.Version + 1,
	}
	return true, nil
}

// JSONFileLearningPersistence stores versioned learned catalogs durably in a single JSON file.
type JSONFileLearningPersistence struct {
	path string
	mu   sync.Mutex
}

// NewJSONFileLearningPersistence creates a file-backed LearningPersistence adapter at path.
func NewJSONFileLearningPersistence(path string) (*JSONFileLearningPersistence, error) {
	trimmed := strings.TrimSpace(path)
	// Reject empty paths upfront so persistence failures never occur lazily.
	if trimmed == "" {
		return nil, errors.New("learning persistence path must be non-empty")
	}
	return &JSONFileLearningPersistence{path: trimmed}, nil
}

// Load reads key from the JSON backing file.
func (j *JSONFileLearningPersistence) Load(_ context.Context, key string) ([]byte, int64, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	records, err := j.readAllLocked()
	if err != nil {
		return nil, 0, false, err
	}
	rec, ok := records[key]
	// Report missing key without error so new catalogs initialize cleanly.
	if !ok {
		return nil, 0, false, nil
	}
	return append([]byte(nil), rec.Data...), rec.Version, true, nil
}

// Save updates key atomically via temp-file rename when the CAS precondition holds.
func (j *JSONFileLearningPersistence) Save(_ context.Context, key string, data []byte, expectedVersion int64, ifAbsent bool) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	records, err := j.readAllLocked()
	if err != nil {
		return false, err
	}
	existing, exists := records[key]
	// Reject conflicting concurrent writers without modifying the backing file.
	if ifAbsent && exists {
		return false, nil
	}
	if !ifAbsent && (!exists || existing.Version != expectedVersion) {
		return false, nil
	}
	records[key] = versionedBlob{
		Data:    append([]byte(nil), data...),
		Version: existing.Version + 1,
	}
	if err := j.writeAllLocked(records); err != nil {
		return false, err
	}
	return true, nil
}

// readAllLocked decodes all stored versioned blobs, returning an empty map when the file does not yet exist.
func (j *JSONFileLearningPersistence) readAllLocked() (map[string]versionedBlob, error) {
	raw, err := os.ReadFile(j.path)
	// Treat a missing file as an empty store on first startup.
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]versionedBlob), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read learning persistence %q: %w", j.path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return make(map[string]versionedBlob), nil
	}
	var out map[string]versionedBlob
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode learning persistence %q: %w", j.path, err)
	}
	if out == nil {
		out = make(map[string]versionedBlob)
	}
	return out, nil
}

// writeAllLocked persists records atomically using a sibling temporary file and rename.
func (j *JSONFileLearningPersistence) writeAllLocked(records map[string]versionedBlob) error {
	if err := os.MkdirAll(filepath.Dir(j.path), 0o755); err != nil {
		return fmt.Errorf("create learning persistence dir: %w", err)
	}
	raw, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return fmt.Errorf("encode learning persistence: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(j.path), ".learning-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp learning file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, j.path)
}

// EvalRunner executes one held-out scenario with optional candidate skill document injected.
type EvalRunner func(ctx context.Context, caseID string, doc *contract.SkillDocument) (bool, error)

// SkillReview manages one tenant-scoped learned skill catalog without exposing mutation rights to model tools.
type SkillReview struct {
	store *LearningStore
	key   string
}

var candidateSeq atomic.Uint64

// ValidateSkillPolicy ensures automatic approval cannot bypass evaluation.
func ValidateSkillPolicy(spec agentir.LearningRuntimeSpec) error {
	scope := effectiveScope(spec.Scope)
	// Reject unrecognized tenant scope names before constructing storage keys.
	switch scope {
	case ScopeAgent, ScopeUser, ScopeTeam, ScopeOrganization:
	default:
		return fmt.Errorf("unsupported skill learning scope %q", spec.Scope)
	}
	approval := effectiveApproval(spec.Approval)
	evalMode := effectiveEvaluation(spec.Evaluation)
	// Observations alone must never auto-publish without paired evaluation.
	if approval == ApprovalAutomatic && evalMode == EvalOptional {
		return errors.New("automatic approval requires evaluation")
	}
	return nil
}

// ResolveSubject extracts the required verified tenant claim from principal for scope.
func ResolveSubject(scope string, p contract.Principal) (string, error) {
	switch effectiveScope(scope) {
	case ScopeAgent:
		return "", nil
	case ScopeUser:
		// User-scoped learning requires an authenticated non-empty user ID.
		if strings.TrimSpace(p.UserID) == "" {
			return "", errors.New("user learning requires verified user_id")
		}
		return strings.TrimSpace(p.UserID), nil
	case ScopeTeam:
		return extractClaimSubject(p.Claims, "team_id", "team")
	case ScopeOrganization:
		return extractClaimSubject(p.Claims, "organization_id", "organization")
	default:
		return "", fmt.Errorf("unsupported skill learning scope %q", scope)
	}
}

// extractClaimSubject pulls a non-empty string claim for team or organization tenant scoping.
func extractClaimSubject(claims map[string]any, claimKey, scopeName string) (string, error) {
	raw, ok := claims[claimKey]
	if !ok {
		return "", fmt.Errorf("%s learning requires verified %s claim", scopeName, claimKey)
	}
	str, ok := raw.(string)
	if !ok || strings.TrimSpace(str) == "" {
		return "", fmt.Errorf("%s learning requires non-empty string %s claim", scopeName, claimKey)
	}
	return strings.TrimSpace(str), nil
}

// Review opens a single tenant-isolated SkillReview catalog keyed by hashed (agent, scope, subject).
func (s *LearningStore) Review(subject string) (*SkillReview, error) {
	scope := effectiveScope(s.spec.Scope)
	trimmed := strings.TrimSpace(subject)
	// Enforce strict separation between agent-wide and tenant-scoped catalogs.
	if scope == ScopeAgent && trimmed != "" {
		return nil, errors.New("agent learning has no subject")
	}
	if scope != ScopeAgent && trimmed == "" {
		return nil, fmt.Errorf("%s learning requires a subject", scope)
	}
	key := digestParts(s.agentNameSnapshot(), scope, trimmed)
	return &SkillReview{store: s, key: key}, nil
}

// ObserveRun evaluates a completed run against v0.5.1 eligibility guards and updates pattern evidence.
func (r *SkillReview) ObserveRun(ctx context.Context, obs RunObservation) (bool, error) {
	// Ignore observations when skill learning is disabled.
	if !r.store.spec.SkillsEnabled {
		return false, nil
	}
	// Reject observations missing invocation identity or attributed to another agent.
	if err := r.validateObservation(obs); err != nil {
		return false, err
	}
	if !r.isEligibleObservation(obs) {
		return false, nil
	}
	verified := obs.OutcomeVerified != nil && *obs.OutcomeVerified
	// Require verified outcomes when policy forbids unverified observations.
	if r.store.spec.RequireOutcome && !verified {
		return false, nil
	}
	return r.recordEvidence(ctx, obs.Tools, obs.InvocationID, obs.TraceID, obs.Nomination, verified)
}

// validateObservation checks agent attribution and invocation ID presence.
func (r *SkillReview) validateObservation(obs RunObservation) error {
	if strings.TrimSpace(obs.InvocationID) == "" {
		return errors.New("observation must include invocation_id")
	}
	agentName := r.store.agentNameSnapshot()
	if agentName != "" && obs.AgentName != "" && obs.AgentName != agentName {
		return fmt.Errorf("observation agent %q does not match store agent %q", obs.AgentName, agentName)
	}
	return nil
}

// isEligibleObservation enforces main-agent-only, parallel-overlap, error, status, step-cap, and permission checks.
func (r *SkillReview) isEligibleObservation(obs RunObservation) bool {
	// Skip subagent runs, parallel tool overlaps, tool errors, and non-completed statuses.
	if obs.IsSubagent || obs.HasParallelOverlap || obs.ToolErrors {
		return false
	}
	if !isCompletedStatus(obs.Status) {
		return false
	}
	if obs.OutcomeVerified != nil && !*obs.OutcomeVerified {
		return false
	}
	maxSteps := effectiveMaxSteps(r.store.spec)
	if len(obs.Tools) < 1 || len(obs.Tools) > maxSteps {
		return false
	}
	return r.store.allToolsPermitted(obs.Tools)
}

// isCompletedStatus reports whether a run status indicates clean completion.
func isCompletedStatus(status string) bool {
	return status == "" || strings.EqualFold(status, "completed") || strings.EqualFold(status, "done")
}

// RecordOutcome records an explicit operator outcome for an invocation and promotes eligible patterns.
func (r *SkillReview) RecordOutcome(ctx context.Context, obs RunObservation, successful bool) (bool, error) {
	obs.OutcomeVerified = &successful
	return r.ObserveRun(ctx, obs)
}

// recordEvidence atomically appends deduplicated run evidence and drafts a candidate at threshold.
func (r *SkillReview) recordEvidence(ctx context.Context, tools []string, invocation, trace, nomination string, verified bool) (bool, error) {
	fpArgs := append([]string{fmt.Sprintf("%t", r.store.spec.RequireOutcome)}, tools...)
	fp := digestParts(fpArgs...)
	runHash := digestParts(invocation)
	evidence := runHash
	if strings.TrimSpace(trace) != "" {
		evidence = strings.TrimSpace(trace)
	}
	recorded := false
	err := r.update(ctx, func(cat *learnedCatalog) (bool, error) {
		// Skip duplicate invocation replays or already-known/rejected/retired workflows.
		if containsString(cat.Recent, runHash) || r.isKnownWorkflow(cat, tools) {
			return false, nil
		}
		cat.Recent = appendBounded(cat.Recent, runHash, recentRunWindow)
		pattern := ensurePattern(cat, fp, tools)
		if containsString(pattern.Evidence, evidence) {
			return false, nil
		}
		pattern.Evidence = append(pattern.Evidence, evidence)
		pattern.Verified = pattern.Verified && verified
		if strings.TrimSpace(nomination) != "" {
			pattern.Nomination = strings.TrimSpace(nomination)
		}
		recorded = true
		return r.maybeDraftPattern(cat, fp, pattern)
	})
	return recorded, err
}

// maybeDraftPattern promotes a pattern into a draft candidate once evidence meets minSuccessfulRuns.
func (r *SkillReview) maybeDraftPattern(cat *learnedCatalog, fp string, pattern *skillPattern) (bool, error) {
	minRuns := effectiveMinSuccessfulRuns(r.store.spec)
	// Wait until enough distinct successful runs accumulate before creating a draft.
	if len(pattern.Evidence) < minRuns {
		return true, nil
	}
	if len(cat.Versions) >= effectiveMaxVersions(r.store.spec) {
		return false, errors.New("skill catalog version limit reached")
	}
	delete(cat.Patterns, fp)
	cat.PatternKeys = removeString(cat.PatternKeys, fp)
	draft := draftCandidate(pattern, fp)
	cat.Versions[draft.Version] = draft
	return true, nil
}

// ensurePattern fetches or creates a pattern entry while capping tracked patterns at 64.
func ensurePattern(cat *learnedCatalog, fp string, tools []string) *skillPattern {
	if existing, ok := cat.Patterns[fp]; ok {
		return existing
	}
	pat := &skillPattern{
		Tools:    append([]string(nil), tools...),
		Evidence: []string{},
		Verified: true,
	}
	cat.Patterns[fp] = pat
	cat.PatternKeys = append(cat.PatternKeys, fp)
	// Evict the oldest partial pattern to bound persisted catalog size.
	for len(cat.PatternKeys) > maxPendingPatterns {
		oldest := cat.PatternKeys[0]
		cat.PatternKeys = cat.PatternKeys[1:]
		delete(cat.Patterns, oldest)
	}
	return pat
}

// draftCandidate renders procedural instructions strictly from registered tool identifiers.
func draftCandidate(pattern *skillPattern, fingerprint string) SkillCandidate {
	steps := []string{
		"Use this sequence only when the current task needs these actions.",
		"Confirm authorization and required approvals for each action. Use current inputs and check for already completed work before making changes.",
	}
	for i, tool := range pattern.Tools {
		steps = append(steps, fmt.Sprintf("%d. Use `%s` and verify its result before continuing.", i+1, tool))
	}
	steps = append(steps, "Stop on failure or missing information. Report only confirmed outcomes.")
	name := pattern.Nomination
	// Derive a stable readable name from the leading tool and pattern fingerprint when unnominated.
	if name == "" {
		slug := strings.ToLower(strings.ReplaceAll(truncateString(pattern.Tools[0], 32), "_", "-"))
		name = fmt.Sprintf("workflow-%s-%s", slug, truncateString(fingerprint, 10))
	}
	return SkillCandidate{
		Name:         name,
		Version:      nextVersionID(fingerprint),
		Tools:        append([]string(nil), pattern.Tools...),
		Evidence:     append([]string(nil), pattern.Evidence...),
		Verified:     pattern.Verified,
		Nominated:    pattern.Nomination != "",
		Instructions: strings.Join(steps, "\n"),
		Status:       CandidateDraft,
	}
}

// ProposeDraft inserts a pre-built candidate directly into the catalog after policy validation.
func (r *SkillReview) ProposeDraft(ctx context.Context, cand SkillCandidate) (SkillCandidate, error) {
	if !r.store.spec.SkillsEnabled {
		return SkillCandidate{}, errors.New("skill learning is disabled")
	}
	if strings.TrimSpace(cand.Name) == "" || len(cand.Tools) == 0 {
		return SkillCandidate{}, errors.New("candidate requires non-empty name and tools")
	}
	if strings.TrimSpace(cand.Version) == "" {
		cand.Version = nextVersionID(cand.Name)
	}
	cand.Status = CandidateDraft
	cand.Tools = append([]string(nil), cand.Tools...)
	cand.Evidence = append([]string(nil), cand.Evidence...)
	err := r.update(ctx, func(cat *learnedCatalog) (bool, error) {
		if len(cat.Versions) >= effectiveMaxVersions(r.store.spec) {
			return false, errors.New("skill catalog version limit reached")
		}
		cat.Versions[cand.Version] = cand
		return true, nil
	})
	return cand, err
}

// Evaluate runs paired baseline-vs-assisted evaluation outside the catalog lock and stores the result.
func (r *SkillReview) Evaluate(ctx context.Context, version string, cases []string, run EvalRunner) (SkillEvaluation, error) {
	if run == nil {
		return SkillEvaluation{}, errors.New("evaluation runner is required")
	}
	cat, _, _, err := r.read(ctx)
	if err != nil {
		return SkillEvaluation{}, err
	}
	cand, err := pendingCandidate(&cat, version)
	if err != nil {
		return SkillEvaluation{}, err
	}
	score, err := compareCandidate(ctx, cand.Document(), cases, run)
	if err != nil {
		return SkillEvaluation{}, err
	}
	err = r.update(ctx, func(current *learnedCatalog) (bool, error) {
		latest, err := pendingCandidate(current, version)
		if err != nil || !candidatesEqual(latest, cand) {
			return false, errors.New("skill evaluation changed during review")
		}
		scoreCopy := score
		latest.Evaluation = &scoreCopy
		current.Versions[version] = latest
		// Auto-activate only when paired evaluation passes and policy explicitly enables automatic approval.
		if score.Passed() && effectiveApproval(r.store.spec.Approval) == ApprovalAutomatic {
			if err := r.activateLocked(current, version); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	return score, err
}

// compareCandidate executes every distinct scenario ID both without and with the candidate document.
func compareCandidate(ctx context.Context, doc contract.SkillDocument, cases []string, run EvalRunner) (SkillEvaluation, error) {
	if len(cases) == 0 || hasDuplicates(cases) {
		return SkillEvaluation{}, errors.New("provide distinct held-out scenario IDs")
	}
	eval := SkillEvaluation{Cases: len(cases)}
	for _, caseID := range cases {
		before, err := run(ctx, caseID, nil)
		if err != nil {
			return SkillEvaluation{}, err
		}
		docCopy := doc
		after, err := run(ctx, caseID, &docCopy)
		if err != nil {
			return SkillEvaluation{}, err
		}
		if before {
			eval.Baseline++
		}
		if after {
			eval.Assisted++
		}
		if before && !after {
			eval.Regressions++
		}
	}
	return eval, nil
}

// Approve publishes a pending draft after re-checking current policy and tool permissions.
func (r *SkillReview) Approve(ctx context.Context, version string) (SkillCandidate, error) {
	var out SkillCandidate
	err := r.update(ctx, func(cat *learnedCatalog) (bool, error) {
		if _, err := pendingCandidate(cat, version); err != nil {
			return false, err
		}
		if err := r.activateLocked(cat, version); err != nil {
			return false, err
		}
		out = cat.Versions[version]
		return true, nil
	})
	return out, err
}

// Reject permanently declines a pending draft without disturbing any active version.
func (r *SkillReview) Reject(ctx context.Context, version string) (SkillCandidate, error) {
	var out SkillCandidate
	err := r.update(ctx, func(cat *learnedCatalog) (bool, error) {
		item, err := pendingCandidate(cat, version)
		if err != nil {
			return false, err
		}
		item.Status = CandidateRejected
		cat.Versions[version] = item
		out = item
		return true, nil
	})
	return out, err
}

// Rollback restores a previously superseded version if it still satisfies current policy and permissions.
func (r *SkillReview) Rollback(ctx context.Context, version string) (SkillCandidate, error) {
	var out SkillCandidate
	err := r.update(ctx, func(cat *learnedCatalog) (bool, error) {
		item, ok := cat.Versions[version]
		if !ok || item.Status != CandidateSuperseded {
			return false, errors.New("expected a superseded skill")
		}
		if err := r.activateLocked(cat, version); err != nil {
			return false, err
		}
		out = cat.Versions[version]
		return true, nil
	})
	return out, err
}

// Retire withdraws an active skill and all superseded versions sharing its name.
func (r *SkillReview) Retire(ctx context.Context, version string) (SkillCandidate, error) {
	var out SkillCandidate
	err := r.update(ctx, func(cat *learnedCatalog) (bool, error) {
		item, ok := cat.Versions[version]
		if !ok || item.Status != CandidateActive {
			return false, errors.New("expected an active skill")
		}
		for key, existing := range cat.Versions {
			if existing.Name == item.Name && (existing.Status == CandidateActive || existing.Status == CandidateSuperseded) {
				existing.Status = CandidateRetired
				cat.Versions[key] = existing
			}
		}
		out = cat.Versions[version]
		return true, nil
	})
	return out, err
}

// List returns all candidates in deterministic version order.
func (r *SkillReview) List(ctx context.Context) ([]SkillCandidate, error) {
	cat, _, _, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SkillCandidate, 0, len(cat.Versions))
	for _, cand := range cat.Versions {
		out = append(out, cand)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Version < out[j].Version
	})
	return out, nil
}

// ActiveSource returns a live contract.SkillSource exposing only active learned skills with source="learned".
func (r *SkillReview) ActiveSource() *LearnedSkillSource {
	return &LearnedSkillSource{review: r}
}

// activateLocked validates eligibility, supersedes prior active versions of the same name, and activates version.
func (r *SkillReview) activateLocked(cat *learnedCatalog, version string) error {
	item := cat.Versions[version]
	if err := r.checkEligibility(item); err != nil {
		return err
	}
	for key, existing := range cat.Versions {
		if existing.Name == item.Name && existing.Status == CandidateActive {
			existing.Status = CandidateSuperseded
			cat.Versions[key] = existing
		}
	}
	item.Status = CandidateActive
	cat.Versions[version] = item
	return nil
}

// checkEligibility enforces outcome verification, tool permissions, run count, and evaluation gate.
func (r *SkillReview) checkEligibility(item SkillCandidate) error {
	if r.store.spec.RequireOutcome && !item.Verified {
		return errors.New("verified outcomes required")
	}
	if !r.store.allToolsPermitted(item.Tools) {
		return errors.New("skill references unavailable tools")
	}
	if len(item.Evidence) < effectiveMinSuccessfulRuns(r.store.spec) {
		return errors.New("insufficient successful runs")
	}
	if item.Evaluation == nil {
		if effectiveEvaluation(r.store.spec.Evaluation) == EvalRequired {
			return errors.New("evaluation required")
		}
		return nil
	}
	if !item.Evaluation.Passed() {
		return errors.New("evaluation failed")
	}
	return nil
}

// isKnownWorkflow suppresses duplicate proposals while allowing fresh evidence under stricter policies.
func (r *SkillReview) isKnownWorkflow(cat *learnedCatalog, tools []string) bool {
	minRuns := effectiveMinSuccessfulRuns(r.store.spec)
	for _, item := range cat.Versions {
		if !stringSlicesEqual(item.Tools, tools) {
			continue
		}
		if item.Status == CandidateRejected || item.Status == CandidateRetired {
			return true
		}
		if r.store.spec.RequireOutcome && !item.Verified {
			continue
		}
		if len(item.Evidence) >= minRuns {
			return true
		}
	}
	return false
}

// read decodes a detached catalog snapshot and its CAS version from persistence.
func (r *SkillReview) read(ctx context.Context) (learnedCatalog, int64, bool, error) {
	raw, ver, found, err := r.store.persistenceSnapshot().Load(ctx, r.key)
	if err != nil {
		return learnedCatalog{}, 0, false, err
	}
	if !found {
		return newLearnedCatalog(), 0, false, nil
	}
	var cat learnedCatalog
	if err := json.Unmarshal(raw, &cat); err != nil {
		return learnedCatalog{}, 0, false, fmt.Errorf("decode learned catalog: %w", err)
	}
	if cat.Patterns == nil {
		cat.Patterns = make(map[string]*skillPattern)
	}
	if cat.Versions == nil {
		cat.Versions = make(map[string]SkillCandidate)
	}
	return cat, ver, true, nil
}

// update executes a pure state transition with bounded optimistic-concurrency retries.
func (r *SkillReview) update(ctx context.Context, change func(*learnedCatalog) (bool, error)) error {
	for attempt := 0; attempt < maxCatalogUpdateRetries; attempt++ {
		cat, ver, found, err := r.read(ctx)
		if err != nil {
			return err
		}
		dirty, err := change(&cat)
		if err != nil || !dirty {
			return err
		}
		encoded, err := json.Marshal(cat)
		if err != nil {
			return err
		}
		written, err := r.store.persistenceSnapshot().Save(ctx, r.key, encoded, ver, !found)
		if err != nil {
			return err
		}
		if written {
			return nil
		}
	}
	return errors.New("concurrent skill catalog updates exceeded retry limit")
}

// LearnedSkillSource adapts a SkillReview's active versions into a live contract.SkillSource.
type LearnedSkillSource struct {
	review *SkillReview
}

// ListSkills exposes active learned skills tagged with source="learned".
func (l *LearnedSkillSource) ListSkills(ctx context.Context, query, _ string, limit int) (contract.SkillPage, error) {
	items, err := l.review.List(ctx)
	if err != nil {
		return contract.SkillPage{}, err
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var out []contract.SkillDescriptor
	for _, item := range items {
		// Expose only active learned skills; retired or superseded versions are hidden.
		if item.Status != CandidateActive {
			continue
		}
		desc := item.Document().Descriptor
		if q != "" && !strings.Contains(strings.ToLower(desc.Name+" "+desc.Description), q) {
			continue
		}
		out = append(out, desc)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return contract.SkillPage{Items: out}, nil
}

// LoadSkill loads the active (or pinned non-retired) learned skill document by ID and optional version.
func (l *LearnedSkillSource) LoadSkill(ctx context.Context, id, version string) (contract.SkillDocument, error) {
	items, err := l.review.List(ctx)
	if err != nil {
		return contract.SkillDocument{}, err
	}
	for _, item := range items {
		if version != "" && item.Version == version && item.Name == id && item.Status == CandidateActive {
			return item.Document(), nil
		}
		if version == "" && item.Name == id && item.Status == CandidateActive {
			return item.Document(), nil
		}
	}
	return contract.SkillDocument{}, fmt.Errorf("learned skill %q not active", id)
}

// LoadSkillResource always returns not found because learned skills store instructions inline.
func (l *LearnedSkillSource) LoadSkillResource(_ context.Context, id, path, _ string) (contract.SkillResource, error) {
	return contract.SkillResource{}, fmt.Errorf("learned skill %q has no resource %q", id, path)
}

// effectiveScope returns the normalized scope name defaulting to "agent".
func effectiveScope(scope string) string {
	trimmed := strings.ToLower(strings.TrimSpace(scope))
	if trimmed == "" {
		return ScopeAgent
	}
	return trimmed
}

// effectiveApproval returns the normalized approval mode defaulting to "required".
func effectiveApproval(mode string) string {
	trimmed := strings.ToLower(strings.TrimSpace(mode))
	if trimmed == "" {
		return ApprovalRequired
	}
	return trimmed
}

// effectiveEvaluation returns the normalized evaluation mode defaulting to "required".
func effectiveEvaluation(mode string) string {
	trimmed := strings.ToLower(strings.TrimSpace(mode))
	if trimmed == "" {
		return EvalRequired
	}
	return trimmed
}

// effectiveMaxSteps returns the per-run tool-sequence cap defaulting to 16.
func effectiveMaxSteps(spec agentir.LearningRuntimeSpec) int {
	if spec.MaxStepsPerRun != nil && *spec.MaxStepsPerRun > 0 {
		return *spec.MaxStepsPerRun
	}
	return defaultMaxStepsPerRun
}

// effectiveMaxVersions returns the per-catalog version cap defaulting to 256.
func effectiveMaxVersions(spec agentir.LearningRuntimeSpec) int {
	if spec.MaxVersions != nil && *spec.MaxVersions > 0 {
		return *spec.MaxVersions
	}
	return defaultMaxCatalogVersion
}

// effectiveMinSuccessfulRuns resolves the minimum distinct successful run threshold.
func effectiveMinSuccessfulRuns(spec agentir.LearningRuntimeSpec) int {
	if spec.MinSuccessfulRuns > 0 {
		return spec.MinSuccessfulRuns
	}
	if spec.MinPatternCount != nil && *spec.MinPatternCount > 0 {
		return *spec.MinPatternCount
	}
	return defaultMinSuccessfulRuns
}

// pendingCandidate returns the candidate version if it exists and is still in draft status.
func pendingCandidate(cat *learnedCatalog, version string) (SkillCandidate, error) {
	item, ok := cat.Versions[version]
	if !ok {
		return SkillCandidate{}, fmt.Errorf("unknown skill version %q", version)
	}
	if item.Status != CandidateDraft {
		return SkillCandidate{}, errors.New("expected a draft skill")
	}
	return item, nil
}

// candidatesEqual compares immutable candidate metadata used for optimistic evaluation checks.
func candidatesEqual(a, b SkillCandidate) bool {
	return a.Name == b.Name &&
		a.Version == b.Version &&
		a.Status == b.Status &&
		a.Verified == b.Verified &&
		a.Instructions == b.Instructions &&
		stringSlicesEqual(a.Tools, b.Tools) &&
		stringSlicesEqual(a.Evidence, b.Evidence)
}

// digestParts computes a SHA-256 hex digest over JSON-encoded identity components.
func digestParts(parts ...string) string {
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// nextVersionID generates a unique monotonic version identifier incorporating a short fingerprint prefix.
func nextVersionID(seed string) string {
	seq := candidateSeq.Add(1)
	raw := digestParts(seed, fmt.Sprintf("%d", seq))
	return truncateString(raw, 24)
}

// truncateString slices s to at most n bytes safely.
func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// containsString reports whether target appears in items.
func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

// removeString deletes all occurrences of target from items.
func removeString(items []string, target string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item != target {
			out = append(out, item)
		}
	}
	return out
}

// appendBounded appends item and retains only the trailing limit entries.
func appendBounded(items []string, item string, limit int) []string {
	items = append(items, item)
	if len(items) > limit {
		return items[len(items)-limit:]
	}
	return items
}

// hasDuplicates reports whether items contains any repeated string.
func hasDuplicates(items []string) bool {
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if _, dup := seen[item]; dup {
			return true
		}
		seen[item] = struct{}{}
	}
	return false
}

// stringSlicesEqual checks element-by-element equality of two string slices.
func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
