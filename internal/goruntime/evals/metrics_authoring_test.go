// File metrics_authoring_test.go verifies the Metric authoring type, MetricFromJudge, and RegisterMetric dispatch.
package evals

import (
	"context"
	"errors"
	"testing"
)

// gapJudge records the request it receives and returns a canned judgment.
type gapJudge struct {
	received JudgeRequest
	judgment Judgment
	err      error
}

func (j *gapJudge) Evaluate(_ context.Context, req JudgeRequest) (Judgment, error) {
	j.received = req
	return j.judgment, j.err
}

// TestGapMetricFromJudgeAndRegisterMetric verifies MetricFromJudge authoring and registry dispatch.
func TestGapMetricFromJudgeAndRegisterMetric(t *testing.T) {
	ctx := context.Background()
	threshold := 0.85
	judge := &gapJudge{judgment: Judgment{Score: 0.9, Passed: true, Rationale: "clear"}}
	metric := MetricFromJudge("clarity", judge, &threshold)
	if metric.Name != "clarity" || metric.Kind != MetricKindJudge || metric.Judge == nil || metric.Version != "1" {
		t.Fatalf("MetricFromJudge = %+v", metric)
	}
	if metric.Threshold == nil || *metric.Threshold != 0.85 {
		t.Fatalf("threshold = %v, want 0.85", metric.Threshold)
	}

	reg := NewMetricRegistry()
	if err := reg.RegisterMetric(metric); err != nil {
		t.Fatalf("RegisterMetric: %v", err)
	}
	checkJudgedScore(t, ctx, judge, reg)

	checkDefaultThreshold(t, ctx, reg)

	checkBrokenMetrics(t, ctx, threshold, reg)
}

// checkJudgedScore runs the registered metric.
func checkJudgedScore(t *testing.T, ctx context.Context, judge *gapJudge, reg *MetricRegistry) {
	t.Helper()
	fn, ok := reg.Get("clarity")
	if !ok {
		t.Fatalf("registered metric not found")
	}
	score, err := fn(ctx, MetricContext{EvalSetID: "es", EvalID: "e1"})
	if err != nil {
		t.Fatalf("metric func: %v", err)
	}
	if score.EvalStatus != MetricPassed || score.Score == nil || *score.Score != 0.9 {
		t.Fatalf("metric score = %+v", score)
	}
	if judge.received.MetricName != "clarity" {
		t.Fatalf("judge request = %+v", judge.received)
	}
	if score.Details["rationale"] != "clear" {
		t.Fatalf("expected rationale detail, got %+v", score.Details)
	}
}

// checkBrokenMetrics registers a failing judge and invalid metrics.
func checkBrokenMetrics(t *testing.T, ctx context.Context, threshold float64, reg *MetricRegistry) {
	t.Helper()
	// Judge errors propagate.
	broken := &gapJudge{err: errors.New("judge down")}
	if err := reg.RegisterMetric(MetricFromJudge("broken", broken, &threshold)); err != nil {
		t.Fatalf("RegisterMetric broken: %v", err)
	}
	brokenFn, _ := reg.Get("broken")
	if _, err := brokenFn(ctx, MetricContext{}); err == nil {
		t.Fatalf("expected judge error propagation")
	}

	// Invalid metrics are rejected.
	invalid := []Metric{
		{Name: "", Kind: MetricKindFunc},
		{Name: "no_func", Kind: MetricKindFunc},
		{Name: "no_judge", Kind: MetricKindJudge},
		{Name: "bad_kind", Kind: "weird"},
	}
	for i, m := range invalid {
		if err := reg.RegisterMetric(m); err == nil {
			t.Fatalf("case %d: expected RegisterMetric error for %+v", i, m)
		}
	}
}

// checkDefaultThreshold scores below the default threshold.
func checkDefaultThreshold(t *testing.T, ctx context.Context, reg *MetricRegistry) {
	t.Helper()
	// A nil threshold defaults to 0.8: a 0.7 score fails, a 0.9 score passes.
	low := &gapJudge{judgment: Judgment{Score: 0.7}}
	lowMetric := MetricFromJudge("low", low, nil)
	if lowMetric.Threshold != nil {
		t.Fatalf("expected nil threshold preserved on Metric")
	}
	if err := reg.RegisterMetric(lowMetric); err != nil {
		t.Fatalf("RegisterMetric low: %v", err)
	}
	lowFn, _ := reg.Get("low")
	lowScore, err := lowFn(ctx, MetricContext{})
	if err != nil || lowScore.EvalStatus != MetricFailed || lowScore.Threshold == nil || *lowScore.Threshold != 0.8 {
		t.Fatalf("default threshold score = (%+v, %v)", lowScore, err)
	}
}
