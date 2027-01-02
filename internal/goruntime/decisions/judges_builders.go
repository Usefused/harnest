// File judges_builders.go implements choice/levels/predicate scoring judges over
// contract.DecisionProvider and the configured judge factory registry.
package decisions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// scoringJudge evaluates one typed decision question and maps the validated result into a JudgeVerdict.
type scoringJudge struct {
	name     string
	version  string
	provider contract.DecisionProvider
	request  contract.DecisionRequest
	budget   *DailyBudget
	score    func(res contract.DecisionResult) (JudgeVerdict, error)
}

// Name returns the authored judge name.
func (j *scoringJudge) Name() string { return j.name }

// Version returns the authored judge version.
func (j *scoringJudge) Version() string { return j.version }

// Evaluate reserves budget, checks capabilities, calls the provider, and scores the response.
func (j *scoringJudge) Evaluate(ctx context.Context, input any) (JudgeVerdict, error) {
	if j == nil || j.provider == nil {
		name := ""
		if j != nil {
			name = j.name
		}
		return JudgeVerdict{}, judgeConfigError(name, "decision judge provider is nil")
	}
	if err := j.budget.Reserve(); err != nil {
		return JudgeVerdict{}, wrapJudgeError(j.name, err)
	}
	req := j.request
	req.Input = input
	if err := validateCapabilities(req, j.provider.Capabilities()); err != nil {
		return JudgeVerdict{}, wrapJudgeError(j.name, err)
	}
	res, err := j.provider.Decide(ctx, req)
	if err != nil {
		return JudgeVerdict{}, judgeDecisionCallError(ctx, j.name, err)
	}
	verdict, err := j.score(res)
	if err != nil {
		return JudgeVerdict{}, wrapJudgeError(j.name, err)
	}
	verdict.Name = j.name
	return verdict, nil
}

// newScoringBoundJudge validates common construction inputs and returns a timeout-bound judge.
func newScoringBoundJudge(
	name string,
	provider contract.DecisionProvider,
	instructions string,
	req contract.DecisionRequest,
	cfg judgeConfig,
	score func(contract.DecisionResult) (JudgeVerdict, error),
) (*BoundJudge, error) {
	if err := validateJudgeDeclaration(name, cfg); err != nil {
		return nil, judgeConfigError(name, "%v", err)
	}
	if err := validateJudgeInstructions(instructions); err != nil {
		return nil, judgeConfigError(name, "%v", err)
	}
	if provider == nil {
		return nil, judgeConfigError(name, "decision judge provider is nil")
	}
	req.Name = name
	req.Prompt = instructions
	if req.Metadata == nil {
		req.Metadata = map[string]any{}
	}
	req.Metadata["version"] = cfg.version
	core := &scoringJudge{
		name:     name,
		version:  cfg.version,
		provider: provider,
		request:  req,
		budget:   cfg.budget,
		score:    score,
	}
	return BindJudge(core, cfg.timeout, nil), nil
}

// ChoiceJudge authors a reusable bounded-choice judge, optionally scoring a match against expected.
// An empty expected string leaves the verdict unscored while preserving the selected choice.
func ChoiceJudge(
	name string,
	provider contract.DecisionProvider,
	instructions string,
	options []string,
	expected string,
	opts ...JudgeOption,
) (*BoundJudge, error) {
	cfg := newJudgeConfig(opts...)
	if err := validateChoiceOptions(options); err != nil {
		return nil, judgeConfigError(name, "%v", err)
	}
	if err := validateExpectedChoice(options, expected); err != nil {
		return nil, judgeConfigError(name, "%v", err)
	}
	copied := append([]string(nil), options...)
	req := contract.DecisionRequest{
		Kind:    contract.DecisionKindChoice,
		Choices: copied,
	}
	score := func(res contract.DecisionResult) (JudgeVerdict, error) {
		return scoreChoiceResult(res, copied, expected)
	}
	return newScoringBoundJudge(name, provider, instructions, req, cfg, score)
}

// validateExpectedChoice requires expected (when supplied) to be one of the declared options.
func validateExpectedChoice(options []string, expected string) error {
	if expected == "" || containsOption(options, expected) {
		return nil
	}
	return fmt.Errorf("expected must be a declared option")
}

// scoreChoiceResult validates the provider's choice answer and converts it to a JudgeVerdict.
func scoreChoiceResult(res contract.DecisionResult, options []string, expected string) (JudgeVerdict, error) {
	if err := validateChoiceResult(res, options); err != nil {
		return JudgeVerdict{}, err
	}
	verdict := JudgeVerdict{Choice: res.Choice, Rationale: res.Rationale, Raw: res}
	if expected != "" {
		return scoredMatchVerdict(verdict, res.Choice == expected), nil
	}
	verdict.Passed = !isRejectingChoice(res.Choice)
	return verdict, nil
}

// validateChoiceResult checks choice bounds, confidence, and optional probability distribution.
func validateChoiceResult(res contract.DecisionResult, options []string) error {
	if res.Choice == "" || !containsOption(options, res.Choice) {
		return newValidationError("choice result is outside the declared answer space")
	}
	if res.Confidence != nil {
		if err := validateProbabilityValue(*res.Confidence); err != nil {
			return newValidationError("choice confidence is invalid: %v", err)
		}
	}
	if res.Probabilities == nil {
		return nil
	}
	if err := validateDistribution(mapValues(res.Probabilities)); err != nil {
		return newValidationError("choice probabilities are invalid: %v", err)
	}
	if !choiceDistributionCovers(options, res.Probabilities) {
		return newValidationError("choice distribution must cover exactly the declared options")
	}
	return nil
}

// scoredMatchVerdict sets a 0/1 score and pass state from a match result.
func scoredMatchVerdict(verdict JudgeVerdict, match bool) JudgeVerdict {
	score := 0.0
	if match {
		score = 1.0
	}
	verdict.Score = &score
	verdict.Passed = match
	return verdict
}

// isRejectingChoice reports whether choice is one of the built-in negative verdict words.
func isRejectingChoice(choice string) bool {
	return choice == "fail" || choice == "reject" || choice == "deny"
}

// validateChoiceOptions requires at least two distinct identifier options.
func validateChoiceOptions(options []string) error {
	if len(options) < 2 {
		return fmt.Errorf("choice questions require at least two options")
	}
	seen := make(map[string]bool, len(options))
	for _, opt := range options {
		if err := validateJudgeIdentifier(opt); err != nil {
			return fmt.Errorf("invalid choice option %q: %w", opt, err)
		}
		if seen[opt] {
			return fmt.Errorf("choice options must be distinct")
		}
		seen[opt] = true
	}
	return nil
}

// LevelsJudge authors a reusable ordered-level judge scoring the normalized selected position in [0,1].
func LevelsJudge(
	name string,
	provider contract.DecisionProvider,
	instructions string,
	levels []string,
	opts ...JudgeOption,
) (*BoundJudge, error) {
	cfg := newJudgeConfig(opts...)
	if err := validateLevels(levels); err != nil {
		return nil, judgeConfigError(name, "%v", err)
	}
	copied := append([]string(nil), levels...)
	minVal := 0.0
	maxVal := float64(len(copied) - 1)
	req := contract.DecisionRequest{
		Kind:     contract.DecisionKindScore,
		MinScore: &minVal,
		MaxScore: &maxVal,
		Metadata: map[string]any{"levels": append([]string(nil), copied...)},
	}
	score := func(res contract.DecisionResult) (JudgeVerdict, error) {
		if res.Score == nil {
			return JudgeVerdict{}, newValidationError("score result is outside the declared rubric")
		}
		value := *res.Score
		if value < minVal || value > maxVal {
			return JudgeVerdict{}, newValidationError("score result is outside the declared rubric")
		}
		if res.Confidence != nil {
			if err := validateProbabilityValue(*res.Confidence); err != nil {
				return JudgeVerdict{}, newValidationError("score confidence is invalid: %v", err)
			}
		}
		if res.ScoreProbabilities != nil {
			if err := validateDistribution(res.ScoreProbabilities); err != nil {
				return JudgeVerdict{}, newValidationError("score probabilities are invalid: %v", err)
			}
			if len(res.ScoreProbabilities) != len(copied) {
				return JudgeVerdict{}, newValidationError("score distribution must cover exactly the declared levels")
			}
		}
		normalized := value / maxVal
		return JudgeVerdict{
			Passed:    normalized >= 0.5,
			Score:     &normalized,
			Rationale: res.Rationale,
			Raw:       res,
		}, nil
	}
	return newScoringBoundJudge(name, provider, instructions, req, cfg, score)
}

// validateLevels requires at least two distinct nonempty level labels.
func validateLevels(levels []string) error {
	if len(levels) < 2 {
		return fmt.Errorf("score questions require at least two levels")
	}
	seen := make(map[string]bool, len(levels))
	for _, level := range levels {
		if strings.TrimSpace(level) == "" {
			return fmt.Errorf("score levels must be nonempty text")
		}
		if seen[level] {
			return fmt.Errorf("score levels must be distinct")
		}
		seen[level] = true
	}
	return nil
}

// PredicateJudge authors a reusable statement judge scoring the calibrated probability in [0,1].
func PredicateJudge(
	name string,
	provider contract.DecisionProvider,
	instructions string,
	opts ...JudgeOption,
) (*BoundJudge, error) {
	cfg := newJudgeConfig(opts...)
	req := contract.DecisionRequest{Kind: contract.DecisionKindPredicate}
	score := func(res contract.DecisionResult) (JudgeVerdict, error) {
		probability, err := predicateProbability(res)
		if err != nil {
			return JudgeVerdict{}, err
		}
		if res.Confidence != nil {
			if err := validateProbabilityValue(*res.Confidence); err != nil {
				return JudgeVerdict{}, newValidationError("predicate confidence is invalid: %v", err)
			}
		}
		return JudgeVerdict{
			Passed:    probability >= 0.5,
			Score:     &probability,
			Rationale: res.Rationale,
			Raw:       res,
		}, nil
	}
	return newScoringBoundJudge(name, provider, instructions, req, cfg, score)
}

// predicateProbability uses the calibrated probability when present, falling back to the boolean
// verdict as 1 or 0 for providers that only populate Predicate.
func predicateProbability(res contract.DecisionResult) (float64, error) {
	if res.Probability != nil {
		if err := validateProbabilityValue(*res.Probability); err != nil {
			return 0, newValidationError("predicate probability is invalid: %v", err)
		}
		return *res.Probability, nil
	}
	if res.Predicate != nil {
		if *res.Predicate {
			return 1, nil
		}
		return 0, nil
	}
	return 0, newValidationError("predicate response is missing its verdict")
}

// JudgeFactory builds a named reusable judge from configuration options.
type JudgeFactory func(options map[string]any) (Judge, error)

var (
	judgeFactoryMu sync.RWMutex
	judgeFactories = map[string]JudgeFactory{}
)

// RegisterJudgeFactory installs or replaces the factory resolved by ConfiguredJudge under name.
func RegisterJudgeFactory(name string, factory JudgeFactory) error {
	if err := validateJudgeIdentifier(name); err != nil {
		return judgeConfigError(name, "%v", err)
	}
	if factory == nil {
		return judgeConfigError(name, "judge factory must be non-nil")
	}
	judgeFactoryMu.Lock()
	defer judgeFactoryMu.Unlock()
	judgeFactories[name] = factory
	return nil
}

// unregisterJudgeFactory removes a registered factory so isolated tests leave no global state.
func unregisterJudgeFactory(name string) {
	judgeFactoryMu.Lock()
	defer judgeFactoryMu.Unlock()
	delete(judgeFactories, name)
}

// ConfiguredJudge resolves a registered judge factory by name and verifies the returned judge identity.
// Optional option maps are shallow-copied and merged before being passed to the factory.
func ConfiguredJudge(name string, options ...map[string]any) (*BoundJudge, error) {
	if err := validateJudgeIdentifier(name); err != nil {
		return nil, judgeConfigError(name, "%v", err)
	}
	judgeFactoryMu.RLock()
	factory, ok := judgeFactories[name]
	judgeFactoryMu.RUnlock()
	if !ok {
		return nil, wrapJudgeError(name, fmt.Errorf("%w: %s", ErrUnknownJudgeFactory, name))
	}
	merged := map[string]any{}
	for _, opts := range options {
		for k, v := range opts {
			merged[k] = v
		}
	}
	judge, err := factory(merged)
	if err != nil {
		return nil, wrapJudgeError(name, fmt.Errorf("failed to build configured judge: %w", err))
	}
	if judge == nil {
		return nil, wrapJudgeError(name, errors.New("factory must return a judge"))
	}
	if strings.TrimSpace(judge.Name()) != name {
		return nil, wrapJudgeError(name, fmt.Errorf("factory must return a judge named %s", name))
	}
	if bound, ok := judge.(*BoundJudge); ok {
		if bound == nil {
			return nil, wrapJudgeError(name, errors.New("factory must return a judge"))
		}
		return bound, nil
	}
	return BindJudge(judge, 0, nil), nil
}
