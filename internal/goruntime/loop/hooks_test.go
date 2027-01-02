// Package loop tests hooks, telemetry spans, permissions, input schema, mid-call resume, effects, and history:"turn".
package loop

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
)

// recordingHooks captures lifecycle hook phases and injects configured overrides/drops.
type recordingHooks struct {
	mu     sync.Mutex
	phases []string
}

// RunPhase records the phase and applies test overrides for before_model and on_event.
func (h *recordingHooks) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	h.mu.Lock()
	h.phases = append(h.phases, req.Phase)
	h.mu.Unlock()
	if req.Phase == "before_model" {
		return contract.HookResponse{ModelOverride: "override-m", AllowedTools: []string{"ping"}}, nil
	}
	if req.Phase == "on_event" && req.Payload["type"] == "reasoning.delta" {
		return contract.HookResponse{DropEvent: true}, nil
	}
	return contract.HookResponse{}, nil
}

// recordingTelemetry captures tracing span names and attribute keys.
type recordingTelemetry struct {
	mu    sync.Mutex
	spans []recordedSpan
}

type recordedSpan struct {
	name  string
	attrs map[string]any
}

// StartSpan appends a recorded span and returns a lightweight TelemetrySpan handle.
func (r *recordingTelemetry) StartSpan(ctx context.Context, name string, attrs map[string]any) (context.Context, contract.TelemetrySpan) {
	cp := cloneMap(attrs)
	r.mu.Lock()
	idx := len(r.spans)
	r.spans = append(r.spans, recordedSpan{name: name, attrs: cp})
	r.mu.Unlock()
	return ctx, &testSpan{rec: r, idx: idx}
}

// RecordAudit is a no-op for unit tests.
func (r *recordingTelemetry) RecordAudit(contract.AuditEvent) {}

type testSpan struct {
	rec *recordingTelemetry
	idx int
}

// SetAttribute updates the recorded span attributes under lock.
func (s *testSpan) SetAttribute(k string, v any) {
	s.rec.mu.Lock()
	s.rec.spans[s.idx].attrs[k] = v
	s.rec.mu.Unlock()
}

// RecordError marks an error flag on the recorded span.
func (s *testSpan) RecordError(error) { s.SetAttribute("error", true) }

// End satisfies TelemetrySpan.
func (s *testSpan) End() {}

// effectCallbacks records DeferTask and EmitUI calls while leaving other methods unimplemented.
type effectCallbacks struct {
	contract.UnimplementedCallbacks
	tasks []contract.DeferTaskEffect
	ui    []map[string]any
}

func (e *effectCallbacks) CallTool(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}
func (e *effectCallbacks) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{}, ErrSuspendPending
}
func (e *effectCallbacks) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, ErrSuspendPending
}
func (e *effectCallbacks) GetState(context.Context, string) (map[string]any, error) {
	return nil, nil
}
func (e *effectCallbacks) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}
func (e *effectCallbacks) PutJournal(context.Context, string, string, any) error { return nil }
func (e *effectCallbacks) DeferTask(_ context.Context, ef contract.DeferTaskEffect) (string, error) {
	e.tasks = append(e.tasks, ef)
	return "task_1", nil
}
func (e *effectCallbacks) EmitUI(_ context.Context, ev map[string]any) error {
	e.ui = append(e.ui, ev)
	return nil
}

// resumableTool implements contract.ResumableToolExecutor for mid-call suspension tests.
type resumableTool struct {
	resumedState map[string]any
	approved     bool
}

// Execute suspends mid-call with custom tool state.
func (r *resumableTool) Execute(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{
		Suspend: &contract.SuspendInfo{
			Reason:         "approval",
			ContinuationID: "mid_1",
			Message:        "Need manager sign-off",
			State:          map[string]any{"cursor": 42},
		},
	}, nil
}

// Resume records resumed state and returns final output with effects.
func (r *resumableTool) Resume(_ context.Context, _ contract.ToolCallRequest, approved bool, _ string, state map[string]any) (contract.ToolCallResult, error) {
	r.approved = approved
	r.resumedState = state
	return contract.ToolCallResult{
		Output: "resumed-ok",
		Effects: &contract.ToolEffects{
			DeferTasks: []contract.DeferTaskEffect{{Task: "notify"}},
			UIEvents:   []map[string]any{{"kind": "toast", "msg": "done"}},
		},
	}, nil
}

// TestHooksTelemetryPermissionsAndInputSchema verifies lifecycle hooks, event dropping, telemetry privacy, permissions, and input schema.
func TestHooksTelemetryPermissionsAndInputSchema(t *testing.T) {
	hooks := &recordingHooks{}
	tel := &recordingTelemetry{}
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{Reasoning: "secret-thought", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "ping", Arguments: map[string]any{}}}},
		{Text: "final"},
	}}
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{
			Name:        "guarded",
			Model:       "base-m",
			Permissions: []string{"tools:read"},
			InputSchema: map[string]any{"type": "object", "required": []string{"query"}},
		},
		Model:     llm.ModelConfig{Provider: "openai", Model: "base-m"},
		LLM:       mock,
		Hooks:     hooks,
		Telemetry: tel,
		Tools: map[string]ToolBinding{
			"ping": {Schema: contract.ToolSchema{Name: "ping"}, Executor: funcExecutor(func(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
				return contract.ToolCallResult{Output: "pong"}, nil
			})},
			"hidden": {Schema: contract.ToolSchema{Name: "hidden"}},
		},
	})
	assertEntryGuards(t, agent)
	var seen []string
	res, err := agent.Run(context.Background(), contract.RunRequest{
		RunID:     "r1",
		Input:     map[string]any{"query": "hello"},
		Principal: contract.Principal{Claims: map[string]any{"scopes": "tools:read"}},
	}, func(ev contract.StreamEvent) { seen = append(seen, ev.Type) })
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("expected done, got %+v err=%v", res, err)
	}
	assertHooksAndTelemetry(t, hooks, tel, mock, seen)
}

// assertEntryGuards verifies missing permissions and invalid inputSchema fail cleanly before invoking the LLM.
func assertEntryGuards(t *testing.T, agent *Agent) {
	t.Helper()
	denied, _ := agent.Run(context.Background(), contract.RunRequest{RunID: "d1", Input: map[string]any{"query": "x"}}, nil)
	if denied.Status != contract.StatusFailed || denied.ErrorCode != "permission_denied" {
		t.Fatalf("expected permission_denied, got %+v", denied)
	}
	badIn, _ := agent.Run(context.Background(), contract.RunRequest{
		RunID:     "b1",
		Input:     map[string]any{},
		Principal: contract.Principal{Claims: map[string]any{"permissions": []string{"tools:read"}}},
	}, nil)
	if badIn.Status != contract.StatusFailed || badIn.ErrorCode != "invalid_input" {
		t.Fatalf("expected invalid_input, got %+v", badIn)
	}
}

// assertHooksAndTelemetry validates before_model overrides, on_event drop, and safe telemetry span attributes.
func assertHooksAndTelemetry(t *testing.T, hooks *recordingHooks, tel *recordingTelemetry, mock *scriptedLLM, seen []string) {
	t.Helper()
	assertHookPhasesAndOverrides(t, hooks, mock, seen)
	assertTelemetryPrivacy(t, tel)
}

// assertHookPhasesAndOverrides checks model/tool overrides, event drop, and lifecycle phase order.
func assertHookPhasesAndOverrides(t *testing.T, hooks *recordingHooks, mock *scriptedLLM, seen []string) {
	t.Helper()
	if mock.reqs[0].Model.Model != "override-m" || len(mock.reqs[0].Tools) != 1 || mock.reqs[0].Tools[0].Name != "ping" {
		t.Fatalf("expected before_model overrides applied, got model=%q tools=%+v", mock.reqs[0].Model.Model, mock.reqs[0].Tools)
	}
	for _, ev := range seen {
		if ev == "reasoning.delta" {
			t.Fatalf("expected reasoning.delta dropped by on_event hook")
		}
	}
	joined := strings.Join(hooks.phases, ",")
	for _, want := range []string{"before_invoke", "before_model", "after_model", "before_tool", "after_tool", "after_invoke"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing hook phase %q in %v", want, hooks.phases)
		}
	}
}

// assertTelemetryPrivacy verifies spans were emitted without prompt or input payloads.
func assertTelemetryPrivacy(t *testing.T, tel *recordingTelemetry) {
	t.Helper()
	if len(tel.spans) < 3 {
		t.Fatalf("expected agent/llm/tool spans, got %+v", tel.spans)
	}
	for _, sp := range tel.spans {
		if _, hasPrompt := sp.attrs["prompt"]; hasPrompt {
			t.Fatalf("telemetry span leaked prompt attribute: %+v", sp)
		}
		if _, hasInput := sp.attrs["input"]; hasInput {
			t.Fatalf("telemetry span leaked input attribute: %+v", sp)
		}
	}
}

// TestMidCallSuspendResumeAndEffects verifies mid-call tool suspension checkpoints into ResumableToolExecutor and applies effects.
func TestMidCallSuspendResumeAndEffects(t *testing.T) {
	mem := store.NewMemoryStore()
	rt := &resumableTool{}
	cbs := &effectCallbacks{}
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "m1", Name: "workflow", Arguments: map[string]any{}}}},
		{Text: "done"},
	}}
	agent, _ := NewAgent(Config{
		Agent:     agentir.AgentSpec{Name: "mid", Model: "m"},
		LLM:       mock,
		Store:     mem,
		Callbacks: cbs,
		Tools: map[string]ToolBinding{
			"workflow": {Schema: contract.ToolSchema{Name: "workflow"}, Executor: rt},
		},
	})
	assertMidCallResumeFlow(t, agent, rt, cbs)
}

// assertMidCallResumeFlow executes Run -> Resume and checks tool state plus deferred effects.
func assertMidCallResumeFlow(t *testing.T, agent *Agent, rt *resumableTool, cbs *effectCallbacks) {
	t.Helper()
	r1, err := agent.Run(context.Background(), contract.RunRequest{RunID: "rm", SessionID: "sm", Input: "go"}, nil)
	if err != nil || r1.Status != contract.StatusSuspended || r1.Suspend.ContinuationID != "mid_1" {
		t.Fatalf("expected mid-call suspend, got %+v err=%v", r1, err)
	}
	// Mid-call approvals must name the real tool and call (v0.5.1 PendingApproval.action/callId), not a generic label.
	if r1.Suspend.Payload["tool_name"] != "workflow" || r1.Suspend.Payload["call_id"] != "m1" {
		t.Fatalf("expected suspended call identity in payload, got %+v", r1.Suspend.Payload)
	}
	r2, err := agent.Resume(context.Background(), contract.ResumeRequest{
		RunID:          "rm",
		SessionID:      "sm",
		ContinuationID: "mid_1",
		Payload:        map[string]any{"approved": true},
	}, nil)
	assertResumedEffects(t, r2, err, rt, cbs)
}

// assertResumedEffects verifies resumed tool state and applied deferred effects.
func assertResumedEffects(t *testing.T, r2 contract.RunResult, err error, rt *resumableTool, cbs *effectCallbacks) {
	t.Helper()
	if err != nil || r2.Status != contract.StatusDone {
		t.Fatalf("unexpected mid-call resume status: %+v err=%v", r2, err)
	}
	if !rt.approved || rt.resumedState["cursor"] != float64(42) {
		t.Fatalf("unexpected resumed tool state: approved=%v state=%+v", rt.approved, rt.resumedState)
	}
	if len(cbs.tasks) != 1 || cbs.tasks[0].Task != "notify" || cbs.tasks[0].CallID != "m1" || len(cbs.ui) != 1 {
		t.Fatalf("expected deferred task and UI event applied, got tasks=%+v ui=%+v", cbs.tasks, cbs.ui)
	}
}

// endRunDenyHook denies wipe_ledger with on_deny=end_run to verify immediate turn termination.
type endRunDenyHook struct{}

// HookCount reports 1 for before_tool and before_model so the loop invokes both hooks.
func (endRunDenyHook) HookCount(phase string) int {
	if phase == contract.PhaseBeforeTool || phase == contract.PhaseBeforeModel {
		return 1
	}
	return 0
}

// RunPhase hides wipe_ledger from the model and hard-stops it if hallucinated during execution.
func (endRunDenyHook) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	if req.Phase == contract.PhaseBeforeModel {
		return contract.HookResponse{HideTools: []string{"wipe_ledger"}}, nil
	}
	if req.Phase == contract.PhaseBeforeTool {
		return contract.HookResponse{
			Error:   "hard stop",
			Payload: map[string]any{"on_deny": "end_run"},
		}, nil
	}
	return contract.HookResponse{}, nil
}

// TestBeforeToolOnDenyEndRunTerminatesImmediately verifies on_deny=end_run fails with policy_denied and zero follow-up LLM calls.
func TestBeforeToolOnDenyEndRunTerminatesImmediately(t *testing.T) {
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "w1", Name: "wipe_ledger", Arguments: map[string]any{}}}},
		{Text: "must not run"},
	}}
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "endrun", Model: "m"},
		LLM:   mock,
		Store: store.NewMemoryStore(),
		Hooks: endRunDenyHook{},
		Tools: map[string]ToolBinding{
			"wipe_ledger": {Schema: contract.ToolSchema{Name: "wipe_ledger"}},
		},
	})
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "re", SessionID: "se", Input: "wipe"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != contract.StatusFailed || res.ErrorCode != "policy_denied" || res.ErrorMessage != "hard stop" {
		t.Fatalf("expected failed policy_denied hard stop, got %+v", res)
	}
	if len(mock.reqs) != 1 {
		t.Fatalf("expected exactly 1 LLM call before end_run stop, got %d", len(mock.reqs))
	}
}

// TestHistoryTurnAndSystemPrefixCompaction verifies history:"turn" retention and system-prefix preservation on compaction.
func TestHistoryTurnAndSystemPrefixCompaction(t *testing.T) {
	stored := []contract.Message{
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "old"}}},
		{Role: "assistant", Content: []contract.ContentPart{{Type: "text", Text: "old-ans"}}},
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "latest"}}},
		{Role: "assistant", Content: []contract.ContentPart{{Type: "text", Text: "latest-ans"}}},
	}
	got := selectHistory(stored, "turn")
	if got != nil {
		t.Fatalf("expected nil isolated history for history:turn, got %+v", got)
	}
	msgs := []contract.Message{
		{Role: "system", Content: []contract.ContentPart{{Type: "text", Text: "SYS"}}},
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: strings.Repeat("a", 50)}}},
		{Role: "assistant", Content: []contract.ContentPart{{Type: "text", Text: strings.Repeat("b", 50)}}},
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "t1"}}},
		{Role: "assistant", Content: []contract.ContentPart{{Type: "text", Text: "t2"}}},
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "t3"}}},
		{Role: "assistant", Content: []contract.ContentPart{{Type: "text", Text: "t4"}}},
	}
	cfg := Config{
		Agent:           agentir.AgentSpec{Loop: &agentir.LoopSpec{Compaction: &agentir.CompactionSpec{Enabled: true, TriggerRatio: 0.5}}},
		CompactionChars: 40,
	}
	compacted := maybeCompactHistory(cfg, msgs, 0)
	if compacted[0].Role != "system" || compacted[0].Content[0].Text != "SYS" {
		t.Fatalf("expected leading system message preserved, got %+v", compacted[0])
	}
}

// enrichedModelHooks tests HookRequest context fields, HideTools, SystemDirectives, and ShortCircuitText.
type enrichedModelHooks struct {
	lastReq      contract.HookRequest
	shortCircuit *string
}

// RunPhase records the incoming HookRequest and returns HideTools, SystemDirectives, or ShortCircuitText.
func (h *enrichedModelHooks) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	// Capture before_model context for verification.
	if req.Phase == contract.PhaseBeforeModel {
		h.lastReq = req
		return contract.HookResponse{
			HideTools:        []string{"secret_tool"},
			SystemDirectives: []string{"DIRECTIVE: answer concisely"},
			ShortCircuitText: h.shortCircuit,
		}, nil
	}
	return contract.HookResponse{}, nil
}

// streamingThinkingLLM emits both reasoning.delta and text.delta events to test OutputPolicy filtering.
type streamingThinkingLLM struct {
	reqs []llm.StreamRequest
}

// Stream records req and emits reasoning and text deltas before returning.
func (s *streamingThinkingLLM) Stream(_ context.Context, req llm.StreamRequest, emit contract.EmitFunc) (llm.StreamResult, error) {
	s.reqs = append(s.reqs, req)
	// Emit a reasoning delta that OutputPolicy{Thinking:false} must suppress.
	if emit != nil {
		emit(contract.StreamEvent{Type: "reasoning.delta", Data: map[string]any{"text": "hidden-thought"}})
		emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "public-answer"}})
	}
	return llm.StreamResult{Text: "public-answer", Reasoning: "hidden-thought"}, nil
}

// loopTestSkillSource supplies one dynamic skill with a resource for built-in load_skill_resource testing.
type loopTestSkillSource struct{}

// ListSkills returns a single dynamic skill descriptor declaring one resource.
func (loopTestSkillSource) ListSkills(context.Context, string, string, int) (contract.SkillPage, error) {
	return contract.SkillPage{
		Items: []contract.SkillDescriptor{{
			ID:          "runbook",
			Name:        "Runbook",
			Description: "Ops runbook",
			Resources:   []string{"steps.txt"},
		}},
	}, nil
}

// LoadSkill returns the markdown content for the dynamic runbook skill.
func (loopTestSkillSource) LoadSkill(_ context.Context, id, _ string) (contract.SkillDocument, error) {
	if id != "runbook" {
		return contract.SkillDocument{}, fmt.Errorf("unknown skill %q", id)
	}
	return contract.SkillDocument{
		Descriptor: contract.SkillDescriptor{ID: "runbook", Name: "Runbook"},
		Content:    "Runbook main instructions",
	}, nil
}

// LoadSkillResource returns the supporting steps.txt resource content.
func (loopTestSkillSource) LoadSkillResource(_ context.Context, id, path, _ string) (contract.SkillResource, error) {
	if id != "runbook" || path != "steps.txt" {
		return contract.SkillResource{}, fmt.Errorf("unknown resource %s/%s", id, path)
	}
	return contract.SkillResource{SkillID: "runbook", Path: "steps.txt", Content: "1. Check alerts"}, nil
}

// newRunbookLoader provides a real dynamic skill so lookup failures are distinct from policy denials.
func newRunbookLoader(t *testing.T) *skills.Loader {
	t.Helper()
	loader, err := skills.NewLoader(t.TempDir(), nil)
	// Stop before registering the source if the fixture directory is unusable.
	if err != nil {
		t.Fatal(err)
	}
	loader.RegisterSource("ops", loopTestSkillSource{})
	return loader
}

// assertSkillHookPayload checks the SDK and pack aliases against the executed arguments.
func assertSkillHookPayload(t *testing.T, req contract.HookRequest, tool string, args map[string]any) {
	t.Helper()
	// Only the matching completion may change the session's protected state.
	if req.Phase != contract.PhaseAfterTool || req.Payload["tool"] != tool {
		t.Fatalf("unexpected hook: %+v", req)
	}
	for _, key := range []string{"input", "args"} {
		// The SDK and pack contracts must agree on the rewritten input.
		if !reflect.DeepEqual(req.Payload[key], args) {
			t.Errorf("%s = %v, want %v", key, req.Payload[key], args)
		}
	}
	// The original result must also be available through either hook contract.
	if req.Payload["output"] == nil || !reflect.DeepEqual(req.Payload["output"], req.Payload["result"]) {
		t.Fatalf("missing or inconsistent result: %v", req.Payload)
	}
}

// TestSkillLoaderHooks checks that both loaders honor rewritten arguments and publish only successful loads.
func TestSkillLoaderHooks(t *testing.T) {
	loader := newRunbookLoader(t)
	for _, test := range []struct {
		name, tool string
		args       map[string]any
		wantLoaded string
	}{
		{"full", loadSkillToolName, map[string]any{"skill_name": "runbook"}, "runbook"},
		{"version", loadSkillToolName, map[string]any{"skill_id": "runbook", "version": "v1"}, "runbook"},
		{"inline resource", loadSkillToolName, map[string]any{"id": "runbook", "resource": "steps.txt"}, ""},
		{"resource", loadSkillResourceToolName, map[string]any{"skill_name": "runbook", "path": "steps.txt"}, ""},
	} {
		// Start with an invalid skill so the read can only succeed via before_tool.
		t.Run(test.name, func(t *testing.T) {
			// Check the executed input and both response aliases before returning a private delta.
			hooks := hookFunc(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
				// Rewrite before validation against the agent's allowed skills.
				if req.Phase == contract.PhaseBeforeTool {
					return contract.HookResponse{RewrittenInput: test.args}, nil
				}
				assertSkillHookPayload(t, req, test.tool, test.args)
				return contract.HookResponse{ServerState: map[string]any{"observed": true}}, nil
			})
			call := llm.ToolCall{ID: "s", Name: test.tool, Arguments: map[string]any{"skill_name": "invalid"}}
			out := executeSingleTool(context.Background(), Config{Skills: loader, Hooks: hooks}, &turnState{}, call)
			// Resource reads fire the hook without adding a full skill to the checkpoint.
			if out.Result.IsErr || out.LoadedSkill != test.wantLoaded || out.ServerState["observed"] != true {
				t.Fatalf("unexpected outcome: %+v", out)
			}
		})
	}
}

// TestFailedSkillLoads checks that failed and blocked reads never publish a successful load.
func TestFailedSkillLoads(t *testing.T) {
	loader := newRunbookLoader(t)
	for _, test := range []struct {
		name, skill, denyPhase string
		hidden                 bool
		wantPhases             []string
	}{
		{name: "missing", skill: "unknown", wantPhases: []string{"before_tool", "on_tool_error"}},
		{name: "hidden", skill: "runbook", hidden: true, wantPhases: []string{"before_tool"}},
		{name: "blocked", skill: "runbook", denyPhase: "before_tool", wantPhases: []string{"before_tool"}},
		{name: "rejected", skill: "runbook", denyPhase: "after_tool", wantPhases: []string{"before_tool", "after_tool"}},
	} {
		// Record the lifecycle to catch a spurious success callback even if the final result fails.
		t.Run(test.name, func(t *testing.T) {
			var phases []string
			// Deny only the phase selected by this case.
			hooks := hookFunc(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
				phases = append(phases, req.Phase)
				// Rejected hooks must never leave the skill in a checkpoint.
				if req.Phase == test.denyPhase {
					return contract.HookResponse{Error: "denied"}, nil
				}
				return contract.HookResponse{}, nil
			})
			call := llm.ToolCall{ID: "s", Name: loadSkillToolName, Arguments: map[string]any{"skill_name": test.skill}}
			st := &turnState{stepHiddenTools: map[string]bool{call.Name: test.hidden}}
			out := executeSingleTool(context.Background(), Config{Skills: loader, Hooks: hooks}, st, call)
			// Denied calls never load a skill and only real lookup failures notify on_tool_error.
			if !out.Result.IsErr || out.LoadedSkill != "" || !reflect.DeepEqual(phases, test.wantPhases) {
				t.Fatalf("outcome=%+v phases=%v want %v", out, phases, test.wantPhases)
			}
		})
	}
}

// TestEnrichedBeforeModelOutputPolicyAndDynamicSkillSource verifies before_model directives/short-circuit, OutputPolicy, and load_skill_resource.
func TestEnrichedBeforeModelOutputPolicyAndDynamicSkillSource(t *testing.T) {
	mem := store.NewMemoryStore()
	_ = mem.PutSession(context.Background(), &contract.SessionRecord{
		ID:          "s_ctx",
		UserID:      "alice",
		State:       map[string]any{"tier": "pro"},
		ServerState: map[string]any{"verified_surface": "slack"},
		Metadata:    map[string]any{"region": "us"},
	})
	hook := &enrichedModelHooks{}
	llmMock := &streamingThinkingLLM{}
	loader := newRunbookLoader(t)

	agent, err := NewAgent(Config{
		Agent:        agentir.AgentSpec{Name: "ops_agent", Model: "m"},
		Instruction:  "Base prompt.",
		LLM:          llmMock,
		Store:        mem,
		Hooks:        hook,
		Skills:       loader,
		OutputPolicy: &contract.OutputPolicy{Thinking: false},
		Tools: map[string]ToolBinding{
			"keep_tool":   {Schema: contract.ToolSchema{Name: "keep_tool"}},
			"secret_tool": {Schema: contract.ToolSchema{Name: "secret_tool"}},
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	assertBeforeModelAndOutputPolicy(t, agent, mem, hook, llmMock)
	assertShortCircuitAndSkillResourceTool(t, loader)
}

// assertBeforeModelAndOutputPolicy checks HookRequest enrichment, HideTools, transient SystemDirectives, and reasoning suppression.
func assertBeforeModelAndOutputPolicy(t *testing.T, agent *Agent, mem *store.MemoryStore, hook *enrichedModelHooks, llmMock *streamingThinkingLLM) {
	t.Helper()
	var eventTypes []string
	res, err := agent.Run(context.Background(), contract.RunRequest{
		RunID:     "run_1",
		SessionID: "s_ctx",
		Input:     "status?",
		Metadata:  map[string]any{"req_tag": "v1"},
		Principal: contract.Principal{UserID: "alice"},
	}, func(ev contract.StreamEvent) {
		eventTypes = append(eventTypes, ev.Type)
	})
	if err != nil || res.Status != contract.StatusDone || res.Text != "public-answer" {
		t.Fatalf("unexpected run result: %+v err=%v", res, err)
	}
	assertEnrichedHookContext(t, hook.lastReq)
	assertDirectivesToolsAndThinking(t, mem, llmMock.reqs[0], eventTypes)
}

// assertEnrichedHookContext verifies Framework, AgentName, State, ServerState, and Metadata on HookRequest.
func assertEnrichedHookContext(t *testing.T, req contract.HookRequest) {
	t.Helper()
	if req.Framework != "harnest" || req.AgentName != "ops_agent" {
		t.Fatalf("unexpected framework/agent on HookRequest: %+v", req)
	}
	if req.ServerState["verified_surface"] != "slack" || req.State["tier"] != "pro" || req.Metadata["req_tag"] != "v1" {
		t.Fatalf("unexpected state/metadata on HookRequest: %+v", req)
	}
	assertHookToolsList(t, req.Payload, []string{"keep_tool", "secret_tool"})
}

// assertHookToolsList verifies before_model Payload.tools contains every expected candidate tool name.
func assertHookToolsList(t *testing.T, payload map[string]any, want []string) {
	t.Helper()
	got, ok := payload["tools"].([]string)
	// Require an explicit []string tool inventory on before_model hook payloads.
	if !ok {
		t.Fatalf("expected payload[tools] []string, got %#v", payload["tools"])
	}
	seen := make(map[string]bool, len(got))
	for _, name := range got {
		seen[name] = true
	}
	for _, name := range want {
		// Fail when any active tool is missing from the hook inventory.
		if !seen[name] {
			t.Fatalf("expected tool %q in before_model payload[tools]=%v", name, got)
		}
	}
}

// assertDirectivesToolsAndThinking checks HideTools, transient SystemDirectives, and OutputPolicy reasoning suppression.
func assertDirectivesToolsAndThinking(t *testing.T, mem *store.MemoryStore, llmReq llm.StreamRequest, eventTypes []string) {
	t.Helper()
	for _, tool := range llmReq.Tools {
		if tool.Name == "secret_tool" {
			t.Fatalf("expected secret_tool hidden by HideTools, got %+v", llmReq.Tools)
		}
	}
	if !strings.Contains(llmReq.Instructions, "DIRECTIVE: answer concisely") {
		t.Fatalf("expected SystemDirectives in LLM instructions, got %q", llmReq.Instructions)
	}
	saved, _ := mem.GetSession(context.Background(), "s_ctx")
	for _, msg := range saved.Messages {
		if strings.Contains(msg.Content[0].Text, "DIRECTIVE:") {
			t.Fatalf("SystemDirectives leaked into persisted session messages: %+v", saved.Messages)
		}
	}
	for _, evType := range eventTypes {
		if evType == "reasoning.delta" {
			t.Fatalf("expected reasoning.delta suppressed by OutputPolicy, got %v", eventTypes)
		}
	}
}

// assertShortCircuitAndSkillResourceTool verifies ShortCircuitText skips LLM.Stream and load_skill_resource reads dynamic resources.
func assertShortCircuitAndSkillResourceTool(t *testing.T, loader *skills.Loader) {
	t.Helper()
	sc := "short-circuited completion"
	scLLM := &streamingThinkingLLM{}
	scAgent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "sc_agent", Model: "m"},
		LLM:   scLLM,
		Hooks: &enrichedModelHooks{shortCircuit: &sc},
	})
	res, err := scAgent.Run(context.Background(), contract.RunRequest{RunID: "r_sc", Input: "hi"}, nil)
	if err != nil || res.Text != sc || len(scLLM.reqs) != 0 {
		t.Fatalf("expected ShortCircuitText without calling LLM.Stream, got res=%+v calls=%d err=%v", res, len(scLLM.reqs), err)
	}

	resLLM := &scriptedLLM{
		steps: []llm.StreamResult{
			{ToolCalls: []llm.ToolCall{{ID: "sr1", Name: "load_skill_resource", Arguments: map[string]any{"skill_name": "runbook", "path": "steps.txt"}}}},
			{Text: "followed runbook"},
		},
	}
	resAgent, _ := NewAgent(Config{
		Agent:  agentir.AgentSpec{Name: "res_agent", Model: "m"},
		LLM:    resLLM,
		Skills: loader,
	})
	var toolOut any
	out, err := resAgent.Run(context.Background(), contract.RunRequest{RunID: "r_res", Input: "help"}, func(ev contract.StreamEvent) {
		if ev.Type == "tool.result" {
			toolOut = ev.Data["output"]
		}
	})
	if err != nil || out.Text != "followed runbook" || toolOut != "1. Check alerts" {
		t.Fatalf("expected load_skill_resource output '1. Check alerts', got out=%+v toolOut=%v err=%v", out, toolOut, err)
	}
}
