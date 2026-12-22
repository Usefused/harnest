// Package loop tests hook mutations, OutputPolicy, permissions, schemas, subagent propagation, and TokenPolicy.
package loop

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/store"
)

// TestReasoningOnlyAndOutputRepairRetries verifies reasoning-only failure and bounded structured output repair retries.
func TestReasoningOnlyAndOutputRepairRetries(t *testing.T) {
	// Reasoning-only response without text must fail cleanly.
	roAgent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "ro", Model: "m"},
		LLM:   &scriptedLLM{steps: []llm.StreamResult{{Reasoning: "internal thought only"}}},
	})
	roRes, err := roAgent.Run(context.Background(), contract.RunRequest{RunID: "r1", Input: "hi"}, nil)
	if err != nil || roRes.Status != contract.StatusFailed || roRes.ErrorCode != "reasoning_only_output" {
		t.Fatalf("expected reasoning_only_output failure, got %+v err=%v", roRes, err)
	}
	assertStructuredRepairRetry(t)
}

// assertStructuredRepairRetry verifies one repair retry fixes invalid JSON against OutputSchema.
func assertStructuredRepairRetry(t *testing.T) {
	t.Helper()
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{Text: "not json"},
		{Text: `{"answer":"fixed"}`},
	}}
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{
			Name:         "repair",
			Model:        "m",
			OutputSchema: map[string]any{"type": "object", "required": []string{"answer"}},
		},
		LLM: mock,
	})
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "rr", Input: "give json"}, nil)
	if err != nil || res.Status != contract.StatusDone || res.Output.(map[string]any)["answer"] != "fixed" {
		t.Fatalf("expected repaired structured output, got %+v err=%v", res, err)
	}
	if len(mock.reqs) != 2 {
		t.Fatalf("expected 2 LLM attempts (initial + 1 repair), got %d", len(mock.reqs))
	}
}

// mutatingHooks returns phase-specific HookResponse mutations to verify loop mutation application.
type mutatingHooks struct {
	seen []string
}

// RunPhase applies input, output, tool, directive, hide, and state mutations per lifecycle phase.
func (m *mutatingHooks) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	m.seen = append(m.seen, req.Phase)
	switch req.Phase {
	case contract.PhaseBeforeTool:
		return contract.HookResponse{
			RewrittenInput: map[string]any{"x": "rewritten"},
			StateDelta:     map[string]any{"bt": true},
		}, nil
	case contract.PhaseAfterTool:
		return contract.HookResponse{
			RewrittenOutput:  "tool-rewritten",
			HideTools:        []string{"echo"},
			SystemDirectives: []string{"DIR-AFTER-TOOL"},
			StateDelta:       map[string]any{"at": true},
		}, nil
	case contract.PhaseAfterModel:
		// Only rewrite final text when no tool calls remain.
		if tc, _ := req.Payload["tool_calls"].(int); tc == 0 {
			sc := "after-model-text"
			return contract.HookResponse{ShortCircuitText: &sc, StateDelta: map[string]any{"am": true}}, nil
		}
	case contract.PhaseAfterInvoke:
		return contract.HookResponse{
			RewrittenOutput: map[string]any{"final": true},
			StateDelta:      map[string]any{"ai": true},
		}, nil
	}
	return contract.HookResponse{}, nil
}

// TestHookMutationsApplied verifies before_tool, after_tool, after_model, and after_invoke mutations are never discarded.
func TestHookMutationsApplied(t *testing.T) {
	var seenToolArg string
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "t1", Name: "echo", Arguments: map[string]any{"x": "orig"}}}},
		{Text: "raw-model"},
	}}
	hooks := &mutatingHooks{}
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "mut", Model: "m"},
		LLM:   mock,
		Hooks: hooks,
		Tools: map[string]ToolBinding{
			"echo": {
				Schema: contract.ToolSchema{Name: "echo"},
				Executor: funcExecutor(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
					seenToolArg, _ = call.Input["x"].(string)
					return contract.ToolCallResult{Output: "orig-out"}, nil
				}),
			},
		},
	})
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "rm", Input: "go"}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("Run failed: %+v err=%v", res, err)
	}
	assertHookMutationsObserved(t, res, mock, seenToolArg)
}

// assertHookMutationsObserved requires the final hook to replace both public answer representations.
func assertHookMutationsObserved(t *testing.T, res contract.RunResult, mock *scriptedLLM, seenToolArg string) {
	t.Helper()
	// A structured final rewrite must also replace the provisional text.
	if seenToolArg != "rewritten" || res.Text != `{"final":true}` || res.Output.(map[string]any)["final"] != true {
		t.Fatalf("unexpected mutated outputs: arg=%q res=%+v", seenToolArg, res)
	}
	for _, k := range []string{"bt", "at", "am", "ai"} {
		if res.StateDelta[k] != true {
			t.Fatalf("expected state delta key %q set, got %+v", k, res.StateDelta)
		}
	}
	if len(mock.reqs[1].Tools) != 0 || !strings.Contains(mock.reqs[1].Instructions, "DIR-AFTER-TOOL") {
		t.Fatalf("expected after_tool HideTools and SystemDirectives on step 2, got tools=%+v instr=%q", mock.reqs[1].Tools, mock.reqs[1].Instructions)
	}
}

// TestOutputPolicyAndToolPermissionsAndSchemas verifies OutputPolicy filtering, permission checks, and tool input/output schemas.
func TestOutputPolicyAndToolPermissionsAndSchemas(t *testing.T) {
	mem := store.NewMemoryStore()
	_ = mem.PutSession(context.Background(), &contract.SessionRecord{
		ID: "op1", Metadata: map[string]any{"raw_agent_metadata": "secret", "keep": "yes"},
	})
	mock := &scriptedLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "p1", Name: "secret_op", Arguments: map[string]any{}}}},
		{ToolCalls: []llm.ToolCall{{ID: "s1", Name: "strict_tool", Arguments: map[string]any{"ok": 1, "extra": true}}}},
		{ToolCalls: []llm.ToolCall{{ID: "s2", Name: "strict_tool", Arguments: map[string]any{"ok": 1}}}},
		{Text: "done", Reasoning: "secret thought"},
	}}
	perm := "admin:write"
	readPerm := "read:only"
	agent, _ := NewAgent(Config{
		Agent:          agentir.AgentSpec{Name: "pol", Model: "m"},
		LLM:            mock,
		Store:          mem,
		AgentPrincipal: &contract.AgentRuntimePrincipal{Subject: "bot", Permissions: []string{"read:only"}},
		Tools: map[string]ToolBinding{
			"secret_op": {
				Schema:  contract.ToolSchema{Name: "secret_op"},
				Options: &agentir.ToolOptionsSpec{Permission: &perm},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					t.Fatalf("secret_op must be blocked by permission check")
					return contract.ToolCallResult{}, nil
				}),
			},
			"strict_tool": {
				Options: &agentir.ToolOptionsSpec{Permission: &readPerm},
				Schema: contract.ToolSchema{
					Name: "strict_tool",
					InputSchema: map[string]any{
						"type":                 "object",
						"required":             []string{"ok"},
						"additionalProperties": false,
						"properties":           map[string]any{"ok": map[string]any{"type": "integer"}},
					},
				},
				OutputSchema: map[string]any{"type": "object", "required": []string{"status"}},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					return contract.ToolCallResult{Output: map[string]any{"wrong": 1}}, nil
				}),
			},
		},
	})
	var events []string
	var toolErrs []string
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "rp", SessionID: "op1", Input: "go"}, func(ev contract.StreamEvent) {
		events = append(events, ev.Type)
		if ev.Type == "tool.result" && ev.Data["is_error"] == true {
			toolErrs = append(toolErrs, ev.Data["name"].(string))
		}
	})
	if err != nil || res.Status != contract.StatusDone || res.Metadata != nil {
		t.Fatalf("unexpected OutputPolicy/perm run result: %+v err=%v", res, err)
	}
	assertPermissionsAndSchemas(t, mem, mock, toolErrs)
}

// assertPermissionsAndSchemas checks schema filtering, raw metadata stripping, and call-time/schema rejections.
func assertPermissionsAndSchemas(t *testing.T, mem *store.MemoryStore, mock *scriptedLLM, toolErrs []string) {
	t.Helper()
	for _, tool := range mock.reqs[0].Tools {
		if tool.Name == "secret_op" {
			t.Fatalf("expected secret_op filtered from LLM tool schemas")
		}
	}
	if len(toolErrs) != 3 {
		t.Fatalf("expected 3 tool errors (permission + input schema + output schema), got %v", toolErrs)
	}
	saved, _ := mem.GetSession(context.Background(), "op1")
	if _, hasRaw := saved.Metadata["raw_agent_metadata"]; hasRaw {
		t.Fatalf("expected raw_agent_metadata stripped by DefaultOutputPolicy, got %+v", saved.Metadata)
	}
}

// recordingPhaseHooks captures all hook phase invocations across parent and inherited child agents.
type recordingPhaseHooks struct {
	agents []string
}

// RunPhase records the invoking agent name.
func (r *recordingPhaseHooks) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	r.agents = append(r.agents, req.AgentName+":"+req.Phase)
	return contract.HookResponse{}, nil
}

// TestSubagentHookAndSuspendPropagationAndRunner verifies hook inheritance, suspend/resume propagation, and SubAgentRunner.
func TestSubagentHookAndSuspendPropagationAndRunner(t *testing.T) {
	mem := store.NewMemoryStore()
	childHooks := &recordingPhaseHooks{}
	child, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "child", Model: "m"},
		Store: mem,
		LLM: &scriptedLLM{steps: []llm.StreamResult{
			{ToolCalls: []llm.ToolCall{{ID: "cap", Name: "approve_me", Arguments: map[string]any{}}}},
			{Text: "child-approved-answer"},
		}},
		Tools: map[string]ToolBinding{
			"approve_me": {
				Schema:  contract.ToolSchema{Name: "approve_me"},
				Options: &agentir.ToolOptionsSpec{Approval: agentir.StringApproval("Approve child tool")},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					return contract.ToolCallResult{Output: "ok"}, nil
				}),
			},
		},
	})
	parent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "parent", Model: "m", Subagents: []string{"child"}},
		Store: mem,
		Hooks: childHooks,
		LLM: &scriptedLLM{steps: []llm.StreamResult{
			{ToolCalls: []llm.ToolCall{{ID: "call_sub", Name: "child", Arguments: map[string]any{"input": "do it"}}}},
			{Text: "final-parent"},
		}},
		Subagents: map[string]SubagentBinding{"child": {Name: "child", Runnable: child}},
	})

	r1, err := parent.Run(context.Background(), contract.RunRequest{RunID: "p1", SessionID: "ps1", Input: "go"}, nil)
	if err != nil || r1.Status != contract.StatusSuspended || r1.Suspend.Reason != "approval" {
		t.Fatalf("expected propagated child approval suspend, got %+v err=%v", r1, err)
	}
	r2, err := parent.Resume(context.Background(), contract.ResumeRequest{
		RunID: "p1", SessionID: "ps1", ContinuationID: r1.Suspend.ContinuationID, Payload: map[string]any{"approved": true},
	}, nil)
	if err != nil || r2.Status != contract.StatusDone || r2.Text != "final-parent" {
		t.Fatalf("expected parent completion after child resume, got %+v err=%v", r2, err)
	}
	assertChildHookInherited(t, childHooks.agents)
	assertSubAgentRunnerLifecycle(t)
}

// assertChildHookInherited confirms parent hooks executed on behalf of the child agent.
func assertChildHookInherited(t *testing.T, entries []string) {
	t.Helper()
	for _, e := range entries {
		if strings.HasPrefix(e, "child:") {
			return
		}
	}
	t.Fatalf("expected child agent hook invocations inherited from parent, got %v", entries)
}

// assertSubAgentRunnerLifecycle checks Start, Run, Close, and MaxSubagentDepth enforcement on SubAgentRunner.
func assertSubAgentRunnerLifecycle(t *testing.T) {
	t.Helper()
	child, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "ephemeral", Model: "m"},
		LLM:   &scriptedLLM{steps: []llm.StreamResult{{Text: "sub-done"}}},
	})
	runner, err := NewSubAgentRunner(SubAgentOptions{Name: "eph", Runnable: child, ParentRunID: "r", ParentSessionID: "s", RequestTimeout: time.Second})
	if err != nil {
		t.Fatalf("NewSubAgentRunner: %v", err)
	}
	if _, err := runner.Run(context.Background(), "early", nil); err == nil {
		t.Fatalf("expected error running before Start")
	}
	if err := runner.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	res, err := runner.Run(context.Background(), "hi", nil)
	if err != nil || res.Text != "sub-done" {
		t.Fatalf("unexpected runner result: %+v err=%v", res, err)
	}
	deepCtx := withSubagentDepth(context.Background(), MaxSubagentDepth)
	if _, err := runner.Run(deepCtx, "too deep", nil); err == nil {
		t.Fatalf("expected MaxSubagentDepth error")
	}
	_ = runner.Close(context.Background())
	if _, err := runner.Run(context.Background(), "closed", nil); err == nil {
		t.Fatalf("expected error running after Close")
	}
}

// TestTokenPolicyReductionDryRunAndBudget verifies KeepRecentTurns, MaxToolResultChars, ToolSelector, RequestTransform, DryRun, and budget error.
func TestTokenPolicyReductionDryRunAndBudget(t *testing.T) {
	msgs := []contract.Message{
		{Role: "system", Content: []contract.ContentPart{{Type: "text", Text: "SYS"}}},
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "old turn"}}},
		{Role: "assistant", Content: []contract.ContentPart{{Type: "text", Text: "old reply"}}},
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "latest turn"}}},
		{Role: "tool", Name: "fetch", ToolCallID: "t1", Content: []contract.ContentPart{{Type: "text", Text: strings.Repeat("Z", 80)}}},
	}
	tools := []contract.ToolSchema{{Name: "keep"}, {Name: "drop"}}
	policy := &contract.TokenPolicy{
		MaxInputTokens:     5,
		KeepRecentTurns:    1,
		MaxToolResultChars: 10,
		DryRun:             true,
		ToolSelector: func(_ context.Context, _ []contract.Message, ts []contract.ToolSchema) ([]contract.ToolSchema, error) {
			return ts[:1], nil
		},
		RequestTransform: func(_ context.Context, ms []contract.Message, ts []contract.ToolSchema) ([]contract.Message, []contract.ToolSchema, error) {
			return ms, ts, nil
		},
	}
	outMsgs, outTools, rep, err := applyTokenPolicy(context.Background(), policy, msgs, tools, "sess1")
	if err != nil || !rep.Exceeded || !rep.DryRun || rep.TruncatedToolResults != 1 || rep.RemovedTools != 1 || len(outTools) != 1 {
		t.Fatalf("unexpected dry-run token policy result: rep=%+v tools=%v err=%v", rep, outTools, err)
	}
	if !strings.HasSuffix(outMsgs[len(outMsgs)-1].Content[0].Text, truncatedToolSuffix) {
		t.Fatalf("expected truncated tool suffix, got %q", outMsgs[len(outMsgs)-1].Content[0].Text)
	}
	// Turning off DryRun must return *contract.TokenBudgetExceededError.
	policy.DryRun = false
	_, _, _, err = applyTokenPolicy(context.Background(), policy, msgs, tools, "sess1")
	var budgetErr *contract.TokenBudgetExceededError
	if !errors.As(err, &budgetErr) || budgetErr.Kind != "input" {
		t.Fatalf("expected TokenBudgetExceededError, got %v", err)
	}
}
