// Package evals executes multi-turn EvalSets and emits schema-valid EvalRunResult and EvalRunnerSummary envelopes.
package evals

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Schema envelope constants matching schemas/eval-run-result.schema.json and eval-runner-summary.schema.json.
const (
	EvalAPIVersion        = "harnest.dev/v1alpha1"
	KindEvalRunResult     = "EvalRunResult"
	KindEvalRunnerSummary = "EvalRunnerSummary"
)

// EvalRunResult matches schemas/eval-run-result.schema.json.
type EvalRunResult struct {
	APIVersion     string          `json:"apiVersion"`
	Kind           string          `json:"kind"`
	CreatedAt      string          `json:"createdAt"`
	Framework      string          `json:"framework"`
	Trajectory     string          `json:"trajectory"`
	Status         string          `json:"status"`
	Summary        RunSummary      `json:"summary"`
	EvalSetResults []EvalSetResult `json:"evalSetResults"`
	Error          *RunError       `json:"error,omitempty"`
}

// RunSummary holds aggregate counts across all executed evaluation suites and cases.
type RunSummary struct {
	SuiteCount        int `json:"suiteCount"`
	CaseCount         int `json:"caseCount"`
	PassedCases       int `json:"passedCases"`
	FailedCases       int `json:"failedCases"`
	NotEvaluatedCases int `json:"notEvaluatedCases"`
}

// EvalSetResult holds all case outcomes for one EvalSet suite.
type EvalSetResult struct {
	AppName         string           `json:"appName"`
	EvalSetID       string           `json:"evalSetId"`
	Status          string           `json:"status"`
	EvalCaseResults []EvalCaseResult `json:"evalCaseResults"`
}

// EvalCaseResult matches the evalCaseResult definition in eval-run-result.schema.json.
type EvalCaseResult struct {
	EvalSetFile                   *string            `json:"evalSetFile,omitempty"`
	EvalSetID                     string             `json:"evalSetId"`
	EvalID                        string             `json:"evalId"`
	FinalEvalStatus               string             `json:"finalEvalStatus"`
	OverallEvalMetricResults      []MetricScore      `json:"overallEvalMetricResults"`
	EvalMetricResultPerInvocation []InvocationResult `json:"evalMetricResultPerInvocation"`
	SessionID                     string             `json:"sessionId"`
	SessionDetails                map[string]any     `json:"sessionDetails"`
	UserID                        *string            `json:"userId"`
}

// InvocationResult pairs actual/expected turn payloads with their per-turn metric results.
type InvocationResult struct {
	ActualInvocation   Invocation    `json:"actualInvocation"`
	ExpectedInvocation *Invocation   `json:"expectedInvocation"`
	EvalMetricResults  []MetricScore `json:"evalMetricResults"`
}

// RunError carries a sanitized infrastructure error envelope when EvalRunResult.Status == "error".
type RunError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// EvalRunnerSummary matches schemas/eval-runner-summary.schema.json.
type EvalRunnerSummary struct {
	APIVersion string               `json:"apiVersion"`
	Kind       string               `json:"kind"`
	Status     string               `json:"status"`
	Runners    []RunnerOutcomeEntry `json:"runners"`
}

// RunnerOutcomeEntry records one configured external/custom runner outcome and artifact list.
type RunnerOutcomeEntry struct {
	Name      string   `json:"name"`
	Status    string   `json:"status"`
	Artifacts []string `json:"artifacts"`
	Error     string   `json:"error,omitempty"`
	Message   string   `json:"message,omitempty"`
}

// TurnRequest represents one replayed user turn handed to a TurnExecutor.
type TurnRequest struct {
	SessionID    string
	SessionInput *SessionInput
	TurnIndex    int
	Invocation   Invocation
}

// TurnExecutor executes one conversation turn against the agent under test.
type TurnExecutor func(ctx context.Context, req TurnRequest) (Invocation, error)

// Runner replays multi-turn EvalSets, scores metrics, and produces schema-valid EvalRunResult envelopes.
type Runner struct {
	// SessionPrefix isolates concurrent replays on a shared embedded runtime.
	SessionPrefix string
	Framework     string
	AppName       string
	Trajectory    string
	Registry      *MetricRegistry
	Executor      TurnExecutor
	// Evaluator adds the scores of the project's own evaluator to every turn. It may be nil.
	Evaluator TurnEvaluator
}

// TurnEvaluator scores one turn on as many checks as it likes.
type TurnEvaluator func(ctx context.Context, mc MetricContext) ([]MetricScore, error)

// RunEvalSet replays every multi-turn case in set and returns an EvalSetResult.
func (r *Runner) RunEvalSet(ctx context.Context, set EvalSet, cfg TestConfig, evalSetFile string) (EvalSetResult, error) {
	if r.Executor == nil {
		return EvalSetResult{}, fmt.Errorf("eval runner executor must be non-nil")
	}
	registry := r.Registry
	if registry == nil {
		registry = NewMetricRegistry()
	}
	appName := r.AppName
	if strings.TrimSpace(appName) == "" {
		appName = "harnest"
	}
	mode := resolveTrajectoryMode(r.Trajectory, cfg.Trajectory)
	metricNames := resolveMetricNames(cfg)
	results := make([]EvalCaseResult, 0, len(set.EvalCases))
	for _, tc := range set.EvalCases {
		cr, err := r.runEvalCase(ctx, set.EvalSetID, evalSetFile, tc, mode, metricNames, registry, cfg)
		if err != nil {
			return EvalSetResult{}, err
		}
		results = append(results, cr)
	}
	return EvalSetResult{
		AppName:         appName,
		EvalSetID:       set.EvalSetID,
		Status:          aggregateEvalStatus(results),
		EvalCaseResults: results,
	}, nil
}

// BuildRunResult wraps one or more EvalSetResults into a schema-valid EvalRunResult envelope.
func (r *Runner) BuildRunResult(setResults []EvalSetResult, runErr error) EvalRunResult {
	framework := strings.TrimSpace(r.Framework)
	if framework == "" {
		framework = "harnest"
	}
	mode := resolveTrajectoryMode(r.Trajectory, "")
	summary := computeSummary(setResults)
	res := EvalRunResult{
		APIVersion:     EvalAPIVersion,
		Kind:           KindEvalRunResult,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		Framework:      framework,
		Trajectory:     mode,
		Status:         deriveRunStatus(summary, runErr),
		Summary:        summary,
		EvalSetResults: setResults,
	}
	if res.EvalSetResults == nil {
		res.EvalSetResults = []EvalSetResult{}
	}
	if runErr != nil {
		res.Error = &RunError{Type: "runtime_error", Message: RedactText(runErr.Error())}
	}
	return res
}

// BuildRunnerSummary constructs a schema-valid EvalRunnerSummary envelope.
func BuildRunnerSummary(runners []RunnerOutcomeEntry) EvalRunnerSummary {
	status := MetricPassed
	for i := range runners {
		if runners[i].Artifacts == nil {
			runners[i].Artifacts = []string{}
		}
		if runners[i].Status == "error" {
			status = "error"
		} else if runners[i].Status == MetricFailed && status != "error" {
			status = MetricFailed
		} else if runners[i].Status == MetricNotEvaluated && status == MetricPassed {
			status = MetricNotEvaluated
		}
	}
	return EvalRunnerSummary{
		APIVersion: EvalAPIVersion,
		Kind:       KindEvalRunnerSummary,
		Status:     status,
		Runners:    runners,
	}
}

// runEvalCase executes every turn of a single EvalCase sharing a single sessionID.
func (r *Runner) runEvalCase(
	ctx context.Context,
	evalSetID, evalSetFile string,
	tc EvalCase,
	mode string,
	metricNames []string,
	registry *MetricRegistry,
	cfg TestConfig,
) (EvalCaseResult, error) {
	sessionID := r.SessionPrefix + fmt.Sprintf("eval_%s_%s", evalSetID, tc.EvalID)
	var userID *string
	if tc.SessionInput != nil && tc.SessionInput.UserID != "" {
		u := tc.SessionInput.UserID
		userID = &u
	}
	invResults := make([]InvocationResult, 0, len(tc.Conversation))
	var allScores []MetricScore
	for i, expected := range tc.Conversation {
		actual, err := r.Executor(ctx, TurnRequest{
			SessionID:    sessionID,
			SessionInput: tc.SessionInput,
			TurnIndex:    i,
			Invocation:   expected,
		})
		if err != nil {
			return EvalCaseResult{}, err
		}
		scores, err := r.evaluateTurnMetrics(ctx, registry, evalSetID, tc, i, mode, expected, actual, metricNames, cfg)
		if err != nil {
			return EvalCaseResult{}, err
		}
		expCopy := expected
		invResults = append(invResults, InvocationResult{
			ActualInvocation:   actual,
			ExpectedInvocation: &expCopy,
			EvalMetricResults:  scores,
		})
		allScores = append(allScores, scores...)
	}
	var filePtr *string
	if evalSetFile != "" {
		f := evalSetFile
		filePtr = &f
	}
	overall := aggregateMetricScores(allScores)
	return EvalCaseResult{
		EvalSetFile:                   filePtr,
		EvalSetID:                     evalSetID,
		EvalID:                        tc.EvalID,
		FinalEvalStatus:               rollupMetricStatuses(overall),
		OverallEvalMetricResults:      overall,
		EvalMetricResultPerInvocation: invResults,
		SessionID:                     sessionID,
		SessionDetails:                map[string]any{},
		UserID:                        userID,
	}, nil
}

// evaluateTurnMetrics runs every selected metric over one expected/actual turn pair.
func (r *Runner) evaluateTurnMetrics(
	ctx context.Context,
	registry *MetricRegistry,
	evalSetID string,
	tc EvalCase,
	turnIdx int,
	mode string,
	expected, actual Invocation,
	metricNames []string,
	cfg TestConfig,
) ([]MetricScore, error) {
	rubrics := append([]RubricItem(nil), tc.Rubrics...)
	rubrics = append(rubrics, expected.Rubrics...)
	mc := MetricContext{
		EvalSetID: evalSetID,
		EvalID:    tc.EvalID,
		TurnIndex: turnIdx,
		Mode:      mode,
		Expected:  expected,
		Actual:    actual,
		Rubrics:   rubrics,
	}
	out := make([]MetricScore, 0, len(metricNames))
	for _, name := range metricNames {
		fn, ok := registry.Get(name)
		if !ok {
			out = append(out, MetricScore{MetricName: name, EvalStatus: MetricNotEvaluated, Details: map[string]any{"reason": "metric not registered"}})
			continue
		}
		score, err := fn(ctx, mc)
		if err != nil {
			return nil, err
		}
		score = applyConfiguredThreshold(score, cfg)
		out = append(out, score)
	}
	if r.Evaluator == nil {
		return out, nil
	}
	scores, err := r.Evaluator(ctx, mc)
	for _, score := range scores {
		out = append(out, applyConfiguredThreshold(score, cfg))
	}
	return out, err
}

// applyConfiguredThreshold re-evaluates pass/fail against a TestConfig threshold override when present.
func applyConfiguredThreshold(ms MetricScore, cfg TestConfig) MetricScore {
	if ms.Score == nil || ms.EvalStatus == MetricInformational || ms.EvalStatus == MetricNotEvaluated {
		return ms
	}
	if cfg.Criteria == nil {
		return ms
	}
	if _, ok := cfg.Criteria[ms.MetricName]; !ok {
		return ms
	}
	thr := cfg.Threshold(ms.MetricName, 0)
	ms.Threshold = &thr
	if *ms.Score >= thr {
		ms.EvalStatus = MetricPassed
	} else {
		ms.EvalStatus = MetricFailed
	}
	return ms
}

// aggregateMetricScores rolls per-turn scores into one overall MetricScore per metric name.
func aggregateMetricScores(scores []MetricScore) []MetricScore {
	if len(scores) == 0 {
		return []MetricScore{}
	}
	grouped := make(map[string][]MetricScore)
	var order []string
	for _, s := range scores {
		if _, exists := grouped[s.MetricName]; !exists {
			order = append(order, s.MetricName)
		}
		grouped[s.MetricName] = append(grouped[s.MetricName], s)
	}
	out := make([]MetricScore, 0, len(order))
	for _, name := range order {
		out = append(out, mergeMetricGroup(name, grouped[name]))
	}
	return out
}

// mergeMetricGroup averages numeric scores and resolves overall status for one metric name.
func mergeMetricGroup(name string, group []MetricScore) MetricScore {
	status := MetricNotEvaluated
	var sum float64
	var count int
	for _, s := range group {
		if s.Score != nil {
			sum += *s.Score
			count++
		}
		if s.EvalStatus == MetricFailed {
			status = MetricFailed
		} else if s.EvalStatus == MetricPassed && status != MetricFailed {
			status = MetricPassed
		} else if s.EvalStatus == MetricInformational && status == MetricNotEvaluated {
			status = MetricInformational
		}
	}
	ms := MetricScore{MetricName: name, EvalStatus: status, Details: map[string]any{"count": len(group)}}
	if count > 0 {
		avg := sum / float64(count)
		ms.Score = &avg
	}
	return ms
}

// rollupMetricStatuses determines the final case status from its overall metric results.
func rollupMetricStatuses(overall []MetricScore) string {
	status := MetricNotEvaluated
	for _, s := range overall {
		if s.EvalStatus == MetricFailed {
			return MetricFailed
		}
		if s.EvalStatus == MetricPassed {
			status = MetricPassed
		}
	}
	return status
}

// aggregateEvalStatus computes suite status from its case results.
func aggregateEvalStatus(cases []EvalCaseResult) string {
	status := MetricNotEvaluated
	for _, c := range cases {
		if c.FinalEvalStatus == MetricFailed {
			return MetricFailed
		}
		if c.FinalEvalStatus == MetricPassed {
			status = MetricPassed
		}
	}
	return status
}

// computeSummary counts suites and passed/failed/not_evaluated cases.
func computeSummary(sets []EvalSetResult) RunSummary {
	sum := RunSummary{SuiteCount: len(sets)}
	for _, s := range sets {
		sum.CaseCount += len(s.EvalCaseResults)
		for _, c := range s.EvalCaseResults {
			switch c.FinalEvalStatus {
			case MetricPassed:
				sum.PassedCases++
			case MetricFailed:
				sum.FailedCases++
			default:
				sum.NotEvaluatedCases++
			}
		}
	}
	return sum
}

// deriveRunStatus picks the top-level EvalRunResult status.
func deriveRunStatus(sum RunSummary, runErr error) string {
	if runErr != nil {
		return "error"
	}
	if sum.FailedCases > 0 {
		return MetricFailed
	}
	if sum.PassedCases > 0 {
		return MetricPassed
	}
	return MetricNotEvaluated
}

// resolveTrajectoryMode normalizes trajectory matching mode, defaulting to "business".
func resolveTrajectoryMode(runnerMode, cfgMode string) string {
	candidate := strings.ToLower(strings.TrimSpace(cfgMode))
	if candidate == "" {
		candidate = strings.ToLower(strings.TrimSpace(runnerMode))
	}
	if candidate == TrajectoryStrict {
		return TrajectoryStrict
	}
	return TrajectoryBusiness
}

// resolveMetricNames picks built-in plus configured custom metric names.
func resolveMetricNames(cfg TestConfig) []string {
	names := []string{MetricToolTrajectory, MetricResponseMatch}
	seen := map[string]bool{MetricToolTrajectory: true, MetricResponseMatch: true}
	for _, m := range cfg.CustomMetrics {
		trimmed := strings.TrimSpace(m)
		if trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			names = append(names, trimmed)
		}
	}
	return names
}
