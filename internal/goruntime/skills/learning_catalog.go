// File learning_catalog.go owns learned skill proposals: review, publishing, persistence, and loading approved skills.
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
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// Candidate lifecycle status values.
const (
	CandidateDraft      = "draft"
	CandidateActive     = "active"
	CandidateSuperseded = "superseded"
	CandidateRejected   = "rejected"
	CandidateRetired    = "retired"
)

// LearnedSkillSourceName is attached as a descriptor tag when learned skills are activated into a Loader.
const LearnedSkillSourceName = "learned"

const (
	maxCatalogVersions      = 256
	maxCatalogUpdateRetries = 8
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
	Nominated    bool             `json:"nominated"`
	Instructions string           `json:"instructions"`
	Status       string           `json:"status"`
	Evaluation   *SkillEvaluation `json:"evaluation,omitempty"`
}

// Document renders a SkillCandidate into a contract.SkillDocument tagged with source="learned".
func (c SkillCandidate) Document() contract.SkillDocument {
	desc := c.Description
	// Proposals made without a description still need text the model can route on.
	if desc == "" {
		desc = "Workflow for " + strings.Join(c.Tools[:min(len(c.Tools), 4)], " then ") + "."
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

// learnedCatalog stores the workflow groups, the skill versions, and the approval rule in one atomic record.
type learnedCatalog struct {
	// Approval is written by the runtime so the CLI applies the project's rule to the same file.
	Approval string                    `json:"approval,omitempty"`
	Groups   map[string]WorkflowGroup  `json:"groups,omitempty"`
	Versions map[string]SkillCandidate `json:"versions"`
}

// newLearnedCatalog initializes an empty catalog with non-nil maps.
func newLearnedCatalog() learnedCatalog {
	return learnedCatalog{
		Groups:   make(map[string]WorkflowGroup),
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

// Keys lists the catalogs in the file, so a command can find the only one without being told the agent's name.
func (j *JSONFileLearningPersistence) Keys() ([]string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	records, err := j.readAllLocked()
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(records))
	for key := range records {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys, nil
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

// SkillReview manages one agent's learned skill catalog without exposing mutation rights to model tools.
type SkillReview struct {
	store *LearningStore
	key   string
}

var candidateSeq atomic.Uint64

// Review opens the agent's catalog of learned skills.
func (s *LearningStore) Review() *SkillReview {
	return &SkillReview{store: s, key: digestParts(s.agentName, "agent", "")}
}

// ReviewKey opens a catalog by the key it is stored under, for tools that only have the file.
func (s *LearningStore) ReviewKey(key string) *SkillReview {
	return &SkillReview{store: s, key: key}
}

// ProposeDraft stores a proposal for review. Proposing the same version again returns the stored one.
func (r *SkillReview) ProposeDraft(ctx context.Context, cand SkillCandidate) (SkillCandidate, error) {
	if strings.TrimSpace(cand.Name) == "" || strings.TrimSpace(cand.Instructions) == "" {
		return SkillCandidate{}, errors.New("candidate requires a name and instructions")
	}
	if strings.TrimSpace(cand.Version) == "" {
		cand.Version = truncateString(digestParts(cand.Name, fmt.Sprint(time.Now().UnixNano()), fmt.Sprint(candidateSeq.Add(1))), 24)
	}
	cand.Status, cand.Evaluation = CandidateDraft, nil
	cand.Tools = append([]string{}, cand.Tools...)
	cand.Evidence = append([]string{}, cand.Evidence...)
	err := r.update(ctx, func(cat *learnedCatalog) (bool, error) {
		// A retried proposal must not undo a decision that was already made on it.
		if existing, ok := cat.Versions[cand.Version]; ok {
			cand = existing
			return false, nil
		}
		if len(cat.Versions) >= maxCatalogVersions {
			return false, errors.New("skill catalog version limit reached")
		}
		cat.Versions[cand.Version] = cand
		return true, nil
	})
	return cand, err
}

// approvalMode returns this store's rule, or the one the runtime saved in the catalog.
func (r *SkillReview) approvalMode(cat *learnedCatalog) string {
	if r.store.approval != "" {
		return r.store.approval
	}
	return cat.Approval
}

// checkEligibility enforces tool access and the evaluation rule before a skill is published.
func (r *SkillReview) checkEligibility(cat *learnedCatalog, item SkillCandidate) error {
	if !r.store.allToolsPermitted(item.Tools) {
		return errors.New("skill references unavailable tools")
	}
	// A recorded evaluation always counts, even when the project does not require one.
	if item.Evaluation != nil && !item.Evaluation.Passed() {
		return errors.New("evaluation failed")
	}
	mode := r.approvalMode(cat)
	if item.Evaluation == nil && (mode == agentir.ApprovalEvaluated || mode == agentir.ApprovalAutomatic) {
		return errors.New("evaluation required")
	}
	return nil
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
		if score.Passed() && r.approvalMode(current) == agentir.ApprovalAutomatic {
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

// Get returns one version, and false when it does not exist.
func (r *SkillReview) Get(ctx context.Context, version string) (SkillCandidate, bool, error) {
	cat, _, _, err := r.read(ctx)
	if err != nil {
		return SkillCandidate{}, false, err
	}
	item, ok := cat.Versions[version]
	return item, ok, nil
}

// ActiveSource returns a live contract.SkillSource exposing only active learned skills with source="learned".
func (r *SkillReview) ActiveSource() *LearnedSkillSource {
	return &LearnedSkillSource{review: r}
}

// activateLocked validates eligibility, supersedes prior active versions of the same name, and activates version.
func (r *SkillReview) activateLocked(cat *learnedCatalog, version string) error {
	item := cat.Versions[version]
	if err := r.checkEligibility(cat, item); err != nil {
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

// read decodes a detached catalog snapshot and its CAS version from persistence.
func (r *SkillReview) read(ctx context.Context) (learnedCatalog, int64, bool, error) {
	raw, ver, found, err := r.store.persistence.Load(ctx, r.key)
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
	if cat.Groups == nil {
		cat.Groups = make(map[string]WorkflowGroup)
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
		cat.Approval = r.approvalMode(&cat)
		encoded, err := json.Marshal(cat)
		if err != nil {
			return err
		}
		written, err := r.store.persistence.Save(ctx, r.key, encoded, ver, !found)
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
		a.Description == b.Description &&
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

// truncateString slices s to at most n bytes safely.
func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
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
