// Package evals implements built-in deterministic metrics, LLM rubric judging, judge interfaces, and custom metric registration.
package evals

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"unicode"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// Metric status constants matching eval-run-result.schema.json.
const (
	MetricPassed        = "passed"
	MetricFailed        = "failed"
	MetricNotEvaluated  = "not_evaluated"
	MetricInformational = "informational"

	MetricToolTrajectory = "tool_trajectory_avg_score"
	MetricResponseMatch  = "response_match_score"
	MetricResponseRubric = "response_rubric_score"

	TrajectoryBusiness = "business"
	TrajectoryStrict   = "strict"
)

// MetricContext passes expected and actual turn data into built-in and custom metrics.
type MetricContext struct {
	EvalSetID string
	EvalID    string
	TurnIndex int
	Mode      string
	Expected  Invocation
	Actual    Invocation
	Rubrics   []RubricItem
}

// MetricScore captures the computed status, score, threshold, and diagnostic details of one metric evaluation.
type MetricScore struct {
	MetricName string         `json:"metricName"`
	EvalStatus string         `json:"evalStatus"`
	Score      *float64       `json:"score,omitempty"`
	Threshold  *float64       `json:"threshold,omitempty"`
	Details    map[string]any `json:"details"`
}

// MetricFunc evaluates one metric over a MetricContext.
type MetricFunc func(ctx context.Context, mc MetricContext) (MetricScore, error)

// Judge evaluates natural-language quality or rubric criteria via an LLM or custom function.
type Judge interface {
	Evaluate(ctx context.Context, req JudgeRequest) (Judgment, error)
}

// JudgeRequest carries expected/actual content and rubric instructions for a Judge call.
type JudgeRequest struct {
	MetricName string
	Prompt     string
	Expected   string
	Actual     string
	Rubrics    []RubricItem
}

// Judgment holds the score, pass decision, and rationale returned by a Judge.
type Judgment struct {
	Score     float64        `json:"score"`
	Passed    bool           `json:"passed"`
	Rationale string         `json:"rationale,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}

// MetricKind discriminates a Metric's scorer implementation.
type MetricKind string

const (
	// MetricKindFunc marks a Metric backed by a plain MetricFunc scorer.
	MetricKindFunc MetricKind = "func"
	// MetricKindJudge marks a Metric backed by a Judge with an optional pass threshold.
	MetricKindJudge MetricKind = "judge"
)

// Metric is an authored, named evaluation metric. It reconciles the existing
// MetricRegistry.Register (func) and RegisterJudge (judge) entry points into a
// single declarative authoring type analogous to Python's Metric.
type Metric struct {
	Name      string
	Kind      MetricKind
	Func      MetricFunc
	Judge     Judge
	Threshold *float64
	Version   string
}

// MetricFromJudge authors a Metric from a named bound Judge and optional pass
// threshold, analogous to Python's Metric.from_judge. name supplies the judge's
// authored metric name because Go's Judge interface carries no name or version
// of its own.
func MetricFromJudge(name string, judge Judge, threshold *float64) Metric {
	return Metric{
		Name:      name,
		Kind:      MetricKindJudge,
		Judge:     judge,
		Threshold: threshold,
		Version:   "1",
	}
}

// MetricRegistry stores named custom metrics alongside built-in deterministic scorers.
type MetricRegistry struct {
	mu      sync.RWMutex
	metrics map[string]MetricFunc
}

// NewMetricRegistry initializes a registry pre-populated with built-in deterministic and rubric metrics.
func NewMetricRegistry() *MetricRegistry {
	r := &MetricRegistry{metrics: make(map[string]MetricFunc)}
	_ = r.Register(MetricToolTrajectory, scoreToolTrajectoryMetric)
	_ = r.Register(MetricResponseMatch, scoreResponseMatchMetric)
	_ = r.Register(MetricResponseRubric, scoreResponseRubricMetric)
	return r
}

// Register adds or replaces a named metric function.
func (r *MetricRegistry) Register(name string, fn MetricFunc) error {
	key := strings.TrimSpace(name)
	if key == "" || fn == nil {
		return fmt.Errorf("metric name and function are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metrics[key] = fn
	return nil
}

// RegisterJudge wraps a Judge implementation as a named rubric/LLM metric.
func (r *MetricRegistry) RegisterJudge(name string, judge Judge, threshold float64) error {
	if judge == nil {
		return fmt.Errorf("judge must be non-nil")
	}
	return r.Register(name, func(ctx context.Context, mc MetricContext) (MetricScore, error) {
		expected := ""
		if mc.Expected.FinalResponse != nil {
			expected = mc.Expected.FinalResponse.PlainText()
		}
		actual := ""
		if mc.Actual.FinalResponse != nil {
			actual = mc.Actual.FinalResponse.PlainText()
		}
		j, err := judge.Evaluate(ctx, JudgeRequest{
			MetricName: name,
			Prompt:     mc.Expected.UserContent.PlainText(),
			Expected:   expected,
			Actual:     actual,
			Rubrics:    mc.Rubrics,
		})
		if err != nil {
			return MetricScore{}, err
		}
		status := MetricFailed
		if j.Passed || j.Score >= threshold {
			status = MetricPassed
		}
		score := j.Score
		thr := threshold
		details := map[string]any{"rationale": j.Rationale}
		for k, v := range j.Details {
			details[k] = v
		}
		return MetricScore{MetricName: name, EvalStatus: status, Score: &score, Threshold: &thr, Details: details}, nil
	})
}

// RegisterMetric registers an authored Metric, dispatching to func or judge scoring.
// A nil judge threshold defaults to 0.8, matching the rubric metric convention.
func (r *MetricRegistry) RegisterMetric(m Metric) error {
	key := strings.TrimSpace(m.Name)
	if key == "" {
		return fmt.Errorf("metric name is required")
	}
	switch m.Kind {
	case MetricKindFunc:
		if m.Func == nil {
			return fmt.Errorf("metric func must be non-nil")
		}
		return r.Register(key, m.Func)
	case MetricKindJudge:
		if m.Judge == nil {
			return fmt.Errorf("metric judge must be non-nil")
		}
		thr := 0.8
		if m.Threshold != nil {
			thr = *m.Threshold
		}
		return r.RegisterJudge(key, m.Judge, thr)
	default:
		return fmt.Errorf("unknown metric kind %q", m.Kind)
	}
}

// Get retrieves a registered metric function by name.
func (r *MetricRegistry) Get(name string) (MetricFunc, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	fn, ok := r.metrics[name]
	return fn, ok
}

// List returns sorted registered metric names.
func (r *MetricRegistry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.metrics))
	for name := range r.metrics {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ToolTrajectoryScore compares expected vs actual tool calls under business or strict policy.
func ToolTrajectoryScore(expected, actual []ToolUse, mode string) float64 {
	if len(expected) == 0 && len(actual) == 0 {
		return 1.0
	}
	if strings.EqualFold(strings.TrimSpace(mode), TrajectoryStrict) {
		return strictTrajectoryScore(expected, actual)
	}
	return businessTrajectoryScore(expected, actual)
}

// strictTrajectoryScore requires identical sequence length, order, names, and deep-equal args.
func strictTrajectoryScore(expected, actual []ToolUse) float64 {
	if len(expected) != len(actual) {
		return 0.0
	}
	for i := range expected {
		if expected[i].Name != actual[i].Name || !reflect.DeepEqual(normalizeArgs(expected[i].Args), normalizeArgs(actual[i].Args)) {
			return 0.0
		}
	}
	return 1.0
}

// businessTrajectoryScore matches expected tool calls in order against actual calls with subset args.
func businessTrajectoryScore(expected, actual []ToolUse) float64 {
	if len(expected) == 0 {
		return 1.0
	}
	nextIdx := 0
	matched := 0
	for _, want := range expected {
		// Advance strictly forward so out-of-order tool sequences cannot score as full matches.
		for j := nextIdx; j < len(actual); j++ {
			got := actual[j]
			if want.Name != got.Name || !argsSubset(want.Args, got.Args) {
				continue
			}
			nextIdx = j + 1
			matched++
			break
		}
	}
	return float64(matched) / float64(len(expected))
}

// normalizeArgs converts nil arg maps to empty maps for uniform equality comparison.
func normalizeArgs(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// argsSubset reports whether every key/value in want exists with an equal value in got.
func argsSubset(want, got map[string]any) bool {
	for k, v := range want {
		actualVal, ok := got[k]
		if !ok || !reflect.DeepEqual(v, actualVal) {
			return false
		}
	}
	return true
}

// ResponseMatchScore computes ROUGE-1 F1 token overlap between expected and actual response text.
func ResponseMatchScore(expected, actual string) float64 {
	expTokens := tokenizeWords(expected)
	actTokens := tokenizeWords(actual)
	if len(expTokens) == 0 && len(actTokens) == 0 {
		return 1.0
	}
	if len(expTokens) == 0 || len(actTokens) == 0 {
		return 0.0
	}
	expCounts := countTokens(expTokens)
	actCounts := countTokens(actTokens)
	overlap := 0
	for tok, want := range expCounts {
		if have := actCounts[tok]; have > 0 {
			if have < want {
				overlap += have
			} else {
				overlap += want
			}
		}
	}
	if overlap == 0 {
		return 0.0
	}
	precision := float64(overlap) / float64(len(actTokens))
	recall := float64(overlap) / float64(len(expTokens))
	return (2 * precision * recall) / (precision + recall)
}

// tokenizeWords splits text into lowercased alphanumeric tokens for ROUGE-1 scoring.
func tokenizeWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// countTokens builds a multiset frequency map for ROUGE-1 overlap.
func countTokens(tokens []string) map[string]int {
	counts := make(map[string]int, len(tokens))
	for _, t := range tokens {
		counts[t]++
	}
	return counts
}

// scoreToolTrajectoryMetric computes tool_trajectory_avg_score using mc.Mode (business or strict).
func scoreToolTrajectoryMetric(_ context.Context, mc MetricContext) (MetricScore, error) {
	if mc.Expected.IntermediateData == nil {
		return MetricScore{MetricName: MetricToolTrajectory, EvalStatus: MetricNotEvaluated, Details: map[string]any{"reason": "no expected tool trajectory"}}, nil
	}
	var actualTools []ToolUse
	if mc.Actual.IntermediateData != nil {
		actualTools = mc.Actual.IntermediateData.ToolUses
	}
	score := ToolTrajectoryScore(mc.Expected.IntermediateData.ToolUses, actualTools, mc.Mode)
	thr := 1.0
	status := MetricFailed
	if score >= thr {
		status = MetricPassed
	}
	return MetricScore{
		MetricName: MetricToolTrajectory,
		EvalStatus: status,
		Score:      &score,
		Threshold:  &thr,
		Details:    map[string]any{"mode": mc.Mode, "score": score},
	}, nil
}

// scoreResponseMatchMetric computes ROUGE-1 response_match_score against expected finalResponse text.
func scoreResponseMatchMetric(_ context.Context, mc MetricContext) (MetricScore, error) {
	if mc.Expected.FinalResponse == nil {
		return MetricScore{MetricName: MetricResponseMatch, EvalStatus: MetricNotEvaluated, Details: map[string]any{"reason": "no expected final response"}}, nil
	}
	actual := ""
	if mc.Actual.FinalResponse != nil {
		actual = mc.Actual.FinalResponse.PlainText()
	}
	score := ResponseMatchScore(mc.Expected.FinalResponse.PlainText(), actual)
	thr := 0.8
	status := MetricFailed
	if score >= thr {
		status = MetricPassed
	}
	return MetricScore{
		MetricName: MetricResponseMatch,
		EvalStatus: status,
		Score:      &score,
		Threshold:  &thr,
		Details:    map[string]any{"score": score},
	}, nil
}

// scoreResponseRubricMetric scores actual response text against RubricItems deterministically until overridden with RegisterJudge.
func scoreResponseRubricMetric(_ context.Context, mc MetricContext) (MetricScore, error) {
	// Skip rubric scoring cleanly when neither the case nor turn declares rubrics.
	if len(mc.Rubrics) == 0 {
		return MetricScore{
			MetricName: MetricResponseRubric,
			EvalStatus: MetricNotEvaluated,
			Details:    map[string]any{"reason": "no rubrics provided"},
		}, nil
	}
	actual := ""
	if mc.Actual.FinalResponse != nil {
		actual = mc.Actual.FinalResponse.PlainText()
	}
	passed, items := evaluateRubricItems(mc.Rubrics, actual)
	score := float64(passed) / float64(len(mc.Rubrics))
	thr := 0.8
	status := MetricFailed
	if score >= thr {
		status = MetricPassed
	}
	return MetricScore{
		MetricName: MetricResponseRubric,
		EvalStatus: status,
		Score:      &score,
		Threshold:  &thr,
		Details: map[string]any{
			"mode":   "deterministic_rubric",
			"passed": passed,
			"total":  len(mc.Rubrics),
			"items":  items,
		},
	}, nil
}

// evaluateRubricItems scores each RubricItem via case-insensitive substring or token recall overlap.
func evaluateRubricItems(rubrics []RubricItem, actual string) (int, []map[string]any) {
	lowerActual := strings.ToLower(actual)
	actCounts := countTokens(tokenizeWords(actual))
	passed := 0
	items := make([]map[string]any, 0, len(rubrics))
	for _, r := range rubrics {
		criterion := rubricCriterionText(r)
		recall := tokenRecall(criterion, actCounts)
		ok := criterion != "" && (strings.Contains(lowerActual, strings.ToLower(criterion)) || recall >= 0.5)
		if ok {
			passed++
		}
		items = append(items, map[string]any{
			"rubricId": r.RubricID,
			"passed":   ok,
			"recall":   recall,
		})
	}
	return passed, items
}

// rubricCriterionText selects ExpectedResult when set, falling back to RubricContent.
func rubricCriterionText(r RubricItem) string {
	if trimmed := strings.TrimSpace(r.ExpectedResult); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(r.RubricContent)
}

// tokenRecall returns the fraction of unique criterion tokens present in actCounts.
func tokenRecall(criterion string, actCounts map[string]int) float64 {
	critCounts := countTokens(tokenizeWords(criterion))
	if len(critCounts) == 0 {
		return 0.0
	}
	hits := 0
	for tok := range critCounts {
		if actCounts[tok] > 0 {
			hits++
		}
	}
	return float64(hits) / float64(len(critCounts))
}

// NewLLMRubricJudge returns a MetricFunc that prompts an LLM client to grade each RubricItem as JSON pass/fail.
func NewLLMRubricJudge(client llm.Client, model llm.ModelConfig) MetricFunc {
	return NewNamedLLMRubricJudge(MetricResponseRubric, client, model)
}

// NewNamedLLMRubricJudge returns an LLM rubric MetricFunc stamped with metricName so custom judge keys match criteria thresholds.
func NewNamedLLMRubricJudge(metricName string, client llm.Client, model llm.ModelConfig) MetricFunc {
	resolvedName := strings.TrimSpace(metricName)
	// Fall back to the canonical response_rubric_score metric name when no custom name was supplied.
	if resolvedName == "" {
		resolvedName = MetricResponseRubric
	}
	return func(ctx context.Context, mc MetricContext) (MetricScore, error) {
		// Fail closed when no LLM client was supplied for the rubric judge.
		if client == nil {
			return MetricScore{}, fmt.Errorf("llm rubric judge requires a non-nil llm.Client")
		}
		// Skip rubric scoring cleanly when no rubric criteria are declared.
		if len(mc.Rubrics) == 0 {
			return MetricScore{
				MetricName: resolvedName,
				EvalStatus: MetricNotEvaluated,
				Details:    map[string]any{"reason": "no rubrics provided"},
			}, nil
		}
		prompt := buildLLMRubricPrompt(mc)
		res, err := client.Stream(ctx, llm.StreamRequest{
			Model:        model,
			Instructions: "You are a strict evaluation judge. Respond ONLY with valid JSON: {\"items\":[{\"rubricId\":\"...\",\"passed\":true,\"reason\":\"...\"}]}.",
			Messages:     []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: prompt}}}},
		}, nil)
		if err != nil {
			return MetricScore{}, fmt.Errorf("llm rubric judge failed: %w", err)
		}
		score, err := scoreLLMRubricOutput(res.Text, mc.Rubrics)
		if err != nil {
			return MetricScore{}, err
		}
		score.MetricName = resolvedName
		return score, nil
	}
}

// buildLLMRubricPrompt renders the prompt, actual/expected responses, and numbered rubric criteria for grading.
func buildLLMRubricPrompt(mc MetricContext) string {
	var b strings.Builder
	b.WriteString("Evaluate the actual response against every rubric item.\n\n")
	if user := strings.TrimSpace(mc.Expected.UserContent.PlainText()); user != "" {
		fmt.Fprintf(&b, "User prompt:\n%s\n\n", user)
	}
	if mc.Expected.FinalResponse != nil {
		if exp := strings.TrimSpace(mc.Expected.FinalResponse.PlainText()); exp != "" {
			fmt.Fprintf(&b, "Expected response:\n%s\n\n", exp)
		}
	}
	actual := ""
	if mc.Actual.FinalResponse != nil {
		actual = mc.Actual.FinalResponse.PlainText()
	}
	fmt.Fprintf(&b, "Actual response:\n%s\n\nRubrics:\n", actual)
	for _, r := range mc.Rubrics {
		fmt.Fprintf(&b, "- %s: %s\n", r.RubricID, rubricCriterionText(r))
	}
	return b.String()
}

// llmRubricVerdict captures a single rubric item verdict parsed from judge JSON output.
type llmRubricVerdict struct {
	RubricID string `json:"rubricId"`
	Passed   bool   `json:"passed"`
	Reason   string `json:"reason,omitempty"`
}

// scoreLLMRubricOutput parses JSON rubric verdicts and averages pass rates against threshold 0.8.
func scoreLLMRubricOutput(raw string, rubrics []RubricItem) (MetricScore, error) {
	verdicts, err := parseLLMRubricVerdicts(raw)
	if err != nil {
		return MetricScore{}, err
	}
	byID := make(map[string]llmRubricVerdict, len(verdicts))
	for _, v := range verdicts {
		byID[v.RubricID] = v
	}
	passed, items := 0, make([]map[string]any, 0, len(rubrics))
	for _, r := range rubrics {
		v := byID[r.RubricID]
		if v.Passed {
			passed++
		}
		items = append(items, map[string]any{
			"rubricId": r.RubricID,
			"passed":   v.Passed,
			"reason":   v.Reason,
		})
	}
	score := float64(passed) / float64(len(rubrics))
	thr := 0.8
	status := MetricFailed
	if score >= thr {
		status = MetricPassed
	}
	return MetricScore{
		MetricName: MetricResponseRubric,
		EvalStatus: status,
		Score:      &score,
		Threshold:  &thr,
		Details: map[string]any{
			"mode":   "llm_rubric",
			"passed": passed,
			"total":  len(rubrics),
			"items":  items,
		},
	}, nil
}

// parseLLMRubricVerdicts strips optional markdown fences and parses wrapped or array JSON verdicts.
func parseLLMRubricVerdicts(raw string) ([]llmRubricVerdict, error) {
	cleaned := stripJSONCodeFence(raw)
	var wrapped struct {
		Items []llmRubricVerdict `json:"items"`
	}
	if err := json.Unmarshal([]byte(cleaned), &wrapped); err == nil && wrapped.Items != nil {
		return wrapped.Items, nil
	}
	var list []llmRubricVerdict
	if err := json.Unmarshal([]byte(cleaned), &list); err != nil {
		return nil, fmt.Errorf("decode llm rubric verdicts JSON: %w", err)
	}
	return list, nil
}

// stripJSONCodeFence removes surrounding ```json ... ``` markdown fences if present.
func stripJSONCodeFence(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	// Drop the opening fence line (e.g., ```json or ```).
	if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 {
		trimmed = trimmed[nl+1:]
	}
	trimmed = strings.TrimSuffix(strings.TrimSpace(trimmed), "```")
	return strings.TrimSpace(trimmed)
}
