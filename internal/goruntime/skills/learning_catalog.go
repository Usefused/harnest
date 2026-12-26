// File learning_catalog.go owns learned skill proposals: review, publishing, persistence, and loading approved skills.
package skills

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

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

// SkillCandidate captures one immutable-identity version of a learned workflow skill.
type SkillCandidate struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Version     string `json:"version"`
	// UserID names the only user who gets the skill. Empty means everyone who uses the agent.
	UserID       string   `json:"user_id,omitempty"`
	Tools        []string `json:"tools"`
	Evidence     []string `json:"evidence"`
	Nominated    bool     `json:"nominated"`
	Instructions string   `json:"instructions"`
	Status       string   `json:"status"`
	// Withheld keeps the skill away from the agent and all of its subagents. It follows Status.
	Withheld bool `json:"withheld"`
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

// learnedCatalog stores the workflow groups and the skill versions in one atomic record.
type learnedCatalog struct {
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

// put stores a version and keeps its flag in step with its status.
func (c *learnedCatalog) put(item SkillCandidate) {
	item.Withheld = item.Status != CandidateActive
	c.Versions[item.Version] = item
}

// SkillReview manages one learned skill catalog, of an agent or of one of its users, without exposing mutation rights
// to model tools.
type SkillReview struct {
	store *LearningStore
	owner LearningOwner
}

var candidateSeq atomic.Uint64

// Review opens the catalog of learned skills that everyone who uses the agent shares.
func (s *LearningStore) Review() *SkillReview {
	return &SkillReview{store: s, owner: LearningOwner{Agent: s.agentName}}
}

// Owner returns whose skills the catalog holds.
func (r *SkillReview) Owner() LearningOwner {
	return r.owner
}

// ProposeDraft stores a proposal for review. Proposing the same version again returns the stored one.
func (r *SkillReview) ProposeDraft(ctx context.Context, cand SkillCandidate) (SkillCandidate, error) {
	if strings.TrimSpace(cand.Name) == "" || strings.TrimSpace(cand.Instructions) == "" {
		return SkillCandidate{}, errors.New("candidate requires a name and instructions")
	}
	if strings.TrimSpace(cand.Version) == "" {
		cand.Version = truncateString(digestParts(cand.Name, fmt.Sprint(time.Now().UnixNano()), fmt.Sprint(candidateSeq.Add(1))), 24)
	}
	cand.Status, cand.UserID = CandidateDraft, r.owner.User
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
		cat.put(cand)
		cand = cat.Versions[cand.Version]
		return true, nil
	})
	return cand, err
}

// Approve publishes a pending draft when the agent still has its tools.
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
		cat.put(item)
		out = item
		return true, nil
	})
	return out, err
}

// Rollback restores a previously superseded version when the agent still has its tools.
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
		for _, existing := range cat.Versions {
			if existing.Name == item.Name && (existing.Status == CandidateActive || existing.Status == CandidateSuperseded) {
				existing.Status = CandidateRetired
				cat.put(existing)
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

// FindVersion returns the catalog that holds a version, or nil when none does. It refuses to guess between several,
// because the wrong one would release a skill to somebody else.
func FindVersion(ctx context.Context, catalogs []*SkillReview, version string) (*SkillReview, error) {
	var found *SkillReview
	for _, review := range catalogs {
		_, ok, err := review.Get(ctx, version)
		if err != nil {
			return nil, err
		}
		if ok && found != nil {
			return nil, fmt.Errorf("version %q exists for users %q and %q; choose one user, where an empty name means everyone", version, found.owner.User, review.owner.User)
		}
		if ok {
			found = review
		}
	}
	return found, nil
}

// ActiveSource returns a live contract.SkillSource exposing only active learned skills with source="learned".
func (r *SkillReview) ActiveSource() *LearnedSkillSource {
	return &LearnedSkillSource{reviews: func(context.Context) []*SkillReview { return []*SkillReview{r} }}
}

// activateLocked checks the skill's tools, supersedes prior active versions of the same name, and activates version.
func (r *SkillReview) activateLocked(cat *learnedCatalog, version string) error {
	item := cat.Versions[version]
	// A skill must not send the agent to a tool that it lost.
	if !r.store.allToolsPermitted(item.Tools) {
		return errors.New("skill references unavailable tools")
	}
	for _, existing := range cat.Versions {
		if existing.Name == item.Name && existing.Status == CandidateActive {
			existing.Status = CandidateSuperseded
			cat.put(existing)
		}
	}
	item.Status = CandidateActive
	cat.put(item)
	return nil
}

// read decodes a detached catalog snapshot and its CAS version from persistence.
func (r *SkillReview) read(ctx context.Context) (learnedCatalog, int64, bool, error) {
	record, found, err := r.store.persistence.Load(ctx, r.owner)
	if err != nil {
		return learnedCatalog{}, 0, false, fmt.Errorf("load learned skills: %w", err)
	}
	if !found {
		return newLearnedCatalog(), 0, false, nil
	}
	var cat learnedCatalog
	if err := json.Unmarshal(record.Catalog, &cat); err != nil {
		return learnedCatalog{}, 0, false, fmt.Errorf("decode learned catalog: %w", err)
	}
	if cat.Groups == nil {
		cat.Groups = make(map[string]WorkflowGroup)
	}
	if cat.Versions == nil {
		cat.Versions = make(map[string]SkillCandidate)
	}
	r.applyFlags(&cat, record.Withheld)
	return cat, record.Version, true, nil
}

// applyFlags follows flags that a person changed in the database. A cleared flag releases a skill, a set one withdraws it.
func (r *SkillReview) applyFlags(cat *learnedCatalog, withheld map[string]bool) {
	var released []string
	for _, version := range slices.Sorted(maps.Keys(cat.Versions)) {
		item := cat.Versions[version]
		flag, stored := withheld[version]
		if !stored || flag == item.Withheld {
			continue
		}
		if !flag {
			released = append(released, version)
			continue
		}
		item.Status = CandidateDraft
		cat.put(item)
	}
	// Releasing a version replaces an older one of the same name, so this needs the complete list first.
	for _, version := range released {
		// A skill that names a tool the agent lost stays withheld.
		_ = r.activateLocked(cat, version)
	}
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
		written, err := r.store.persistence.Save(ctx, r.owner, LearningChange{
			Catalog: encoded, Version: ver, Create: !found, Skills: slices.Collect(maps.Values(cat.Versions)),
		})
		if err != nil {
			return err
		}
		if written {
			return nil
		}
	}
	return errors.New("concurrent skill catalog updates exceeded retry limit")
}

// LearnedSkillSource adapts the active versions of one or more catalogs into a live contract.SkillSource.
type LearnedSkillSource struct {
	// reviews returns the catalogs that a call may read. A name in an earlier one hides the same name in a later one.
	reviews func(ctx context.Context) []*SkillReview
}

// active lists the released skills that a call may read, in the order of their catalogs.
func (l *LearnedSkillSource) active(ctx context.Context) ([]SkillCandidate, error) {
	var out []SkillCandidate
	for _, review := range l.reviews(ctx) {
		items, err := review.List(ctx)
		if err != nil {
			return nil, err
		}
		// Retired and superseded versions stay hidden.
		out = append(out, slices.DeleteFunc(items, func(item SkillCandidate) bool { return item.Status != CandidateActive })...)
	}
	return out, nil
}

// ListSkills exposes active learned skills tagged with source="learned".
func (l *LearnedSkillSource) ListSkills(ctx context.Context, query, _ string, limit int) (contract.SkillPage, error) {
	items, err := l.active(ctx)
	if err != nil {
		return contract.SkillPage{}, err
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var out []contract.SkillDescriptor
	seen := map[string]bool{}
	for _, item := range items {
		if seen[item.Name] {
			continue
		}
		seen[item.Name] = true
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
	items, err := l.active(ctx)
	if err != nil {
		return contract.SkillDocument{}, err
	}
	for _, item := range items {
		if item.Name == id && (version == "" || item.Version == version) {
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
