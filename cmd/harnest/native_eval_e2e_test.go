// Exercises runNativeEvalLane end-to-end against a live mock-LLM loop agent, WASI tool, judges, runners, and exporters.
package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/goruntime/evals"
)

// TestNativeEvalLaneRealLoopAgentE2E runs native evals against a real loop runtime with mock LLM, judge, runner, and retrying exporter.
func TestNativeEvalLaneRealLoopAgentE2E(t *testing.T) {
	mockLLM := newEvalLoopMockLLM(t)
	defer mockLLM.Close()
	// Isolate LLM env vars so prior tests setting OPENAI_BASE_URL in this process cannot shadow mockLLM.
	t.Setenv("OPENAI_BASE_URL", mockLLM.URL)
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_MODEL", "mock-gpt")

	exporter := newRetryingEvalExporterServer(t)
	defer exporter.server.Close()

	agentDir := t.TempDir()
	buildTestWASITool(t, agentDir)
	writeEvalE2EAgentProject(t, agentDir, mockLLM.URL, exporter.server.URL)
	writeEvalE2ESuite(t, agentDir, "The doubled value is 42.")

	outPass := filepath.Join(t.TempDir(), "pass.eval.json")
	runEvalCLICheck(t, agentDir, outPass, true)
	assertEvalRunResultEnvelope(t, outPass, evals.MetricPassed, 1, 0)
	assertEvalRunnerSummaryFile(t, outPass+".runners.json", "harnest", evals.MetricPassed)
	if exporter.attemptCount() != 2 || exporter.acceptedCount() != 1 {
		t.Fatalf("expected retrying exporter attempts=2 accepted=1, got attempts=%d accepted=%d", exporter.attemptCount(), exporter.acceptedCount())
	}

	// Verify --no-eval-export suppresses exporter delivery completely.
	outNoExp := filepath.Join(t.TempDir(), "no-export.eval.json")
	runEvalCLICheck(t, agentDir, outNoExp, false)
	if exporter.acceptedCount() != 1 {
		t.Fatalf("expected --no-eval-export to suppress delivery, accepted=%d", exporter.acceptedCount())
	}

	// Verify mismatched expected response fails the eval run and returns a non-nil CLI error.
	writeEvalE2ESuite(t, agentDir, "Completely unrelated sentence about weather.")
	outFail := filepath.Join(t.TempDir(), "fail.eval.json")
	if _, _, err := executeForTest(t, defaultSystem(), "test", agentDir, "--evals", "--no-eval-export", "--eval-output", outFail); err == nil {
		t.Fatalf("expected non-zero CLI error for failing eval case")
	}
	assertEvalRunResultEnvelope(t, outFail, evals.MetricFailed, 0, 1)
}

// runEvalCLICheck executes `harnest test --evals` with judge, runner, and exporter selection flags.
func runEvalCLICheck(t *testing.T, agentDir, outPath string, enableExport bool) {
	t.Helper()
	args := []string{
		"test", agentDir,
		"--evals",
		"--eval-output", outPath,
		"--eval-judge", "quality=strict",
		"--eval-runner", "harnest",
	}
	if enableExport {
		args = append(args, "--eval-exporter", "http-sink")
	} else {
		args = append(args, "--no-eval-export")
	}
	stdout, stderr, err := executeForTest(t, defaultSystem(), args...)
	if err != nil {
		t.Fatalf("harnest %v failed: %v\nstdout=%s\nstderr=%s", args, err, stdout, stderr)
	}
}

// newEvalLoopMockLLM returns a tool call double(n=21) then synthesizes "The doubled value is 42." from tool output.
func newEvalLoopMockLLM(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	var calls int
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls++
		step := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		isChat := strings.HasSuffix(r.URL.Path, "/chat/completions")
		if step%2 == 1 {
			writeMockToolCallSSE(w, isChat, "call-1", "double", `{"n":21}`)
			return
		}
		msg := "The doubled value is 42."
		if !strings.Contains(string(body), "42") {
			msg = "Missing tool output in prompt."
		}
		writeMockTextSSE(w, isChat, msg)
	}))
}

// retryingEvalExporterServer returns HTTP 503 on the first POST and HTTP 200 thereafter to verify DeliverExport retries.
type retryingEvalExporterServer struct {
	mu       sync.Mutex
	attempts int
	accepted int
	server   *httptest.Server
}

// newRetryingEvalExporterServer starts an httptest server capturing ExportEvent POST payloads.
func newRetryingEvalExporterServer(t *testing.T) *retryingEvalExporterServer {
	t.Helper()
	rec := &retryingEvalExporterServer{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.attempts++
		attempt := rec.attempts
		rec.mu.Unlock()
		// Fail the initial request transiently so evals.DeliverExport retries cleanly.
		if attempt == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var ev evals.ExportEvent
		if err := json.Unmarshal(raw, &ev); err != nil || ev.Kind != evals.KindEvalRunResult {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rec.mu.Lock()
		rec.accepted++
		rec.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	return rec
}

// attemptCount returns total POST requests received by the exporter server.
func (s *retryingEvalExporterServer) attemptCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

// acceptedCount returns successfully accepted ExportEvent payloads.
func (s *retryingEvalExporterServer) acceptedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepted
}

// writeEvalE2EAgentProject writes a zero-Python native agent declaring evaluation judges, runners, and exporters.
func writeEvalE2EAgentProject(t *testing.T, agentDir, llmURL, exporterURL string) {
	t.Helper()
	writeValidTestAgentCard(t, agentDir, "eval-e2e-agent")
	cfg := "apiVersion: harnest.dev/v1alpha1\n" +
		"kind: Agent\n" +
		"metadata:\n  name: eval-e2e-agent\n" +
		"spec:\n" +
		"  framework:\n    name: harnest\n" +
		"  interfaces:\n    cli: true\n" +
		"  environment:\n" +
		"    OPENAI_MODEL: mock-gpt\n" +
		"    OPENAI_BASE_URL: " + llmURL + "\n" +
		"    OPENAI_API_KEY: test-key\n" +
		"  evaluation:\n" +
		"    judges:\n" +
		"      quality:\n" +
		"        default: strict\n" +
		"        implementations:\n" +
		"          strict:\n" +
		"            entrypoint: judges:strict\n" +
		"            options:\n" +
		"              threshold: 0.8\n" +
		"    runners:\n" +
		"      - name: harnest\n" +
		"    exporters:\n" +
		"      - name: http-sink\n" +
		"        sources: [offline]\n" +
		"        entrypoint: exporters:http_sink\n" +
		"        options:\n" +
		"          url: " + exporterURL + "\n"
	if err := os.WriteFile(filepath.Join(agentDir, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "instructions.md"), []byte("Always call double.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeEvalE2ESuite writes tests/evals/smoke.evalset.json expecting double(n=21) and expectedText.
func writeEvalE2ESuite(t *testing.T, agentDir, expectedText string) {
	t.Helper()
	evalDir := filepath.Join(agentDir, "tests", "evals")
	if err := os.MkdirAll(evalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	suite := map[string]any{
		"evalSetId": "e2e",
		"evalCases": []map[string]any{{
			"evalId": "double_21",
			"conversation": []map[string]any{{
				"userContent":      map[string]any{"parts": []map[string]any{{"text": "Double 21"}}},
				"finalResponse":    map[string]any{"parts": []map[string]any{{"text": expectedText}}},
				"intermediateData": map[string]any{"toolUses": []map[string]any{{"name": "double", "args": map[string]any{"n": 21}}}},
			}},
		}},
	}
	raw, _ := json.MarshalIndent(suite, "", "  ")
	if err := os.WriteFile(filepath.Join(evalDir, "smoke.evalset.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// assertEvalRunResultEnvelope verifies EvalRunResult schema fields, summary counts, and built-in metrics.
func assertEvalRunResultEnvelope(t *testing.T, path, wantStatus string, wantPass, wantFail int) {
	t.Helper()
	raw := mustReadTestFile(t, path)
	var res evals.EvalRunResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode EvalRunResult: %v (raw=%s)", err, string(raw))
	}
	if res.APIVersion != evals.EvalAPIVersion || res.Kind != evals.KindEvalRunResult || res.Status != wantStatus {
		t.Fatalf("unexpected EvalRunResult envelope: %+v", res)
	}
	if res.Summary.PassedCases != wantPass || res.Summary.FailedCases != wantFail {
		t.Fatalf("unexpected summary counts: %+v", res.Summary)
	}
	assertEvalCaseMetrics(t, res, wantStatus)
}

// assertEvalCaseMetrics checks tool_trajectory_avg_score and response_match_score scores in the first case.
func assertEvalCaseMetrics(t *testing.T, res evals.EvalRunResult, wantStatus string) {
	t.Helper()
	metrics := indexEvalCaseMetrics(res)
	traj, ok := metrics[evals.MetricToolTrajectory]
	// Require an exact 1.0 trajectory score for the mocked tool call sequence.
	if !ok || traj.Score == nil || *traj.Score != 1.0 {
		t.Fatalf("expected tool_trajectory_avg_score=1.0, got %+v", traj)
	}
	resp, ok := metrics[evals.MetricResponseMatch]
	if !ok || resp.Score == nil || resp.EvalStatus != wantStatus {
		t.Fatalf("expected response_match_score status=%s, got %+v", wantStatus, resp)
	}
}

// indexEvalCaseMetrics maps the first eval case's overall metric scores by metric name.
func indexEvalCaseMetrics(res evals.EvalRunResult) map[string]evals.MetricScore {
	metrics := map[string]evals.MetricScore{}
	for _, m := range res.EvalSetResults[0].EvalCaseResults[0].OverallEvalMetricResults {
		metrics[m.MetricName] = m
	}
	return metrics
}

// assertEvalRunnerSummaryFile verifies EvalRunnerSummary JSON emitted beside evalOutput.
func assertEvalRunnerSummaryFile(t *testing.T, path, wantRunner, wantStatus string) {
	t.Helper()
	raw := mustReadTestFile(t, path)
	var sum evals.EvalRunnerSummary
	if err := json.Unmarshal(raw, &sum); err != nil {
		t.Fatalf("decode EvalRunnerSummary: %v", err)
	}
	if sum.Kind != evals.KindEvalRunnerSummary || sum.Status != wantStatus || len(sum.Runners) != 1 || sum.Runners[0].Name != wantRunner {
		t.Fatalf("unexpected EvalRunnerSummary: %+v", sum)
	}
}
