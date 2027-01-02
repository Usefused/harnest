// Package goruntime tests interactive scheduling and private worker execution through native Loop.
package goruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/work"
	"harnest.dev/harnest/internal/rules"
)

type scheduleModel struct {
	steps []llm.StreamRequest
	// scheduled records for each step whether its run was marked as started by a schedule.
	scheduled []bool
	schedule  string
}

// Stream asks Loop to schedule one worker and one turn, then tries to schedule recursively.
func (m *scheduleModel) Stream(ctx context.Context, req llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	m.steps = append(m.steps, req)
	m.scheduled = append(m.scheduled, contract.IsScheduledRun(ctx))
	// Distinguish the interactive turn from the scheduled invocation.
	switch len(m.steps) {
	case 1:
		return llm.StreamResult{ToolCalls: []llm.ToolCall{
			{ID: "job1", Name: contract.CronToolName, Arguments: map[string]any{"action": "create", "target": "digest", "name": "one", "schedule": m.schedule, "arguments": map[string]any{"subject": "private report"}, "max_runs": 1}},
			{ID: "job2", Name: contract.CronToolName, Arguments: map[string]any{"action": "create", "target": "reminder", "name": "two", "schedule": m.schedule, "prompt": "check the weather", "max_runs": 1}},
		}}, nil
	case 2:
		return llm.StreamResult{Text: "scheduled"}, nil
	case 3:
		return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "again", Name: contract.CronToolName, Arguments: map[string]any{"action": "create", "target": "reminder", "name": "again", "schedule": m.schedule, "prompt": "recurse"}}}}, nil
	default:
		return llm.StreamResult{Text: "scheduled weather answer"}, nil
	}
}

// buildCronFixture installs a restricted target alongside two optionally managed ones.
func buildCronFixture(t *testing.T, managed bool, model *scheduleModel) (*Runtime, chan contract.ToolCallRequest) {
	t.Helper()
	doc := regressionDoc()
	doc.Tasks = map[string]agentir.TaskSpec{"send": {Name: "send", Queue: "reports", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}, InputSchema: map[string]any{"type": "object", "properties": map[string]any{"subject": map[string]any{"type": "string"}}, "required": []string{"subject"}, "additionalProperties": false}}}
	doc.Crons = map[string]agentir.CronSpec{
		"digest":     {Name: "digest", Dynamic: true, AgentManaged: managed, Task: strPtr("send")},
		"reminder":   {Name: "reminder", Dynamic: true, AgentManaged: managed, AgentTurn: true},
		"restricted": {Name: "restricted", Dynamic: true, Runtime: &agentir.ToolRuntimeSpec{Kind: "native_go"}},
	}
	calls := make(chan contract.ToolCallRequest, 8)
	// Keep handler observations independent of global task history.
	handler := funcTool(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
		calls <- call
		return contract.ToolCallResult{Output: "sensitive output"}, nil
	})
	rt, err := BuildFull(context.Background(), doc, t.TempDir(), BuildOptions{LLMClient: model, NativeGoTools: map[string]contract.ToolExecutor{"echo": funcTool(regressionEcho), "send": handler, "restricted": handler}})
	// Fail before testing the model if target registration did not work.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt.Runtime, calls
}

// runCronTick advances a single minute and drains every admitted job before assertions.
func runCronTick(t *testing.T, rt *Runtime, due time.Time, count int) {
	t.Helper()
	scheduler := rt.Work.(*work.Scheduler)
	ids := scheduler.TriggerDueCrons(context.Background(), due)
	// Include the current session for diagnosis when a tool call failed.
	if len(ids) != count {
		rec, _ := rt.Store.GetSession(context.Background(), "session")
		t.Fatalf("got %d jobs, want %d, history: %+v", len(ids), count, rec)
	}
	// Join workers to observe the complete scheduled turn.
	if err := scheduler.Close(); err != nil {
		t.Fatal(err)
	}
	// Neither host listing may disclose private job details.
	if len(scheduler.ListDynamicCrons()) != 0 || len(scheduler.ListTasks(context.Background())) != 0 {
		t.Fatal("private job visible in global work API")
	}
}

// TestLoopManagedCronEndToEnd exercises both job kinds through actual model tool execution.
func TestLoopManagedCronEndToEnd(t *testing.T) {
	ctx := context.Background()
	due := time.Now().UTC().Add(3 * time.Minute)
	model := &scheduleModel{schedule: fmt.Sprintf("%d * * * *", due.Minute())}
	rt, calls := buildCronFixture(t, true, model)
	principal := contract.Principal{UserID: "alice", Credentials: map[string]string{"key": "secret"}, Claims: map[string]any{"admin": true}}
	res, err := rt.Entrypoint.Run(ctx, contract.RunRequest{RunID: "live", SessionID: "session", Principal: principal, Input: "schedule both"}, nil)
	// A fresh session must be able to create jobs on its very first turn.
	if err != nil || res.Text != "scheduled" {
		t.Fatalf("interactive turn: %+v %v", res, err)
	}
	runCronTick(t, rt, due, 2)
	// Exactly one real handler receives the original user and no reusable grants.
	if len(calls) != 1 {
		t.Fatalf("handler calls: %d", len(calls))
	}
	call := <-calls
	if call.Name != "send" || call.SessionID != "session" || call.Principal.UserID != "alice" || len(call.Principal.Claims)+len(call.Principal.Credentials) != 0 {
		t.Fatalf("wrong handler identity: %+v", call)
	}
	// Do not inject unvalidated scheduler metadata into the handler payload.
	if len(call.Input) != 1 || call.Input["subject"] != "private report" {
		t.Fatalf("wrong handler input: %+v", call.Input)
	}
	assertScheduledTurn(t, rt, model, call)
}

// assertScheduledTurn checks the actual conversation, targeting and anti-recursion behavior.
func assertScheduledTurn(t *testing.T, rt *Runtime, model *scheduleModel, call contract.ToolCallRequest) {
	t.Helper()
	ctx := context.Background()
	// Reject short-circuiting of either model step.
	if len(model.steps) != 4 {
		t.Fatalf("model steps: %d", len(model.steps))
	}
	// Only the scheduled turn carries the mark, not the user's turn that created the schedule.
	if !slices.Equal(model.scheduled, []bool{false, false, true, true}) {
		t.Fatalf("scheduled marks: %v", model.scheduled)
	}
	first, _ := json.Marshal(model.steps[0].Tools)
	later, _ := json.Marshal(model.steps[2].Tools)
	// The model may see only explicitly managed declarations on an interactive turn.
	if !strings.Contains(string(first), "manage_cron") || strings.Contains(string(first), "restricted") || strings.Contains(string(later), "manage_cron") {
		t.Fatalf("tool inventory: %s / %s", first, later)
	}
	assertStoredTurn(t, ctx, rt, call)
}

// assertStoredTurn checks the saved answer and that no schedule was added.
func assertStoredTurn(t *testing.T, ctx context.Context, rt *Runtime, call contract.ToolCallRequest) {
	t.Helper()
	rec, err := rt.Store.GetSession(ctx, "session")
	// The future answer belongs in the existing session.
	if err != nil || rec == nil {
		t.Fatalf("session: %v", err)
	}
	raw, _ := json.Marshal(rec.Messages)
	// Only the new answer demonstrates that inference completed.
	if !strings.Contains(string(raw), "scheduled weather answer") {
		t.Fatalf("missing future turn: %s", raw)
	}
	list, err := rt.manageCron(ctx, contract.ToolCallRequest{SessionID: "session", Principal: call.Principal}, map[string]any{"action": "list"}, true)
	// Even a guessed tool call must not create a self-replicating schedule.
	if err != nil || len(list.([]work.DynamicCronState)) != 2 {
		t.Fatalf("unexpected jobs: %+v %v", list, err)
	}
}

// rejectInvalidCronCalls rejects forged identity, schema mismatches and attempts to bypass the builder.
func rejectInvalidCronCalls(t *testing.T, cb *wiredCallbacks, call contract.ToolCallRequest) {
	t.Helper()
	for _, bad := range []map[string]any{
		{"target": "echo"},
		{"target": "send"},
		{"target": "restricted", "user_id": "eve"},
		{"target": "digest", "arguments": map[string]any{"subject": 42}},
		{"target": "reminder", "arguments": map[string]any{}},
		{"target": "restricted", "prompt": "run"},
		{"target": "restricted", "action": "list"},
	} {
		bad["name"] = "invalid"
		bad["schedule"] = "* * * * *"
		// A bad request must never produce an acknowledged job.
		if _, err := cb.CreateCron(context.Background(), call, bad); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	// Check reverse callbacks from a scheduled handler as well as direct Loop calls.
	call.InvocationID = "cron_task_worker"
	if _, err := cb.CreateCron(context.Background(), call, map[string]any{"target": "restricted", "name": "again", "schedule": "* * * * *"}); err == nil {
		t.Fatal("recursive callback allowed")
	}
}

// TestCronBuilderControls verifies the rules, root-only binding and explicit model opt-out.
func TestCronBuilderControls(t *testing.T) {
	doc := regressionDoc()
	doc.Crons = map[string]agentir.CronSpec{"remind": {Name: "remind", Dynamic: true, AgentTurn: true, AgentManaged: true}}
	rt := &Runtime{Document: doc}
	spec := doc.Agents["main"]
	// A child agent must never inherit the root agent's inventory.
	if _, ok := rt.agentBindings("child", spec, nil)[contract.CronToolName]; ok {
		t.Fatal("child got scheduler")
	}
	policy := &agentir.ToolRulesSpec{RequireApproval: []agentir.ToolRule{{Tools: []string{contract.CronToolName}}}}
	doc.Runtime.Rules = &agentir.RulesSpec{Tools: policy}
	rt.Rules = rules.NewEvaluator(doc.Runtime.Rules)
	binding := rt.agentBindings("main", spec, nil)[contract.CronToolName]
	// Opt-in must not bypass a required approval or an active agent principal.
	if binding.Options == nil || binding.Options.Approval == nil {
		t.Fatal("missing approval policy")
	}
	if binding.Authorizer(context.Background(), contract.AgentRuntimePrincipal{Subject: "limited"}) == nil {
		t.Fatal("missing grant accepted")
	}
	policy.Deny = []agentir.ToolRule{{Tools: []string{contract.CronToolName}}}
	if _, ok := rt.agentBindings("main", spec, nil)[contract.CronToolName]; ok {
		t.Fatal("deny rule ignored")
	}
	req := work.CronRequest{Target: "remind", Prompt: "report"}
	// Restored jobs also obey a newly installed deny rule.
	if _, err := rt.checkCronTarget(req, true); err == nil {
		t.Fatal("deny rule ignored by worker")
	}
	policy.Deny = nil
	// Simulate a restored model-owned job after the builder withdrew model access.
	doc.Crons["remind"] = agentir.CronSpec{Name: "remind", Dynamic: true, AgentTurn: true}
	if _, err := rt.checkCronTarget(req, true); err == nil {
		t.Fatal("opted-out model job still eligible")
	}
	if _, err := rt.checkCronTarget(req, false); err != nil {
		t.Fatal("builder-only target unavailable")
	}
}

// assertControlledBindings verifies that a private declaration exposes no public entry point.
func assertControlledBindings(t *testing.T, rt *Runtime) {
	t.Helper()
	bindings := rt.agentBindings("main", rt.Document.Agents["main"], nil)
	// The public task dispatcher must not accept a private inline alias.
	if rt.lookupTaskExecutor("restricted") != nil {
		t.Fatal("private target available to unscoped tasks")
	}
	// Controlled tools must not grant the model a generic scheduling tool.
	if _, ok := bindings[contract.CronToolName]; ok {
		t.Fatal("scheduling advertised without opt-in")
	}
}

// TestDirectTaskWithFixedCron keeps a fixed schedule out of dynamic task resolution.
func TestDirectTaskWithFixedCron(t *testing.T) {
	rt, _ := buildCronFixture(t, false, &scheduleModel{})
	rt.Document.Crons["send"] = agentir.CronSpec{Name: "send", Task: strPtr("send"), Schedule: "0 1 * * *"}
	req := work.CronRequest{Action: "create", Target: "send", Arguments: map[string]any{"subject": "report"}}
	queue, err := rt.prepareCron(&req, contract.ToolCallRequest{}, false)
	// The task must retain its queue and type even when a fixed schedule shares its ID.
	if err != nil || queue != "reports" || !req.DirectTask {
		t.Fatalf("task hidden by a fixed schedule: %q %+v %v", queue, req, err)
	}
}

// TestCronTargetBoundary prevents a model from guessing a task ID or a worker-local callback handle.
func TestCronTargetBoundary(t *testing.T) {
	rt, _ := buildCronFixture(t, true, &scheduleModel{})
	ctx := context.Background()
	call := contract.ToolCallRequest{SessionID: "one", Principal: contract.Principal{UserID: "alice"}}
	// Seed the owner directly so failures must come from target resolution.
	if err := rt.Store.PutSession(ctx, &contract.SessionRecord{ID: "one", UserID: "alice"}); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"action": "create", "target": "send", "arguments": map[string]any{"subject": "subject"}, "schedule": "0 9 * * *", "name": "job"}
	// A named task alone grants access only through application code.
	if _, err := rt.manageCron(ctx, call, args, true); err == nil {
		t.Fatal("model bypassed alias opt-in")
	}
	out, err := rt.manageCron(ctx, call, args, false)
	if err != nil || out.(work.DynamicCronState).Queue != "reports" {
		t.Fatalf("task defaults: %v %v", out, err)
	}
	delete(args, "target")
	args["callback_id"] = strings.Repeat("a", 32)
	args["name"] = "inline"
	// An exec worker cannot accept an ephemeral job that will be lost immediately.
	if _, err := rt.manageCron(ctx, call, args, false); err == nil {
		t.Fatal("accepted callback without a worker")
	}
	call.CronWorker = regressionEcho
	if _, err := rt.manageCron(ctx, call, args, true); err == nil {
		t.Fatal("model gained a callback handle")
	}
	// Named task jobs may not be redirected to a replacement cron alias.
	rt.Document.Crons["send"] = agentir.CronSpec{Name: "send", Dynamic: true, Task: strPtr("send")}
	if _, err := rt.checkCronTarget(work.CronRequest{Target: "send", DirectTask: true}, false); err == nil {
		t.Fatal("task changed to a cron alias")
	}
}

// TestBoundTaskAccess forbids argument replacement, recursive runs, model access and volatile durability.
func TestBoundTaskAccess(t *testing.T) {
	rt, calls := buildCronFixture(t, false, &scheduleModel{})
	ctx := context.Background()
	cb := wiredCallbacks{rt: &rt}
	call := contract.ToolCallRequest{SessionID: "s", Principal: contract.Principal{UserID: "alice"}}
	// Seed the host session for a custom application tool.
	if err := rt.Store.PutSession(ctx, &contract.SessionRecord{ID: "s", UserID: "alice"}); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"name": "report", "target": "send", "arguments": map[string]any{"subject": "private"}, "durable": true}
	// Volatile sessions cannot honor a durable task request.
	if _, err := cb.CreateTask(ctx, call, args); err == nil {
		t.Fatal("silently downgraded durable binding")
	}
	args["durable"] = false
	result, err := cb.CreateTask(ctx, call, args)
	// A task only runs when explicitly invoked or its schedule fires.
	if err != nil || len(calls) != 0 {
		t.Fatalf("unexpected dispatch: %v", err)
	}
	id := result.(work.TaskHandle).ID
	schedule := map[string]any{"action": "create", "task_id": id, "name": "test", "schedule": "0 9 * * *"}
	// Model opt-in cannot confer access to a custom tool's private handles.
	if _, err := rt.manageCron(ctx, call, schedule, true); err == nil {
		t.Fatal("model scheduled a handle")
	}
	schedule["arguments"] = map[string]any{}
	// Reject conflicting inputs even when the replacement is an empty object.
	if _, err := cb.CreateCron(ctx, call, schedule); err == nil {
		t.Fatal("overwrote bound arguments")
	}
	call.InvocationID = "cron_task_run"
	// Nested background invocations cannot exhaust the worker pool.
	if _, err := cb.RunTask(ctx, call, id); err == nil {
		t.Fatal("recursive manual task")
	}
}

// TestControlledCronAuthorization verifies private opt-in, strict inputs and session invalidation.
func TestControlledCronAuthorization(t *testing.T) {
	ctx := context.Background()
	rt, calls := buildCronFixture(t, false, &scheduleModel{})
	assertControlledBindings(t, rt)
	call := contract.ToolCallRequest{SessionID: "session", Principal: contract.Principal{UserID: "alice"}}
	// Simulate the initial interactive session that owns a custom callback.
	if err := rt.Store.PutSession(ctx, &contract.SessionRecord{ID: call.SessionID, UserID: "alice"}); err != nil {
		t.Fatal(err)
	}
	cb := wiredCallbacks{rt: &rt}
	args := map[string]any{"name": "allowed", "target": "restricted", "schedule": "* * * * *", "max_runs": 1}
	rejectInvalidCronCalls(t, &cb, call)
	// A generic model call cannot use even a known private target ID.
	if _, err := rt.manageCron(ctx, call, map[string]any{"action": "create", "name": "bad", "target": "restricted", "schedule": "* * * * *"}, true); err == nil {
		t.Fatal("private target allowed")
	}
	// A trusted custom tool can schedule it independently.
	if _, err := cb.CreateCron(ctx, call, args); err != nil {
		t.Fatal(err)
	}
	call.Principal.UserID = "eve"
	// Reusing a session ID must never transfer authority.
	if _, err := cb.CreateCron(ctx, call, args); err == nil {
		t.Fatal("foreign owner allowed")
	}
	// Reject late callbacks after the session was deleted.
	if err := rt.Store.DeleteSession(ctx, "session"); err != nil {
		t.Fatal(err)
	}
	call.Principal.UserID = "alice"
	if _, err := cb.CreateCron(ctx, call, args); err == nil {
		t.Fatal("late callback recreated a deleted owner")
	}
	// Recreating an ID for the same user must also invalidate old jobs.
	if err := rt.Store.PutSession(ctx, &contract.SessionRecord{ID: "session", UserID: "alice"}); err != nil {
		t.Fatal(err)
	}
	runCronTick(t, rt, time.Now().UTC().Add(3*time.Minute), 1)
	if len(calls) != 0 {
		t.Fatal("retired job executed")
	}
}
