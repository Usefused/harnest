// Tests the built-in steps and the worker with scripted models and in-memory runs.
package improvement

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
)

// scriptedModel answers every request with the same text.
type scriptedModel struct {
	reply string
	err   error
	calls atomic.Int32
}

// Stream returns the scripted reply.
func (m *scriptedModel) Stream(context.Context, llm.StreamRequest, contract.EmitFunc) (llm.StreamResult, error) {
	m.calls.Add(1)
	return llm.StreamResult{Text: m.reply}, m.err
}

// finishedRun builds a run that used the tools one after another.
func finishedRun(tools ...string) FinishedRun {
	run := FinishedRun{RunID: "r", SessionID: "s", Status: "done", Request: "Refund order A1"}
	for i, tool := range tools {
		run.ToolCalls = append(run.ToolCalls, ToolCall{Step: i + 1, Name: tool, OK: true})
	}
	return run
}

// text builds a message with one text part.
func text(role, run, body string) contract.Message {
	return contract.Message{Role: role, RunID: run, Content: []contract.ContentPart{{Type: "text", Text: body}}}
}

// calls builds an assistant message that asks for tools in parallel.
func calls(run string, names ...string) contract.Message {
	msg := contract.Message{Role: "assistant", RunID: run}
	for _, name := range names {
		msg.Content = append(msg.Content, contract.ContentPart{Type: "tool_call", Data: map[string]any{
			"id": run + name, "name": name, "arguments": map[string]any{"id": "A1"},
		}})
	}
	return msg
}

// result builds the tool message that answers a call.
func result(run, name string, failed bool) contract.Message {
	msg := text("tool", run, name+" result")
	msg.ToolCallID, msg.Failed = run+name, failed
	return msg
}

// TestRunFromMessages finds one run between others and keeps parallel calls together.
func TestRunFromMessages(t *testing.T) {
	messages := []contract.Message{
		text("user", "r1", "first"), text("assistant", "r1", "ok"),
		text("user", "r2", "second"), calls("r2", "find", "check"), result("r2", "check", true), result("r2", "find", false),
		calls("r2", "refund"), text("assistant", "r2", "done"),
		text("user", "r3", "third"),
	}
	run := RunFromMessages(messages, "r2")
	if run == nil || run.Request != "second" || run.Answer != "done" || len(run.ToolCalls) != 3 {
		t.Fatalf("unexpected run: %+v", run)
	}
	if run.ToolCalls[0].Step != run.ToolCalls[1].Step || run.ToolCalls[2].Step == run.ToolCalls[1].Step {
		t.Errorf("parallel calls must share a step: %+v", run.ToolCalls)
	}
	if ok := []bool{run.ToolCalls[0].OK, run.ToolCalls[1].OK, run.ToolCalls[2].OK}; !reflect.DeepEqual(ok, []bool{true, false, false}) {
		t.Errorf("a failed call and a call without a result must not count as successful: %+v", run.ToolCalls)
	}
	if RunFromMessages(messages, "gone") != nil {
		t.Error("an unknown run must return nothing")
	}
}

// TestRunFromMessagesAfterResume keeps the request when an approval resumes a run.
func TestRunFromMessagesAfterResume(t *testing.T) {
	// An approval can resume a run under a new id. The request still belongs to it.
	resumed := RunFromMessages([]contract.Message{text("user", "a", "pay"), calls("a", "pay"), result("a", "pay", false), text("assistant", "b", "paid")}, "b")
	if resumed == nil || resumed.Request != "pay" || len(resumed.ToolCalls) != 1 {
		t.Errorf("unexpected resumed run: %+v", resumed)
	}
}

// TestCaptureWorkflow covers each reason a run does not count.
func TestCaptureWorkflow(t *testing.T) {
	failed := finishedRun("find", "refund")
	failed.ToolCalls[1].OK = false
	unsuccessful := finishedRun("find", "refund")
	unsuccessful.Outcome = OutcomeFailed
	for name, run := range map[string]FinishedRun{
		"one tool":            finishedRun("find"),
		"only reads a skill":  finishedRun("load_skill", "find"),
		"a tool failed":       failed,
		"marked unsuccessful": unsuccessful,
	} {
		if flow := captureWorkflow(run); flow != nil {
			t.Errorf("%s: expected nothing, got %+v", name, flow)
		}
	}
	flow := captureWorkflow(finishedRun("load_skill", "find", "refund"))
	if flow == nil || !reflect.DeepEqual(flow.Steps, [][]string{{"find"}, {"refund"}}) {
		t.Errorf("unexpected workflow: %+v", flow)
	}
}

// decideInput places the same workflow next to a known group.
func decideInput(count int, status string) DecideInput {
	steps := [][]string{{"find"}, {"refund"}}
	return DecideInput{Workflow: Workflow{Steps: steps}, Groups: []skills.WorkflowGroup{{Name: "refunds", Steps: steps, Count: count, Status: status}}}
}

// TestDecideSkillAsksOnlyWhenNeeded keeps identical workflows from costing a model call each time.
func TestDecideSkillAsksOnlyWhenNeeded(t *testing.T) {
	for _, tc := range []struct {
		count  int
		status string
		asked  bool
	}{
		{2, skills.GroupOpen, false},
		{4, skills.GroupOpen, true},
		{5, skills.GroupOpen, false},
		{9, skills.GroupOpen, true},
		{4, skills.GroupRejected, false},
	} {
		model := &scriptedModel{reply: `{"group":"something else","create":true}`}
		got, err := decideSkill(context.Background(), &Model{Client: model}, decideInput(tc.count, tc.status), 5)
		if err != nil || got.Group != "refunds" || got.Create != tc.asked || (model.calls.Load() == 1) != tc.asked {
			t.Errorf("%d runs, %s: %+v asked=%d err=%v", tc.count, tc.status, got, model.calls.Load(), err)
		}
	}
	other := decideInput(1, skills.GroupOpen)
	other.Workflow.Steps = [][]string{{"search"}, {"write"}}
	got, err := decideSkill(context.Background(), &Model{Client: &scriptedModel{reply: `{"group":"Weekly Report!","create":true}`}}, other, 5)
	if err != nil || got.Group != "weekly-report" || got.Create {
		t.Errorf("a new group needs a clean name and more runs: %+v %v", got, err)
	}
}

// TestSameToolSequence counts identical sequences without a model.
func TestSameToolSequence(t *testing.T) {
	if got := sameToolSequence(decideInput(3, skills.GroupOpen), 5); got.Create || got.Group != "refunds" {
		t.Errorf("four runs are not five: %+v", got)
	}
	if got := sameToolSequence(decideInput(4, skills.GroupOpen), 5); !got.Create {
		t.Errorf("the fifth run must create: %+v", got)
	}
	if a, b := sequenceName([][]string{{"a", "b"}}), sequenceName([][]string{{"a"}, {"b"}}); a == b {
		t.Errorf("parallel and ordered calls must not share the group %q", a)
	}
}

// TestDraftLeavesOutOutputs keeps tool results, which often hold customer data, away from the model.
func TestDraftLeavesOutOutputs(t *testing.T) {
	run := finishedRun("find", "refund")
	run.UserID, run.ToolCalls[0].Output = "user-7", "card 4242"
	run.Request = strings.Repeat("é", maxTextChars+10)
	data := trimForDraft(DraftInput{Runs: []FinishedRun{run}})
	sent := data["runs"].([]map[string]any)[0]
	if len([]rune(sent["request"].(string))) != maxTextChars {
		t.Error("long requests must be shortened")
	}
	if _, ok := sent["user_id"]; ok || strings.Contains(strings.ToLower(clipJSON(t, data)), "4242") {
		t.Errorf("the draft request holds more than it needs: %v", sent)
	}
}

// clipJSON renders data the way the model receives it.
func clipJSON(t *testing.T, data any) string {
	t.Helper()
	var out map[string]any
	if err := convert(data, &out); err != nil {
		t.Fatal(err)
	}
	return strings.Join(strings.Fields(strings.TrimSpace(toString(out))), " ")
}

// toString prints nested values.
func toString(value any) string {
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("", "v", value)
	return buf.String()
}

// workerFixture is a worker with two finished runs of the same workflow.
type workerFixture struct {
	*Worker
	review *skills.SkillReview
	small  *scriptedModel
	log    *bytes.Buffer
}

// newWorker starts a worker whose steps can be replaced by a unit.
func newWorker(t *testing.T, steps map[string]agentir.StepSpec, unit UnitRunner) workerFixture {
	t.Helper()
	small := &scriptedModel{reply: `{"name":"refund","description":"d","instructions":"i"}`}
	review := skills.NewLearningStore(skills.LearningOptions{Approval: agentir.ApprovalPerson}).Review()
	log := &bytes.Buffer{}
	if steps == nil {
		steps = map[string]agentir.StepSpec{}
	}
	if _, set := steps[agentir.StepDecide]; !set {
		steps[agentir.StepDecide] = agentir.StepSpec{Builtin: agentir.BuiltinSameToolSequence, With: map[string]any{"runs": 2}}
	}
	return workerFixture{review: review, small: small, log: log, Worker: Start(Config{
		Agent:  "agent",
		Spec:   agentir.FeatureSpec{Steps: steps},
		Models: map[string]*Model{agentir.ModelRoleSmall: {Client: small}},
		Review: review,
		Skills: func(context.Context) []ExistingSkill { return nil },
		LoadRun: func(_ context.Context, ref skills.WorkflowRun) (*FinishedRun, error) {
			run := finishedRun("find", "refund")
			run.RunID = ref.RunID
			return &run, nil
		},
		RunUnit: unit,
		Logger:  slog.New(slog.NewTextHandler(log, nil)),
	})}
}

// finish waits for the queue and returns the stored proposals.
func (f workerFixture) finish(t *testing.T) []skills.SkillCandidate {
	t.Helper()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	items, err := f.review.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return items
}

// TestOutcomeDecidesWhetherARunCounts covers what tools report, including tools of a subagent.
func TestOutcomeDecidesWhetherARunCounts(t *testing.T) {
	f := newWorker(t, nil, nil)
	f.RecordOutcome("r1", false)
	f.RecordOutcome("r1", true)
	f.RecordOutcome("r2_call-9", false)
	f.RecordOutcome("r3", true)
	for _, id := range []string{"r1", "r2", "r3"} {
		f.Submit(skills.WorkflowRun{RunID: id, SessionID: "s"})
	}
	if items := f.finish(t); len(items) != 0 {
		t.Errorf("two of the three runs were marked unsuccessful, so nothing repeats: %+v", items)
	}
	if groups, _ := f.review.Groups(context.Background()); len(groups) != 1 || groups[0].Count != 1 {
		t.Errorf("only r3 counts: %+v", groups)
	}
}

// TestRequestedSkillSkipsTheCount drafts at once, and again when a later run asks for a new version.
func TestRequestedSkillSkipsTheCount(t *testing.T) {
	f := newWorker(t, nil, nil)
	for _, id := range []string{"r1", "r2"} {
		if !f.RequestSkill(id, "refunds", "asked by the tool") {
			t.Fatal("the request was refused")
		}
		f.Submit(skills.WorkflowRun{RunID: id, SessionID: "s"})
	}
	items := f.finish(t)
	if len(items) != 2 || !items[0].Nominated {
		t.Errorf("expected one draft for each request: %+v", items)
	}
}

// TestFailedStepIsLoggedAndRetried keeps the group open, so the next run tries the proposal again.
func TestFailedStepIsLoggedAndRetried(t *testing.T) {
	var ids []string
	f := newWorker(t, map[string]agentir.StepSpec{agentir.StepOnProposal: {Unit: "save"}}, func(_ context.Context, _ string, _ skills.WorkflowRun, input map[string]any) (any, error) {
		ids = append(ids, input["id"].(string))
		if len(ids) == 1 {
			return nil, errors.New("the CRM is down")
		}
		return nil, nil
	})
	for _, id := range []string{"r1", "r2", "r3", "r4"} {
		f.Submit(skills.WorkflowRun{RunID: id, SessionID: "s"})
	}
	f.finish(t)
	if len(ids) != 2 || ids[0] != ids[1] {
		t.Errorf("expected one retry with the same id: %v", ids)
	}
	if !strings.Contains(f.log.String(), "the CRM is down") {
		t.Errorf("the failure was not logged: %s", f.log)
	}
}

// TestIdleWithoutModels names what is missing and does nothing else.
func TestIdleWithoutModels(t *testing.T) {
	f := newWorker(t, map[string]agentir.StepSpec{agentir.StepDecide: {Builtin: agentir.BuiltinDecideSkill}}, nil)
	if got := f.MissingRoles(); !reflect.DeepEqual(got, []string{agentir.ModelRoleDecision}) {
		t.Errorf("missing roles: %v", got)
	}
	if f.RequestSkill("r1", "refunds", "") {
		t.Error("an idle feature must refuse a request")
	}
	f.Submit(skills.WorkflowRun{RunID: "r1", SessionID: "s"})
	if f.finish(t); f.small.calls.Load() != 0 {
		t.Error("an idle feature must not call a model")
	}
}

// TestCloseStopsAStuckStep keeps shutdown short when a step never returns.
func TestCloseStopsAStuckStep(t *testing.T) {
	defer func(limit time.Duration) { drainTimeout = limit }(drainTimeout)
	drainTimeout = 50 * time.Millisecond
	f := newWorker(t, map[string]agentir.StepSpec{agentir.StepCapture: {Unit: "stuck"}}, func(ctx context.Context, _ string, _ skills.WorkflowRun, _ map[string]any) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	f.Submit(skills.WorkflowRun{RunID: "r1", SessionID: "s"})
	start := time.Now()
	_ = f.Close()
	if took := time.Since(start); took > drainTimeout+5*time.Second {
		t.Errorf("shutdown took %s", took)
	}
}
