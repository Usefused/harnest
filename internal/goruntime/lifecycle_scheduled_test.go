// Checks that a schedule's own repetition is never mistaken for a workflow that users need.
package goruntime

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
	"harnest.dev/harnest/internal/goruntime/store"
)

// TestScheduledRunsTeachNoSkills repeats a workflow on a schedule, then lets a user repeat the same one.
func TestScheduledRunsTeachNoSkills(t *testing.T) {
	models := newScriptedModels()
	rt := scopeRuntime(t, models, agentir.ScopeAgent, filepath.Join(t.TempDir(), "team.db"))
	workflow := planText(planned{"find", nil}, planned{"find", nil})
	run := func(ctx context.Context, id string) {
		t.Helper()
		res, err := rt.Entrypoint.Run(ctx, contract.RunRequest{RunID: id, SessionID: "s-" + id, Input: workflow, Principal: contract.Principal{UserID: "ana"}}, nil)
		if err != nil || res.Status != contract.StatusDone {
			t.Fatalf("run %s: %+v %v", id, res, err)
		}
		eventually(t, "the skills job", func() bool { return settled(rt) })
	}
	scheduled := contract.WithScheduledRun(context.Background())
	for i := range 3 {
		run(scheduled, fmt.Sprintf("scheduled-%d", i))
	}
	run(context.Background(), "asked-0")
	groups, err := rt.SkillReview().Groups(context.Background())
	if err != nil || len(groups) != 1 || len(models.requests("small-1")) != 0 {
		t.Fatalf("only the user's run should count: %+v, %d drafts, %v", groups, len(models.requests("small-1")), err)
	}
	// The second request of a user is the second run in total, so it reaches the threshold.
	run(context.Background(), "asked-1")
	if got := len(models.requests("small-1")); got != 1 {
		t.Errorf("a user's repeated workflow led to %d drafts, want 1", got)
	}
}

// TestScheduledRunsCannotProposeSkills keeps a tool from promising a skill that nobody will write.
func TestScheduledRunsCannotProposeSkills(t *testing.T) {
	rt := scopeRuntime(t, newScriptedModels(), agentir.ScopeAgent, filepath.Join(t.TempDir(), "team.db"))
	ctx := contract.WithActiveRunTracker(contract.WithScheduledRun(context.Background()), &contract.ActiveRunTracker{InvocationID: "r"})
	answer, kind, _ := hostops.Dispatch(ctx, rt.Callbacks, contract.ToolCallRequest{}, nil, "skill.propose", map[string]any{"name": "x"})
	if kind != "" || fmt.Sprint(answer) != "map[proposed:false]" {
		t.Errorf("propose during a scheduled run: %v %s", answer, kind)
	}
}

// scheduledTurn runs a prompt the way the scheduler does.
func scheduledTurn(t *testing.T, rt *Runtime, id, session, text string) {
	t.Helper()
	res, err := rt.Entrypoint.Run(contract.WithScheduledRun(context.Background()), contract.RunRequest{
		RunID: id, SessionID: session, Input: text, Principal: contract.Principal{UserID: "ana"},
	}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("scheduled run %s: %+v %v", id, res, err)
	}
	eventually(t, "background work", func() bool { return settled(rt) })
}

// TestMemoryIgnoresScheduledPrompts keeps a schedule from filling memory, while its runs still know the user.
func TestMemoryIgnoresScheduledPrompts(t *testing.T) {
	models := newScriptedModels()
	models.set("small-1", say(`{"fields": {"decisions": ["likes short reports"]}, "summary": "s"}`))
	rt := featureRuntime(t, models, everyTurn(), nil)
	for i := range 5 {
		scheduledTurn(t, rt, fmt.Sprintf("tick-%d", i), "s1", fmt.Sprintf("send report %d", i))
	}
	if got := len(models.requests("small-1")); got != 0 {
		t.Fatalf("a schedule alone led to %d extractions", got)
	}
	// Two messages per run: everything before the newest run is passed over, which waits for the user's reply.
	if got := position(rt, "s1"); got != 8 {
		t.Errorf("position %d, want 8", got)
	}
	turn(t, rt, "s1", "ana", "keep them short")
	eventually(t, "the user's turn in memory", func() bool { return position(rt, "s1") == 12 })
	read := prompt(models.requests("small-1")[0])
	for text, want := range map[string]bool{
		"send report": false, `"role":"schedule"`: true, `"role":"user","text":"keep them short"`: true,
	} {
		if strings.Contains(read, text) != want {
			t.Errorf("%q in what memory read: want %v\n%s", text, want, read)
		}
	}
	scheduledTurn(t, rt, "later", "s2", "send report 6")
	sent := models.requests("main")
	if !strings.Contains(prompt(sent[len(sent)-1]), "likes short reports") {
		t.Error("a scheduled run must still read what is known about the user")
	}
}

// TestSchedulesDoNotKeepAConversationBusy lets memory notice that the user went quiet while a schedule goes on.
func TestSchedulesDoNotKeepAConversationBusy(t *testing.T) {
	kv := store.NewMemoryKVStore()
	models := newScriptedModels()
	declared := map[string]agentir.FeatureSpec{agentir.FeatureMemory: {
		Settings: map[string]any{"capture": map[string]any{"decisions": "Choices"}, "idleMinutes": 60.0},
		Steps:    map[string]agentir.StepSpec{"save": {Unit: "memory_save"}},
	}}
	rt := featureRuntime(t, models, declared, func(_ *agentir.Document, opts *BuildOptions) { opts.MemoryStore = kv })
	scheduledTurn(t, rt, "tick", "only-schedule", "send report")
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "the user's timer", func() bool {
		saved, _ := kv.Search(context.Background(), idleScope, "", 0)
		_, waiting := saved["s1"]
		return waiting && len(saved) == 1
	})
}

// TestEvalsLabelScheduledRuns scores both kinds of run and checks that a project can tell them apart everywhere.
func TestEvalsLabelScheduledRuns(t *testing.T) {
	models := newScriptedModels()
	models.set("decision-1", say(politeAnswer))
	exporter := &recordingExporter{}
	rt := scoringRuntime(t, models, "", nil, exporter)
	scheduledTurn(t, rt, "tick", "s1", "send the report")
	turn(t, rt, "s2", "ana", "hello")
	eventually(t, "both scores", func() bool { return exporter.count() == 2 })
	records, err := rt.Evals.List(context.Background(), 10)
	if err != nil || len(records) != 2 {
		t.Fatalf("records: %+v %v", records, err)
	}
	for _, rec := range records {
		if want := rec.ResponseID == "tick"; rec.Metadata["scheduled"] != want {
			t.Errorf("%s stored as scheduled=%v", rec.ResponseID, rec.Metadata["scheduled"])
		}
	}
	for _, ev := range exporter.events {
		if want := ev.Payload["response_id"] == "tick"; ev.Payload["scheduled"] != want {
			t.Errorf("%v exported as scheduled=%v", ev.Payload["response_id"], ev.Payload["scheduled"])
		}
	}
	asked := models.requests("decision-1")
	if first, second := prompt(asked[0]), prompt(asked[1]); !strings.Contains(first, "A schedule started this run") || strings.Contains(second, "A schedule started this run") {
		t.Errorf("the judge was told the wrong thing:\n%s\n%s", first, second)
	}
}

// TestSelectCanSkipScheduledRuns gives a project's own step what it needs to leave them out.
func TestSelectCanSkipScheduledRuns(t *testing.T) {
	models := newScriptedModels()
	models.set("decision-1", say(politeAnswer))
	pick := stepUnit(func(call contract.ToolCallRequest) (any, error) { return call.Input["scheduled"] == false, nil })
	declared := map[string]agentir.FeatureSpec{agentir.FeatureEvalsImprovement: {Steps: map[string]agentir.StepSpec{"select": {Unit: "pick"}}}}
	rt := featureRuntime(t, models, declared, withUnit("pick", pick))
	scheduledTurn(t, rt, "tick", "s1", "send the report")
	if got := len(models.requests("decision-1")); got != 0 {
		t.Fatalf("a skipped run was judged %d times", got)
	}
	turn(t, rt, "s2", "ana", "hello")
	eventually(t, "the user's run", func() bool { return len(models.requests("decision-1")) == 1 })
}

// TestCallersCannotMarkMessages keeps a caller from hiding its own words by sending the mark.
func TestCallersCannotMarkMessages(t *testing.T) {
	models := newScriptedModels()
	rt := featureRuntime(t, models, everyTurn(), nil)
	mine := contract.Message{Role: "user", Scheduled: true, Content: []contract.ContentPart{{Type: "text", Text: "mine"}}}
	if _, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r", SessionID: "s1", Messages: []contract.Message{mine}, Input: "hello", Principal: contract.Principal{UserID: "ana"}}, nil); err != nil {
		t.Fatal(err)
	}
	rec, err := rt.Store.GetSession(context.Background(), "s1")
	if err != nil || rec == nil || len(rec.Messages) != 3 || rec.Messages[0].Scheduled {
		t.Errorf("the caller's mark was kept: %+v %v", rec, err)
	}
}
