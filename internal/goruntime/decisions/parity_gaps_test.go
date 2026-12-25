// File parity_gaps_test.go verifies the Python-parity decision additions:
// calibrated predicate probabilities, choice/score distributions, named bindings
// with provenance and on_error, batch answers, scope-checked context/output, and
// JSON state freezing.
package decisions

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

func gapBoolPtr(b bool) *bool        { return &b }
func gapFloatPtr(f float64) *float64 { return &f }

// gapProvider is a programmable provider with declared capabilities and optional provenance.
type gapProvider struct {
	name    string
	version string
	caps    contract.DecisionCapabilities
	decide  func(ctx context.Context, req contract.DecisionRequest) (contract.DecisionResult, error)
}

func (p *gapProvider) Capabilities() contract.DecisionCapabilities { return p.caps }
func (p *gapProvider) ProviderName() string                        { return p.name }
func (p *gapProvider) ProviderVersion() string                     { return p.version }
func (p *gapProvider) Decide(ctx context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
	return p.decide(ctx, req)
}

// gapAllKinds declares support for every decision kind (an empty Kinds slice also means "all").
func gapAllKinds() contract.DecisionCapabilities {
	return contract.DecisionCapabilities{
		Kinds:          []contract.DecisionKind{contract.DecisionKindPredicate, contract.DecisionKindChoice, contract.DecisionKindScore},
		SupportsScores: true,
	}
}

// TestGapProbabilityAndDistributionValidation verifies calibrated probability and distribution checks.
func TestGapProbabilityAndDistributionValidation(t *testing.T) {
	ctx := context.Background()
	fix := NewFixtureDecisionProvider()

	prob := 0.73
	fix.RegisterName("p", contract.DecisionResult{Kind: contract.DecisionKindPredicate, Predicate: gapBoolPtr(true), Probability: &prob})
	res, err := (Predicate{Name: "p", Prompt: "safe?"}).Evaluate(ctx, fix, "in")
	if err != nil || res.Probability == nil || *res.Probability != 0.73 {
		t.Fatalf("predicate probability = %+v, err=%v", res, err)
	}
	if res.Value != true {
		t.Fatalf("expected true verdict, got %v", res.Value)
	}

	badProb := 1.5
	fix.RegisterName("bad_prob", contract.DecisionResult{Kind: contract.DecisionKindPredicate, Predicate: gapBoolPtr(true), Probability: &badProb})
	if _, err := (Predicate{Name: "bad_prob"}).Evaluate(ctx, fix, "in"); err == nil {
		t.Fatalf("expected out-of-range probability error")
	}

	checkChoiceDistribution(t, ctx, fix)

	checkScoreDistribution(t, ctx, fix)
}

// checkScoreDistribution checks the probabilities of a score.
func checkScoreDistribution(t *testing.T, ctx context.Context, fix *FixtureDecisionProvider) {
	t.Helper()
	score := 0.5
	fix.RegisterName("s", contract.DecisionResult{Kind: contract.DecisionKindScore, Score: &score, ScoreProbabilities: []float64{0.25, 0.75}})
	scoreRes, err := (Score{Name: "s", Prompt: "quality"}).Evaluate(ctx, fix, "in")
	if err != nil || len(scoreRes.Probabilities) != 2 || scoreRes.Probabilities[1] != 0.75 {
		t.Fatalf("score distribution = %+v, err=%v", scoreRes, err)
	}
	fix.RegisterName("s_bad", contract.DecisionResult{Kind: contract.DecisionKindScore, Score: &score, ScoreProbabilities: []float64{0.5}})
	if _, err := (Score{Name: "s_bad"}).Evaluate(ctx, fix, "in"); err == nil {
		t.Fatalf("expected score distribution error")
	}
}

// checkChoiceDistribution checks the probabilities of a choice.
func checkChoiceDistribution(t *testing.T, ctx context.Context, fix *FixtureDecisionProvider) {
	t.Helper()
	fix.RegisterName("c", contract.DecisionResult{Kind: contract.DecisionKindChoice, Choice: "a", Probabilities: map[string]float64{"a": 0.6, "b": 0.4}})
	choiceRes, err := (Choice{Name: "c", Options: []string{"a", "b"}}).Evaluate(ctx, fix, "in")
	if err != nil || choiceRes.Probabilities["a"] != 0.6 || choiceRes.Probabilities["b"] != 0.4 {
		t.Fatalf("choice distribution = %+v, err=%v", choiceRes, err)
	}
	fix.RegisterName("c_bad", contract.DecisionResult{Kind: contract.DecisionKindChoice, Choice: "a", Probabilities: map[string]float64{"a": 0.2, "b": 0.2}})
	if _, err := (Choice{Name: "c_bad", Options: []string{"a", "b"}}).Evaluate(ctx, fix, "in"); err == nil {
		t.Fatalf("expected distribution sum error")
	}
}

// TestGapBindingProvenanceAndErrorCategories verifies decision provenance and closed error categories.
func TestGapBindingProvenanceAndErrorCategories(t *testing.T) {
	ctx := context.Background()
	prov := &gapProvider{
		name: "gap", version: "9.1", caps: gapAllKinds(),
		decide: func(_ context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{Kind: req.Kind, Predicate: gapBoolPtr(true), Probability: gapFloatPtr(0.9)}, nil
		},
	}
	reg := NewDecisions(prov, nil)
	if err := reg.RegisterBinding("ok", DecisionBinding{Request: contract.DecisionRequest{
		Kind:     contract.DecisionKindPredicate,
		Metadata: map[string]any{"version": "3"},
	}}); err != nil {
		t.Fatalf("register: %v", err)
	}
	checkProvenance(t, ctx, reg)

	checkProviderFailures(t, ctx, prov, reg)

	// Out-of-set choice maps to invalid_response.
	prov.decide = func(_ context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
		return contract.DecisionResult{Kind: contract.DecisionKindChoice, Choice: "zzz"}, nil
	}
	reg.RegisterBinding("choice_bad", DecisionBinding{Request: contract.DecisionRequest{Kind: contract.DecisionKindChoice, Choices: []string{"a", "b"}}})
	eval, err := reg.EvaluateDetailed(ctx, "choice_bad", nil)
	if err == nil || eval.ErrorCategory != "invalid_response" {
		t.Fatalf("invalid_response category = %q err=%v", eval.ErrorCategory, err)
	}

	// Unsupported kind is rejected before provider work.
	prov.decide = func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		t.Fatalf("provider must not be called when capability is missing")
		return contract.DecisionResult{}, nil
	}
	checkUnsupportedKind(t, ctx, prov)
}

// checkProvenance checks that an answer names its provider and versions.
func checkProvenance(t *testing.T, ctx context.Context, reg *Decisions) {
	t.Helper()
	eval, err := reg.EvaluateDetailed(ctx, "ok", "input")
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if eval.Provider != "gap" || eval.ProviderVersion != "9.1" || eval.Version != "3" {
		t.Fatalf("provenance = %+v", eval)
	}
	if eval.Duration <= 0 || eval.ErrorCategory != "" || eval.Err != nil {
		t.Fatalf("expected successful evaluation with duration, got %+v", eval)
	}
}

// checkUnsupportedKind asks for a kind of decision that the provider lacks.
func checkUnsupportedKind(t *testing.T, ctx context.Context, prov *gapProvider) {
	t.Helper()
	narrow := &gapProvider{name: "narrow", version: "1", caps: contract.DecisionCapabilities{Kinds: []contract.DecisionKind{contract.DecisionKindChoice}}, decide: prov.decide}
	reg2 := NewDecisions(narrow, nil)
	_ = reg2.RegisterBinding("score", DecisionBinding{Request: contract.DecisionRequest{Kind: contract.DecisionKindScore}})
	if _, err := reg2.EvaluateDetailed(ctx, "score", nil); err == nil {
		t.Fatalf("expected capability rejection")
	}
}

// checkProviderFailures lets the provider fail and time out.
func checkProviderFailures(t *testing.T, ctx context.Context, prov *gapProvider, reg *Decisions) {
	t.Helper()
	// Provider error maps to provider_error.
	reg.RegisterBinding("boom", DecisionBinding{Request: contract.DecisionRequest{Kind: contract.DecisionKindPredicate}})
	prov.decide = func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		return contract.DecisionResult{}, errors.New("upstream exploded")
	}
	if _, err := reg.EvaluateDetailed(ctx, "boom", nil); err == nil {
		t.Fatalf("expected provider error")
	} else if eval, _ := reg.EvaluateDetailed(ctx, "boom", nil); eval.ErrorCategory != "provider_error" {
		t.Fatalf("error category = %q, want provider_error", eval.ErrorCategory)
	}

	// Deadline exceeded maps to timeout.
	prov.decide = func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		return contract.DecisionResult{}, context.DeadlineExceeded
	}
	eval, err := reg.EvaluateDetailed(ctx, "boom", nil)
	if err == nil || eval.ErrorCategory != "timeout" {
		t.Fatalf("timeout category = %q err=%v", eval.ErrorCategory, err)
	}
	var dte *DecisionTimeoutError
	if !errors.As(err, &dte) {
		t.Fatalf("expected typed DecisionTimeoutError, got %T", err)
	}
}

// TestGapOnErrorAndPolicy verifies binding on_error fallback and post-evaluation policy.
func TestGapOnErrorAndPolicy(t *testing.T) {
	ctx := context.Background()
	prov := &gapProvider{
		name: "gap", version: "1", caps: gapAllKinds(),
		decide: func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{}, errors.New("down")
		},
	}
	reg := NewDecisions(prov, nil)
	_ = reg.RegisterBinding("fb", DecisionBinding{
		Request: contract.DecisionRequest{Kind: contract.DecisionKindPredicate},
		OnError: func(context.Context, error) (contract.DecisionResult, error) {
			return contract.DecisionResult{Kind: contract.DecisionKindPredicate, Predicate: gapBoolPtr(false), Probability: gapFloatPtr(0)}, nil
		},
	})
	eval, err := reg.EvaluateDetailed(ctx, "fb", nil)
	if err != nil {
		t.Fatalf("on_error fallback should absorb provider failure: %v", err)
	}
	if eval.Result.Predicate == nil || *eval.Result.Predicate || eval.ErrorCategory != "" {
		t.Fatalf("fallback result = %+v", eval)
	}

	// An on_error handler that returns an error escalates it.
	_ = reg.RegisterBinding("fb_err", DecisionBinding{
		Request: contract.DecisionRequest{Kind: contract.DecisionKindPredicate},
		OnError: func(context.Context, error) (contract.DecisionResult, error) {
			return contract.DecisionResult{}, errors.New("still broken")
		},
	})
	if _, err := reg.EvaluateDetailed(ctx, "fb_err", nil); err == nil {
		t.Fatalf("expected escalated error")
	}

	// Policy transforms the validated result.
	okProv := &gapProvider{
		name: "ok", version: "1", caps: gapAllKinds(),
		decide: func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{Kind: contract.DecisionKindScore, Score: gapFloatPtr(0.2)}, nil
		},
	}
	reg3 := NewDecisions(okProv, nil)
	_ = reg3.RegisterBinding("pol", DecisionBinding{
		Request: contract.DecisionRequest{Kind: contract.DecisionKindScore},
		Policy: gapPolicyFunc(func(res contract.DecisionResult) (contract.DecisionResult, error) {
			res.Score = gapFloatPtr(0.9)
			return res, nil
		}),
	})
	eval, err = reg3.EvaluateDetailed(ctx, "pol", nil)
	if err != nil || eval.Result.Score == nil || *eval.Result.Score != 0.9 {
		t.Fatalf("policy result = %+v err=%v", eval, err)
	}
}

type gapPolicyFunc func(contract.DecisionResult) (contract.DecisionResult, error)

func (f gapPolicyFunc) Apply(res contract.DecisionResult) (contract.DecisionResult, error) {
	return f(res)
}

// gapBatchProvider adds a batched DecideBatch implementation.
type gapBatchProvider struct {
	*gapProvider
	batchCalls int
}

func (b *gapBatchProvider) DecideBatch(_ context.Context, reqs []contract.DecisionRequest) (DecisionResponse, error) {
	b.batchCalls++
	answers := make(map[string]DecisionAnswer, len(reqs))
	for _, req := range reqs {
		answers[req.Name] = PredicateAnswer(contract.DecisionResult{Kind: contract.DecisionKindPredicate, Predicate: gapBoolPtr(true)})
	}
	return DecisionResponse{Answers: answers}, nil
}

// TestGapEvaluateBatch verifies the batched path and sequential fallback.
func TestGapEvaluateBatch(t *testing.T) {
	ctx := context.Background()
	bp := &gapBatchProvider{gapProvider: &gapProvider{
		name: "batch", version: "1",
		caps: contract.DecisionCapabilities{Kinds: []contract.DecisionKind{contract.DecisionKindPredicate}, SupportsBatch: true},
		decide: func(_ context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{Kind: req.Kind, Predicate: gapBoolPtr(false)}, nil
		},
	}}
	reg := NewDecisions(bp, nil)
	_ = reg.Register("a", contract.DecisionRequest{Kind: contract.DecisionKindPredicate})
	_ = reg.Register("b", contract.DecisionRequest{Kind: contract.DecisionKindPredicate})
	resp, err := reg.EvaluateBatch(ctx, []string{"a", "b"}, "in")
	if err != nil || bp.batchCalls != 1 || len(resp.Answers) != 2 {
		t.Fatalf("batch path resp=%+v batchCalls=%d err=%v", resp, bp.batchCalls, err)
	}
	if ans, ok := resp.Answers["a"]; !ok || ans.Predicate == nil || !*ans.Predicate {
		t.Fatalf("unexpected batch answer: %+v", resp.Answers)
	}

	checkSequentialFallback(t, ctx)
}

// checkSequentialFallback uses a provider that answers one question at a time.
func checkSequentialFallback(t *testing.T, ctx context.Context) {
	t.Helper()
	// Without SupportsBatch the registry falls back to sequential Decide.
	seqProv := &gapProvider{
		name: "seq", version: "1", caps: gapAllKinds(),
		decide: func(_ context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{Kind: req.Kind, Predicate: gapBoolPtr(true)}, nil
		},
	}
	seq := NewDecisions(seqProv, nil)
	_ = seq.Register("a", contract.DecisionRequest{Kind: contract.DecisionKindPredicate})
	resp, err := seq.EvaluateBatch(ctx, []string{"a"}, nil)
	if err != nil || len(resp.Answers) != 1 {
		t.Fatalf("sequential fallback resp=%+v err=%v", resp, err)
	}
	if _, err := seq.EvaluateBatch(ctx, nil, nil); err == nil {
		t.Fatalf("expected error for empty batch")
	}
	if _, err := seq.EvaluateBatch(ctx, []string{"missing"}, nil); err == nil {
		t.Fatalf("expected error for unknown decision in batch")
	}
}

// TestGapDecisionContextAndOutput verifies scope guarding and opted-in result recording.
func TestGapDecisionContextAndOutput(t *testing.T) {
	ctx := context.Background()
	prov := &gapProvider{
		name: "gap", version: "1", caps: gapAllKinds(),
		decide: func(_ context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{Kind: req.Kind, Predicate: gapBoolPtr(true)}, nil
		},
	}
	reg := NewDecisions(prov, nil)
	_ = reg.Register("ok", contract.DecisionRequest{Kind: contract.DecisionKindPredicate})

	out := NewDecisionOutput(true)
	dc := NewDecisionContext(reg, out, "agent-a")
	eval, err := dc.Evaluate(ctx, "ok", "in")
	if err != nil || eval.Result.Predicate == nil {
		t.Fatalf("context evaluate = %+v err=%v", eval, err)
	}
	events := out.Drain()
	if len(events) != 1 || events[0].Agent != "agent-a" || events[0].Type != "decision_result" {
		t.Fatalf("recorded events = %+v", events)
	}
	if again := out.Drain(); len(again) != 0 {
		t.Fatalf("expected drain to clear buffer, got %+v", again)
	}

	checkNothingRecorded(t, ctx, reg, out)
}

// checkNothingRecorded uses a refused scope and an output that is off.
func checkNothingRecorded(t *testing.T, ctx context.Context, reg *Decisions, out *DecisionOutput) {
	t.Helper()
	// A failing scope guard rejects evaluation and records nothing.
	guarded := NewDecisionContext(reg, out, "agent-b").WithScopeGuard(func() error { return errors.New("stale invocation") })
	if _, err := guarded.Evaluate(ctx, "ok", "in"); err == nil {
		t.Fatalf("expected scope guard rejection")
	}
	if events := out.Drain(); len(events) != 0 {
		t.Fatalf("scope-rejected evaluation must not record output: %+v", events)
	}

	// Disabled output records nothing.
	off := NewDecisionOutput(false)
	plain := NewDecisionContext(reg, off, "agent-c")
	if _, err := plain.Evaluate(ctx, "ok", "in"); err != nil {
		t.Fatalf("evaluate with disabled output: %v", err)
	}
	if events := off.Drain(); len(events) != 0 {
		t.Fatalf("disabled output recorded events: %+v", events)
	}
}

// TestGapFreezeState verifies JSON-only deep snapshots and rejection of cycles/unsupported values.
func TestGapFreezeState(t *testing.T) {
	nested := map[string]any{"a": []any{1.0, "x"}, "m": map[string]any{"k": true}}
	frozen, err := FreezeState(nested)
	if err != nil {
		t.Fatalf("freeze nested: %v", err)
	}
	fm, ok := frozen.(map[string]any)
	if !ok || fm["m"].(map[string]any)["k"] != true {
		t.Fatalf("unexpected frozen value: %#v", frozen)
	}
	// Frozen snapshot must not alias the original map.
	nested["m"].(map[string]any)["k"] = false
	if fm["m"].(map[string]any)["k"] != true {
		t.Fatalf("expected deep snapshot independent of original")
	}

	cycle := map[string]any{}
	cycle["self"] = cycle
	if _, err := FreezeState(cycle); err == nil {
		t.Fatalf("expected cycle rejection")
	}
	if _, err := FreezeState(map[int]any{1: "a"}); err == nil {
		t.Fatalf("expected non-string map key rejection")
	}
	if _, err := FreezeState(map[string]any{"nan": math.NaN()}); err == nil {
		t.Fatalf("expected non-finite number rejection")
	}
	if _, err := FreezeState(map[string]any{"fn": func() {}}); err == nil {
		t.Fatalf("expected unsupported type rejection")
	}
}

// TestGapDecisionAnswersRoundTrip verifies DecisionAnswer constructors and Result round-trip.
func TestGapDecisionAnswersRoundTrip(t *testing.T) {
	prob := 0.8
	score := 0.4
	raw := contract.DecisionResult{Kind: contract.DecisionKindChoice, Choice: "a", Probabilities: map[string]float64{"a": 1}, Confidence: gapFloatPtr(0.9), Rationale: "because"}
	ans := AnswerFromResult(contract.DecisionKindChoice, raw)
	if ans.Kind != contract.DecisionKindChoice || ans.Choice != "a" || ans.Probabilities["a"] != 1 {
		t.Fatalf("choice answer = %+v", ans)
	}
	if back := ans.Result(); back.Choice != "a" || back.Confidence == nil || *back.Confidence != 0.9 {
		t.Fatalf("choice round-trip = %+v", back)
	}

	// Mutating the answer's clone must not change the raw result.
	ans.Probabilities["a"] = 0.1
	if raw.Probabilities["a"] != 1 {
		t.Fatalf("expected cloned probabilities on answer")
	}

	checkOtherAnswers(t, prob, score)
}

// checkOtherAnswers converts a predicate and a score.
func checkOtherAnswers(t *testing.T, prob float64, score float64) {
	t.Helper()
	pred := PredicateAnswer(contract.DecisionResult{Kind: contract.DecisionKindPredicate, Predicate: gapBoolPtr(true), Probability: &prob})
	if pred.Predicate == nil || !*pred.Predicate || pred.Probability == nil || *pred.Probability != 0.8 {
		t.Fatalf("predicate answer = %+v", pred)
	}
	sc := ScoreAnswer(contract.DecisionResult{Kind: contract.DecisionKindScore, Score: &score, ScoreProbabilities: []float64{0.5, 0.5}})
	if sc.Score == nil || *sc.Score != 0.4 || len(sc.ScoreProbabilities) != 2 {
		t.Fatalf("score answer = %+v", sc)
	}
	resp := NewDecisionResponse(map[string]DecisionAnswer{"x": pred})
	if _, ok := resp.Answers["x"]; !ok {
		t.Fatalf("missing answer x")
	}
}

// TestGapEvaluateDetailedTimeout guards against 0-duration regressions in provenance.
func TestGapEvaluateDetailedTimeout(t *testing.T) {
	ctx := context.Background()
	prov := &gapProvider{
		name: "slow", version: "1", caps: gapAllKinds(),
		decide: func(ctx context.Context, _ contract.DecisionRequest) (contract.DecisionResult, error) {
			select {
			case <-time.After(time.Second):
				return contract.DecisionResult{Kind: contract.DecisionKindPredicate, Predicate: gapBoolPtr(true)}, nil
			case <-ctx.Done():
				return contract.DecisionResult{}, ctx.Err()
			}
		},
	}
	reg := NewDecisions(prov, nil).WithTimeout(5 * time.Millisecond)
	_ = reg.Register("slow", contract.DecisionRequest{Kind: contract.DecisionKindPredicate})
	eval, err := reg.EvaluateDetailed(ctx, "slow", nil)
	if err == nil {
		t.Fatalf("expected timeout error")
	}
	if eval.ErrorCategory != "timeout" {
		t.Fatalf("timeout category = %q, want timeout", eval.ErrorCategory)
	}
	if eval.Duration <= 0 {
		t.Fatalf("expected non-zero duration, got %v", eval.Duration)
	}
}
