// File decisions_test.go tests typed decisions, routing policies, fixture/HTTP/JEV providers, judges, and UTC daily budgets.
package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestTypedDecisionsAndPolicies verifies Predicate, Choice, Score, ChoicePolicy, ThresholdPolicy, and Decisions registry.
func TestTypedDecisionsAndPolicies(t *testing.T) {
	ctx := context.Background()
	fix := newTestDecisionFixture()
	assertPredicateAndChoice(t, ctx, fix)
	assertScoreAndRegistry(t, ctx, fix)
}

// newTestDecisionFixture builds a FixtureDecisionProvider populated with predicate, choice, and score entries.
func newTestDecisionFixture() *FixtureDecisionProvider {
	truth, conf, score := true, 0.9, 0.85
	fix := NewFixtureDecisionProvider()
	fix.RegisterName("is_safe", contract.DecisionResult{Kind: contract.DecisionKindPredicate, Predicate: &truth, Confidence: &conf, Rationale: "ok"})
	fix.RegisterName("route", contract.DecisionResult{Kind: contract.DecisionKindChoice, Choice: "billing", Confidence: &conf})
	fix.RegisterName("quality", contract.DecisionResult{Kind: contract.DecisionKindScore, Score: &score, Confidence: &conf})
	return fix
}

// assertPredicateAndChoice validates Predicate, Choice, and ChoicePolicy routing/confidence rules.
func assertPredicateAndChoice(t *testing.T, ctx context.Context, fix *FixtureDecisionProvider) {
	t.Helper()
	predRes, err := (Predicate{Name: "is_safe", Prompt: "safe?"}).Evaluate(ctx, fix, "hello")
	if err != nil || !predRes.Value {
		t.Fatalf("Predicate failed: %+v err=%v", predRes, err)
	}
	choiceRes, err := (Choice{Name: "route", Prompt: "dept?", Options: []string{"billing", "support"}}).Evaluate(ctx, fix, "refund")
	if err != nil || choiceRes.Selected != "billing" {
		t.Fatalf("Choice failed: %+v err=%v", choiceRes, err)
	}
	cPol := ChoicePolicy{Routes: map[string]DecisionAction{"billing": ActionRoute}, MinConfidence: 0.5, Fallback: ActionAbstain, OnError: ActionDeny}
	if out := cPol.Apply(choiceRes, nil); out.Action != ActionRoute || !out.Passed {
		t.Fatalf("unexpected ChoicePolicy outcome: %+v", out)
	}
	lowConf := 0.2
	if out := cPol.Apply(ChoiceResult{Selected: "billing", Confidence: &lowConf}, nil); out.Action != ActionAbstain {
		t.Fatalf("expected abstain below confidence floor, got %+v", out)
	}
	if _, err := (Choice{Name: "route", Options: []string{"other"}}).Evaluate(ctx, fix, "refund"); err == nil {
		t.Fatalf("expected out-of-set choice error")
	}
}

// assertScoreAndRegistry validates Score bounds, ThresholdPolicy OnError handling, and Decisions.Evaluate.
func assertScoreAndRegistry(t *testing.T, ctx context.Context, fix *FixtureDecisionProvider) {
	t.Helper()
	scoreRes, err := (Score{Name: "quality", Min: 0, Max: 1}).Evaluate(ctx, fix, "ans")
	if err != nil || scoreRes.Value != 0.85 {
		t.Fatalf("Score failed: %+v err=%v", scoreRes, err)
	}
	tPol := ThresholdPolicy{Threshold: 0.7, PassAction: ActionAllow, FailAction: ActionReview, OnError: ActionDeny}
	if out := tPol.Apply(scoreRes, nil); !out.Passed || out.Action != ActionAllow {
		t.Fatalf("unexpected ThresholdPolicy pass: %+v", out)
	}
	if out := tPol.Apply(ScoreResult{}, errors.New("boom")); !out.Errored || out.Action != ActionDeny {
		t.Fatalf("expected OnError deny outcome, got %+v", out)
	}
	reg := NewDecisions(fix, nil).WithTimeout(time.Second)
	_ = reg.Register("is_safe", contract.DecisionRequest{Kind: contract.DecisionKindPredicate, Prompt: "safe?"})
	if res, err := reg.Evaluate(ctx, "is_safe", "hi"); err != nil || res.Predicate == nil || !*res.Predicate {
		t.Fatalf("Decisions.Evaluate failed: %+v err=%v", res, err)
	}
}

// TestHTTPAndJEVProviders verifies HTTPDecisionProvider, JEVProvider wire translation, and URLChecker enforcement.
func TestHTTPAndJEVProviders(t *testing.T) {
	srv := newMockDecisionHTTPServer(t)
	defer srv.Close()
	assertHTTPProvider(t, srv)
	assertJEVProvider(t, srv)
}

// newMockDecisionHTTPServer serves mock /decide and /jev JSON endpoints.
func newMockDecisionHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/decide":
			val := true
			_ = json.NewEncoder(w).Encode(contract.DecisionResult{Kind: contract.DecisionKindPredicate, Predicate: &val})
		case "/jev":
			var req JEVRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			conf := 0.95
			_ = json.NewEncoder(w).Encode(JEVResponse{
				JEVVersion:    "1.0",
				QuestionType:  req.QuestionType,
				Verdict:       jevMockVerdict(req.QuestionType),
				Confidence:    &conf,
				Probabilities: map[string]float64{"yes": 0.95},
				Rationale:     "clear",
			})
		}
	}))
}

// assertHTTPProvider validates HTTPDecisionProvider success and URLChecker rejection.
func assertHTTPProvider(t *testing.T, srv *httptest.Server) {
	t.Helper()
	httpProv, err := NewHTTPDecisionProvider(srv.URL+"/decide", WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewHTTPDecisionProvider: %v", err)
	}
	if res, err := httpProv.Decide(context.Background(), contract.DecisionRequest{Kind: contract.DecisionKindPredicate}); err != nil || res.Predicate == nil || !*res.Predicate {
		t.Fatalf("HTTPDecisionProvider failed: %+v err=%v", res, err)
	}
	blocked, _ := NewHTTPDecisionProvider(srv.URL+"/decide", WithURLChecker(func(string) error { return errors.New("denied") }))
	if _, err := blocked.Decide(context.Background(), contract.DecisionRequest{Kind: contract.DecisionKindPredicate}); err == nil {
		t.Fatalf("expected URLChecker denial")
	}
}

// assertJEVProvider validates JEV wire encoding and verdict decoding across all three decision kinds.
func assertJEVProvider(t *testing.T, srv *httptest.Server) {
	t.Helper()
	jev, err := NewJEVProvider(srv.URL+"/jev", WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewJEVProvider: %v", err)
	}
	if res, err := jev.Decide(context.Background(), contract.DecisionRequest{Kind: contract.DecisionKindPredicate}); err != nil || res.Predicate == nil || !*res.Predicate {
		t.Fatalf("JEV predicate failed: %+v err=%v", res, err)
	}
	if res, err := jev.Decide(context.Background(), contract.DecisionRequest{Kind: contract.DecisionKindChoice}); err != nil || res.Choice != "allow" {
		t.Fatalf("JEV choice failed: %+v err=%v", res, err)
	}
	if res, err := jev.Decide(context.Background(), contract.DecisionRequest{Kind: contract.DecisionKindScore}); err != nil || res.Score == nil || *res.Score != 0.8 {
		t.Fatalf("JEV score failed: %+v err=%v", res, err)
	}
}

// jevMockVerdict returns typed JSON verdicts matching each JEV question type.
func jevMockVerdict(questionType string) any {
	switch questionType {
	case string(contract.DecisionKindPredicate):
		return true
	case string(contract.DecisionKindChoice):
		return "allow"
	default:
		return 0.8
	}
}

// TestJudgesAndUTCDailyBudget verifies Judge, BoundJudge, DecisionJudge, daily cap exhaustion, and UTC day rollover.
func TestJudgesAndUTCDailyBudget(t *testing.T) {
	now := time.Date(2026, 12, 20, 23, 59, 0, 0, time.UTC)
	budget := NewDailyBudget(2)
	budget.now = func() time.Time { return now }

	s := 0.9
	thresh := 0.7
	fix := NewFixtureDecisionProvider()
	fix.RegisterName("helpful", contract.DecisionResult{Kind: contract.DecisionKindScore, Score: &s})
	dj := NewDecisionJudge("helpful", fix, contract.DecisionRequest{Kind: contract.DecisionKindScore, Prompt: "helpful?"}, &thresh, budget)
	bound := BindJudge(dj, time.Second, func(v any) any { return map[string]any{"wrapped": v} })

	if v, err := bound.Evaluate(context.Background(), "a"); err != nil || !v.Passed {
		t.Fatalf("BoundJudge 1 failed: %+v err=%v", v, err)
	}
	fnJudge := NewFunctionJudge("fn", budget, func(_ context.Context, _ any) (JudgeVerdict, error) {
		return JudgeVerdict{Passed: true}, nil
	})
	if v, err := fnJudge.Evaluate(context.Background(), "b"); err != nil || !v.Passed {
		t.Fatalf("JudgeFunc 2 failed: %+v err=%v", v, err)
	}
	if budget.Remaining() != 0 {
		t.Fatalf("expected 0 remaining budget, got %d", budget.Remaining())
	}
	if _, err := dj.Evaluate(context.Background(), "c"); !errors.Is(err, ErrDailyBudgetExceeded) {
		t.Fatalf("expected ErrDailyBudgetExceeded, got %v", err)
	}
	// Advance across UTC midnight; budget must reset cleanly.
	now = now.Add(2 * time.Minute)
	if budget.Remaining() != 2 {
		t.Fatalf("expected budget reset after UTC midnight, got %d", budget.Remaining())
	}
	if _, err := dj.Evaluate(context.Background(), "d"); err != nil {
		t.Fatalf("expected call allowed after UTC day rollover, got %v", err)
	}
}
