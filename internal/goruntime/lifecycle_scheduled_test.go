// Checks that a schedule's own repetition is never mistaken for a workflow that users need.
package goruntime

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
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
