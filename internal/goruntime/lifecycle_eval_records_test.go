// Tests what online evals keep besides scores: the daily limit, the reason for a missing score, and the evaluator's version.
package goruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// politeAnswer is a decision model's verdict on the only check of these tests.
const politeAnswer = `{"answers": [{"name": "polite", "answer": true, "confidence": 0.9}]}`

// scoringRuntime scores every run with one check. An empty database keeps the scores in memory.
func scoringRuntime(t *testing.T, models *scriptedModels, database string, settings map[string]any, exporter *recordingExporter) *Runtime {
	t.Helper()
	merged := map[string]any{"checks": map[string]any{"polite": "Polite?"}}
	for name, value := range settings {
		merged[name] = value
	}
	return featureRuntime(t, models, map[string]agentir.FeatureSpec{agentir.FeatureEvalsImprovement: {
		Settings: merged,
		Steps:    map[string]agentir.StepSpec{"select": {Builtin: "sample_runs", With: map[string]any{"rate": 1.0}}},
	}}, func(doc *agentir.Document, opts *BuildOptions) {
		if exporter != nil {
			opts.EvalExporter = exporter
		}
		if database != "" {
			doc.Runtime.Storage.Evals = &agentir.StorageBackendSpec{Kind: "sqlite", Path: &database}
		}
	})
}

// byStatus counts the stored records of each status.
func byStatus(t *testing.T, rt *Runtime) map[string]int {
	t.Helper()
	records, err := rt.Evals.List(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, rec := range records {
		status, _ := rec.Metadata["status"].(string)
		counts[status]++
	}
	return counts
}

// onlyRecord returns the single stored record.
func onlyRecord(t *testing.T, rt *Runtime) contract.EvalCaptureRecord {
	t.Helper()
	records, err := rt.Evals.List(context.Background(), 10)
	if err != nil || len(records) != 1 {
		t.Fatalf("want one record, got %+v (%v)", records, err)
	}
	return records[0]
}

// TestDailyLimitIsShared uses two servers on one database. Together they must not call the evaluator more than allowed.
func TestDailyLimitIsShared(t *testing.T) {
	models := newScriptedModels()
	models.set("main", say("an answer"))
	models.set("decision-1", say(politeAnswer))
	database := filepath.Join(t.TempDir(), "evals.db")
	limit := map[string]any{"dailyLimit": 3.0}
	first, second := scoringRuntime(t, models, database, limit, nil), scoringRuntime(t, models, database, limit, nil)
	for i := range 3 {
		turn(t, first, fmt.Sprintf("a%d", i), "ana", "hello")
		turn(t, second, fmt.Sprintf("b%d", i), "ana", "hello")
	}
	eventually(t, "six records", func() bool { counts := byStatus(t, first); return counts["scored"]+counts["budget"] == 6 })
	if counts := byStatus(t, first); counts["scored"] != 3 || counts["budget"] != 3 {
		t.Fatalf("records by status: %v", counts)
	}
	if calls := len(models.requests("decision-1")); calls != 3 {
		t.Fatalf("%d evaluator calls with a limit of 3", calls)
	}
}

// TestFailedScoringLeavesAReason checks that a failure is stored in plain words that never quote the conversation.
func TestFailedScoringLeavesAReason(t *testing.T) {
	for name, tc := range map[string]struct {
		fail           func(llm.StreamRequest) (llm.StreamResult, error)
		status, detail string
	}{
		"error": {func(llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{}, errors.New("cannot parse: a private question")
		}, "error", "server log"},
		"timeout": {func(llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{}, fmt.Errorf("a private question: %w", context.DeadlineExceeded)
		}, "timeout", "in time"},
	} {
		t.Run(name, func(t *testing.T) {
			models := newScriptedModels()
			models.set("main", say("the private answer"))
			models.set("decision-1", tc.fail)
			rt := scoringRuntime(t, models, "", nil, nil)
			turn(t, rt, "s1", "ana", "a private question")
			eventually(t, "the reason", func() bool { return byStatus(t, rt)[tc.status] == 1 })
			rec := onlyRecord(t, rt)
			raw, _ := json.Marshal(rec)
			if detail, _ := rec.Metadata["detail"].(string); !strings.Contains(detail, tc.detail) {
				t.Fatalf("detail %q does not say %q", detail, tc.detail)
			}
			if strings.Contains(string(raw), "private") || len(rec.Scores) != 0 {
				t.Fatalf("unexpected record: %s", raw)
			}
		})
	}
}

// TestRetryReplacesTheReason checks that a late success replaces the reason, and that a working evaluator is not asked again.
func TestRetryReplacesTheReason(t *testing.T) {
	models := newScriptedModels()
	models.set("main", say("an answer"))
	var asked atomic.Int32
	models.set("decision-1", func(req llm.StreamRequest) (llm.StreamResult, error) {
		if asked.Add(1) == 1 {
			return llm.StreamResult{}, errors.New("not now")
		}
		return say(politeAnswer)(req)
	})
	exporter := &recordingExporter{}
	rt := scoringRuntime(t, models, "", nil, exporter)
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "the export", func() bool { return exporter.count() == 1 })
	rec := onlyRecord(t, rt)
	if rec.Metadata["status"] != "scored" || rec.Scores["polite"] != 1.0 || rec.Metadata["detail"] != nil {
		t.Fatalf("the reason stayed after a success: %+v", rec)
	}
}

// flakyExporter fails once.
type flakyExporter struct {
	recordingExporter
	failed atomic.Bool
}

// Export fails the first time.
func (e *flakyExporter) Export(ctx context.Context, ev evals.ExportEvent) error {
	if e.failed.CompareAndSwap(false, true) {
		return errors.New("the collector is down")
	}
	return e.recordingExporter.Export(ctx, ev)
}

// TestFailedExportKeepsTheScores checks that a broken exporter neither removes scores nor pays for a second verdict.
func TestFailedExportKeepsTheScores(t *testing.T) {
	models := newScriptedModels()
	models.set("main", say("an answer"))
	models.set("decision-1", say(politeAnswer))
	exporter := &flakyExporter{}
	rt := featureRuntime(t, models, map[string]agentir.FeatureSpec{agentir.FeatureEvalsImprovement: {
		Settings: map[string]any{"checks": map[string]any{"polite": "Polite?"}},
		Steps:    map[string]agentir.StepSpec{"select": {Builtin: "sample_runs", With: map[string]any{"rate": 1.0}}},
	}}, func(_ *agentir.Document, opts *BuildOptions) { opts.EvalExporter = exporter })
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "the second export", func() bool { return exporter.count() == 1 })
	if rec := onlyRecord(t, rt); rec.Metadata["status"] != "scored" {
		t.Fatalf("the exporter's failure replaced the scores: %+v", rec)
	}
	if calls := len(models.requests("decision-1")); calls != 1 {
		t.Fatalf("%d evaluator calls for one run", calls)
	}
}

// TestVersionFollowsTheEvaluator checks the version that Harnest derives, and the one that a project sets.
func TestVersionFollowsTheEvaluator(t *testing.T) {
	version := func(settings map[string]any) string {
		models, exporter := newScriptedModels(), &recordingExporter{}
		models.set("main", say("an answer"))
		models.set("decision-1", say(politeAnswer))
		rt := scoringRuntime(t, models, "", settings, exporter)
		turn(t, rt, "s1", "ana", "hello")
		eventually(t, "the export", func() bool { return exporter.count() == 1 })
		versions, _ := onlyRecord(t, rt).Metadata["versions"].(map[string]any)
		out, _ := versions["polite"].(string)
		exported, _ := json.Marshal(exporter.events[0])
		if out == "" || !strings.Contains(string(exported), out) {
			t.Fatalf("version %q is not in the export: %s", out, exported)
		}
		return out
	}
	usual := version(nil)
	if again := version(nil); again != usual {
		t.Fatalf("the version changed without a reason: %s, %s", usual, again)
	}
	if other := version(map[string]any{"checks": map[string]any{"polite": "Was it very polite?"}}); other == usual {
		t.Fatal("a new question kept the old version")
	}
	if own := version(map[string]any{"version": "2026-12"}); own != "2026-12" {
		t.Fatalf("the project's version is %q", own)
	}
}

// TestDecisionServiceTimeoutIsNamed uses a real connection, whose timeout is a different error than a cancelled context.
func TestDecisionServiceTimeoutIsNamed(t *testing.T) {
	release := make(chan struct{})
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); service.Close() })
	client := &http.Client{Timeout: 50 * time.Millisecond}
	_, err := client.Get(service.URL)
	models := newScriptedModels()
	models.set("main", say("an answer"))
	models.set("decision-1", func(llm.StreamRequest) (llm.StreamResult, error) { return llm.StreamResult{}, err })
	rt := scoringRuntime(t, models, "", nil, nil)
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "the timeout", func() bool { return byStatus(t, rt)["timeout"] == 1 })
}
