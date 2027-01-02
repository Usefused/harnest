// Tests for ExtendedUnitCallbacks host dispatch and UI event size enforcement inside wazero WASM runtime.
package wasm

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

type wasmExtCallbacks struct {
	contract.UnimplementedCallbacks
	contract.UnimplementedExtendedCallbacks
	state       map[string]any
	serverState map[string]any
}

// CallTool satisfies contract.HarnessCallbacks.
func (c *wasmExtCallbacks) CallTool(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// RequestApproval satisfies contract.HarnessCallbacks.
func (c *wasmExtCallbacks) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{}, nil
}

// RequestClientTool satisfies contract.HarnessCallbacks.
func (c *wasmExtCallbacks) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "base"}, nil
}

// GetState returns the in-memory session state.
func (c *wasmExtCallbacks) GetState(context.Context, string) (map[string]any, error) {
	return c.state, nil
}

// GetJournal satisfies contract.HarnessCallbacks.
func (c *wasmExtCallbacks) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}

// PutJournal satisfies contract.HarnessCallbacks.
func (c *wasmExtCallbacks) PutJournal(context.Context, string, string, any) error { return nil }

// StateSet writes one public session key.
func (c *wasmExtCallbacks) StateSet(_ context.Context, _, k string, v any) error {
	c.state[k] = v
	return nil
}

// StateUpdate merges updates into public session state.
func (c *wasmExtCallbacks) StateUpdate(_ context.Context, _ string, updates map[string]any) error {
	for k, v := range updates {
		c.state[k] = v
	}
	return nil
}

// StateDelete removes a public session key.
func (c *wasmExtCallbacks) StateDelete(_ context.Context, _, k string) error {
	delete(c.state, k)
	return nil
}

// ServerStateGet reads a server-private state key.
func (c *wasmExtCallbacks) ServerStateGet(_ context.Context, _, k string) (any, bool, error) {
	v, ok := c.serverState[k]
	return v, ok, nil
}

// ServerStateSet writes a server-private state key.
func (c *wasmExtCallbacks) ServerStateSet(_ context.Context, _, k string, v any) error {
	c.serverState[k] = v
	return nil
}

// ServerStateDelete deletes a server-private state key.
func (c *wasmExtCallbacks) ServerStateDelete(_ context.Context, _, k string) error {
	delete(c.serverState, k)
	return nil
}

// ServerStateSnapshot returns the server-private state map.
func (c *wasmExtCallbacks) ServerStateSnapshot(context.Context, string) (map[string]any, error) {
	return c.serverState, nil
}

// ClientToolRequest overrides base RequestClientTool when implemented.
func (c *wasmExtCallbacks) ClientToolRequest(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "ext"}, nil
}

// AssetStat returns metadata for a test asset.
func (c *wasmExtCallbacks) AssetStat(_ context.Context, id string) (*contract.AssetRecord, error) {
	return &contract.AssetRecord{SessionID: "s1", ID: id}, nil
}

// AssetDelete succeeds for test asset deletions.
func (c *wasmExtCallbacks) AssetDelete(context.Context, string) error { return nil }

// AssetURL returns a deterministic signed URL.
func (c *wasmExtCallbacks) AssetURL(_ context.Context, id string, _ int) (string, error) {
	return "https://signed/" + id, nil
}

// MemorySearch returns a deterministic search hit.
func (c *wasmExtCallbacks) MemorySearch(context.Context, string, string, int) (map[string]any, error) {
	return map[string]any{"k": "v"}, nil
}

// MemoryStore succeeds for test memory writes.
func (c *wasmExtCallbacks) MemoryStore(context.Context, string, string, any) error { return nil }

// SkillLoad returns a test skill document.
func (c *wasmExtCallbacks) SkillLoad(_ context.Context, id, _ string) (contract.SkillDocument, error) {
	return contract.SkillDocument{Descriptor: contract.SkillDescriptor{ID: id}}, nil
}

// MCPCall echoes a test MCP result.
func (c *wasmExtCallbacks) MCPCall(_ context.Context, server, tool string, _ map[string]any) (any, error) {
	return map[string]any{"server": server, "tool": tool}, nil
}

// Resource returns a test resource handle.
func (c *wasmExtCallbacks) Resource(_ context.Context, uri string) (any, error) {
	return "res:" + uri, nil
}

// TestExtendedHostOpsAndUICap verifies WASM dispatches ExtendedUnitCallbacks ops and enforces the 64 KiB UI cap.
func TestExtendedHostOpsAndUICap(t *testing.T) {
	cb := &wasmExtCallbacks{state: map[string]any{}, serverState: map[string]any{}}
	callCtx := callContextValue{call: contract.ToolCallRequest{SessionID: "s1"}, callbacks: cb}
	for _, tc := range []struct {
		op   string
		args map[string]any
	}{
		{"state.set", map[string]any{"key": "a", "value": 1}},
		{"state.update", map[string]any{"updates": map[string]any{"b": 2}}},
		{"state.delete", map[string]any{"key": "a"}},
		{"state.server_set", map[string]any{"key": "k", "value": "v"}},
		{"state.server_get", map[string]any{"key": "k"}},
		{"state.server_snapshot", map[string]any{}},
		{"state.server_delete", map[string]any{"key": "k"}},
		{"asset.stat", map[string]any{"asset_id": "a1"}},
		{"asset.url", map[string]any{"asset_id": "a1", "ttl_seconds": 10}},
		{"asset.delete", map[string]any{"asset_id": "a1"}},
		{"memory.store", map[string]any{"scope": "u", "key": "k", "value": "v"}},
		{"memory.search", map[string]any{"scope": "u", "limit": 5}},
		{"skill.load", map[string]any{"id": "sk"}},
		{"mcp.call", map[string]any{"server": "docs", "tool": "find"}},
		{"resource.get", map[string]any{"uri": "db"}},
		{"client_tool.request", map[string]any{"name": "pick"}},
	} {
		reply := dispatchHostCall(context.Background(), callCtx, tc.op, tc.args)
		if reply.Error != nil {
			t.Fatalf("op %s failed: %+v", tc.op, reply.Error)
		}
	}
	// Oversized UI events must be rejected before invoking EmitUI.
	bad := dispatchHostCall(context.Background(), callCtx, "ui.emit", map[string]any{"blob": strings.Repeat("x", contract.MaxUIEventBytes)})
	if bad.Error == nil {
		t.Fatalf("expected oversized ui.emit error")
	}
	// Cross-session state writes must remain forbidden.
	denied := dispatchHostCall(context.Background(), callCtx, "state.set", map[string]any{"session_id": "other", "key": "k", "value": 1})
	if denied.Error == nil || denied.Error.Kind != "forbidden" {
		t.Fatalf("expected forbidden cross-session error, got %+v", denied)
	}
}

// TestEncodeCallInputExtendedCtx verifies all 7 extended unit.Ctx fields and idempotency_key in WASM stdin JSON.
func TestEncodeCallInputExtendedCtx(t *testing.T) {
	isRoot := false
	ctx := WithCallMetadata(context.Background(), CallMetadata{
		Framework:       "native",
		AgentName:       "wasm_child",
		ParentAgentName: "root",
		Depth:           1,
		IsRoot:          &isRoot,
		IdempotencyKey:  "idem-wasm",
		Metadata:        map[string]any{"k": "v"},
	})
	call := contract.ToolCallRequest{
		InvocationID: "i-1",
		CallID:       "c-2",
		SessionID:    "s-3",
		Name:         "my_wasm",
	}
	raw, err := encodeCallInput(ctx, call)
	if err != nil {
		t.Fatalf("encodeCallInput error: %v", err)
	}
	var env struct {
		Ctx map[string]any `json:"ctx"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode stdin envelope: %v", err)
	}
	assertExtendedWasmCtx(t, env.Ctx)
}

// assertExtendedWasmCtx verifies all 7 extended unit.Ctx fields and idempotency_key on the decoded WASI ctx map.
func assertExtendedWasmCtx(t *testing.T, c map[string]any) {
	t.Helper()
	if c["session_id"] != "s-3" || c["framework"] != "native" || c["agent_name"] != "wasm_child" {
		t.Fatalf("unexpected identity fields: %#v", c)
	}
	if c["parent_agent_name"] != "root" || c["depth"] != float64(1) || c["is_root"] != false || c["idempotency_key"] != "idem-wasm" {
		t.Fatalf("unexpected hierarchy/idempotency fields: %#v", c)
	}
	meta, ok := c["metadata"].(map[string]any)
	if !ok || meta["k"] != "v" {
		t.Fatalf("unexpected metadata field: %#v", c["metadata"])
	}
}

type wasmSkillLearner struct {
	wasmExtCallbacks
	outcomes []bool
	proposed bool
	lastName string
	lastWhy  string
}

// SkillRecordOutcome captures skill outcome signals for WASM host assertions.
func (c *wasmSkillLearner) SkillRecordOutcome(_ context.Context, successful bool) error {
	c.outcomes = append(c.outcomes, successful)
	return nil
}

// SkillPropose captures skill proposals and returns the configured boolean result.
func (c *wasmSkillLearner) SkillPropose(_ context.Context, name, reason string) (bool, error) {
	c.lastName = name
	c.lastWhy = reason
	return c.proposed, nil
}

// TestSkillLearningHostOps verifies WASM dispatches skill.record_outcome and skill.propose with validation and fallback.
func TestSkillLearningHostOps(t *testing.T) {
	cb := &wasmSkillLearner{proposed: true}
	callCtx := callContextValue{call: contract.ToolCallRequest{SessionID: "s1"}, callbacks: cb}
	if reply := dispatchHostCall(context.Background(), callCtx, "skill.record_outcome", map[string]any{"successful": true}); reply.Error != nil {
		t.Fatalf("skill.record_outcome failed: %+v", reply.Error)
	}
	reply := dispatchHostCall(context.Background(), callCtx, "skill.propose", map[string]any{"name": "classify", "reason": "reusable"})
	if reply.Error != nil {
		t.Fatalf("skill.propose failed: %+v", reply.Error)
	}
	if m, ok := reply.OK.(map[string]any); !ok || m["proposed"] != true {
		t.Fatalf("unexpected skill.propose reply: %#v", reply.OK)
	}
	if len(cb.outcomes) != 1 || !cb.outcomes[0] || cb.lastName != "classify" || cb.lastWhy != "reusable" {
		t.Fatalf("unexpected callback args: outcomes=%v name=%q reason=%q", cb.outcomes, cb.lastName, cb.lastWhy)
	}
	assertWasmSkillLearningErrors(t, callCtx)
}

// assertWasmSkillLearningErrors checks validation errors and unavailable fallback for WASM skill learning ops.
func assertWasmSkillLearningErrors(t *testing.T, callCtx callContextValue) {
	t.Helper()
	if bad := dispatchHostCall(context.Background(), callCtx, "skill.record_outcome", map[string]any{}); bad.Error == nil {
		t.Fatalf("expected missing successful bool error")
	}
	if bad := dispatchHostCall(context.Background(), callCtx, "skill.propose", map[string]any{"name": " "}); bad.Error == nil {
		t.Fatalf("expected blank proposal name error")
	}
	baseCtx := callContextValue{call: contract.ToolCallRequest{SessionID: "s1"}, callbacks: &struct {
		contract.UnimplementedCallbacks
		wasmBaseOnlyStub
	}{}}
	if unavail := dispatchHostCall(context.Background(), baseCtx, "skill.propose", map[string]any{"name": "x"}); unavail.Error == nil || unavail.Error.Kind != "unavailable" {
		t.Fatalf("expected unavailable error without learner interface, got %+v", unavail.Error)
	}
}

type wasmBaseOnlyStub struct{}

// CallTool satisfies contract.HarnessCallbacks for base-only fallback testing.
func (wasmBaseOnlyStub) CallTool(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// RequestApproval satisfies contract.HarnessCallbacks.
func (wasmBaseOnlyStub) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{}, nil
}

// RequestClientTool satisfies contract.HarnessCallbacks.
func (wasmBaseOnlyStub) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// GetState satisfies contract.HarnessCallbacks.
func (wasmBaseOnlyStub) GetState(context.Context, string) (map[string]any, error) { return nil, nil }

// GetJournal satisfies contract.HarnessCallbacks.
func (wasmBaseOnlyStub) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}

// PutJournal satisfies contract.HarnessCallbacks.
func (wasmBaseOnlyStub) PutJournal(context.Context, string, string, any) error { return nil }
