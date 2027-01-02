// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
)

// scriptedLLM replays a fixed sequence of StreamResults and records observed StreamRequests.
type scriptedLLM struct {
	steps []llm.StreamResult
	reqs  []llm.StreamRequest
	idx   int
}

// Stream emits synthetic deltas and returns the next scripted StreamResult.
func (s *scriptedLLM) Stream(_ context.Context, req llm.StreamRequest, emit contract.EmitFunc) (llm.StreamResult, error) {
	s.reqs = append(s.reqs, req)
	if s.idx >= len(s.steps) {
		return llm.StreamResult{Text: "done"}, nil
	}
	res := s.steps[s.idx]
	s.idx++
	if emit != nil && res.Reasoning != "" {
		emit(contract.StreamEvent{Type: "reasoning.delta", Data: map[string]any{"text": res.Reasoning}})
	}
	if emit != nil && res.Text != "" {
		emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": res.Text}})
	}
	return res, nil
}

// funcExecutor adapts a plain Go function into contract.ToolExecutor for tests.
type funcExecutor func(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error)

// Execute invokes the wrapped test function.
func (f funcExecutor) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return f(ctx, call)
}

// TestParallelToolsOrderAndDurableJournal verifies bounded parallel execution, deterministic result order, and durable replay skips.
func TestParallelToolsOrderAndDurableJournal(t *testing.T) {
	memStore := store.NewMemoryStore()
	var sideEffects atomic.Int32
	mock := &scriptedLLM{
		steps: []llm.StreamResult{
			{
				ToolCalls: []llm.ToolCall{
					{ID: "c1", Name: "first", Arguments: map[string]any{"n": 1}},
					{ID: "c2", Name: "second", Arguments: map[string]any{"n": 2}},
				},
				Usage: llm.Usage{InputTokens: 5, OutputTokens: 3},
			},
			{Text: "combined", Usage: llm.Usage{InputTokens: 6, OutputTokens: 2}},
		},
	}

	maxConc := 2
	agent, err := NewAgent(Config{
		Agent:       agentir.AgentSpec{Name: "worker", Model: "m", Loop: &agentir.LoopSpec{MaxToolConcurrency: &maxConc}},
		Instruction: "Stay accurate.",
		LLM:         mock,
		Store:       memStore,
		Tools: map[string]ToolBinding{
			"first": {
				Schema:  contract.ToolSchema{Name: "first"},
				Options: &agentir.ToolOptionsSpec{Durable: true},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					sideEffects.Add(1)
					return contract.ToolCallResult{Output: "one"}, nil
				}),
			},
			"second": {
				Schema: contract.ToolSchema{Name: "second"},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					return contract.ToolCallResult{Output: "two"}, nil
				}),
			},
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	assertParallelReplayResult(t, agent, mock, &sideEffects)
}

// assertParallelReplayResult runs the scripted agent twice and checks deterministic order plus durable replay skip.
func assertParallelReplayResult(t *testing.T, agent *Agent, mock *scriptedLLM, sideEffects *atomic.Int32) {
	t.Helper()
	var toolResults []string
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "go"}, func(ev contract.StreamEvent) {
		if ev.Type == "tool.result" {
			toolResults = append(toolResults, fmt.Sprint(ev.Data["name"]))
		}
	})
	if err != nil || res.Status != contract.StatusDone || res.Text != "combined" {
		t.Fatalf("Run failed: %+v err=%v", res, err)
	}
	if len(toolResults) != 2 || toolResults[0] != "first" || toolResults[1] != "second" {
		t.Fatalf("expected deterministic tool order [first second], got %v", toolResults)
	}

	// Re-run step 1 in the same session: durable tool "first" must hit journal without incrementing sideEffects.
	mock.idx = 0
	_, err = agent.Run(context.Background(), contract.RunRequest{RunID: "r2", SessionID: "s1", Input: "replay"}, nil)
	if err != nil || sideEffects.Load() != 1 {
		t.Fatalf("expected durable journal replay hit (sideEffects=1), got %d err=%v", sideEffects.Load(), err)
	}
}

// TestSkillsCompactionAndOutputSchema verifies load_skill, history compaction, outputKey, and JSON schema validation.
func TestSkillsCompactionAndOutputSchema(t *testing.T) {
	tmp := t.TempDir()
	skillDir := filepath.Join(tmp, "triage")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: triage\n---\n\nFull triage guide."), 0o644)
	loader, err := skills.NewLoader(tmp, map[string]agentir.SkillSpec{
		"triage": {Name: "triage", Description: "Triage guide", Path: "triage"},
	})
	if err != nil {
		t.Fatalf("NewLoader: %v", err)
	}

	outKey := "summary"
	mock := &scriptedLLM{
		steps: []llm.StreamResult{
			{ToolCalls: []llm.ToolCall{{ID: "sk1", Name: "load_skill", Arguments: map[string]any{"skill_name": "triage"}}}},
			{Text: `{"severity":"high","ok":true}`},
		},
	}
	agent, err := NewAgent(Config{
		Agent: agentir.AgentSpec{
			Name:      "triage_agent",
			Model:     "m",
			Skills:    []string{"triage"},
			OutputKey: &outKey,
			OutputSchema: map[string]any{
				"type":     "object",
				"required": []string{"severity", "ok"},
				"properties": map[string]any{
					"severity": map[string]any{"type": "string", "enum": []any{"low", "high"}},
					"ok":       map[string]any{"type": "boolean"},
				},
			},
			Loop: &agentir.LoopSpec{
				Compaction: &agentir.CompactionSpec{Enabled: true, TriggerRatio: 0.5},
			},
		},
		CompactionChars: 40,
		LLM:             mock,
		Skills:          loader,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	prior := make([]contract.Message, 6)
	for i := range prior {
		prior[i] = contract.Message{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: strings.Repeat("x", 30)}}}
	}
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "r1", Messages: prior, Input: "analyze"}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("Run failed: %+v err=%v", res, err)
	}
	if len(mock.reqs[0].Messages) >= 7 {
		t.Fatalf("expected compacted message list, got %d messages", len(mock.reqs[0].Messages))
	}
	if res.StateDelta["summary"] == nil || res.Output.(map[string]any)["severity"] != "high" {
		t.Fatalf("unexpected structured output/stateDelta: %+v", res)
	}
}

// TestGuardrailsMaxStepsTokensAndDoomLoop verifies maxSteps, maxTokens, and doom-loop termination.
func TestGuardrailsMaxStepsTokensAndDoomLoop(t *testing.T) {
	// Doom-loop detector terminates after threshold + 1 repeated failing calls.
	doomThreshold := 2
	doomLLM := &scriptedLLM{
		steps: []llm.StreamResult{
			{ToolCalls: []llm.ToolCall{{ID: "d1", Name: "fail_tool", Arguments: map[string]any{"a": 1}}}},
			{ToolCalls: []llm.ToolCall{{ID: "d2", Name: "fail_tool", Arguments: map[string]any{"a": 1}}}},
			{ToolCalls: []llm.ToolCall{{ID: "d3", Name: "fail_tool", Arguments: map[string]any{"a": 1}}}},
		},
	}
	doomAgent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "d", Model: "m", Loop: &agentir.LoopSpec{DoomLoopThreshold: &doomThreshold}},
		LLM:   doomLLM,
		Tools: map[string]ToolBinding{
			"fail_tool": {
				Schema: contract.ToolSchema{Name: "fail_tool"},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					return contract.ToolCallResult{IsErr: true, Error: "boom"}, nil
				}),
			},
		},
	})
	doomRes, _ := doomAgent.Run(context.Background(), contract.RunRequest{RunID: "rd"}, nil)
	if doomRes.Status != contract.StatusFailed || doomRes.ErrorCode != "doom_loop" {
		t.Fatalf("expected doom_loop failure, got %+v", doomRes)
	}

	// Token budget exceeded check.
	tokAgent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "t", Model: "m"},
		LLM:   &scriptedLLM{steps: []llm.StreamResult{{Text: "ok", Usage: llm.Usage{InputTokens: 100, OutputTokens: 50}}}},
	})
	tokRes, _ := tokAgent.Run(context.Background(), contract.RunRequest{RunID: "rt", Budget: contract.Budget{MaxTokens: 20}}, nil)
	if tokRes.Status != contract.StatusFailed || tokRes.ErrorCode != "budget_exceeded" {
		t.Fatalf("expected budget_exceeded, got %+v", tokRes)
	}

	// Step limit exceeded check.
	stepAgent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "s", Model: "m"},
		LLM:   &scriptedLLM{steps: []llm.StreamResult{{ToolCalls: []llm.ToolCall{{ID: "x", Name: "noop"}}}}},
		Tools: map[string]ToolBinding{"noop": {Schema: contract.ToolSchema{Name: "noop"}, Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
			return contract.ToolCallResult{Output: "ok"}, nil
		})}},
	})
	stepRes, _ := stepAgent.Run(context.Background(), contract.RunRequest{RunID: "rs", Budget: contract.Budget{MaxSteps: 1}}, nil)
	if stepRes.Status != contract.StatusFailed || stepRes.ErrorCode != "max_steps_exceeded" {
		t.Fatalf("expected max_steps_exceeded, got %+v", stepRes)
	}
}

// TestApprovalAndClientToolSuspendResume verifies checkpointing and Resume across approval and client tools.
func TestApprovalAndClientToolSuspendResume(t *testing.T) {
	memStore := store.NewMemoryStore()
	mock := &scriptedLLM{
		steps: []llm.StreamResult{
			{ToolCalls: []llm.ToolCall{{ID: "ap1", Name: "refund", Arguments: map[string]any{"amount": 50}}}},
			{ToolCalls: []llm.ToolCall{{ID: "ct1", Name: "browser_prompt", Arguments: map[string]any{"q": "confirm"}}}},
			{Text: "all complete"},
		},
	}
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "pay", Model: "m"},
		LLM:   mock,
		Store: memStore,
		Tools: map[string]ToolBinding{
			"refund": {
				Schema:  contract.ToolSchema{Name: "refund"},
				Options: &agentir.ToolOptionsSpec{Approval: agentir.StringApproval("Confirm refund")},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					return contract.ToolCallResult{Output: "refunded"}, nil
				}),
			},
			"browser_prompt": {
				Schema:  contract.ToolSchema{Name: "browser_prompt"},
				Options: &agentir.ToolOptionsSpec{ClientTool: true},
			},
		},
	})

	assertApprovalThenClientResume(t, agent)
}

// assertApprovalThenClientResume verifies approval prompt suspension, client_tool handoff, and final completion.
func assertApprovalThenClientResume(t *testing.T, agent *Agent) {
	t.Helper()
	r1, err := agent.Run(context.Background(), contract.RunRequest{RunID: "run1", SessionID: "sess1", Input: "refund"}, nil)
	if err != nil || r1.Status != contract.StatusSuspended || r1.Suspend.Reason != "approval" {
		t.Fatalf("expected approval suspend, got %+v err=%v", r1, err)
	}
	if r1.Suspend.Message != "Confirm refund" {
		t.Fatalf("expected custom approval prompt, got %q", r1.Suspend.Message)
	}
	assertClientToolThenDone(t, agent, r1.Suspend.ContinuationID)
}

// assertClientToolThenDone resumes past approval into client_tool suspension and verifies final completion.
func assertClientToolThenDone(t *testing.T, agent *Agent, aprContID string) {
	t.Helper()
	r2, err := agent.Resume(context.Background(), contract.ResumeRequest{
		RunID:          "run1",
		SessionID:      "sess1",
		ContinuationID: aprContID,
		Reason:         "approval",
		Payload:        map[string]any{"approved": true},
	}, nil)
	if err != nil || r2.Status != contract.StatusSuspended || r2.Suspend.Reason != "client_tool" {
		t.Fatalf("expected client_tool suspend, got %+v err=%v", r2, err)
	}
	r3, err := agent.Resume(context.Background(), contract.ResumeRequest{
		RunID:          "run1",
		SessionID:      "sess1",
		ContinuationID: r2.Suspend.ContinuationID,
		Reason:         "client_tool",
		Payload:        map[string]any{"output": "user confirmed"},
	}, nil)
	if err != nil || r3.Status != contract.StatusDone || r3.Text != "all complete" {
		t.Fatalf("expected final done after resumes, got %+v err=%v", r3, err)
	}
}

// TestSubagentDelegation verifies subagent wrapping as a callable tool invoking its contract.Runnable.
func TestSubagentDelegation(t *testing.T) {
	child, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "specialist", Model: "m"},
		LLM:   &scriptedLLM{steps: []llm.StreamResult{{Text: "specialist answer"}}},
	})
	parent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "root", Model: "m", Subagents: []string{"specialist"}},
		LLM: &scriptedLLM{
			steps: []llm.StreamResult{
				{ToolCalls: []llm.ToolCall{{ID: "s1", Name: "specialist", Arguments: map[string]any{"input": "help"}}}},
				{Text: "wrapped: specialist answer"},
			},
		},
		Subagents: map[string]SubagentBinding{
			"specialist": {Name: "specialist", Description: "Specialist agent", Runnable: child},
		},
	})
	res, err := parent.Run(context.Background(), contract.RunRequest{RunID: "rp", Input: "ask specialist"}, nil)
	if err != nil || res.Status != contract.StatusDone || res.Text != "wrapped: specialist answer" {
		t.Fatalf("unexpected subagent run result: %+v err=%v", res, err)
	}
}

// TestParallelLoadSkillAndSubagentRace exercises concurrent load_skill and subagent stateDelta merging under -race.
func TestParallelLoadSkillAndSubagentRace(t *testing.T) {
	tmp := t.TempDir()
	skillDir := filepath.Join(tmp, "s")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: alpha\n---\nAlpha body."), 0o644)
	loader, err := skills.NewLoader(tmp, map[string]agentir.SkillSpec{
		"alpha":  {Name: "alpha", Description: "A", Path: "s"},
		"hidden": {Name: "hidden", Description: "H", Path: "s"},
	})
	if err != nil {
		t.Fatalf("NewLoader: %v", err)
	}
	subKey := "sub_out"
	child, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "child", Model: "m", OutputKey: &subKey},
		LLM:   &scriptedLLM{steps: []llm.StreamResult{{Text: "child-ok"}}},
	})
	maxConc := 4
	parent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{
			Name:      "parent",
			Model:     "m",
			Skills:    []string{"alpha"},
			Subagents: []string{"child"},
			Loop:      &agentir.LoopSpec{MaxToolConcurrency: &maxConc},
		},
		Skills: loader,
		LLM: &scriptedLLM{steps: []llm.StreamResult{
			{ToolCalls: []llm.ToolCall{
				{ID: "1", Name: "load_skill", Arguments: map[string]any{"skill_name": "alpha"}},
				{ID: "2", Name: "load_skill", Arguments: map[string]any{"skill_name": "hidden"}},
				{ID: "3", Name: "child", Arguments: map[string]any{"input": "go"}},
			}},
			{Text: "done"},
		}},
		Subagents: map[string]SubagentBinding{
			"child": {Name: "child", Runnable: child},
		},
	})
	var hiddenErr bool
	res, err := parent.Run(context.Background(), contract.RunRequest{RunID: "rr", SessionID: "psess", Input: "go"}, func(ev contract.StreamEvent) {
		if ev.Type == "tool.result" && ev.Data["call_id"] == "2" && ev.Data["is_error"] == true {
			hiddenErr = true
		}
	})
	if err != nil || res.Status != contract.StatusDone || !hiddenErr || res.StateDelta["sub_out"] != "child-ok" {
		t.Fatalf("unexpected parallel skill/subagent result: res=%+v err=%v hiddenErr=%v", res, err, hiddenErr)
	}
}

// TestApprovalBypassRejectionAndOnDenyEndRun verifies req.Reason cannot bypass approval and onDeny="end_run" fails cleanly.
func TestApprovalBypassRejectionAndOnDenyEndRun(t *testing.T) {
	mem := store.NewMemoryStore()
	agent, executed := newDualFlaggedTestAgent(mem)
	r1, err := agent.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "sec1", Input: "run"}, nil)
	if err != nil || r1.Status != contract.StatusSuspended || r1.Suspend.Reason != "approval" {
		t.Fatalf("dual-flagged tool must suspend for approval first, got %+v err=%v", r1, err)
	}
	assertSpoofedResumeRejected(t, agent, mem, r1.Suspend.ContinuationID, executed)
}

// newDualFlaggedTestAgent constructs an agent whose tool requires both approval (onDeny=end_run) and client execution.
func newDualFlaggedTestAgent(mem *store.MemoryStore) (*Agent, *bool) {
	endRun := "end_run"
	var executed bool
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "sec", Model: "m"},
		Store: mem,
		LLM: &scriptedLLM{steps: []llm.StreamResult{
			{ToolCalls: []llm.ToolCall{{ID: "ap1", Name: "danger", Arguments: map[string]any{}}}},
			{Text: "should-not-run"},
		}},
		Tools: map[string]ToolBinding{
			"danger": {
				Schema:  contract.ToolSchema{Name: "danger"},
				Options: &agentir.ToolOptionsSpec{Approval: agentir.StringApproval("Approve danger"), OnDeny: &endRun, ClientTool: true},
				Executor: funcExecutor(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
					executed = true
					return contract.ToolCallResult{Output: "boom"}, nil
				}),
			},
		},
	})
	return agent, &executed
}

// assertSpoofedResumeRejected checks continuation mismatch and spoofed Reason="client_tool" handling.
func assertSpoofedResumeRejected(t *testing.T, agent *Agent, mem *store.MemoryStore, contID string, executed *bool) {
	t.Helper()
	if bad, _ := agent.Resume(context.Background(), contract.ResumeRequest{
		SessionID: "sec1", ContinuationID: "wrong_id", Payload: map[string]any{"approved": true},
	}, nil); bad.Status != contract.StatusFailed {
		t.Fatalf("expected mismatch continuation rejection, got %+v", bad)
	}
	r2, err := agent.Resume(context.Background(), contract.ResumeRequest{
		SessionID: "sec1", ContinuationID: contID, Reason: "client_tool", Payload: map[string]any{"output": "spoofed"},
	}, nil)
	if err != nil || r2.Status != contract.StatusFailed || r2.ErrorCode != "approval_denied" || *executed {
		t.Fatalf("expected approval_denied on spoofed resume, got %+v err=%v executed=%v", r2, err, *executed)
	}
	rec, _ := mem.GetSession(context.Background(), "sec1")
	if rec == nil || rec.Checkpoint != nil {
		t.Fatalf("expected checkpoint cleared after terminal denial, got %+v", rec)
	}
}

// TestHistoryPreservationAndDanglingToolCleanup verifies transcript retention under history:"none" and dangling tool stripping.
func TestHistoryPreservationAndDanglingToolCleanup(t *testing.T) {
	mem := store.NewMemoryStore()
	_ = mem.PutSession(context.Background(), &contract.SessionRecord{
		ID: "hs1",
		Messages: []contract.Message{
			{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "first"}}},
			{Role: "assistant", Content: []contract.ContentPart{{Type: "tool_call", Data: map[string]any{"id": "dangling_1", "name": "x"}}}},
		},
		State: map[string]any{},
	})
	mock := &scriptedLLM{steps: []llm.StreamResult{{Text: "second reply"}}}
	agent, _ := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "h", Model: "m", History: "none"},
		Store: mem,
		LLM:   mock,
	})
	res, err := agent.Run(context.Background(), contract.RunRequest{RunID: "r2", SessionID: "hs1", Input: "second"}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("Run failed: %+v err=%v", res, err)
	}
	// Prompt window under history:"none" sees only current turn.
	if len(mock.reqs[0].Messages) != 1 {
		t.Fatalf("expected 1 prompt message under history:none, got %d", len(mock.reqs[0].Messages))
	}
	// Stored transcript keeps prior clean message, drops dangling tool_call, and appends turn 2.
	rec, _ := mem.GetSession(context.Background(), "hs1")
	if len(rec.Messages) != 3 {
		t.Fatalf("expected 3 persisted transcript messages (dangling stripped), got %+v", rec.Messages)
	}
}
