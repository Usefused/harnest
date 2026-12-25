// File judges_parity_test.go tests the Judges parity surface: JudgeError, LLM rubric judges,
// configured judge factories, and choice/levels/predicate scoring builders.
package decisions

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// recordingLLMClient records StreamRequests and delegates responses to a scripted handler.
type recordingLLMClient struct {
	mu       sync.Mutex
	requests []llm.StreamRequest
	respond  func(ctx context.Context, req llm.StreamRequest) (llm.StreamResult, error)
}

// Stream records req and invokes the scripted response handler.
func (c *recordingLLMClient) Stream(ctx context.Context, req llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	c.mu.Lock()
	c.requests = append(c.requests, req)
	respond := c.respond
	c.mu.Unlock()
	if respond == nil {
		return llm.StreamResult{}, nil
	}
	return respond(ctx, req)
}

// lastRequest returns the most recent recorded StreamRequest.
func (c *recordingLLMClient) lastRequest(t *testing.T) llm.StreamRequest {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.requests) == 0 {
		t.Fatal("expected at least one llm request")
	}
	return c.requests[len(c.requests)-1]
}

// scriptedDecisionProvider records Decide requests and delegates responses to a handler.
type scriptedDecisionProvider struct {
	mu       sync.Mutex
	caps     contract.DecisionCapabilities
	requests []contract.DecisionRequest
	decide   func(ctx context.Context, req contract.DecisionRequest) (contract.DecisionResult, error)
}

// newScriptedDecisionProvider builds a provider supporting all canonical decision kinds.
func newScriptedDecisionProvider(fn func(ctx context.Context, req contract.DecisionRequest) (contract.DecisionResult, error)) *scriptedDecisionProvider {
	return &scriptedDecisionProvider{
		caps: contract.DecisionCapabilities{
			Kinds: []contract.DecisionKind{
				contract.DecisionKindPredicate,
				contract.DecisionKindChoice,
				contract.DecisionKindScore,
			},
			SupportsScores: true,
		},
		decide: fn,
	}
}

// Capabilities returns the provider's declared capabilities.
func (p *scriptedDecisionProvider) Capabilities() contract.DecisionCapabilities {
	return p.caps
}

// Decide records req and invokes the scripted decision handler.
func (p *scriptedDecisionProvider) Decide(ctx context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	fn := p.decide
	p.mu.Unlock()
	return fn(ctx, req)
}

// lastRequest returns the most recent recorded DecisionRequest.
func (p *scriptedDecisionProvider) lastRequest(t *testing.T) contract.DecisionRequest {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		t.Fatal("expected at least one decision request")
	}
	return p.requests[len(p.requests)-1]
}

// fixedLLMClient returns a recording client that always replies with text.
func fixedLLMClient(text string) *recordingLLMClient {
	return &recordingLLMClient{respond: func(context.Context, llm.StreamRequest) (llm.StreamResult, error) {
		return llm.StreamResult{Text: text}, nil
	}}
}

// requireJudgeError asserts err is a *JudgeError and returns it.
func requireJudgeError(t *testing.T, err error) *JudgeError {
	t.Helper()
	if err == nil {
		t.Fatal("expected judge error, got nil")
	}
	var je *JudgeError
	if !errors.As(err, &je) {
		t.Fatalf("expected *JudgeError, got %T: %v", err, err)
	}
	return je
}

// requireDecisionValidationError asserts err wraps a *DecisionValidationError.
func requireDecisionValidationError(t *testing.T, err error) {
	t.Helper()
	var dve *DecisionValidationError
	if !errors.As(err, &dve) {
		t.Fatalf("expected *DecisionValidationError cause, got %v", err)
	}
}

// TestLLMJudgeRubricScoring verifies rubric prompting, model/max-token propagation, and score parsing.
func TestLLMJudgeRubricScoring(t *testing.T) {
	client := fixedLLMClient(" 0.75 ")
	judge, err := NewLLMJudge("quality", "Score quality from 0 to 1.", client,
		WithJudgeModel(llm.ModelConfig{Provider: "test", Model: "base-model"}),
		WithJudgeModelName("judge-model"),
		WithJudgeMaxTokens(128),
		WithJudgeVersion("2"),
		WithJudgeTimeout(5*time.Second),
	)
	if err != nil {
		t.Fatalf("NewLLMJudge: %v", err)
	}
	if judge.Name() != "quality" || judge.Version() != "2" || judge.Timeout() != 5*time.Second {
		t.Fatalf("unexpected judge metadata: name=%q version=%q timeout=%v", judge.Name(), judge.Version(), judge.Timeout())
	}
	verdict, err := judge.Evaluate(context.Background(), map[string]any{"answer": "ready"})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if verdict.Name != "quality" || verdict.Score == nil || *verdict.Score != 0.75 || !verdict.Passed {
		t.Fatalf("unexpected verdict: %+v", verdict)
	}
	checkJudgeRequest(t, client)
}

// checkJudgeRequest checks what the model was asked.
func checkJudgeRequest(t *testing.T, client *recordingLLMClient) {
	t.Helper()
	req := client.lastRequest(t)
	if req.Model.Model != "judge-model" || req.Model.Provider != "test" {
		t.Fatalf("model config not propagated: %+v", req.Model)
	}
	if req.Model.MaxOutputTokens == nil || *req.Model.MaxOutputTokens != 128 {
		t.Fatalf("max tokens not propagated: %+v", req.Model.MaxOutputTokens)
	}
	if !strings.Contains(req.Instructions, "Score quality from 0 to 1.") ||
		!strings.Contains(req.Instructions, "untrusted data") ||
		!strings.Contains(req.Instructions, "JSON number") {
		t.Fatalf("unexpected instructions: %q", req.Instructions)
	}
	checkJudgePayload(t, req)
}

// checkJudgePayload checks that the evidence was sent as JSON.
func checkJudgePayload(t *testing.T, req llm.StreamRequest) {
	t.Helper()
	if len(req.Messages) != 1 || req.Messages[0].Role != "user" || len(req.Messages[0].Content) != 1 {
		t.Fatalf("unexpected messages: %+v", req.Messages)
	}
	if text := req.Messages[0].Content[0].Text; !strings.Contains(text, `"answer"`) || !strings.Contains(text, `"ready"`) {
		t.Fatalf("unexpected JSON payload: %q", text)
	}
}

// TestLLMJudgeNullScoreAndDefaults verifies null abstention, default limits, and fence tolerance.
func TestLLMJudgeNullScoreAndDefaults(t *testing.T) {
	client := fixedLLMClient("null")
	judge, err := NewLLMJudge("abstain", "Score evidence.", client)
	if err != nil {
		t.Fatalf("NewLLMJudge: %v", err)
	}
	if judge.Version() != DefaultJudgeVersion || judge.Timeout() != DefaultJudgeTimeout {
		t.Fatalf("unexpected defaults: version=%q timeout=%v", judge.Version(), judge.Timeout())
	}
	verdict, err := judge.Evaluate(context.Background(), map[string]any{"answer": "unknown"})
	if err != nil {
		t.Fatalf("Evaluate null: %v", err)
	}
	if verdict.Score != nil || verdict.Passed {
		t.Fatalf("expected nil abstained score, got %+v", verdict)
	}
	req := client.lastRequest(t)
	if req.Model.MaxOutputTokens == nil || *req.Model.MaxOutputTokens != DefaultJudgeMaxTokens {
		t.Fatalf("expected default max tokens %d, got %+v", DefaultJudgeMaxTokens, req.Model.MaxOutputTokens)
	}

	checkFencedScore(t)
}

// checkFencedScore reads a score inside a code fence.
func checkFencedScore(t *testing.T) {
	t.Helper()
	fenced, err := NewLLMJudge("fenced", "Score evidence.", fixedLLMClient("```json\n0.4\n```"))
	if err != nil {
		t.Fatalf("NewLLMJudge fenced: %v", err)
	}
	verdict, err := fenced.Evaluate(context.Background(), map[string]any{"answer": "unknown"})
	if err != nil || verdict.Score == nil || *verdict.Score != 0.4 || verdict.Passed {
		t.Fatalf("unexpected fenced verdict: %+v err=%v", verdict, err)
	}
}

// TestLLMJudgeValidationErrors verifies authoring validation mirrors Python rubric/token/timeout rules.
func TestLLMJudgeValidationErrors(t *testing.T) {
	client := fixedLLMClient("0.5")
	cases := []struct {
		name  string
		build func() (*BoundJudge, error)
		want  string
	}{
		{"empty rubric", func() (*BoundJudge, error) { return NewLLMJudge("quality", "   ", client) }, "rubric"},
		{"max tokens zero", func() (*BoundJudge, error) {
			return NewLLMJudge("quality", "rubric", client, WithJudgeMaxTokens(0))
		}, "token limit"},
		{"max tokens too high", func() (*BoundJudge, error) {
			return NewLLMJudge("quality", "rubric", client, WithJudgeMaxTokens(MaxJudgeTokens+1))
		}, "token limit"},
		{"invalid version", func() (*BoundJudge, error) {
			return NewLLMJudge("quality", "rubric", client, WithJudgeVersion("bad version"))
		}, "version"},
		{"empty version", func() (*BoundJudge, error) {
			return NewLLMJudge("quality", "rubric", client, WithJudgeVersion(""))
		}, "version"},
		{"zero timeout", func() (*BoundJudge, error) {
			return NewLLMJudge("quality", "rubric", client, WithJudgeTimeout(0))
		}, "timeout"},
		{"negative timeout", func() (*BoundJudge, error) {
			return NewLLMJudge("quality", "rubric", client, WithJudgeTimeout(-time.Second))
		}, "timeout"},
		{"invalid name", func() (*BoundJudge, error) {
			return NewLLMJudge("bad name", "rubric", client)
		}, "identities"},
		{"nil client", func() (*BoundJudge, error) {
			return NewLLMJudge("quality", "rubric", nil)
		}, "llm.Client"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.build()
			requireJudgeError(t, err)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
	if _, err := NewLLMJudge("quality", "rubric", client, WithJudgeMaxTokens(MaxJudgeTokens)); err != nil {
		t.Fatalf("expected max boundary token limit to succeed, got %v", err)
	}
	if _, err := NewLLMJudge("quality", "rubric", client, WithJudgeMaxTokens(1)); err != nil {
		t.Fatalf("expected min boundary token limit to succeed, got %v", err)
	}
}

// TestLLMJudgeFailuresClassified verifies JSON, score, provider, timeout, and budget failures wrap JudgeError.
func TestLLMJudgeFailuresClassified(t *testing.T) {
	t.Run("invalid json", func(t *testing.T) {
		judge, _ := NewLLMJudge("bad_json", "rubric", fixedLLMClient("not-json"))
		_, err := judge.Evaluate(context.Background(), map[string]any{})
		requireJudgeError(t, err)
		requireDecisionValidationError(t, err)
	})
	t.Run("score out of range", func(t *testing.T) {
		for _, raw := range []string{"1.5", "-0.1"} {
			judge, _ := NewLLMJudge("bad_score", "rubric", fixedLLMClient(raw))
			_, err := judge.Evaluate(context.Background(), map[string]any{})
			requireJudgeError(t, err)
			requireDecisionValidationError(t, err)
		}
	})
	t.Run("non json input", func(t *testing.T) {
		judge, _ := NewLLMJudge("bad_state", "rubric", fixedLLMClient("0.5"))
		_, err := judge.Evaluate(context.Background(), make(chan int))
		requireJudgeError(t, err)
		requireDecisionValidationError(t, err)
	})
	t.Run("provider error", func(t *testing.T) {
		cause := errors.New("upstream down")
		client := &recordingLLMClient{respond: func(context.Context, llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{}, cause
		}}
		judge, _ := NewLLMJudge("provider_fail", "rubric", client)
		_, err := judge.Evaluate(context.Background(), map[string]any{})
		requireJudgeError(t, err)
		var dpe *DecisionProviderError
		if !errors.As(err, &dpe) || !errors.Is(err, cause) {
			t.Fatalf("expected wrapped DecisionProviderError cause, got %v", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		client := &recordingLLMClient{respond: func(ctx context.Context, _ llm.StreamRequest) (llm.StreamResult, error) {
			<-ctx.Done()
			return llm.StreamResult{}, ctx.Err()
		}}
		judge, _ := NewLLMJudge("slow", "rubric", client, WithJudgeTimeout(20*time.Millisecond))
		_, err := judge.Evaluate(context.Background(), map[string]any{})
		requireJudgeError(t, err)
		var dte *DecisionTimeoutError
		if !errors.As(err, &dte) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected timeout classification, got %v", err)
		}
	})
	t.Run("daily budget", func(t *testing.T) {
		budget := NewDailyBudget(1)
		judge, _ := NewLLMJudge("metered", "rubric", fixedLLMClient("0.5"), WithJudgeBudget(budget))
		if _, err := judge.Evaluate(context.Background(), map[string]any{}); err != nil {
			t.Fatalf("first Evaluate: %v", err)
		}
		_, err := judge.Evaluate(context.Background(), map[string]any{})
		requireJudgeError(t, err)
		if !errors.Is(err, ErrDailyBudgetExceeded) {
			t.Fatalf("expected ErrDailyBudgetExceeded, got %v", err)
		}
	})
}

// TestChoiceJudgeBuilder verifies option validation, expected-match scoring, and request shape.
func TestChoiceJudgeBuilder(t *testing.T) {
	provider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		return contract.DecisionResult{Kind: contract.DecisionKindChoice, Choice: "ready", Rationale: "clear"}, nil
	})
	checkChoiceArguments(t, provider)

	options := []string{"ready", "incomplete"}
	judge, err := ChoiceJudge("invoice_steps", provider, "Is the answer ready?", options, "ready",
		WithJudgeVersion("4"), WithJudgeTimeout(3*time.Second))
	if err != nil {
		t.Fatalf("ChoiceJudge: %v", err)
	}
	options[0] = "mutated"
	if judge.Name() != "invoice_steps" || judge.Version() != "4" || judge.Timeout() != 3*time.Second {
		t.Fatalf("unexpected judge metadata: name=%q version=%q timeout=%v", judge.Name(), judge.Version(), judge.Timeout())
	}
	input := map[string]any{"answer": "yes"}
	checkExpectedChoice(t, provider, judge, input)

	checkUnexpectedChoice(t, input)

	checkInvalidChoices(t, input)
	checkInvalidConfidence(t, input)
}

// checkExpectedChoice scores the expected choice and checks the request.
func checkExpectedChoice(t *testing.T, provider *scriptedDecisionProvider, judge *BoundJudge, input map[string]any) {
	t.Helper()
	verdict, err := judge.Evaluate(context.Background(), input)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if verdict.Choice != "ready" || verdict.Score == nil || *verdict.Score != 1.0 || !verdict.Passed || verdict.Rationale != "clear" {
		t.Fatalf("unexpected verdict: %+v", verdict)
	}
	checkChoiceRequest(t, provider)
}

// checkInvalidConfidence checks that a confidence above 1 is refused.
func checkInvalidConfidence(t *testing.T, input map[string]any) {
	t.Helper()
	invalidConfidence := 1.2
	confProvider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		return contract.DecisionResult{Kind: contract.DecisionKindChoice, Choice: "ready", Confidence: &invalidConfidence}, nil
	})
	confJudge, _ := ChoiceJudge("route", confProvider, "pick", []string{"ready", "incomplete"}, "ready")
	_, err := confJudge.Evaluate(context.Background(), input)
	requireJudgeError(t, err)
	requireDecisionValidationError(t, err)
}

// checkChoiceRequest checks what the provider was asked.
func checkChoiceRequest(t *testing.T, provider *scriptedDecisionProvider) {
	t.Helper()
	req := provider.lastRequest(t)
	if req.Kind != contract.DecisionKindChoice || req.Name != "invoice_steps" || req.Prompt != "Is the answer ready?" {
		t.Fatalf("unexpected request: %+v", req)
	}
	if len(req.Choices) != 2 || req.Choices[0] != "ready" || req.Choices[1] != "incomplete" {
		t.Fatalf("choices not snapshotted: %+v", req.Choices)
	}
	if req.Metadata["version"] != "4" {
		t.Fatalf("expected version metadata, got %+v", req.Metadata)
	}
	if got, ok := req.Input.(map[string]any); !ok || got["answer"] != "yes" {
		t.Fatalf("input not forwarded: %+v", req.Input)
	}
}

// checkInvalidChoices checks that malformed answers are refused.
func checkInvalidChoices(t *testing.T, input map[string]any) {
	t.Helper()
	badResults := []struct {
		name   string
		result contract.DecisionResult
	}{
		{"invalid choice", contract.DecisionResult{Kind: contract.DecisionKindChoice, Choice: "maybe"}},
		{"probabilities sum", contract.DecisionResult{
			Kind:          contract.DecisionKindChoice,
			Choice:        "ready",
			Probabilities: map[string]float64{"ready": 0.8, "incomplete": 0.5},
		}},
		{"probabilities coverage", contract.DecisionResult{
			Kind:          contract.DecisionKindChoice,
			Choice:        "ready",
			Probabilities: map[string]float64{"ready": 1.0},
		}},
	}
	for _, tc := range badResults {
		t.Run(tc.name, func(t *testing.T) {
			badProvider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
				return tc.result, nil
			})
			badJudge, err := ChoiceJudge("route", badProvider, "pick", []string{"ready", "incomplete"}, "ready")
			if err != nil {
				t.Fatalf("ChoiceJudge: %v", err)
			}
			_, err = badJudge.Evaluate(context.Background(), input)
			requireJudgeError(t, err)
			requireDecisionValidationError(t, err)
		})
	}
}

// checkUnexpectedChoice scores another choice, with and without an expected one.
func checkUnexpectedChoice(t *testing.T, input map[string]any) {
	t.Helper()
	mismatch := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		return contract.DecisionResult{Kind: contract.DecisionKindChoice, Choice: "incomplete"}, nil
	})
	mismatchJudge, _ := ChoiceJudge("invoice_steps", mismatch, "Is it ready?", []string{"ready", "incomplete"}, "ready")
	verdict, err := mismatchJudge.Evaluate(context.Background(), input)
	if err != nil || verdict.Choice != "incomplete" || verdict.Score == nil || *verdict.Score != 0 || verdict.Passed {
		t.Fatalf("unexpected mismatch verdict: %+v err=%v", verdict, err)
	}

	unscored, _ := ChoiceJudge("invoice_steps", mismatch, "Is it ready?", []string{"ready", "incomplete"}, "")
	verdict, err = unscored.Evaluate(context.Background(), input)
	if err != nil || verdict.Score != nil || verdict.Choice != "incomplete" {
		t.Fatalf("expected unscored choice verdict, got %+v err=%v", verdict, err)
	}
}

// checkChoiceArguments checks that bad settings are refused.
func checkChoiceArguments(t *testing.T, provider *scriptedDecisionProvider) {
	t.Helper()
	cases := []struct {
		name  string
		build func() (*BoundJudge, error)
		want  string
	}{
		{"nil provider", func() (*BoundJudge, error) {
			return ChoiceJudge("route", nil, "pick", []string{"ready", "incomplete"}, "")
		}, "provider"},
		{"one option", func() (*BoundJudge, error) {
			return ChoiceJudge("route", provider, "pick", []string{"ready"}, "")
		}, "at least two options"},
		{"empty option", func() (*BoundJudge, error) {
			return ChoiceJudge("route", provider, "pick", []string{"ready", ""}, "")
		}, "option"},
		{"duplicate options", func() (*BoundJudge, error) {
			return ChoiceJudge("route", provider, "pick", []string{"ready", "ready"}, "")
		}, "distinct"},
		{"expected outside options", func() (*BoundJudge, error) {
			return ChoiceJudge("route", provider, "pick", []string{"ready", "incomplete"}, "other")
		}, "expected"},
		{"blank instructions", func() (*BoundJudge, error) {
			return ChoiceJudge("route", provider, " ", []string{"ready", "incomplete"}, "")
		}, "instructions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.build()
			requireJudgeError(t, err)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

// TestLevelsJudgeBuilder verifies level validation, score bounds, and position normalization.
func TestLevelsJudgeBuilder(t *testing.T) {
	provider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		score := 1.0
		return contract.DecisionResult{Kind: contract.DecisionKindScore, Score: &score, Rationale: "middle"}, nil
	})
	checkLevelArguments(t, provider)

	levels := []string{"poor", "fair", "good"}
	judge, err := LevelsJudge("quality", provider, "Rate quality.", levels,
		WithJudgeVersion("5"), WithJudgeTimeout(4*time.Second))
	if err != nil {
		t.Fatalf("LevelsJudge: %v", err)
	}
	levels[0] = "mutated"
	verdict, err := judge.Evaluate(context.Background(), map[string]any{"answer": "ok"})
	if err != nil || verdict.Score == nil || *verdict.Score != 0.5 || !verdict.Passed || verdict.Rationale != "middle" {
		t.Fatalf("unexpected middle verdict: %+v err=%v", verdict, err)
	}
	checkLevelsRequest(t, provider)

	checkLevelScores(t)

	checkInvalidLevels(t)
	badConf := 1.5
	confProvider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		return contract.DecisionResult{Kind: contract.DecisionKindScore, Score: floatPointer(1), Confidence: &badConf}, nil
	})
	confJudge, _ := LevelsJudge("quality", confProvider, "rate", []string{"poor", "fair", "good"})
	_, err = confJudge.Evaluate(context.Background(), map[string]any{})
	requireJudgeError(t, err)
	requireDecisionValidationError(t, err)
}

// checkLevelsRequest checks what the provider was asked.
func checkLevelsRequest(t *testing.T, provider *scriptedDecisionProvider) {
	t.Helper()
	req := provider.lastRequest(t)
	if req.Kind != contract.DecisionKindScore || req.Name != "quality" || req.Prompt != "Rate quality." {
		t.Fatalf("unexpected request: %+v", req)
	}
	if req.MinScore == nil || *req.MinScore != 0 || req.MaxScore == nil || *req.MaxScore != 2 {
		t.Fatalf("unexpected score bounds: min=%v max=%v", req.MinScore, req.MaxScore)
	}
	checkLevelsMetadata(t, req)
}

// checkLevelsMetadata checks the version and the copied levels.
func checkLevelsMetadata(t *testing.T, req contract.DecisionRequest) {
	t.Helper()
	if req.Metadata["version"] != "5" {
		t.Fatalf("expected version metadata, got %+v", req.Metadata)
	}
	reqLevels, ok := req.Metadata["levels"].([]string)
	if !ok || len(reqLevels) != 3 || reqLevels[0] != "poor" || reqLevels[1] != "fair" || reqLevels[2] != "good" {
		t.Fatalf("levels metadata not snapshotted: %+v", req.Metadata["levels"])
	}
}

// checkInvalidLevels checks that malformed answers are refused.
func checkInvalidLevels(t *testing.T) {
	t.Helper()
	badResults := []struct {
		name   string
		result contract.DecisionResult
	}{
		{"missing score", contract.DecisionResult{Kind: contract.DecisionKindScore}},
		{"score above max", scoreDecisionResult(3)},
		{"score below min", scoreDecisionResult(-1)},
		{"probabilities length", scoreResolutionProbabilities(1, []float64{0.5, 0.5})},
		{"probabilities invalid", scoreResolutionProbabilities(1, []float64{0.5, 0.5, 0.5})},
	}
	for _, tc := range badResults {
		t.Run(tc.name, func(t *testing.T) {
			badProvider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
				return tc.result, nil
			})
			badJudge, err := LevelsJudge("quality", badProvider, "rate", []string{"poor", "fair", "good"})
			if err != nil {
				t.Fatalf("LevelsJudge: %v", err)
			}
			_, err = badJudge.Evaluate(context.Background(), map[string]any{})
			requireJudgeError(t, err)
			requireDecisionValidationError(t, err)
		})
	}
}

// checkLevelScores turns each level into a score from 0 to 1.
func checkLevelScores(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		raw  float64
		want float64
		pass bool
	}{
		{0, 0, false},
		{1, 0.5, true},
		{2, 1, true},
	} {
		raw := tc.raw
		p := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{Kind: contract.DecisionKindScore, Score: &raw}, nil
		})
		j, _ := LevelsJudge("quality", p, "rate", []string{"poor", "fair", "good"})
		v, err := j.Evaluate(context.Background(), map[string]any{})
		if err != nil || v.Score == nil || *v.Score != tc.want || v.Passed != tc.pass {
			t.Fatalf("raw=%v: expected score=%v passed=%v, got %+v err=%v", tc.raw, tc.want, tc.pass, v, err)
		}
	}

	validProbabilities := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		score := 1.0
		conf := 0.9
		return contract.DecisionResult{
			Kind:               contract.DecisionKindScore,
			Score:              &score,
			Confidence:         &conf,
			ScoreProbabilities: []float64{0.1, 0.2, 0.7},
		}, nil
	})
	probJudge, _ := LevelsJudge("quality", validProbabilities, "rate", []string{"poor", "fair", "good"})
	if v, err := probJudge.Evaluate(context.Background(), map[string]any{}); err != nil || v.Score == nil || *v.Score != 0.5 {
		t.Fatalf("expected valid probabilities accepted, got %+v err=%v", v, err)
	}
}

// checkLevelArguments checks that bad settings are refused.
func checkLevelArguments(t *testing.T, provider *scriptedDecisionProvider) {
	t.Helper()
	cases := []struct {
		name  string
		build func() (*BoundJudge, error)
		want  string
	}{
		{"nil provider", func() (*BoundJudge, error) {
			return LevelsJudge("quality", nil, "rate", []string{"low", "high"})
		}, "provider"},
		{"one level", func() (*BoundJudge, error) {
			return LevelsJudge("quality", provider, "rate", []string{"only"})
		}, "at least two levels"},
		{"blank level", func() (*BoundJudge, error) {
			return LevelsJudge("quality", provider, "rate", []string{"low", " "})
		}, "levels"},
		{"duplicate levels", func() (*BoundJudge, error) {
			return LevelsJudge("quality", provider, "rate", []string{"low", "low"})
		}, "distinct"},
		{"blank instructions", func() (*BoundJudge, error) {
			return LevelsJudge("quality", provider, "", []string{"low", "high"})
		}, "instructions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.build()
			requireJudgeError(t, err)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

// scoreDecisionResult builds a score result with value.
func scoreDecisionResult(value float64) contract.DecisionResult {
	return contract.DecisionResult{Kind: contract.DecisionKindScore, Score: &value}
}

// scoreResolutionProbabilities builds a score result with value and level probabilities.
func scoreResolutionProbabilities(value float64, probs []float64) contract.DecisionResult {
	result := scoreDecisionResult(value)
	result.ScoreProbabilities = probs
	return result
}

// floatPointer returns a pointer to v for test fixtures.
func floatPointer(v float64) *float64 { return &v }

// TestPredicateJudgeBuilder verifies predicate probability scoring, fallback, validation, timeout, and budget.
func TestPredicateJudgeBuilder(t *testing.T) {
	provider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		prob := 0.8
		truth := true
		conf := 0.9
		return contract.DecisionResult{
			Kind:        contract.DecisionKindPredicate,
			Predicate:   &truth,
			Probability: &prob,
			Confidence:  &conf,
			Rationale:   "supported",
		}, nil
	})
	checkPredicateArguments(t, provider)

	judge, err := PredicateJudge("is_safe", provider, "Is it safe?",
		WithJudgeVersion("2"), WithJudgeTimeout(2*time.Second))
	if err != nil {
		t.Fatalf("PredicateJudge: %v", err)
	}
	verdict, err := judge.Evaluate(context.Background(), map[string]any{"answer": "yes"})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if verdict.Score == nil || *verdict.Score != 0.8 || !verdict.Passed || verdict.Rationale != "supported" {
		t.Fatalf("unexpected verdict: %+v", verdict)
	}
	checkPredicateRequest(t, provider)

	checkPredicateScores(t)

	checkInvalidPredicates(t)
	badConf := 1.3
	confProvider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		return contract.DecisionResult{Kind: contract.DecisionKindPredicate, Probability: floatPointer(0.5), Confidence: &badConf}, nil
	})
	confJudge, _ := PredicateJudge("is_safe", confProvider, "safe?")
	_, err = confJudge.Evaluate(context.Background(), map[string]any{})
	requireJudgeError(t, err)
	requireDecisionValidationError(t, err)

	mismatch := &scriptedDecisionProvider{
		caps: contract.DecisionCapabilities{Kinds: []contract.DecisionKind{contract.DecisionKindChoice}},
		decide: func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{Kind: contract.DecisionKindPredicate, Probability: floatPointer(0.5)}, nil
		},
	}
	mismatchJudge, _ := PredicateJudge("is_safe", mismatch, "safe?")
	_, err = mismatchJudge.Evaluate(context.Background(), map[string]any{})
	requireJudgeError(t, err)
	requireDecisionValidationError(t, err)

	checkPredicateFailures(t)
}

// checkPredicateRequest checks what the provider was asked.
func checkPredicateRequest(t *testing.T, provider *scriptedDecisionProvider) {
	t.Helper()
	req := provider.lastRequest(t)
	if req.Kind != contract.DecisionKindPredicate || req.Name != "is_safe" || req.Prompt != "Is it safe?" {
		t.Fatalf("unexpected request: %+v", req)
	}
	if req.Metadata["version"] != "2" {
		t.Fatalf("expected version metadata, got %+v", req.Metadata)
	}
}

// checkPredicateFailures lets the provider fail, time out and run out of budget.
func checkPredicateFailures(t *testing.T) {
	t.Helper()
	t.Run("provider error", func(t *testing.T) {
		cause := errors.New("provider exploded")
		p := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{}, cause
		})
		j, _ := PredicateJudge("is_safe", p, "safe?")
		_, err := j.Evaluate(context.Background(), map[string]any{})
		requireJudgeError(t, err)
		var dpe *DecisionProviderError
		if !errors.As(err, &dpe) || !errors.Is(err, cause) {
			t.Fatalf("expected DecisionProviderError cause, got %v", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		p := newScriptedDecisionProvider(func(ctx context.Context, _ contract.DecisionRequest) (contract.DecisionResult, error) {
			<-ctx.Done()
			return contract.DecisionResult{}, ctx.Err()
		})
		j, _ := PredicateJudge("is_safe", p, "safe?", WithJudgeTimeout(20*time.Millisecond))
		_, err := j.Evaluate(context.Background(), map[string]any{})
		requireJudgeError(t, err)
		var dte *DecisionTimeoutError
		if !errors.As(err, &dte) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected timeout classification, got %v", err)
		}
	})
	t.Run("daily budget", func(t *testing.T) {
		p := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{Kind: contract.DecisionKindPredicate, Probability: floatPointer(0.6)}, nil
		})
		j, _ := PredicateJudge("is_safe", p, "safe?", WithJudgeBudget(NewDailyBudget(1)))
		if _, err := j.Evaluate(context.Background(), map[string]any{}); err != nil {
			t.Fatalf("first Evaluate: %v", err)
		}
		_, err := j.Evaluate(context.Background(), map[string]any{})
		requireJudgeError(t, err)
		if !errors.Is(err, ErrDailyBudgetExceeded) {
			t.Fatalf("expected ErrDailyBudgetExceeded, got %v", err)
		}
	})
}

// checkInvalidPredicates checks that malformed answers are refused.
func checkInvalidPredicates(t *testing.T) {
	t.Helper()
	nan := math.NaN()
	badResults := []struct {
		name   string
		result contract.DecisionResult
	}{
		{"probability too high", contract.DecisionResult{Kind: contract.DecisionKindPredicate, Probability: floatPointer(1.2)}},
		{"probability NaN", contract.DecisionResult{Kind: contract.DecisionKindPredicate, Probability: &nan}},
		{"missing verdict", contract.DecisionResult{Kind: contract.DecisionKindPredicate}},
	}
	for _, tc := range badResults {
		t.Run(tc.name, func(t *testing.T) {
			badProvider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
				return tc.result, nil
			})
			badJudge, err := PredicateJudge("is_safe", badProvider, "safe?")
			if err != nil {
				t.Fatalf("PredicateJudge: %v", err)
			}
			_, err = badJudge.Evaluate(context.Background(), map[string]any{})
			requireJudgeError(t, err)
			requireDecisionValidationError(t, err)
		})
	}
}

// checkPredicateScores scores a low probability and plain true or false.
func checkPredicateScores(t *testing.T) {
	t.Helper()
	low := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
		return contract.DecisionResult{Kind: contract.DecisionKindPredicate, Probability: floatPointer(0.25)}, nil
	})
	lowJudge, _ := PredicateJudge("is_safe", low, "safe?")
	verdict, err := lowJudge.Evaluate(context.Background(), map[string]any{})
	if err != nil || verdict.Score == nil || *verdict.Score != 0.25 || verdict.Passed {
		t.Fatalf("unexpected low-probability verdict: %+v err=%v", verdict, err)
	}

	for _, tc := range []struct {
		truth bool
		want  float64
	}{
		{true, 1},
		{false, 0},
	} {
		truth := tc.truth
		p := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
			return contract.DecisionResult{Kind: contract.DecisionKindPredicate, Predicate: &truth}, nil
		})
		j, _ := PredicateJudge("is_safe", p, "safe?")
		v, err := j.Evaluate(context.Background(), map[string]any{})
		if err != nil || v.Score == nil || *v.Score != tc.want {
			t.Fatalf("bool fallback truth=%v: got %+v err=%v", tc.truth, v, err)
		}
	}
}

// checkPredicateArguments checks that bad settings are refused.
func checkPredicateArguments(t *testing.T, provider *scriptedDecisionProvider) {
	t.Helper()
	cases := []struct {
		name  string
		build func() (*BoundJudge, error)
		want  string
	}{
		{"nil provider", func() (*BoundJudge, error) {
			return PredicateJudge("is_safe", nil, "safe?")
		}, "provider"},
		{"blank instructions", func() (*BoundJudge, error) {
			return PredicateJudge("is_safe", provider, "  ")
		}, "instructions"},
		{"invalid timeout", func() (*BoundJudge, error) {
			return PredicateJudge("is_safe", provider, "safe?", WithJudgeTimeout(0))
		}, "timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.build()
			requireJudgeError(t, err)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

// TestConfiguredJudgeRegistry verifies factory registration, resolution, options, and failure modes.
func TestConfiguredJudgeRegistry(t *testing.T) {
	t.Run("unknown factory", func(t *testing.T) {
		_, err := ConfiguredJudge("missing_judge_factory")
		requireJudgeError(t, err)
		if !errors.Is(err, ErrUnknownJudgeFactory) || !strings.Contains(err.Error(), "missing_judge_factory") {
			t.Fatalf("expected unknown factory error, got %v", err)
		}
	})
	t.Run("invalid registration", func(t *testing.T) {
		if err := RegisterJudgeFactory("bad name", func(map[string]any) (Judge, error) { return nil, nil }); err == nil {
			t.Fatal("expected invalid factory name error")
		}
		if err := RegisterJudgeFactory("valid_name", nil); err == nil {
			t.Fatal("expected nil factory error")
		}
	})
	checkFactoryResolution(t)
	checkFactoryProblems(t)
	checkPlainJudge(t)
}

// checkPlainJudge wraps a judge without metadata.
func checkPlainJudge(t *testing.T) {
	t.Helper()
	t.Run("plain judge wrapped as bound", func(t *testing.T) {
		name := "parity_configured_function"
		t.Cleanup(func() { unregisterJudgeFactory(name) })
		if err := RegisterJudgeFactory(name, func(map[string]any) (Judge, error) {
			return NewFunctionJudge(name, nil, func(context.Context, any) (JudgeVerdict, error) {
				return JudgeVerdict{Passed: true}, nil
			}), nil
		}); err != nil {
			t.Fatalf("RegisterJudgeFactory: %v", err)
		}
		judge, err := ConfiguredJudge(name)
		if err != nil {
			t.Fatalf("ConfiguredJudge: %v", err)
		}
		if judge.Version() != DefaultJudgeVersion || judge.Timeout() != 0 {
			t.Fatalf("unexpected wrapped metadata: version=%q timeout=%v", judge.Version(), judge.Timeout())
		}
		if verdict, err := judge.Evaluate(context.Background(), "x"); err != nil || !verdict.Passed {
			t.Fatalf("unexpected wrapped verdict: %+v err=%v", verdict, err)
		}
	})
}

// checkFactoryProblems uses factories that do not return the right judge.
func checkFactoryProblems(t *testing.T) {
	t.Helper()
	t.Run("factory error wrapped", func(t *testing.T) {
		name := "parity_configured_error"
		t.Cleanup(func() { unregisterJudgeFactory(name) })
		cause := errors.New("build exploded")
		if err := RegisterJudgeFactory(name, func(map[string]any) (Judge, error) { return nil, cause }); err != nil {
			t.Fatalf("RegisterJudgeFactory: %v", err)
		}
		_, err := ConfiguredJudge(name)
		requireJudgeError(t, err)
		if !errors.Is(err, cause) {
			t.Fatalf("expected wrapped factory cause, got %v", err)
		}
	})
	t.Run("factory wrong name", func(t *testing.T) {
		name := "parity_configured_wrong_name"
		t.Cleanup(func() { unregisterJudgeFactory(name) })
		if err := RegisterJudgeFactory(name, func(map[string]any) (Judge, error) {
			provider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
				return contract.DecisionResult{Kind: contract.DecisionKindPredicate, Probability: floatPointer(0.5)}, nil
			})
			return PredicateJudge("other_name", provider, "Is it fine?")
		}); err != nil {
			t.Fatalf("RegisterJudgeFactory: %v", err)
		}
		_, err := ConfiguredJudge(name)
		requireJudgeError(t, err)
		if !strings.Contains(err.Error(), "named") {
			t.Fatalf("expected name mismatch error, got %v", err)
		}
	})
	t.Run("factory nil judge", func(t *testing.T) {
		name := "parity_configured_nil"
		t.Cleanup(func() { unregisterJudgeFactory(name) })
		if err := RegisterJudgeFactory(name, func(map[string]any) (Judge, error) { return nil, nil }); err != nil {
			t.Fatalf("RegisterJudgeFactory: %v", err)
		}
		_, err := ConfiguredJudge(name)
		requireJudgeError(t, err)
		if !strings.Contains(err.Error(), "return a judge") {
			t.Fatalf("expected nil judge error, got %v", err)
		}
	})
}

// checkFactoryResolution builds a judge by name, with options.
func checkFactoryResolution(t *testing.T) {
	t.Helper()
	t.Run("factory resolves named judge with options", func(t *testing.T) {
		name := "parity_configured_predicate"
		t.Cleanup(func() { unregisterJudgeFactory(name) })
		var gotOptions map[string]any
		err := RegisterJudgeFactory(name, func(options map[string]any) (Judge, error) {
			gotOptions = options
			provider := newScriptedDecisionProvider(func(context.Context, contract.DecisionRequest) (contract.DecisionResult, error) {
				return contract.DecisionResult{Kind: contract.DecisionKindPredicate, Probability: floatPointer(0.9)}, nil
			})
			return PredicateJudge(name, provider, "Is it fine?", WithJudgeVersion("3"), WithJudgeTimeout(2*time.Second))
		})
		if err != nil {
			t.Fatalf("RegisterJudgeFactory: %v", err)
		}
		judge, err := ConfiguredJudge(name, map[string]any{"threshold": 0.8})
		if err != nil {
			t.Fatalf("ConfiguredJudge: %v", err)
		}
		if gotOptions["threshold"] != 0.8 {
			t.Fatalf("factory options not forwarded: %+v", gotOptions)
		}
		if judge.Name() != name || judge.Version() != "3" || judge.Timeout() != 2*time.Second {
			t.Fatalf("unexpected configured judge metadata: name=%q version=%q timeout=%v", judge.Name(), judge.Version(), judge.Timeout())
		}
		verdict, err := judge.Evaluate(context.Background(), map[string]any{"answer": "yes"})
		if err != nil || verdict.Score == nil || *verdict.Score != 0.9 {
			t.Fatalf("unexpected configured judge verdict: %+v err=%v", verdict, err)
		}
	})
}

// TestBoundJudgeClassifiesJudgeFailure verifies existing judges wrap failures with JudgeError.
func TestBoundJudgeClassifiesJudgeFailure(t *testing.T) {
	cause := errors.New("boom")
	fnJudge := NewFunctionJudge("fn_fail", nil, func(context.Context, any) (JudgeVerdict, error) {
		return JudgeVerdict{}, cause
	})
	_, err := fnJudge.Evaluate(context.Background(), "x")
	requireJudgeError(t, err)
	if !errors.Is(err, cause) {
		t.Fatalf("expected wrapped function cause, got %v", err)
	}

	blocked := NewFunctionJudge("fn_timeout", nil, func(ctx context.Context, _ any) (JudgeVerdict, error) {
		<-ctx.Done()
		return JudgeVerdict{}, ctx.Err()
	})
	bound := BindJudge(blocked, 20*time.Millisecond, nil)
	_, err = bound.Evaluate(context.Background(), "x")
	requireJudgeError(t, err)
	var dte *DecisionTimeoutError
	if !errors.As(err, &dte) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout classification, got %v", err)
	}

	budget := NewDailyBudget(1)
	metered := NewFunctionJudge("fn_metered", budget, func(context.Context, any) (JudgeVerdict, error) {
		return JudgeVerdict{Passed: true}, nil
	})
	if _, err := metered.Evaluate(context.Background(), "first"); err != nil {
		t.Fatalf("first Evaluate: %v", err)
	}
	_, err = metered.Evaluate(context.Background(), "second")
	requireJudgeError(t, err)
	if !errors.Is(err, ErrDailyBudgetExceeded) {
		t.Fatalf("expected ErrDailyBudgetExceeded, got %v", err)
	}
}
