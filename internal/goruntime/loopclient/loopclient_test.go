// Package loopclient tests stdio NDJSON transport, suspend/resume, cancel, and LoopProtocol v1.1 governance RPCs.
package loopclient

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

type fakeGovCallbacks struct {
	contract.UnimplementedCallbacks
	mu             sync.Mutex
	beforeToolReqs []PolicyBeforeToolRequest
	afterToolReqs  []PolicyAfterToolRequest
	beforeModReqs  []PolicyBeforeModelRequest
	afterModReqs   []PolicyAfterModelRequest
}

// CallTool returns a dummy tool output for reverse tool.call tests.
func (f *fakeGovCallbacks) CallTool(_ context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: map[string]any{"echo": req.Name}}, nil
}

// RequestApproval approves requests unconditionally in unit tests.
func (f *fakeGovCallbacks) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{Approved: true}, nil
}

// RequestClientTool returns a dummy client tool output.
func (f *fakeGovCallbacks) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "ok"}, nil
}

// GetState returns an empty state map.
func (f *fakeGovCallbacks) GetState(context.Context, string) (map[string]any, error) {
	return map[string]any{}, nil
}

// GetJournal reports not found in unit tests.
func (f *fakeGovCallbacks) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}

// PutJournal accepts writes cleanly.
func (f *fakeGovCallbacks) PutJournal(context.Context, string, string, any) error {
	return nil
}

// EmitUI accepts UI events cleanly.
func (f *fakeGovCallbacks) EmitUI(context.Context, map[string]any) error {
	return nil
}

// PolicyBeforeTool denies delete_* tools and requires approval on pay_* tools.
func (f *fakeGovCallbacks) PolicyBeforeTool(_ context.Context, req PolicyBeforeToolRequest) (PolicyBeforeToolReply, error) {
	f.mu.Lock()
	f.beforeToolReqs = append(f.beforeToolReqs, req)
	f.mu.Unlock()
	if strings.HasPrefix(req.Tool, "delete_") {
		return PolicyBeforeToolReply{Decision: "deny", Reason: "blocked by test", OnDeny: "tell_model"}, nil
	}
	if strings.HasPrefix(req.Tool, "pay_") {
		return PolicyBeforeToolReply{Decision: "require_approval", ApprovalPrompt: "confirm?", OnDeny: "end_run"}, nil
	}
	return PolicyBeforeToolReply{Decision: "allow"}, nil
}

// PolicyAfterTool records after-tool calls and redacts secret outputs.
func (f *fakeGovCallbacks) PolicyAfterTool(_ context.Context, req PolicyAfterToolRequest) (PolicyAfterToolReply, error) {
	f.mu.Lock()
	f.afterToolReqs = append(f.afterToolReqs, req)
	f.mu.Unlock()
	return PolicyAfterToolReply{RewrittenResult: "[redacted]"}, nil
}

// PolicyBeforeModel blocks disallowed models and hides delete_file.
func (f *fakeGovCallbacks) PolicyBeforeModel(_ context.Context, req PolicyBeforeModelRequest) (PolicyBeforeModelReply, error) {
	f.mu.Lock()
	f.beforeModReqs = append(f.beforeModReqs, req)
	f.mu.Unlock()
	if req.Model == "bad-model" {
		return PolicyBeforeModelReply{Decision: "deny", Reason: "model denied"}, nil
	}
	return PolicyBeforeModelReply{Decision: "allow", HideTools: []string{"delete_file"}}, nil
}

// PolicyAfterModel records token counts and allows output.
func (f *fakeGovCallbacks) PolicyAfterModel(_ context.Context, req PolicyAfterModelRequest) (PolicyAfterModelReply, error) {
	f.mu.Lock()
	f.afterModReqs = append(f.afterModReqs, req)
	f.mu.Unlock()
	return PolicyAfterModelReply{Decision: "allow"}, nil
}

// TestStdioClientGovernanceRPCs verifies initialize capabilities and all four policy.* reverse RPCs.
func TestStdioClientGovernanceRPCs(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	cb := &fakeGovCallbacks{}
	client := newStreamClient(s2cR, c2sW, cb)
	defer client.Close()

	// Run a minimal in-process LoopProtocol v1.1 mock peer on the opposite pipe ends.
	go runMockGovPeer(c2sR, s2cW)

	info, err := client.Initialize(context.Background())
	if err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	if len(info.Capabilities.GovernanceHooks) != 4 {
		t.Fatalf("expected 4 governance hooks, got %+v", info.Capabilities.GovernanceHooks)
	}
	if err := client.Health(context.Background()); err != nil {
		t.Fatalf("Health failed: %v", err)
	}
	var events []string
	res, err := client.Run(context.Background(), contract.RunRequest{
		RunID:     "run-1",
		SessionID: "sess-1",
		Input:     "hello",
	}, func(ev contract.StreamEvent) {
		events = append(events, ev.Type)
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Status != contract.StatusDone || res.Text != "governed ok" {
		t.Fatalf("unexpected run result: %+v", res)
	}
	if len(events) != 1 || events[0] != "message.delta" {
		t.Fatalf("unexpected events: %+v", events)
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	assertAllFourGovCallbacks(t, cb)
}

// assertAllFourGovCallbacks verifies every reverse policy.* callback fired exactly once.
func assertAllFourGovCallbacks(t *testing.T, cb *fakeGovCallbacks) {
	t.Helper()
	if len(cb.beforeToolReqs) != 1 || len(cb.afterToolReqs) != 1 || len(cb.beforeModReqs) != 1 || len(cb.afterModReqs) != 1 {
		t.Fatalf("expected all 4 governance callbacks invoked, got bt=%d at=%d bm=%d am=%d",
			len(cb.beforeToolReqs), len(cb.afterToolReqs), len(cb.beforeModReqs), len(cb.afterModReqs))
	}
}

// runMockGovPeer handles initialize, health, run (emitting all 4 policy.* reverse RPCs), and shutdown.
func runMockGovPeer(r io.ReadCloser, w io.WriteCloser) {
	defer r.Close()
	defer w.Close()
	dec := json.NewDecoder(r)
	enc := json.NewEncoder(w)
	for {
		var env Envelope
		if err := dec.Decode(&env); err != nil {
			return
		}
		switch env.Op {
		case "initialize":
			_ = enc.Encode(Envelope{
				V:  ProtocolVersion,
				ID: env.ID,
				Initialized: &InitializedInfo{
					Name:      "mock-adk",
					Framework: "adk",
					Capabilities: LoopCapabilities{
						Streaming:       true,
						Resume:          true,
						Cancel:          true,
						GovernanceHooks: []string{"before_tool", "after_tool", "before_model", "after_model"},
					},
				},
			})
		case "health", "shutdown":
			ok := true
			_ = enc.Encode(Envelope{V: ProtocolVersion, ID: env.ID, OK: &ok})
			if env.Op == "shutdown" {
				return
			}
		case "run":
			handleMockGovRun(dec, enc, env)
		}
	}
}

// handleMockGovRun issues all four policy.* reverse calls, verifies replies, and completes the turn.
func handleMockGovRun(dec *json.Decoder, enc *json.Encoder, env Envelope) {
	calls := []map[string]any{
		{"op": OpPolicyBeforeModel, "framework": "adk", "model": "gpt-4o", "tools": []string{"delete_file", "read_file"}},
		{"op": OpPolicyBeforeTool, "framework": "adk", "tool": "delete_file", "args": map[string]any{"path": "/tmp/x"}},
		{"op": OpPolicyAfterTool, "framework": "adk", "tool": "read_file", "result": "secret"},
		{"op": OpPolicyAfterModel, "framework": "adk", "model": "gpt-4o", "input_tokens": 10, "output_tokens": 5},
	}
	for i, c := range calls {
		_ = enc.Encode(Envelope{V: ProtocolVersion, ID: env.ID, Seq: int64(i + 1), Call: c})
		var reply Envelope
		if err := dec.Decode(&reply); err != nil || reply.Reply == nil || !reply.Reply.OK {
			_ = enc.Encode(Envelope{V: ProtocolVersion, ID: env.ID, Failed: &FailedPayload{Message: "callback failed"}})
			return
		}
	}
	_ = enc.Encode(Envelope{V: ProtocolVersion, ID: env.ID, Event: map[string]any{"type": "message.delta", "text": "governed ok"}})
	_ = enc.Encode(Envelope{V: ProtocolVersion, ID: env.ID, Done: &DonePayload{Text: "governed ok"}})
}

// TestNewExternalLoopRejectsNonStdio verifies v1 rejects non-stdio external loop transports.
func TestNewExternalLoopRejectsNonStdio(t *testing.T) {
	_, err := NewExternalLoop(context.Background(), agentir.ExternalLoopSpec{
		Name:      "remote",
		Framework: "adk",
		Transport: agentir.ExternalLoopTransportSpec{Kind: "http_sse"},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "only stdio is supported") {
		t.Fatalf("expected stdio-only error, got %v", err)
	}
}
