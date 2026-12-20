// File selector_decision.go implements DecisionSkillSelector backed by contract.DecisionProvider or an LLM ranker.
package skills

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// staticSkillError is an allocation-free sentinel error so slim binaries can dead-code-eliminate the skills package.
type staticSkillError string

// Error implements the error interface for staticSkillError.
func (e staticSkillError) Error() string { return string(e) }

// ErrDecisionProviderUnconfigured is returned when DecisionSkillSelector has no DecisionProvider or Ranker and fallback is disabled.
var ErrDecisionProviderUnconfigured error = staticSkillError("decision skill selector has no configured DecisionProvider or ranker")

var (
	skillMentionOnce    sync.Once
	skillMentionPattern *regexp.Regexp
)

// getSkillMentionPattern lazily compiles the $skill-name pattern so unused skills packages keep no package init.
func getSkillMentionPattern() *regexp.Regexp {
	skillMentionOnce.Do(func() {
		skillMentionPattern = regexp.MustCompile(`\$([a-zA-Z0-9][a-zA-Z0-9._-]*)`)
	})
	return skillMentionPattern
}

// LLMRanker scores candidate skills for a prompt turn using a model backend.
type LLMRanker interface {
	RankSkills(ctx context.Context, query string, candidates []Summary, instructions string) (map[string]float64, error)
}

// SelectionResult carries selected skills together with whether keyword fallback was used.
type SelectionResult struct {
	Skills       []Summary
	UsedFallback bool
}

// DecisionSkillSelector selects skills via an injected contract.DecisionProvider or LLMRanker.
// When unconfigured, it fails explicitly with ErrDecisionProviderUnconfigured unless FallbackToKeyword is true.
type DecisionSkillSelector struct {
	Provider          contract.DecisionProvider
	Ranker            LLMRanker
	Instructions      string
	MaxCandidates     int
	Timeout           time.Duration
	FallbackToKeyword bool
}

// Select ranks candidates using the configured DecisionProvider or LLMRanker, honoring threshold, maxSkills, and $skill mentions.
func (d DecisionSkillSelector) Select(ctx context.Context, query string, candidates []Summary, spec *agentir.SkillSelectionSpec) ([]Summary, error) {
	res, err := d.SelectWithMeta(ctx, query, candidates, spec)
	if err != nil {
		return nil, err
	}
	return res.Skills, nil
}

// SelectWithMeta returns the selected skills plus an explicit flag indicating whether fallback ranking occurred.
func (d DecisionSkillSelector) SelectWithMeta(ctx context.Context, query string, candidates []Summary, spec *agentir.SkillSelectionSpec) (SelectionResult, error) {
	if len(candidates) == 0 {
		return SelectionResult{}, nil
	}
	bounded := limitCandidates(candidates, d.MaxCandidates)
	scores, err := d.scoreCandidates(ctx, query, bounded)
	if err != nil {
		// Fall back to keyword overlap only when callers explicitly opt into FallbackToKeyword.
		if d.FallbackToKeyword {
			selected, kwErr := KeywordSelector{}.Select(ctx, query, bounded, spec)
			return SelectionResult{Skills: selected, UsedFallback: true}, kwErr
		}
		return SelectionResult{}, err
	}
	threshold := selectionThreshold(spec)
	mentions := extractMentionSet(query)
	scored := make([]scoredSkill, 0, len(bounded))
	for _, cand := range bounded {
		score := scores[cand.Name]
		// Always preserve explicitly $mentioned skills even if the ranker scored them low.
		if _, mentioned := mentions[strings.ToLower(cand.Name)]; mentioned {
			score = 1.0
		}
		if score < threshold {
			continue
		}
		scored = append(scored, scoredSkill{summary: cand, score: score})
	}
	return SelectionResult{Skills: finalizeScoredSkills(scored, spec)}, nil
}

// scoreCandidates dispatches scoring to the configured Ranker or DecisionProvider with optional timeout.
func (d DecisionSkillSelector) scoreCandidates(ctx context.Context, query string, candidates []Summary) (map[string]float64, error) {
	callCtx, cancel := withSelectionTimeout(ctx, d.Timeout)
	defer cancel()
	// Prefer a batch LLMRanker when both Ranker and DecisionProvider are supplied.
	if d.Ranker != nil {
		return d.Ranker.RankSkills(callCtx, query, candidates, d.Instructions)
	}
	if d.Provider != nil {
		return DecisionFuncFromProvider(d.Provider, d.Instructions)(callCtx, query, candidates)
	}
	return nil, ErrDecisionProviderUnconfigured
}

// DecisionFuncFromProvider adapts a contract.DecisionProvider into a DecisionFunc over candidate skills.
func DecisionFuncFromProvider(provider contract.DecisionProvider, instructions string) DecisionFunc {
	return func(ctx context.Context, query string, candidates []Summary) (map[string]float64, error) {
		if provider == nil {
			return nil, ErrDecisionProviderUnconfigured
		}
		scores := make(map[string]float64, len(candidates))
		caps := provider.Capabilities()
		kind := selectDecisionKind(caps)
		for _, cand := range candidates {
			req := buildSkillDecisionRequest(kind, query, cand, instructions)
			res, err := provider.Decide(ctx, req)
			if err != nil {
				return nil, fmt.Errorf("decide skill %q: %w", cand.Name, err)
			}
			scores[cand.Name] = extractDecisionScore(res)
		}
		return scores, nil
	}
}

// selectDecisionKind picks score when supported, falling back to predicate for boolean-only providers.
func selectDecisionKind(caps contract.DecisionCapabilities) contract.DecisionKind {
	if caps.SupportsScores {
		return contract.DecisionKindScore
	}
	for _, k := range caps.Kinds {
		if k == contract.DecisionKindScore {
			return contract.DecisionKindScore
		}
	}
	for _, k := range caps.Kinds {
		if k == contract.DecisionKindPredicate {
			return contract.DecisionKindPredicate
		}
	}
	return contract.DecisionKindScore
}

// buildSkillDecisionRequest builds a normalized [0,1] scoring or predicate request for one skill candidate.
func buildSkillDecisionRequest(kind contract.DecisionKind, query string, cand Summary, instructions string) contract.DecisionRequest {
	minScore, maxScore := 0.0, 1.0
	prompt := fmt.Sprintf("Rate relevance of skill %q (%s) for the request: %s", cand.Name, cand.Description, query)
	if strings.TrimSpace(instructions) != "" {
		prompt = strings.TrimSpace(instructions) + "\n" + prompt
	}
	return contract.DecisionRequest{
		Kind:     kind,
		Name:     "skill_select:" + cand.Name,
		Prompt:   prompt,
		Input:    map[string]any{"query": query, "skill": cand.Name, "description": cand.Description},
		MinScore: &minScore,
		MaxScore: &maxScore,
	}
}

// extractDecisionScore normalizes score, predicate, or confidence fields from a DecisionResult into [0,1].
func extractDecisionScore(res contract.DecisionResult) float64 {
	if res.Score != nil {
		return clampUnit(*res.Score)
	}
	if res.Predicate != nil {
		if !*res.Predicate {
			return 0
		}
		if res.Confidence != nil {
			return clampUnit(*res.Confidence)
		}
		return 1
	}
	if res.Confidence != nil {
		return clampUnit(*res.Confidence)
	}
	return 0
}

// clampUnit constrains a score to the closed interval [0,1].
func clampUnit(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// ExtractMentionedSkills extracts unique lowercase skill names explicitly referenced via $skill syntax.
func ExtractMentionedSkills(query string) []string {
	matches := getSkillMentionPattern().FindAllStringSubmatch(query, -1)
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		name := strings.ToLower(m[1])
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

// extractMentionSet converts ExtractMentionedSkills into a fast lookup set.
func extractMentionSet(query string) map[string]struct{} {
	mentions := ExtractMentionedSkills(query)
	set := make(map[string]struct{}, len(mentions))
	for _, m := range mentions {
		set[m] = struct{}{}
	}
	return set
}

// limitCandidates caps the candidate slice evaluated by the ranker when maxCandidates > 0.
func limitCandidates(candidates []Summary, maxCandidates int) []Summary {
	if maxCandidates > 0 && len(candidates) > maxCandidates {
		return candidates[:maxCandidates]
	}
	return candidates
}

// withSelectionTimeout applies a per-selection deadline when timeout > 0.
func withSelectionTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}
