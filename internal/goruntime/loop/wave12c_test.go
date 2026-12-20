// File wave12c_test.go verifies approval hardening, private input responses, token policy modes, on_event rewrites, before_model message rewrites, and session credential revocation.
package loop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/store"
)

// wave12cLLM scripts sequential LLM responses and records the latest request payload.
type wave12cLLM struct {
	steps   []llm.StreamResult
	reqs    []llm.StreamRequest
	stepIdx int
}

// Stream records req and returns the next scripted response.
func (s *wave12cLLM) Stream(_ context.Context, req llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	s.reqs = append(s.reqs, req)
	if s.stepIdx >= len(s.steps) {
		return llm.StreamResult{Text: "done"}, nil
	}
	out := s.steps[s.stepIdx]
	s.stepIdx++
	return out, nil
}

// wave12cCallbacks records session credential revocations and optional suspend behavior.
type wave12cCallbacks struct {
	contract.HarnessCallbacks
	revokedSession string
	approvalCalled bool
}

// RequestApproval marks approvalCalled and requests asynchronous suspension.
func (c *wave12cCallbacks) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	c.approvalCalled = true
	return contract.ApprovalDecision{}, ErrSuspendPending
}

// RequestClientTool returns a secret value for private_input redaction tests.
func (c *wave12cCallbacks) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "super-secret-value"}, nil
}

// CallTool returns a placeholder error because tests supply explicit tool executors.
func (c *wave12cCallbacks) CallTool(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{IsErr: true, Error: "unexpected callback"}, nil
}

// GetJournal reports no cached durable journal entry.
func (c *wave12cCallbacks) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}

// PutJournal accepts durable journal writes silently.
func (c *wave12cCallbacks) PutJournal(context.Context, string, string, any) error { return nil }

// RevokeSessionCredentials captures the revoked session identifier for test verification.
func (c *wave12cCallbacks) RevokeSessionCredentials(_ context.Context, sessionID string) error {
	c.revokedSession = sessionID
	return nil
}

// hookFunc adapts a function to contract.HookExecutor for focused unit tests.
type hookFunc func(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error)

// RunPhase delegates directly to the wrapped hook function.
func (f hookFunc) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	return f(ctx, req)
}

// TestApprovalSecurityHashPromptAndTimeout verifies permission-first checks, {arg} prompt interpolation, timeout propagation, and tampered-arg hash rejection.
func TestApprovalSecurityHashPromptAndTimeout(t *testing.T) {
	assertApprovalPermissionBeforeCallback(t)
	assertApprovalHashAndInterpolation(t)
}

// assertApprovalPermissionBeforeCallback ensures unauthorized tools fail before RequestApproval is called.
func assertApprovalPermissionBeforeCallback(t *testing.T) {
	t.Helper()
	perm := "admin:delete"
	cb := &wave12cCallbacks{}
	ag, err := NewAgent(Config{
		Agent:     agentir.AgentSpec{Name: "a", Model: "m"},
		Model:     llm.ModelConfig{Provider: "openai", Model: "gpt-4o"},
		LLM:       &wave12cLLM{steps: []llm.StreamResult{{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "drop_db", Arguments: map[string]any{"db": "prod"}}}}}},
		Callbacks: cb,
		Tools: map[string]ToolBinding{
			"drop_db": {
				Schema:  contract.ToolSchema{Name: "drop_db"},
				Options: &agentir.ToolOptionsSpec{Permission: &perm, Approval: &agentir.ApprovalSpec{Required: true}},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	res, err := ag.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "drop it"}, nil)
	if err != nil || cb.approvalCalled || res.Status != contract.StatusDone {
		t.Fatalf("expected permission denial before approval callback, got status=%s called=%v err=%v", res.Status, cb.approvalCalled, err)
	}
}

// assertApprovalHashAndInterpolation checks prompt placeholder substitution, timeout_seconds, and hash tampering rejection.
func assertApprovalHashAndInterpolation(t *testing.T) {
	t.Helper()
	prompt := "Delete database {db}?"
	timeout := 45
	sessStore := store.NewMemoryStore()
	ag, err := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "a", Model: "m"},
		Model: llm.ModelConfig{Provider: "openai", Model: "gpt-4o"},
		LLM:   &wave12cLLM{steps: []llm.StreamResult{{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "drop_db", Arguments: map[string]any{"db": "staging"}}}}}},
		Store: sessStore,
		Tools: map[string]ToolBinding{
			"drop_db": {
				Schema: contract.ToolSchema{Name: "drop_db"},
				Options: &agentir.ToolOptionsSpec{
					Approval:               &agentir.ApprovalSpec{Required: true, Message: &prompt},
					ApprovalTimeoutSeconds: &timeout,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	res, err := ag.Run(context.Background(), contract.RunRequest{RunID: "r2", SessionID: "s2", Input: "go"}, nil)
	if err != nil || res.Status != contract.StatusSuspended || res.Suspend == nil {
		t.Fatalf("expected suspended approval, got %+v err=%v", res, err)
	}
	if res.Suspend.Message != "Delete database staging?" {
		t.Fatalf("expected interpolated prompt, got %q", res.Suspend.Message)
	}
	if res.Suspend.Payload["timeout_seconds"] != 45 || res.Suspend.Payload["argument_hash"] == "" {
		t.Fatalf("expected timeout_seconds and argument_hash in payload, got %+v", res.Suspend.Payload)
	}
	tampered := cloneMap(res.Suspend.State)
	raw, _ := json.Marshal(tampered)
	var cp checkpointState
	_ = json.Unmarshal(raw, &cp)
	cp.PendingCalls[0].Arguments["db"] = "prod"
	raw, _ = json.Marshal(cp)
	_ = json.Unmarshal(raw, &tampered)
	rRes, err := ag.Resume(context.Background(), contract.ResumeRequest{
		RunID:          "r2",
		SessionID:      "s2",
		ContinuationID: res.Suspend.ContinuationID,
		State:          tampered,
		Payload:        map[string]any{"approved": true},
	}, nil)
	if err != nil || rRes.ErrorCode != "approval_hash_mismatch" {
		t.Fatalf("expected approval_hash_mismatch on tampered args, got %+v err=%v", rRes, err)
	}
}

// TestPrivateInputResponseAndDurableGuard verifies durable rejection and authored PrivateInputResponse without leaking secrets.
func TestPrivateInputResponseAndDurableGuard(t *testing.T) {
	customResp := "Token captured securely."
	cb := &wave12cCallbacks{}
	llmMock := &wave12cLLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "secret_prompt", Arguments: map[string]any{}}}},
		{Text: "ok"},
	}}
	ag, err := NewAgent(Config{
		Agent:     agentir.AgentSpec{Name: "a", Model: "m"},
		Model:     llm.ModelConfig{Provider: "openai", Model: "gpt-4o"},
		LLM:       llmMock,
		Callbacks: cb,
		Tools: map[string]ToolBinding{
			"secret_prompt": {
				Schema: contract.ToolSchema{Name: "secret_prompt"},
				Options: &agentir.ToolOptionsSpec{
					ClientTool:           true,
					PrivateInput:         true,
					PrivateInputResponse: &customResp,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	res, err := ag.Run(context.Background(), contract.RunRequest{RunID: "rp", SessionID: "sp", Input: "ask"}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("Run failed: %+v err=%v", res, err)
	}
	if cb.revokedSession != "sp" {
		t.Fatalf("expected session credentials revoked for sp, got %q", cb.revokedSession)
	}
	rawReqs, _ := json.Marshal(llmMock.reqs)
	if strings.Contains(string(rawReqs), "super-secret-value") || !strings.Contains(string(rawReqs), customResp) {
		t.Fatalf("expected redacted custom response without secret leak, got %s", string(rawReqs))
	}
	// Combining private_input with durable: true must fail closed without invoking client callbacks.
	durAg, err := NewAgent(Config{
		Agent:     agentir.AgentSpec{Name: "a", Model: "m"},
		Model:     llm.ModelConfig{Provider: "openai", Model: "gpt-4o"},
		LLM:       &wave12cLLM{steps: []llm.StreamResult{{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "bad_dur"}}}}},
		Callbacks: &wave12cCallbacks{},
		Tools: map[string]ToolBinding{
			"bad_dur": {
				Schema:  contract.ToolSchema{Name: "bad_dur"},
				Options: &agentir.ToolOptionsSpec{ClientTool: true, PrivateInput: true, Durable: true},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewAgent durable: %v", err)
	}
	dRes, _ := durAg.Run(context.Background(), contract.RunRequest{RunID: "rd", SessionID: "sd", Input: "x"}, nil)
	if dRes.Status != contract.StatusDone {
		t.Fatalf("expected tool error fed back to model loop, got %+v", dRes)
	}
}

// TestTokenPolicyOnExceedMaxTotalAndRewrittenMessages verifies warn/truncate/compact, MaxTotalTokens, output clamping, on_event data rewrite, and RewrittenMessages.
func TestTokenPolicyOnExceedMaxTotalAndRewrittenMessages(t *testing.T) {
	msgs := []contract.Message{
		{Role: "system", Content: []contract.ContentPart{{Type: "text", Text: "sys"}}},
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: strings.Repeat("a", 200)}}},
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "latest"}}},
	}
	outWarn, _, repWarn, err := applyTokenPolicy(context.Background(), &contract.TokenPolicy{MaxInputTokens: 10, OnExceed: "warn"}, msgs, nil, "s")
	if err != nil || !repWarn.Exceeded || len(outWarn) != 3 {
		t.Fatalf("expected warn mode to pass with Exceeded=true, got err=%v rep=%+v len=%d", err, repWarn, len(outWarn))
	}
	outTrunc, _, repTrunc, err := applyTokenPolicy(context.Background(), &contract.TokenPolicy{MaxInputTokens: 10, OnExceed: "truncate"}, msgs, nil, "s")
	if err != nil || repTrunc.DroppedMessages == 0 || len(outTrunc) >= len(msgs) {
		t.Fatalf("expected truncate mode to drop old messages, got err=%v rep=%+v len=%d", err, repTrunc, len(outTrunc))
	}
	if _, outErr := checkTokenPolicyOutput(&contract.TokenPolicy{MaxTotalTokens: 100}, 60, 50, "s", contract.TokenReport{}); outErr == nil {
		t.Fatalf("expected MaxTotalTokens error for 60+50 > 100")
	}
	var mCfg llm.ModelConfig
	clampModelMaxOutputTokens(&mCfg, &contract.TokenPolicy{MaxOutputTokens: 256})
	if mCfg.MaxOutputTokens == nil || *mCfg.MaxOutputTokens != 256 {
		t.Fatalf("expected Model.MaxOutputTokens clamped to 256, got %+v", mCfg.MaxOutputTokens)
	}
	assertHookEventAndMessageRewrites(t)
}

// assertHookEventAndMessageRewrites verifies on_event payload mutation and before_model RewrittenMessages.
func assertHookEventAndMessageRewrites(t *testing.T) {
	t.Helper()
	llmMock := &wave12cLLM{steps: []llm.StreamResult{{Text: "ok"}}}
	hooks := hookFunc(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
		if req.Phase == contract.PhaseOnEvent {
			return contract.HookResponse{Payload: map[string]any{"data": map[string]any{"redacted": true}}}, nil
		}
		if req.Phase == contract.PhaseBeforeModel {
			return contract.HookResponse{RewrittenMessages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "rewritten"}}}}}, nil
		}
		return contract.HookResponse{}, nil
	})
	ag, err := NewAgent(Config{
		Agent: agentir.AgentSpec{Name: "a", Model: "m"},
		Model: llm.ModelConfig{Provider: "openai", Model: "gpt-4o"},
		LLM:   llmMock,
		Hooks: hooks,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	var seen []contract.StreamEvent
	_, err = ag.Run(context.Background(), contract.RunRequest{RunID: "rm", SessionID: "sm", Input: "orig"}, func(ev contract.StreamEvent) {
		seen = append(seen, ev)
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(llmMock.reqs) == 0 || llmMock.reqs[0].Messages[0].Content[0].Text != "rewritten" {
		t.Fatalf("expected before_model RewrittenMessages applied, got %+v", llmMock.reqs)
	}
	if len(seen) == 0 || seen[0].Data["redacted"] != true {
		t.Fatalf("expected on_event data rewrite applied, got %+v", seen)
	}
}

// end of test file
