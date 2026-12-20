//go:build !harnest_slim || harnest_SQLite

// Package evals tests ListPage keyset cursor pagination on MemoryStore/SQLiteStore and built-in response_rubric_score.
package evals

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// TestEvalStoreListPageCursorPagination verifies keyset paging across MemoryStore and SQLiteStore.
func TestEvalStoreListPageCursorPagination(t *testing.T) {
	assertListPageBehavior(t, NewMemoryStore())
	dbPath := filepath.Join(t.TempDir(), "evals_page.db")
	sq, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer sq.Close()
	assertListPageBehavior(t, sq)
}

// pagerStore captures the cursor pagination interface satisfied by MemoryStore and SQLiteStore.
type pagerStore interface {
	contract.EvalCaptureStore
	ListPage(ctx context.Context, cursor string, limit int) ([]contract.EvalCaptureRecord, string, error)
}

// assertListPageBehavior checks ordering (created_at DESC, id ASC), non-overlapping pages, final empty cursor, and invalid cursor errors.
func assertListPageBehavior(t *testing.T, st pagerStore) {
	t.Helper()
	ctx := context.Background()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	records := []contract.EvalCaptureRecord{
		{ID: "e1", ResponseID: "r1", CreatedAt: base.Add(3 * time.Second)},
		{ID: "e2", ResponseID: "r2", CreatedAt: base.Add(2 * time.Second)},
		{ID: "e3", ResponseID: "r3", CreatedAt: base.Add(2 * time.Second)},
		{ID: "e4", ResponseID: "r4", CreatedAt: base.Add(1 * time.Second)},
	}
	for _, rec := range records {
		if err := st.Save(ctx, rec); err != nil {
			t.Fatalf("Save %s: %v", rec.ID, err)
		}
	}
	p1, cur1, err := st.ListPage(ctx, "", 2)
	assertEvalPage(t, p1, err, []string{"e1", "e2"}, cur1, true)
	p2, cur2, err := st.ListPage(ctx, cur1, 2)
	assertEvalPage(t, p2, err, []string{"e3", "e4"}, cur2, false)
	if _, _, err := st.ListPage(ctx, "not-valid-cursor", 2); !errors.Is(err, contract.ErrInvalidCursor) {
		t.Fatalf("expected contract.ErrInvalidCursor on invalid cursor, got %v", err)
	}
}

// assertEvalPage checks returned record IDs and whether a next cursor should be present.
func assertEvalPage(t *testing.T, page []contract.EvalCaptureRecord, err error, wantIDs []string, cursor string, wantCursor bool) {
	t.Helper()
	if err != nil || len(page) != len(wantIDs) {
		t.Fatalf("unexpected page: len=%d want=%d err=%v", len(page), len(wantIDs), err)
	}
	for i, want := range wantIDs {
		if page[i].ID != want {
			t.Fatalf("page[%d].ID = %q, want %q", i, page[i].ID, want)
		}
	}
	if (cursor != "") != wantCursor {
		t.Fatalf("cursor=%q, wantCursor=%v", cursor, wantCursor)
	}
}

// TestBuiltinResponseRubricScoreMetric verifies response_rubric_score is registered, evaluates rubrics, and supports judge override.
func TestBuiltinResponseRubricScoreMetric(t *testing.T) {
	reg := NewMetricRegistry()
	fn, ok := reg.Get(MetricResponseRubric)
	if !ok {
		t.Fatalf("expected built-in %q metric registered", MetricResponseRubric)
	}
	// Missing rubrics must return not_evaluated rather than failing.
	emptyRes, err := fn(context.Background(), MetricContext{})
	if err != nil || emptyRes.EvalStatus != MetricNotEvaluated {
		t.Fatalf("expected not_evaluated without rubrics, got %+v err=%v", emptyRes, err)
	}
	mc := MetricContext{
		Actual: Invocation{FinalResponse: &Content{Parts: []ContentPart{{Text: "Your refund of $42 is approved and will arrive in 3 days."}}}},
		Rubrics: []RubricItem{
			{RubricID: "r1", RubricContent: "Mentions refund approved"},
			{RubricID: "r2", ExpectedResult: "arrive in 3 days"},
		},
	}
	assertRubricOutcome(t, fn, mc, MetricPassed, 1.0)
	// Verify callers can override the built-in rubric metric with a custom LLM Judge.
	if err := reg.RegisterJudge(MetricResponseRubric, staticJudge{score: 0.4, passed: false}, 0.8); err != nil {
		t.Fatalf("RegisterJudge override: %v", err)
	}
	overridden, _ := reg.Get(MetricResponseRubric)
	assertRubricOutcome(t, overridden, mc, MetricFailed, 0.4)
}

// staticJudge implements Judge for testing rubric/LLM judge metric registration across build tags.
type staticJudge struct {
	score  float64
	passed bool
}

// Evaluate returns the configured static Judgment.
func (j staticJudge) Evaluate(_ context.Context, _ JudgeRequest) (Judgment, error) {
	return Judgment{Score: j.score, Passed: j.passed, Rationale: "meets rubric"}, nil
}

// assertRubricOutcome evaluates fn on mc and checks status and numeric score.
func assertRubricOutcome(t *testing.T, fn MetricFunc, mc MetricContext, wantStatus string, wantScore float64) {
	t.Helper()
	res, err := fn(context.Background(), mc)
	if err != nil || res.EvalStatus != wantStatus || res.Score == nil || *res.Score != wantScore {
		t.Fatalf("expected %s/%v, got %+v err=%v", wantStatus, wantScore, res, err)
	}
}

// mockJudgeLLM implements llm.Client returning canned JSON rubric evaluations for tests.
type mockJudgeLLM struct {
	text string
	err  error
}

// Stream returns the configured canned text or error.
func (m mockJudgeLLM) Stream(_ context.Context, _ llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	return llm.StreamResult{Text: m.text}, m.err
}

// TestNewLLMRubricJudge verifies JSON pass/fail rubric grading, fenced JSON parsing, and nil client rejection.
func TestNewLLMRubricJudge(t *testing.T) {
	mc := MetricContext{
		Actual: Invocation{FinalResponse: &Content{Parts: []ContentPart{{Text: "Approved in 3 days."}}}},
		Rubrics: []RubricItem{
			{RubricID: "r1", RubricContent: "Mentions approval"},
			{RubricID: "r2", RubricContent: "Mentions timeline"},
		},
	}
	passFn := NewLLMRubricJudge(mockJudgeLLM{text: "```json\n{\"items\":[{\"rubricId\":\"r1\",\"passed\":true},{\"rubricId\":\"r2\",\"passed\":true}]}\n```"}, llm.ModelConfig{Model: "judge-m"})
	assertRubricOutcome(t, passFn, mc, MetricPassed, 1.0)

	failFn := NewLLMRubricJudge(mockJudgeLLM{text: `{"items":[{"rubricId":"r1","passed":true},{"rubricId":"r2","passed":false}]}`}, llm.ModelConfig{Model: "judge-m"})
	assertRubricOutcome(t, failFn, mc, MetricFailed, 0.5)

	nilFn := NewLLMRubricJudge(nil, llm.ModelConfig{})
	if _, err := nilFn(context.Background(), mc); err == nil {
		t.Fatalf("expected error when llm client is nil")
	}
}
