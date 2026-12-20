//go:build !harnest_slim || harnest_Postgres || harnest_postgres

// Package evals tests offline EvalSet loading, test_config scoping, metrics, judges, custom metrics,
// schema-valid envelopes, online policy registry, env controls, deferred leases, LocalCaptureStore, exporter retries, and Postgres SQL.
package evals

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time assertion that PostgresEvalStore satisfies contract.EvalCaptureStore.
var _ contract.EvalCaptureStore = (*PostgresEvalStore)(nil)

// TestEvalSetLoaderAndTestConfigScoping verifies JSON parsing and <set>.test_config.json overriding test_config.json.
func TestEvalSetLoaderAndTestConfigScoping(t *testing.T) {
	dir := t.TempDir()
	setPath := writeSampleEvalSet(t, dir)
	mustWriteFile(t, filepath.Join(dir, "test_config.json"), `{"trajectory":"business","criteria":{"response_match_score":0.5}}`)
	assertTestConfig(t, setPath, "business", 0.5)
	mustWriteFile(t, filepath.Join(dir, "billing.test_config.json"), `{"trajectory":"strict","criteria":{"response_match_score":0.9}}`)
	assertTestConfig(t, setPath, "strict", 0.9)
	set, err := LoadEvalSetFile(setPath)
	if err != nil || set.EvalSetID != "billing" || len(set.EvalCases) != 1 || set.EvalCases[0].SessionInput.UserID != "alice" {
		t.Fatalf("unexpected LoadEvalSetFile: %+v err=%v", set, err)
	}
}

// assertTestConfig checks resolved trajectory mode and response match threshold for setPath.
func assertTestConfig(t *testing.T, setPath, wantMode string, wantThreshold float64) {
	t.Helper()
	cfg, err := LoadTestConfig(setPath)
	if err != nil || cfg.Trajectory != wantMode || cfg.Threshold(MetricResponseMatch, 0) != wantThreshold {
		t.Fatalf("expected %s/%v test_config, got %+v err=%v", wantMode, wantThreshold, cfg, err)
	}
}

// writeSampleEvalSet writes a minimal billing.evalset.json fixture into dir and returns its path.
func writeSampleEvalSet(t *testing.T, dir string) string {
	t.Helper()
	setPath := filepath.Join(dir, "billing.evalset.json")
	setJSON := `{"evalSetId":"billing","evalCases":[{"evalId":"case-1","sessionInput":{"appName":"demo","userId":"alice","state":{"plan":"pro"}},"conversation":[{"invocationId":"t1","userContent":{"parts":[{"text":"check balance"}]},"finalResponse":{"parts":[{"text":"your balance is 42 dollars"}]},"intermediateData":{"toolUses":[{"name":"get_balance","args":{"acct":"1"}}]}}]}]}`
	mustWriteFile(t, setPath, setJSON)
	return setPath
}

// mustWriteFile writes content to path or fails the test.
func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestOfflineMetricsRunnerAndSchemaEnvelopes verifies trajectory/ROUGE-1/judge/custom metrics and schema-valid outputs.
func TestOfflineMetricsRunnerAndSchemaEnvelopes(t *testing.T) {
	assertBuiltinOfflineMetrics(t)
	reg := NewMetricRegistry()
	if err := reg.RegisterJudge("rubric_quality", staticJudge{score: 0.95, passed: true}, 0.8); err != nil {
		t.Fatal(err)
	}
	_ = reg.Register("custom_len", func(_ context.Context, _ MetricContext) (MetricScore, error) {
		val := 1.0
		return MetricScore{MetricName: "custom_len", EvalStatus: MetricPassed, Score: &val, Details: map[string]any{}}, nil
	})
	set := EvalSet{
		EvalSetID: "suite-1",
		EvalCases: []EvalCase{{
			EvalID:       "c1",
			SessionInput: &SessionInput{AppName: "demo", UserID: "u1"},
			Conversation: []Invocation{
				{UserContent: Content{Parts: []ContentPart{{Text: "turn 1"}}}, FinalResponse: &Content{Parts: []ContentPart{{Text: "hello world"}}}, IntermediateData: &IntermediateData{ToolUses: []ToolUse{{Name: "lookup"}}}},
				{UserContent: Content{Parts: []ContentPart{{Text: "turn 2"}}}, FinalResponse: &Content{Parts: []ContentPart{{Text: "done now"}}}},
			},
		}},
	}
	var turns []int
	runner := &Runner{Framework: "harnest", AppName: "demo", Trajectory: TrajectoryStrict, Registry: reg, Executor: func(_ context.Context, req TurnRequest) (Invocation, error) {
		turns = append(turns, req.TurnIndex)
		return req.Invocation, nil
	}}
	sr, err := runner.RunEvalSet(context.Background(), set, TestConfig{CustomMetrics: []string{"rubric_quality", "custom_len"}}, "suite-1.evalset.json")
	if err != nil || len(turns) != 2 || sr.Status != MetricPassed {
		t.Fatalf("unexpected RunEvalSet: sr=%+v turns=%v err=%v", sr, turns, err)
	}
	verifyRunResultEnvelope(t, runner.BuildRunResult([]EvalSetResult{sr}, nil))
	summary := BuildRunnerSummary([]RunnerOutcomeEntry{{Name: "smoke-eval", Status: MetricPassed, Artifacts: []string{"report.json"}}})
	if summary.APIVersion != EvalAPIVersion || summary.Kind != KindEvalRunnerSummary || summary.Status != MetricPassed {
		t.Fatalf("unexpected EvalRunnerSummary: %+v", summary)
	}
}

// assertBuiltinOfflineMetrics checks business/strict trajectory scoring and ROUGE-1 match.
func assertBuiltinOfflineMetrics(t *testing.T) {
	t.Helper()
	if s := ToolTrajectoryScore([]ToolUse{{Name: "a", Args: map[string]any{"x": 1}}}, []ToolUse{{Name: "b"}, {Name: "a", Args: map[string]any{"x": 1, "y": 2}}}, TrajectoryBusiness); s != 1.0 {
		t.Fatalf("expected business trajectory 1.0, got %v", s)
	}
	if s := ToolTrajectoryScore([]ToolUse{{Name: "a"}}, []ToolUse{{Name: "b"}, {Name: "a"}}, TrajectoryStrict); s != 0.0 {
		t.Fatalf("expected strict trajectory 0.0 on order mismatch, got %v", s)
	}
	if r := ResponseMatchScore("hello world", "hello world"); r != 1.0 {
		t.Fatalf("expected ROUGE-1 1.0, got %v", r)
	}
}

// verifyRunResultEnvelope checks all required fields of eval-run-result.schema.json.
func verifyRunResultEnvelope(t *testing.T, env EvalRunResult) {
	t.Helper()
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"apiVersion", "kind", "createdAt", "framework", "trajectory", "status", "summary", "evalSetResults"} {
		if _, ok := m[key]; !ok {
			t.Fatalf("missing required EvalRunResult key %q in %s", key, string(raw))
		}
	}
	if env.APIVersion != EvalAPIVersion || env.Kind != KindEvalRunResult || env.Summary.PassedCases != 1 {
		t.Fatalf("unexpected EvalRunResult values: %+v", env)
	}
}

// TestOnlineRuntimePoliciesQueueCaptureAndExporter verifies env controls, Selector wiring, deferred leases, LocalCaptureStore, exporter retries, and Postgres SQL.
func TestOnlineRuntimePoliciesQueueCaptureAndExporter(t *testing.T) {
	verifyOnlinePolicyRegistry(t)
	verifyDeferredQueue(t)
	verifyLocalCaptureStore(t)
	verifyExporterAndPostgresSQL(t)
}

// verifyOnlinePolicyRegistry checks env kill-switch parsing, Selector admission, allowlisted metadata, and counters.
func verifyOnlinePolicyRegistry(t *testing.T) {
	t.Helper()
	reg := newTestOnlineRegistry(t)
	decs, err := reg.Process(context.Background(), OnlineEvent{ResponseID: "r1", Outcome: "done", Observations: []ToolObservation{{ToolName: "search", Success: true}}, Metadata: map[string]any{"env": "prod", "drop_me": "secret"}})
	if err != nil || len(decs) != 1 || decs[0].Scores["completed"] != 1.0 || decs[0].Scores["tool_success"] != 1.0 {
		t.Fatalf("unexpected policy decisions: %+v err=%v", decs, err)
	}
	if _, leaked := decs[0].Metadata["drop_me"]; leaked {
		t.Fatalf("expected non-allowlisted metadata key stripped")
	}
	if counters := reg.Counters(); counters.Offered != 1 || counters.Admitted != 1 {
		t.Fatalf("unexpected counters: %+v", counters)
	}
}

// newTestOnlineRegistry sets eval env flags and registers sample online and tool-call policies.
func newTestOnlineRegistry(t *testing.T) *PolicyRegistry {
	t.Helper()
	t.Setenv("HARNEST_EVAL_ONLINE", "on")
	t.Setenv("HARNEST_EVAL_CAPTURE", "on")
	t.Setenv("HARNEST_EVAL_CAPTURE_SAMPLE_RATE", "1.0")
	env := LoadEnvConfig()
	if !env.OnlineEnabled || !env.CaptureEnabled || env.CaptureSampleRate != 1.0 {
		t.Fatalf("unexpected LoadEnvConfig: %+v", env)
	}
	reg := NewPolicyRegistry(&env)
	_ = reg.RegisterOnline(OnlinePolicy{Name: "quality", Mode: PolicyModeEvaluate, Selector: Selector{SampleRate: 1.0, AlwaysCaptureFail: true}, MetadataKeys: []string{"env"}})
	_ = reg.RegisterToolCall(ToolCallPolicy{Name: "tool-check", ToolName: "search", Evaluate: func(_ context.Context, obs ToolObservation) (map[string]any, error) {
		return map[string]any{"ok": obs.Success}, nil
	}})
	return reg
}

// verifyDeferredQueue exercises Claim, Renew, Retry, reclaim, and Complete transitions.
func verifyDeferredQueue(t *testing.T) {
	t.Helper()
	dq := NewDeferredQueue()
	a := dq.Enqueue("quality", "v1", OnlineEvent{EventID: "e1", ResponseID: "r1"})
	leases := dq.Claim("w1", time.Minute, 5)
	if len(leases) != 1 || leases[0].Assignment.ID != a.ID {
		t.Fatalf("unexpected Claim: %+v", leases)
	}
	if _, err := dq.Renew(a.ID, "w1", 2*time.Minute); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if err := dq.Retry(a.ID, "w1", "oops"); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	leases2 := dq.Claim("w2", time.Minute, 5)
	if len(leases2) != 1 || leases2[0].Assignment.Attempts != 2 {
		t.Fatalf("expected reclaimed assignment with attempts=2, got %+v", leases2)
	}
	if err := dq.Complete(a.ID, "w2", map[string]any{"score": 0.9}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
}

// verifyLocalCaptureStore exercises daily JSONL rotation and redaction.
func verifyLocalCaptureStore(t *testing.T) {
	t.Helper()
	cs, err := NewLocalCaptureStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saved, err := cs.Append(CaptureRecord{Agent: "demo", ResponseID: "r1", Fields: map[string]any{"token": "raw"}})
	if err != nil || saved.Fields["token"] != redactedToken {
		t.Fatalf("unexpected Append: %+v err=%v", saved, err)
	}
	read, err := cs.ReadDay(saved.CreatedAt.UTC().Format("2006-01-02"))
	if err != nil || len(read) != 1 {
		t.Fatalf("unexpected ReadDay: %+v err=%v", read, err)
	}
}

// flakyExporter fails once with ErrTransientExport before succeeding.
type flakyExporter struct {
	attempts int
}

// Export returns ErrTransientExport on the first call and nil thereafter.
func (f *flakyExporter) Export(_ context.Context, _ ExportEvent) error {
	f.attempts++
	if f.attempts == 1 {
		return ErrTransientExport
	}
	return nil
}

// verifyExporterAndPostgresSQL tests transient export retries and Postgres eval SQL builders.
func verifyExporterAndPostgresSQL(t *testing.T) {
	t.Helper()
	exp := &flakyExporter{}
	if err := DeliverExport(context.Background(), exp, ExportEvent{EventID: "ev-1"}, 2, time.Millisecond); err != nil || exp.attempts != 2 {
		t.Fatalf("expected retry success on attempt 2, attempts=%d err=%v", exp.attempts, err)
	}
	q, err := buildPostgresEvalQueries("ev_")
	if err != nil || !strings.Contains(q.createSQL, "ev_eval_captures") {
		t.Fatalf("buildPostgresEvalQueries: %+v err=%v", q, err)
	}
	cursor := encodeEvalCursor(time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC), "id1")
	sqlText, args, err := buildPostgresEvalListSQL("ev_eval_captures", EvalListFilter{Configuration: "prod", PolicyVersion: "v2", Cursor: cursor, Limit: 10})
	if err != nil || !strings.Contains(sqlText, "configuration = $1") || !strings.Contains(sqlText, "(created_at < $3 OR (created_at = $3 AND id > $4))") || len(args) != 5 {
		t.Fatalf("unexpected Postgres eval list SQL: %s args=%v err=%v", sqlText, args, err)
	}
}
