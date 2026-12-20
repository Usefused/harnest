// Package skills defines pluggable skill sources, dynamic skill selectors, and an in-memory learning proposal store.
package skills

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"harnest.dev/harnest/internal/agentir"
)

// SkillSource abstracts listing, loading, and reading auxiliary resources for skills.
type SkillSource interface {
	Summaries(names []string) []Summary
	Load(name string) (LoadedSkill, error)
	ReadResource(skillName, relPath string) (string, error)
}

// FilesystemSource adapts Loader into the SkillSource interface backed by local SKILL.md bundles.
type FilesystemSource struct {
	loader *Loader
}

// NewFilesystemSource creates a SkillSource backed by SKILL.md bundles under baseDir.
func NewFilesystemSource(baseDir string, specs map[string]agentir.SkillSpec) (*FilesystemSource, error) {
	loader, err := NewLoader(baseDir, specs)
	// Surface base-dir or path-traversal validation failures immediately.
	if err != nil {
		return nil, err
	}
	return &FilesystemSource{loader: loader}, nil
}

// NewFilesystemSourceFromLoader wraps an existing Loader as a SkillSource.
func NewFilesystemSourceFromLoader(loader *Loader) *FilesystemSource {
	return &FilesystemSource{loader: loader}
}

// Summaries returns metadata summaries from the underlying Loader.
func (s *FilesystemSource) Summaries(names []string) []Summary {
	if s == nil || s.loader == nil {
		return nil
	}
	return s.loader.Summaries(names)
}

// Load reads the full SKILL.md body and declared resources for name.
func (s *FilesystemSource) Load(name string) (LoadedSkill, error) {
	if s == nil || s.loader == nil {
		return LoadedSkill{}, fmt.Errorf("filesystem skill source is nil")
	}
	return s.loader.Load(name)
}

// ReadResource reads a declared resource file inside skillName.
func (s *FilesystemSource) ReadResource(skillName, relPath string) (string, error) {
	if s == nil || s.loader == nil {
		return "", fmt.Errorf("filesystem skill source is nil")
	}
	return s.loader.ReadResource(skillName, relPath)
}

// Selector filters and ranks candidate skills for a prompt turn according to SkillSelectionSpec.
type Selector interface {
	Select(ctx context.Context, query string, candidates []Summary, spec *agentir.SkillSelectionSpec) ([]Summary, error)
}

// DecisionFunc computes relevance scores in [0,1] for each candidate skill name.
type DecisionFunc func(ctx context.Context, query string, candidates []Summary) (map[string]float64, error)

// AllSelector retains every candidate skill, honoring an optional MaxSkills cap.
type AllSelector struct{}

// Select returns candidates verbatim up to spec.MaxSkills when specified.
func (AllSelector) Select(_ context.Context, _ string, candidates []Summary, spec *agentir.SkillSelectionSpec) ([]Summary, error) {
	out := append([]Summary(nil), candidates...)
	return capSkills(out, spec), nil
}

// KeywordSelector ranks candidate skills by normalized token overlap against name and description.
type KeywordSelector struct{}

// Select scores candidates by query-token overlap, filters by Threshold, and caps by MaxSkills.
func (KeywordSelector) Select(_ context.Context, query string, candidates []Summary, spec *agentir.SkillSelectionSpec) ([]Summary, error) {
	queryTokens := tokenize(query)
	// Return capped candidates unchanged when the query has no searchable tokens.
	if len(queryTokens) == 0 {
		return capSkills(append([]Summary(nil), candidates...), spec), nil
	}
	scored := make([]scoredSkill, 0, len(candidates))
	threshold := selectionThreshold(spec)
	for _, cand := range candidates {
		score := keywordOverlapScore(queryTokens, cand)
		if score < threshold {
			continue
		}
		scored = append(scored, scoredSkill{summary: cand, score: score})
	}
	return finalizeScoredSkills(scored, spec), nil
}

// DecisionSelector delegates scoring to a pluggable DecisionFunc and falls back to KeywordSelector when nil.
type DecisionSelector struct {
	Decide DecisionFunc
}

// Select invokes Decide (or KeywordSelector fallback), applies Threshold, and caps by MaxSkills.
func (d DecisionSelector) Select(ctx context.Context, query string, candidates []Summary, spec *agentir.SkillSelectionSpec) ([]Summary, error) {
	// Fall back deterministically to keyword scoring when no external decision callback is wired.
	if d.Decide == nil {
		return KeywordSelector{}.Select(ctx, query, candidates, spec)
	}
	scores, err := d.Decide(ctx, query, candidates)
	if err != nil {
		return nil, err
	}
	threshold := selectionThreshold(spec)
	scored := make([]scoredSkill, 0, len(candidates))
	for _, cand := range candidates {
		score := scores[cand.Name]
		if score < threshold {
			continue
		}
		scored = append(scored, scoredSkill{summary: cand, score: score})
	}
	return finalizeScoredSkills(scored, spec), nil
}

// NewSelectorForSpec chooses an appropriate Selector implementation from SkillSelectionSpec.Mode.
func NewSelectorForSpec(spec *agentir.SkillSelectionSpec, decide DecisionFunc) Selector {
	if spec == nil {
		return AllSelector{}
	}
	switch strings.ToLower(strings.TrimSpace(spec.Mode)) {
	case "keyword", "lexical":
		return KeywordSelector{}
	case "decision", "semantic", "llm":
		return DecisionSelector{Decide: decide}
	default:
		return AllSelector{}
	}
}

// scoredSkill pairs a candidate Summary with its relevance score for deterministic sorting.
type scoredSkill struct {
	summary Summary
	score   float64
}

// finalizeScoredSkills sorts by descending score (tie-broken by name) and applies MaxSkills.
func finalizeScoredSkills(scored []scoredSkill, spec *agentir.SkillSelectionSpec) []Summary {
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].summary.Name < scored[j].summary.Name
	})
	out := make([]Summary, 0, len(scored))
	for _, item := range scored {
		out = append(out, item.summary)
	}
	return capSkills(out, spec)
}

// capSkills truncates out to spec.MaxSkills when a positive cap is configured.
func capSkills(out []Summary, spec *agentir.SkillSelectionSpec) []Summary {
	if spec != nil && spec.MaxSkills != nil && *spec.MaxSkills > 0 && len(out) > *spec.MaxSkills {
		return out[:*spec.MaxSkills]
	}
	return out
}

// selectionThreshold returns the configured score threshold or 0 when unset.
func selectionThreshold(spec *agentir.SkillSelectionSpec) float64 {
	if spec != nil && spec.Threshold != nil {
		return *spec.Threshold
	}
	return 0
}

// keywordOverlapScore computes the fraction of query tokens present in a skill's name or description.
func keywordOverlapScore(queryTokens map[string]struct{}, cand Summary) float64 {
	if len(queryTokens) == 0 {
		return 0
	}
	docTokens := tokenize(cand.Name + " " + cand.Description)
	matches := 0
	for tok := range queryTokens {
		if _, ok := docTokens[tok]; ok {
			matches++
		}
	}
	return float64(matches) / float64(len(queryTokens))
}

// tokenize lowercases text and splits on non-alphanumeric runes into a unique token set.
func tokenize(text string) map[string]struct{} {
	parts := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			out[p] = struct{}{}
		}
	}
	return out
}
