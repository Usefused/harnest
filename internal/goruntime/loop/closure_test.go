// File closure_test.go verifies context principal enforcement, hook blocking, skill selector errors,
// OutputPolicy filtering, PrivateInput redaction, merged subagent hooks, and hook overrides.
package loop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
)

// phaseFuncHook adapts a simple callback into contract.HookExecutor for concise unit tests.
type phaseFuncHook func(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error)

// RunPhase delegates directly to the wrapped hook function.
func (f phaseFuncHook) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	return f(ctx, req)
}

// syncClientToolCallbacks returns a fixed client-tool result synchronously for PrivateInput tests.
type syncClientToolCallbacks struct {
	contract.UnimplementedCallbacks
	output any
	isErr  bool
}

// CallTool is unused by client-tool tests.
func (*syncClientToolCallbacks) CallTool(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// RequestApproval suspends by default when unused.
func (*syncClientToolCallbacks) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{}, ErrSuspendPending
}

// RequestClientTool returns the configured secret result payload synchronously.
func (c *syncClientToolCallbacks) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: c.output, IsErr: c.isErr, Error: "bad input"}, nil
}

// GetState returns nil state.
func (*syncClientToolCallbacks) GetState(context.Context, string) (map[string]any, error) {
	return nil, nil
}

// GetJournal reports no journal hit.
func (*syncClientToolCallbacks) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}

// PutJournal is a no-op.
func (*syncClientToolCallbacks) PutJournal(context.Context, string, string, any) error {
	return nil
}

// TestContextAgentPrincipalFailClosedPermissionlessTools verifies context AgentRuntimePrincipal hides and blocks undeclared bound tools.
func TestContextAgentPrincipalFailClosedPermissionlessTools(t *testing.T) {
	readPerm := "tools:read"
	var allowedRan, undeclaredRan bool
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "undeclared", Arguments: map[string]any{}}, {ID: "c2", Name: "allowed", Arguments: map[string]any{}}}},
		{Text: "done"},
	}}
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "ctx_perm", Model: "m"},
		LLM:   mock,
		Tools: map[string]ToolBinding{
			"undeclared": {
				Schema: contract.ToolSchema{Name: "undeclared"},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					undeclaredRan = true
					return contract.ToolCallResult{Output: "nope"}, nil
				}),
			},
			"allowed": {
				Schema:  contract.ToolSchema{Name: "allowed"},
				Options: &agentir.ToolOptionsSpec{Permission: &readPerm},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					allowedRan = true
					return contract.ToolCallResult{Output: "ok"}, nil
				}),
			},
		},
	})
	ctx := contract.WithAgentPrincipal(context.Background(), &contract.AgentRuntimePrincipal{
		Subject:     "agent:scoped",
		Permissions: []string{"tools:read"},
	})
	var toolErr string
	res, err := agent.Run(ctx, contract.RunRequest{RunID: "rp_ctx", Input: "go"}, func(ev contract.StreamEvent) {
		if ev.Type == "tool.result" && ev.Data["name"] == "undeclared" && ev.Data["is_error"] == true {
			toolErr = ev.Data["name"].(string)
		}
	})
	if err != nil || res.Status != contract.StatusDone || !allowedRan || undeclaredRan || toolErr != "undeclared" {
		t.Fatalf("unexpected fail-closed result: res=%+v err=%v allowed=%v undeclared=%v toolErr=%q", res, err, allowedRan, undeclaredRan, toolErr)
	}
	assertOnlyAllowedToolVisible(t, mock.reqs[0].Tools, "allowed")
}

// assertOnlyAllowedToolVisible confirms schema filtering exposed only the permitted tool name.
func assertOnlyAllowedToolVisible(t *testing.T, tools []contract.ToolSchema, want string) {
	t.Helper()
	if len(tools) != 1 || tools[0].Name != want {
		t.Fatalf("expected only %q exposed to model, got %+v", want, tools)
	}
}

// TestBeforeToolBlockSkipsOnToolErrorHook verifies intentional before_tool rejections do not trigger on_tool_error.
func TestBeforeToolBlockSkipsOnToolErrorHook(t *testing.T) {
	var onToolErrCalls int
	var executorCalls int
	hooks := phaseFuncHook(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
		// Block the tool call deliberately during before_tool.
		if req.Phase == contract.PhaseBeforeTool {
			return contract.HookResponse{Error: "blocked by policy"}, nil
		}
		if req.Phase == contract.PhaseOnToolError {
			onToolErrCalls++
		}
		return contract.HookResponse{}, nil
	})
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "b1", Name: "danger", Arguments: map[string]any{}}}},
		{Text: "recovered"},
	}}
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "block_test", Model: "m"},
		LLM:   mock,
		Hooks: hooks,
		Tools: map[string]ToolBinding{
			"danger": {
				Schema: contract.ToolSchema{Name: "danger"},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					executorCalls++
					return contract.ToolCallResult{Output: "ran"}, nil
				}),
			},
		},
	})
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "rb", Input: "go"}, nil)
	if err != nil || res.Status != contract.StatusDone || executorCalls != 0 || onToolErrCalls != 0 {
		t.Fatalf("expected before_tool block without on_tool_error: res=%+v err=%v exec=%d onToolErr=%d", res, err, executorCalls, onToolErrCalls)
	}
	if !strings.Contains(mock.reqs[1].Messages[len(mock.reqs[1].Messages)-1].Content[0].Text, "blocked by policy") {
		t.Fatalf("expected block message fed back to model, got %+v", mock.reqs[1].Messages)
	}
}

// TestDecisionSkillSelectorFallbackErrorPropagates verifies fallback=ERROR surfaces DecisionSkillSelector failures instead of swallowing them.
func TestDecisionSkillSelectorFallbackErrorPropagates(t *testing.T) {
	loader, err := skills.NewLoader(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewLoader: %v", err)
	}
	loader.RegisterSource("ops", loopTestSkillSource{})

	strictAgent, _ := NewAgent(Config{
		Agent:         agentir.AgentSpec{Name: "strict_sel", Model: "m"},
		LLM:           &scriptedLLM{steps: []llm.StreamResult{{Text: "should-not-run"}}},
		Skills:        loader,
		SkillSelector: skills.DecisionSkillSelector{FallbackToKeyword: false},
	})
	res, runErr := strictAgent.Run(context.Background(), contract.RunRequest{RunID: "ds1", Input: "runbook"}, nil)
	if !errors.Is(runErr, skills.ErrDecisionProviderUnconfigured) || res.Status != contract.StatusFailed || res.ErrorCode != "skill_selection_failed" {
		t.Fatalf("expected strict DecisionSkillSelector error propagated, got res=%+v err=%v", res, runErr)
	}

	// Opting into keyword fallback must succeed cleanly without failing the turn.
	fallbackAgent, _ := NewAgent(Config{
		Agent:         agentir.AgentSpec{Name: "fb_sel", Model: "m"},
		LLM:           &scriptedLLM{steps: []llm.StreamResult{{Text: "fallback-ok"}}},
		Skills:        loader,
		SkillSelector: skills.DecisionSkillSelector{FallbackToKeyword: true},
	})
	fbRes, fbErr := fallbackAgent.Run(context.Background(), contract.RunRequest{RunID: "ds2", Input: "runbook"}, nil)
	if fbErr != nil || fbRes.Status != contract.StatusDone || fbRes.Text != "fallback-ok" {
		t.Fatalf("expected fallback-enabled selector to succeed, got res=%+v err=%v", fbRes, fbErr)
	}
}

// TestOutputPolicyDecisionResultsSubagentAndMetadataModes verifies decision_result filtering, SubagentMessages default false, and AgentMetadataMode.
func TestOutputPolicyDecisionResultsSubagentAndMetadataModes(t *testing.T) {
	// Default policy suppresses subagent narration, decision events in both spellings, and agent_metadata.
	var defaultEvents []contract.StreamEvent
	defaultEmit := wrapEventEmitter(context.Background(), Config{}, nil, func(ev contract.StreamEvent) {
		defaultEvents = append(defaultEvents, ev)
	})
	defaultEmit(contract.StreamEvent{Type: "subagent.message", Data: map[string]any{"text": "hidden"}})
	defaultEmit(contract.StreamEvent{Type: "decision.result", Data: map[string]any{"ok": true}})
	defaultEmit(contract.StreamEvent{Type: "decision_result", Data: map[string]any{"ok": true}})
	defaultEmit(contract.StreamEvent{Type: "response.decision_result", Data: map[string]any{"ok": true}})
	defaultEmit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": "hi", "agent_metadata": map[string]any{"m": 1}, "raw_agent_metadata": "secret"}})
	if len(defaultEvents) != 1 || defaultEvents[0].Data["agent_metadata"] != nil || defaultEvents[0].Data["raw_agent_metadata"] != nil {
		t.Fatalf("expected only sanitized text.delta under default policy, got %+v", defaultEvents)
	}
	assertMetadataModesOnEventsAndResult(t)
}

// assertMetadataModesOnEventsAndResult checks normalized, suppress, and raw AgentMetadataMode behavior.
func assertMetadataModesOnEventsAndResult(t *testing.T) {
	t.Helper()
	var normEvents []contract.StreamEvent
	normEmit := wrapEventEmitter(context.Background(), Config{
		OutputPolicy: &contract.OutputPolicy{DecisionResults: true, AgentMetadataMode: contract.AgentMetadataModeNormalized},
	}, nil, func(ev contract.StreamEvent) {
		normEvents = append(normEvents, ev)
	})
	normEmit(contract.StreamEvent{Type: "decision_result", Data: map[string]any{"ok": true}})
	normEmit(contract.StreamEvent{Type: "decision.result", Data: map[string]any{"ok": true}})
	normEmit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"agent_metadata": "norm", "raw_agent_metadata": "secret"}})
	if len(normEvents) != 3 || normEvents[2].Data["agent_metadata"] != "norm" || normEvents[2].Data["raw_agent_metadata"] != nil {
		t.Fatalf("unexpected normalized policy events: %+v", normEvents)
	}
	mem := store.NewMemoryStore()
	_ = mem.PutSession(context.Background(), &contract.SessionRecord{ID: "mm1", Metadata: map[string]any{"raw_agent_metadata": "raw-blob"}})
	rawAgent, _ := NewAgent(Config{
		Agent:        agentir.AgentSpec{Name: "raw_meta", Model: "m"},
		Store:        mem,
		LLM:          &scriptedLLM{steps: []llm.StreamResult{{Text: "ok"}}},
		OutputPolicy: &contract.OutputPolicy{AgentMetadataMode: contract.AgentMetadataModeRaw},
	})
	res, err := rawAgent.Run(context.Background(), contract.RunRequest{RunID: "rm1", SessionID: "mm1", Input: "hi"}, nil)
	if err != nil || res.Metadata == nil || res.Metadata["raw_agent_metadata"] != "raw-blob" {
		t.Fatalf("expected raw_agent_metadata exposed in raw mode, got res=%+v err=%v", res, err)
	}
}

// TestPrivateInputClientToolRedactionSyncAndResume ensures PrivateInput secrets never enter LLM messages, transcripts, or events.
func TestPrivateInputClientToolRedactionSyncAndResume(t *testing.T) {
	const syncSecret = "sk-sync-top-secret-999"
	const asyncSecret = "sk-async-top-secret-888"
	assertPrivateInputSyncRedacted(t, syncSecret)
	assertPrivateInputResumeRedacted(t, asyncSecret)
	assertPrivateInputImpliesClientAndHidesFormSchema(t, "sk-form-secret-777")
}

// assertPrivateInputSuspendPayload verifies the LLM saw empty form fields while the client suspend payload kept input_schema.
func assertPrivateInputSuspendPayload(t *testing.T, modelTools []contract.ToolSchema, suspendPayload map[string]any) {
	t.Helper()
	// Verify LLM saw an empty parameter schema rather than required secret fields.
	if len(modelTools) != 1 || len(modelTools[0].InputSchema["properties"].(map[string]any)) != 0 || modelTools[0].InputSchema["required"] != nil {
		t.Fatalf("expected secret form fields hidden from LLM schema, got %+v", modelTools)
	}
	// Verify client suspend payload still receives the full form input_schema.
	if suspendPayload["private_input"] != true || suspendPayload["input_schema"] == nil {
		t.Fatalf("expected private_input and input_schema in suspend payload, got %+v", suspendPayload)
	}
}

// assertPrivateInputImpliesClientAndHidesFormSchema ensures PrivateInput alone suspends as a client tool, hides form fields from the LLM, and surfaces input_schema to the client.
func assertPrivateInputImpliesClientAndHidesFormSchema(t *testing.T, secret string) {
	t.Helper()
	mem := store.NewMemoryStore()
	formSchema := map[string]any{
		"type":       "object",
		"required":   []string{"token"},
		"properties": map[string]any{"token": map[string]any{"type": "string"}},
	}
	respText := "connected"
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "pi_only", Name: "connect", Arguments: map[string]any{}}}},
		{Text: "done"},
	}}
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "pi_form", Model: "m"},
		Store: mem,
		LLM:   mock,
		Tools: map[string]ToolBinding{
			"connect": {
				Schema:  contract.ToolSchema{Name: "connect", InputSchema: formSchema},
				Options: &agentir.ToolOptionsSpec{PrivateInput: true, PrivateInputResponse: &respText},
			},
		},
	})
	r1, err := agent.Run(context.Background(), contract.RunRequest{RunID: "pif", SessionID: "s_pif", Input: "connect stripe"}, nil)
	if err != nil || r1.Status != contract.StatusSuspended || r1.Suspend.Reason != "client_tool" {
		t.Fatalf("expected PrivateInput without ClientTool to suspend as client_tool, got %+v err=%v", r1, err)
	}
	assertPrivateInputSuspendPayload(t, mock.reqs[0].Tools, r1.Suspend.Payload)
	r2, err := agent.Resume(context.Background(), contract.ResumeRequest{
		RunID:          "pif",
		SessionID:      "s_pif",
		ContinuationID: r1.Suspend.ContinuationID,
		Payload:        map[string]any{"output": map[string]any{"token": secret}},
	}, nil)
	if err != nil || r2.Status != contract.StatusDone {
		t.Fatalf("private_input resume failed: %+v err=%v", r2, err)
	}
	msgJSON, _ := json.Marshal(mock.reqs[1].Messages)
	if strings.Contains(string(msgJSON), secret) || !strings.Contains(string(msgJSON), respText) {
		t.Fatalf("expected canned %q without secret leak, got %s", respText, msgJSON)
	}
}

// assertPrivateInputSyncRedacted checks synchronous RequestClientTool redaction across model messages, events, and transcript.
func assertPrivateInputSyncRedacted(t *testing.T, secret string) {
	t.Helper()
	mem := store.NewMemoryStore()
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "pi_sync", Name: "collect_key", Arguments: map[string]any{"prompt": "API key"}}}},
		{Text: "thanks"},
	}}
	agent, _ := NewAgent(Config{
		Agent:     agentir.AgentSpec{Name: "pi_s", Model: "m"},
		Store:     mem,
		Callbacks: &syncClientToolCallbacks{output: map[string]any{"api_key": secret}},
		LLM:       mock,
		Tools: map[string]ToolBinding{
			"collect_key": {
				Schema:  contract.ToolSchema{Name: "collect_key"},
				Options: &agentir.ToolOptionsSpec{ClientTool: true, PrivateInput: true},
			},
		},
	})
	var seenEvents []contract.StreamEvent
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "pis", SessionID: "s_pis", Input: "connect"}, func(ev contract.StreamEvent) {
		seenEvents = append(seenEvents, ev)
	})
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("sync private input run failed: %+v err=%v", res, err)
	}
	assertNoSecretLeak(t, secret, mock.reqs[1].Messages, seenEvents, mem, "s_pis")
}

// assertPrivateInputResumeRedacted checks async suspend/resume client tool redaction and private_input suspend payload flag.
func assertPrivateInputResumeRedacted(t *testing.T, secret string) {
	t.Helper()
	mem := store.NewMemoryStore()
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "pi_async", Name: "collect_key", Arguments: map[string]any{"prompt": "token"}}}},
		{Text: "connected"},
	}}
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "pi_a", Model: "m"},
		Store: mem,
		LLM:   mock,
		Tools: map[string]ToolBinding{
			"collect_key": {
				Schema:  contract.ToolSchema{Name: "collect_key"},
				Options: &agentir.ToolOptionsSpec{ClientTool: true, PrivateInput: true},
			},
		},
	})
	r1, err := agent.Run(context.Background(), contract.RunRequest{RunID: "pia", SessionID: "s_pia", Input: "auth"}, nil)
	if err != nil || r1.Status != contract.StatusSuspended || r1.Suspend.Payload["private_input"] != true {
		t.Fatalf("expected private_input client_tool suspend, got %+v err=%v", r1, err)
	}
	var seenEvents []contract.StreamEvent
	r2, err := agent.Resume(context.Background(), contract.ResumeRequest{
		RunID:          "pia",
		SessionID:      "s_pia",
		ContinuationID: r1.Suspend.ContinuationID,
		Payload:        map[string]any{"output": secret},
	}, func(ev contract.StreamEvent) {
		seenEvents = append(seenEvents, ev)
	})
	if err != nil || r2.Status != contract.StatusDone {
		t.Fatalf("async private input resume failed: %+v err=%v", r2, err)
	}
	assertNoSecretLeak(t, secret, mock.reqs[1].Messages, seenEvents, mem, "s_pia")
}

// assertNoSecretLeak verifies the secret never appears in LLM messages, events, or persisted transcripts and confirms redaction text.
func assertNoSecretLeak(t *testing.T, secret string, msgs []contract.Message, events []contract.StreamEvent, mem *store.MemoryStore, sessionID string) {
	t.Helper()
	msgJSON, _ := json.Marshal(msgs)
	evJSON, _ := json.Marshal(events)
	saved, _ := mem.GetSession(context.Background(), sessionID)
	savedJSON, _ := json.Marshal(saved)
	for label, blob := range map[string]string{"messages": string(msgJSON), "events": string(evJSON), "session": string(savedJSON)} {
		if strings.Contains(blob, secret) {
			t.Fatalf("private input secret leaked into %s: %s", label, blob)
		}
	}
	if !strings.Contains(string(msgJSON), privateInputConfirmation) {
		t.Fatalf("expected redacted confirmation %q in model messages, got %s", privateInputConfirmation, msgJSON)
	}
}

// TestAttachParentHooksMergesParentAndChild verifies parent hooks prepend to child hooks and intersect AllowedTools.
func TestAttachParentHooksMergesParentAndChild(t *testing.T) {
	var order []string
	parentHook := phaseFuncHook(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
		if req.Phase == contract.PhaseBeforeModel {
			order = append(order, "parent")
			return contract.HookResponse{
				AllowedTools:     []string{"t1", "t2"},
				SystemDirectives: []string{"PARENT_DIR"},
				StateDelta:       map[string]any{"from_parent": true},
			}, nil
		}
		return contract.HookResponse{}, nil
	})
	childHook := phaseFuncHook(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
		if req.Phase == contract.PhaseBeforeModel {
			order = append(order, "child")
			if req.State["from_parent"] != true {
				t.Fatalf("expected parent StateDelta visible to child hook, got %+v", req.State)
			}
			return contract.HookResponse{
				AllowedTools:     []string{"t2", "t3"},
				SystemDirectives: []string{"CHILD_DIR"},
				StateDelta:       map[string]any{"from_child": true},
			}, nil
		}
		return contract.HookResponse{}, nil
	})
	mock := &scriptedLLM{steps: []llm.StreamResult{{Text: "child-ok"}}}
	child, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "child", Model: "m"},
		Hooks: childHook,
		LLM:   mock,
		Tools: map[string]ToolBinding{
			"t1": {Schema: contract.ToolSchema{Name: "t1"}},
			"t2": {Schema: contract.ToolSchema{Name: "t2"}},
			"t3": {Schema: contract.ToolSchema{Name: "t3"}},
		},
	})
	wrapped := attachParentHooks(child, parentHook, nil, nil)
	res, err := wrapped.Run(context.Background(), contract.RunRequest{RunID: "m1", Input: "go"}, nil)
	assertMergedHookOutcome(t, res, err, order, mock.reqs[0])
}

// assertMergedHookOutcome verifies execution order, AllowedTools intersection, directives, and merged StateDelta.
func assertMergedHookOutcome(t *testing.T, res contract.RunResult, err error, order []string, req llm.StreamRequest) {
	t.Helper()
	if err != nil || res.Status != contract.StatusDone || strings.Join(order, ",") != "parent,child" {
		t.Fatalf("expected parent then child hooks, got res=%+v err=%v order=%v", res, err, order)
	}
	assertOnlyAllowedToolVisible(t, req.Tools, "t2")
	if !strings.Contains(req.Instructions, "PARENT_DIR") || !strings.Contains(req.Instructions, "CHILD_DIR") {
		t.Fatalf("expected both parent and child directives, got %q", req.Instructions)
	}
	if res.StateDelta["from_parent"] != true || res.StateDelta["from_child"] != true {
		t.Fatalf("expected merged state deltas, got %+v", res.StateDelta)
	}
}

// TestBeforeInvokeShortCircuitAndInputRewrite verifies before_invoke short-circuit skips the model and input rewrite updates LLM input.
func TestBeforeInvokeShortCircuitAndInputRewrite(t *testing.T) {
	scText := "cached answer"
	scMock := &scriptedLLM{steps: []llm.StreamResult{{Text: "unused"}}}
	scAgent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "bi_sc", Model: "m"},
		LLM:   scMock,
		Hooks: phaseFuncHook(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
			if req.Phase == contract.PhaseBeforeInvoke {
				return contract.HookResponse{ShortCircuitText: &scText, StateDelta: map[string]any{"hit": true}}, nil
			}
			return contract.HookResponse{}, nil
		}),
	})
	scRes, err := scAgent.Run(context.Background(), contract.RunRequest{RunID: "bi1", Input: "hello"}, nil)
	if err != nil || scRes.Text != scText || scRes.StateDelta["hit"] != true || len(scMock.reqs) != 0 {
		t.Fatalf("unexpected before_invoke short-circuit: res=%+v err=%v calls=%d", scRes, err, len(scMock.reqs))
	}

	rwMock := &scriptedLLM{steps: []llm.StreamResult{{Text: "ok"}}}
	rwAgent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "bi_rw", Model: "m"},
		LLM:   rwMock,
		Hooks: phaseFuncHook(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
			if req.Phase == contract.PhaseBeforeInvoke {
				return contract.HookResponse{RewrittenInput: "sanitized prompt"}, nil
			}
			return contract.HookResponse{}, nil
		}),
	})
	rwRes, err := rwAgent.Run(context.Background(), contract.RunRequest{RunID: "bi2", Input: "raw prompt"}, nil)
	if err != nil || rwRes.Status != contract.StatusDone || rwMock.reqs[0].Messages[0].Content[0].Text != "sanitized prompt" {
		t.Fatalf("expected rewritten input sent to model, got res=%+v err=%v msgs=%+v", rwRes, err, rwMock.reqs[0].Messages)
	}
}

// TestBeforeModelOverrides verifies model override, tool allow/hide filtering, directives, and input rewrite on before_model.
func TestBeforeModelOverrides(t *testing.T) {
	mock := &scriptedLLM{steps: []llm.StreamResult{{Text: "override-ok"}}}
	agent, _ := NewAgent(Config{
		Agent:       agentir.AgentSpec{Name: "bm_ovr", Model: "base-model"},
		Model:       llm.ModelConfig{Provider: "openai", Model: "base-model"},
		Instruction: "Base.",
		LLM:         mock,
		Tools: map[string]ToolBinding{
			"alpha": {Schema: contract.ToolSchema{Name: "alpha"}},
			"beta":  {Schema: contract.ToolSchema{Name: "beta"}},
			"gamma": {Schema: contract.ToolSchema{Name: "gamma"}},
		},
		Hooks: phaseFuncHook(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
			if req.Phase == contract.PhaseBeforeModel {
				return contract.HookResponse{
					ModelOverride:    "fast-model",
					AllowedTools:     []string{"alpha", "beta"},
					HideTools:        []string{"beta"},
					SystemDirectives: []string{"BE_BRIEF"},
					RewrittenInput:   "rewritten question",
				}, nil
			}
			return contract.HookResponse{}, nil
		}),
	})
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "bm1", Input: "orig"}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("before_model override run failed: %+v err=%v", res, err)
	}
	req := mock.reqs[0]
	if req.Model.Model != "fast-model" || !strings.Contains(req.Instructions, "BE_BRIEF") || req.Messages[0].Content[0].Text != "rewritten question" {
		t.Fatalf("unexpected before_model request overrides: %+v", req)
	}
	assertOnlyAllowedToolVisible(t, req.Tools, "alpha")
}
