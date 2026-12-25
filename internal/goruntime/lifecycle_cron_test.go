// Runs the lifecycle features on turns that the real scheduler starts.
package goruntime

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/work"
)

// scheduleOnce schedules a future prompt in its first step and answers with text after that.
func scheduleOnce(schedule string) func(llm.StreamRequest) (llm.StreamResult, error) {
	return func(req llm.StreamRequest) (llm.StreamResult, error) {
		asked := req.Messages[len(req.Messages)-1]
		if asked.Role != "user" || !strings.Contains(prompt(req), "remind me") || strings.Contains(prompt(req), "check the weather") {
			return llm.StreamResult{Text: "done"}, nil
		}
		return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "job", Name: contract.CronToolName, Arguments: map[string]any{
			"action": "create", "target": "reminder", "name": "weather", "schedule": schedule, "prompt": "check the weather", "max_runs": 1,
		}}}}, nil
	}
}

// TestScheduledTurnIsScoredButNotRemembered lets a user schedule a turn and waits until the scheduler has run it.
func TestScheduledTurnIsScoredButNotRemembered(t *testing.T) {
	due := time.Now().UTC().Add(3 * time.Minute)
	models, exporter := newScriptedModels(), &recordingExporter{}
	models.set("main", scheduleOnce(fmt.Sprintf("%d * * * *", due.Minute())))
	models.set("decision-1", say(politeAnswer))
	models.set("small-1", say(`{"fields": {"decisions": ["wants reminders"]}, "summary": "s"}`))
	declared := everyTurn()
	declared[agentir.FeatureEvalsImprovement] = agentir.FeatureSpec{
		Settings: map[string]any{"checks": map[string]any{"polite": "Polite?"}},
		Steps:    map[string]agentir.StepSpec{"select": {Builtin: "sample_runs", With: map[string]any{"rate": 1.0}}},
	}
	rt := featureRuntime(t, models, declared, func(doc *agentir.Document, opts *BuildOptions) {
		doc.Crons = map[string]agentir.CronSpec{"reminder": {Name: "reminder", Dynamic: true, AgentManaged: true, AgentTurn: true}}
		opts.EvalExporter = exporter
	})
	turn(t, rt, "s1", "ana", "remind me")
	eventually(t, "the user's score", func() bool { return exporter.count() == 1 && settled(rt) })
	extracted := len(models.requests("small-1"))

	if ids := rt.Work.(*work.Scheduler).TriggerDueCrons(context.Background(), due); len(ids) != 1 {
		t.Fatalf("%d jobs were due, want 1", len(ids))
	}
	eventually(t, "the scheduled score", func() bool { return exporter.count() == 2 && settled(rt) })
	assertOneScheduledScore(t, rt)
	if got := len(models.requests("small-1")); got != extracted {
		t.Errorf("memory read the scheduled prompt: %d extractions, then %d", extracted, got)
	}
}

// assertOneScheduledScore expects the scores of the user's turn and of the scheduled one, both for the same person.
func assertOneScheduledScore(t *testing.T, rt *Runtime) {
	t.Helper()
	records, err := rt.Evals.List(context.Background(), 10)
	if err != nil || len(records) != 2 {
		t.Fatalf("records: %+v %v", records, err)
	}
	marked := 0
	for _, rec := range records {
		if rec.SessionID != "s1" || rec.UserID != "ana" || rec.Metadata["status"] != "scored" {
			t.Errorf("unexpected record: %+v", rec)
		}
		if rec.Metadata["scheduled"] == true {
			marked++
		}
	}
	if marked != 1 {
		t.Errorf("%d of the scores are marked as scheduled, want 1", marked)
	}
}
