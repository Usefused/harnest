// Package decisions implements typed decisions, routing policies, fixture/HTTP/JEV providers, and budgeted judges.
package decisions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// DecisionAction describes the policy action chosen for a typed decision outcome.
type DecisionAction string

// Canonical DecisionAction constants.
const (
	ActionAllow   DecisionAction = "allow"
	ActionDeny    DecisionAction = "deny"
	ActionReview  DecisionAction = "review"
	ActionRoute   DecisionAction = "route"
	ActionAbstain DecisionAction = "abstain"
)

// DecisionOutcome pairs a selected policy action with its raw DecisionResult and optional error reason.
type DecisionOutcome struct {
	Action  DecisionAction          `json:"action"`
	Target  string                  `json:"target,omitempty"`
	Passed  bool                    `json:"passed"`
	Result  contract.DecisionResult `json:"result"`
	Reason  string                  `json:"reason,omitempty"`
	Errored bool                    `json:"errored,omitempty"`
}

// Predicate defines a boolean typed decision question.
type Predicate struct {
	Name   string
	Prompt string
}

// PredicateResult carries the typed boolean outcome of a Predicate evaluation.
type PredicateResult struct {
	Value      bool
	Confidence *float64
	Rationale  string
	// Probability is the calibrated probability of true (0..1), when the provider supplies one.
	Probability *float64
	Raw         contract.DecisionResult
}

// Evaluate invokes provider with a predicate DecisionRequest and validates the returned verdict.
func (p Predicate) Evaluate(ctx context.Context, provider contract.DecisionProvider, input any) (PredicateResult, error) {
	if provider == nil {
		return PredicateResult{}, errors.New("decision provider is nil")
	}
	res, err := provider.Decide(ctx, contract.DecisionRequest{
		Kind:   contract.DecisionKindPredicate,
		Name:   p.Name,
		Prompt: p.Prompt,
		Input:  input,
	})
	if err != nil {
		return PredicateResult{}, err
	}
	if res.Predicate == nil {
		return PredicateResult{}, fmt.Errorf("predicate %q returned empty verdict", p.Name)
	}
	if err := validateProbability(res.Probability); err != nil {
		return PredicateResult{}, fmt.Errorf("predicate %q returned invalid probability: %w", p.Name, err)
	}
	return PredicateResult{
		Value:       *res.Predicate,
		Confidence:  res.Confidence,
		Rationale:   res.Rationale,
		Probability: res.Probability,
		Raw:         res,
	}, nil
}

// Choice defines a bounded single-select typed decision question.
type Choice struct {
	Name    string
	Prompt  string
	Options []string
}

// ChoiceResult carries the validated option returned by a Choice evaluation.
type ChoiceResult struct {
	Selected   string
	Confidence *float64
	Rationale  string
	// Probabilities is an option -> probability distribution (sums to 1), when present.
	Probabilities map[string]float64
	Raw           contract.DecisionResult
}

// Evaluate invokes provider with a choice DecisionRequest and ensures the returned option is bounded.
func (c Choice) Evaluate(ctx context.Context, provider contract.DecisionProvider, input any) (ChoiceResult, error) {
	if provider == nil {
		return ChoiceResult{}, errors.New("decision provider is nil")
	}
	if len(c.Options) == 0 {
		return ChoiceResult{}, fmt.Errorf("choice %q requires at least one option", c.Name)
	}
	res, err := provider.Decide(ctx, contract.DecisionRequest{
		Kind:    contract.DecisionKindChoice,
		Name:    c.Name,
		Prompt:  c.Prompt,
		Input:   input,
		Choices: append([]string(nil), c.Options...),
	})
	if err != nil {
		return ChoiceResult{}, err
	}
	if !containsOption(c.Options, res.Choice) {
		return ChoiceResult{}, fmt.Errorf("choice %q returned invalid option %q", c.Name, res.Choice)
	}
	probs := cloneProbabilities(res.Probabilities)
	if probs != nil {
		if err := validateDistribution(mapValues(probs)); err != nil {
			return ChoiceResult{}, fmt.Errorf("choice %q returned invalid probabilities: %w", c.Name, err)
		}
	}
	return ChoiceResult{
		Selected:      res.Choice,
		Confidence:    res.Confidence,
		Rationale:     res.Rationale,
		Probabilities: probs,
		Raw:           res,
	}, nil
}

// Score defines a bounded numeric typed decision question.
type Score struct {
	Name   string
	Prompt string
	Min    float64
	Max    float64
}

// ScoreResult carries the validated numeric value returned by a Score evaluation.
type ScoreResult struct {
	Value      float64
	Confidence *float64
	Rationale  string
	// Probabilities is an ordered level distribution (sums to 1), when present.
	Probabilities []float64
	Raw           contract.DecisionResult
}

// Evaluate invokes provider with a score DecisionRequest and verifies bounds.
func (s Score) Evaluate(ctx context.Context, provider contract.DecisionProvider, input any) (ScoreResult, error) {
	if provider == nil {
		return ScoreResult{}, errors.New("decision provider is nil")
	}
	minVal, maxVal := s.bounds()
	res, err := provider.Decide(ctx, contract.DecisionRequest{
		Kind:     contract.DecisionKindScore,
		Name:     s.Name,
		Prompt:   s.Prompt,
		Input:    input,
		MinScore: &minVal,
		MaxScore: &maxVal,
	})
	if err != nil {
		return ScoreResult{}, err
	}
	if res.Score == nil {
		return ScoreResult{}, fmt.Errorf("score %q returned empty value", s.Name)
	}
	if *res.Score < minVal || *res.Score > maxVal {
		return ScoreResult{}, fmt.Errorf("score %q value %v out of bounds [%v,%v]", s.Name, *res.Score, minVal, maxVal)
	}
	probs := append([]float64(nil), res.ScoreProbabilities...)
	if probs != nil {
		if err := validateDistribution(probs); err != nil {
			return ScoreResult{}, fmt.Errorf("score %q returned invalid probabilities: %w", s.Name, err)
		}
	}
	return ScoreResult{
		Value:         *res.Score,
		Confidence:    res.Confidence,
		Rationale:     res.Rationale,
		Probabilities: probs,
		Raw:           res,
	}, nil
}

// bounds returns [Min, Max], defaulting to [0, 1] when both are zero.
func (s Score) bounds() (float64, float64) {
	if s.Min == 0 && s.Max == 0 {
		return 0, 1
	}
	return s.Min, s.Max
}

// ChoicePolicy maps bounded Choice selections to policy actions with optional confidence floor and error fallback.
type ChoicePolicy struct {
	Routes        map[string]DecisionAction
	MinConfidence float64
	Fallback      DecisionAction
	OnError       DecisionAction
}

// Apply evaluates a ChoiceResult against configured routes, confidence floor, and fallback action.
func (p ChoicePolicy) Apply(res ChoiceResult, err error) DecisionOutcome {
	if err != nil {
		return errorOutcome(p.OnError, err)
	}
	if p.MinConfidence > 0 && (res.Confidence == nil || *res.Confidence < p.MinConfidence) {
		return DecisionOutcome{Action: defaultAction(p.Fallback, ActionAbstain), Target: res.Selected, Result: res.Raw, Reason: "confidence below threshold"}
	}
	if action, ok := p.Routes[res.Selected]; ok {
		return DecisionOutcome{Action: action, Target: res.Selected, Passed: action == ActionAllow || action == ActionRoute, Result: res.Raw, Reason: res.Rationale}
	}
	return DecisionOutcome{Action: defaultAction(p.Fallback, ActionAbstain), Target: res.Selected, Result: res.Raw, Reason: "unmapped choice"}
}

// ThresholdPolicy compares a ScoreResult against Threshold with fail-safe OnError handling.
type ThresholdPolicy struct {
	Threshold     float64
	MinConfidence float64
	PassAction    DecisionAction
	FailAction    DecisionAction
	OnError       DecisionAction
}

// Apply converts a ScoreResult into a pass/fail DecisionOutcome.
func (p ThresholdPolicy) Apply(res ScoreResult, err error) DecisionOutcome {
	if err != nil {
		return errorOutcome(p.OnError, err)
	}
	if p.MinConfidence > 0 && (res.Confidence == nil || *res.Confidence < p.MinConfidence) {
		return DecisionOutcome{Action: defaultAction(p.FailAction, ActionReview), Result: res.Raw, Reason: "confidence below threshold"}
	}
	if res.Value >= p.Threshold {
		return DecisionOutcome{Action: defaultAction(p.PassAction, ActionAllow), Passed: true, Result: res.Raw, Reason: res.Rationale}
	}
	return DecisionOutcome{Action: defaultAction(p.FailAction, ActionDeny), Passed: false, Result: res.Raw, Reason: res.Rationale}
}

// Decisions registers named decision definitions and evaluates them with timeout and telemetry hooks.
type Decisions struct {
	provider        contract.DecisionProvider
	providerName    string
	providerVersion string
	telemetry       contract.TelemetryRecorder
	timeout         time.Duration
	mu              sync.RWMutex
	bindings        map[string]DecisionBinding
}

// NewDecisions creates a Decisions registry backed by provider and optional telemetry recorder.
func NewDecisions(provider contract.DecisionProvider, telemetry contract.TelemetryRecorder) *Decisions {
	d := &Decisions{
		provider:        provider,
		telemetry:       telemetry,
		providerName:    "default",
		providerVersion: "1",
		bindings:        make(map[string]DecisionBinding),
	}
	if info, ok := provider.(ProviderInfo); ok {
		if n := info.ProviderName(); n != "" {
			d.providerName = n
		}
		if v := info.ProviderVersion(); v != "" {
			d.providerVersion = v
		}
	}
	return d
}

// WithTimeout configures a default per-evaluation timeout on the Decisions registry.
func (d *Decisions) WithTimeout(timeout time.Duration) *Decisions {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.timeout = timeout
	return d
}

// Register stores a named reusable DecisionRequest template using the registry's default provider.
func (d *Decisions) Register(name string, req contract.DecisionRequest) error {
	return d.RegisterBinding(name, DecisionBinding{Request: req})
}

// RegisterBinding stores a named binding that carries its own provider and on_error handler.
func (d *Decisions) RegisterBinding(name string, binding DecisionBinding) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return errors.New("decision name must be non-empty")
	}
	binding.Name = trimmed
	if binding.Request.Name == "" {
		binding.Request.Name = trimmed
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.bindings[trimmed] = binding
	return nil
}

// Evaluate looks up a registered decision by name, injects input, and emits a harnest.decision.evaluate span.
func (d *Decisions) Evaluate(ctx context.Context, name string, input any) (contract.DecisionResult, error) {
	eval, err := d.EvaluateDetailed(ctx, name, input)
	return eval.Result, err
}

// containsOption checks exact option membership.
func containsOption(options []string, candidate string) bool {
	for _, opt := range options {
		if opt == candidate {
			return true
		}
	}
	return false
}

// errorOutcome builds a fail-safe DecisionOutcome when provider evaluation returns an error.
func errorOutcome(onError DecisionAction, err error) DecisionOutcome {
	return DecisionOutcome{
		Action:  defaultAction(onError, ActionDeny),
		Passed:  false,
		Reason:  err.Error(),
		Errored: true,
	}
}

// defaultAction returns action when non-empty or fallback otherwise.
func defaultAction(action, fallback DecisionAction) DecisionAction {
	if action == "" {
		return fallback
	}
	return action
}

// withOptionalDeadline derives a child timeout context when timeout > 0.
func withOptionalDeadline(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}
