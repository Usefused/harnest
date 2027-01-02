// Tests for full HookResponse mapping and ExtendedUnitCallbacks dispatch inside pyunit.
package pyunit

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

type pyExtCallbacks struct {
	contract.UnimplementedCallbacks
	contract.UnimplementedExtendedCallbacks
	state       map[string]any
	serverState map[string]any
}

// CallTool satisfies contract.HarnessCallbacks.
func (c *pyExtCallbacks) CallTool(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// RequestApproval satisfies contract.HarnessCallbacks.
func (c *pyExtCallbacks) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{}, nil
}

// RequestClientTool satisfies contract.HarnessCallbacks.
func (c *pyExtCallbacks) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "base"}, nil
}

// GetState returns the in-memory session state.
func (c *pyExtCallbacks) GetState(context.Context, string) (map[string]any, error) {
	return c.state, nil
}

// GetJournal satisfies contract.HarnessCallbacks.
func (c *pyExtCallbacks) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}

// PutJournal satisfies contract.HarnessCallbacks.
func (c *pyExtCallbacks) PutJournal(context.Context, string, string, any) error { return nil }

// StateSet writes one public session key.
func (c *pyExtCallbacks) StateSet(_ context.Context, _, k string, v any) error {
	c.state[k] = v
	return nil
}

// StateUpdate merges updates into public session state.
func (c *pyExtCallbacks) StateUpdate(_ context.Context, _ string, updates map[string]any) error {
	for k, v := range updates {
		c.state[k] = v
	}
	return nil
}

// StateDelete removes a key from public session state.
func (c *pyExtCallbacks) StateDelete(_ context.Context, _, k string) error {
	delete(c.state, k)
	return nil
}

// ServerStateGet reads a server-private state key.
func (c *pyExtCallbacks) ServerStateGet(_ context.Context, _, k string) (any, bool, error) {
	v, ok := c.serverState[k]
	return v, ok, nil
}

// ServerStateSet writes a server-private state key.
func (c *pyExtCallbacks) ServerStateSet(_ context.Context, _, k string, v any) error {
	c.serverState[k] = v
	return nil
}

// ServerStateDelete deletes a server-private state key.
func (c *pyExtCallbacks) ServerStateDelete(_ context.Context, _, k string) error {
	delete(c.serverState, k)
	return nil
}

// ServerStateSnapshot returns the server-private state map.
func (c *pyExtCallbacks) ServerStateSnapshot(context.Context, string) (map[string]any, error) {
	return c.serverState, nil
}

// ClientToolRequest overrides base RequestClientTool when implemented.
func (c *pyExtCallbacks) ClientToolRequest(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "ext"}, nil
}

// AssetStat returns metadata for a test asset.
func (c *pyExtCallbacks) AssetStat(_ context.Context, id string) (*contract.AssetRecord, error) {
	return &contract.AssetRecord{SessionID: "s1", ID: id}, nil
}

// AssetDelete succeeds for test asset deletions.
func (c *pyExtCallbacks) AssetDelete(context.Context, string) error { return nil }

// AssetURL returns a deterministic signed URL.
func (c *pyExtCallbacks) AssetURL(_ context.Context, id string, _ int) (string, error) {
	return "https://signed/" + id, nil
}

// MemorySearch returns a deterministic search hit.
func (c *pyExtCallbacks) MemorySearch(context.Context, string, string, int) (map[string]any, error) {
	return map[string]any{"k": "v"}, nil
}

// MemoryStore succeeds for test memory writes.
func (c *pyExtCallbacks) MemoryStore(context.Context, string, string, any) error { return nil }

// SkillLoad returns a test skill document.
func (c *pyExtCallbacks) SkillLoad(_ context.Context, id, _ string) (contract.SkillDocument, error) {
	return contract.SkillDocument{Descriptor: contract.SkillDescriptor{ID: id}}, nil
}

// MCPCall echoes a test MCP result.
func (c *pyExtCallbacks) MCPCall(_ context.Context, server, tool string, _ map[string]any) (any, error) {
	return map[string]any{"server": server, "tool": tool}, nil
}

// Resource returns a test resource handle.
func (c *pyExtCallbacks) Resource(_ context.Context, uri string) (any, error) {
	return "res:" + uri, nil
}

// TestMapHookResultAllFields ensures pyunit maps every canonical contract.HookResponse field.
func TestMapHookResultAllFields(t *testing.T) {
	raw := map[string]any{
		"drop_event":         true,
		"model_override":     "claude",
		"allowed_tools":      []any{"a"},
		"hide_tools":         []any{"b"},
		"system_directives":  []any{"dir"},
		"short_circuit_text": "stop",
		"finish_result":      "fin",
		"rewritten_input":    "rin",
		"rewritten_output":   "rout",
		"principal":          map[string]any{"user_id": "u1"},
		"agent_principal":    map[string]any{"subject": "ag", "permissions": []any{"p1"}},
		"headers":            map[string]any{"X-H": "v"},
		"status_code":        float64(403),
		"state_delta":        map[string]any{"x": float64(1)},
		"server_state":       map[string]any{"y": "z"},
		"hidden":             true,
		"ttl_seconds":        float64(60),
		"include_hidden":     false,
		"scores":             map[string]any{"s": 0.8},
		"error":              "deny",
	}
	resp, err := mapHookResult(contract.ToolCallResult{Output: raw}, nil)
	if err != nil {
		t.Fatalf("mapHookResult error: %v", err)
	}
	assertPyMappedHookResponse(t, resp)
}

// assertPyMappedHookResponse verifies slice, scalar, principal, and session policy hook fields.
func assertPyMappedHookResponse(t *testing.T, resp contract.HookResponse) {
	t.Helper()
	if !reflect.DeepEqual(resp.HideTools, []string{"b"}) || !reflect.DeepEqual(resp.SystemDirectives, []string{"dir"}) {
		t.Fatalf("unexpected slice fields: %+v", resp)
	}
	if resp.ShortCircuitText == nil || *resp.ShortCircuitText != "stop" {
		t.Fatalf("unexpected short_circuit_text: %+v", resp.ShortCircuitText)
	}
	if resp.FinishResult != "fin" || resp.StatusCode != 403 {
		t.Fatalf("unexpected finish/status fields: %+v", resp)
	}
	assertPyPrincipalsAndPolicy(t, resp)
}

// assertPyPrincipalsAndPolicy checks decoded principals and session visibility/TTL fields.
func assertPyPrincipalsAndPolicy(t *testing.T, resp contract.HookResponse) {
	t.Helper()
	if resp.Principal == nil || resp.Principal.UserID != "u1" {
		t.Fatalf("unexpected principal: %+v", resp.Principal)
	}
	if resp.AgentPrincipal == nil || !resp.AgentPrincipal.HasPermission("p1") {
		t.Fatalf("unexpected agent_principal: %+v", resp.AgentPrincipal)
	}
	assertPySessionPolicy(t, resp)
}

// assertPySessionPolicy checks hidden, ttl_seconds, and include_hidden pointer fields.
func assertPySessionPolicy(t *testing.T, resp contract.HookResponse) {
	t.Helper()
	if resp.Hidden == nil || !*resp.Hidden || resp.TTLSeconds == nil || *resp.TTLSeconds != 60 {
		t.Fatalf("unexpected hidden/ttl fields: %+v", resp)
	}
	if resp.IncludeHidden == nil || *resp.IncludeHidden {
		t.Fatalf("unexpected include_hidden field: %+v", resp.IncludeHidden)
	}
}

// TestExtendedReverseOpsAndUICap verifies pyunit dispatches ExtendedUnitCallbacks and enforces the 64 KiB UI event cap.
func TestExtendedReverseOpsAndUICap(t *testing.T) {
	cb := &pyExtCallbacks{state: map[string]any{}, serverState: map[string]any{}}
	exec := &Executor{cfg: Config{Callbacks: cb}}
	entry := pendingCall{ctx: context.Background(), call: contract.ToolCallRequest{SessionID: "s1"}}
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
		reply := exec.dispatchReverseCall(entry, protocolFrame{Call: &struct {
			Seq  int64          `json:"seq"`
			Op   string         `json:"op"`
			Args map[string]any `json:"args"`
		}{Seq: 1, Op: tc.op, Args: tc.args}})
		if reply["error"] != nil {
			t.Fatalf("op %s failed: %+v", tc.op, reply)
		}
	}
	// Oversized UI events must be rejected before calling EmitUI.
	bad := exec.dispatchReverseCall(entry, protocolFrame{Call: &struct {
		Seq  int64          `json:"seq"`
		Op   string         `json:"op"`
		Args map[string]any `json:"args"`
	}{
		Seq: 2, Op: "ui.emit", Args: map[string]any{"blob": strings.Repeat("z", contract.MaxUIEventBytes)},
	}})
	if bad["error"] == nil {
		t.Fatalf("expected oversized ui.emit error, got %+v", bad)
	}
}

// TestBuildCtxObjectExtendedFields verifies all 7 extended unit.Ctx fields and idempotency_key in pyunit.
func TestBuildCtxObjectExtendedFields(t *testing.T) {
	isRoot := false
	ctx := WithCallMetadata(context.Background(), CallMetadata{
		Framework:       "native",
		AgentName:       "child",
		ParentAgentName: "parent",
		Depth:           2,
		IsRoot:          &isRoot,
		Metadata:        map[string]any{"env": "test"},
	})
	call := contract.ToolCallRequest{
		InvocationID: "run-1",
		CallID:       "c-9",
		SessionID:    "s-4",
		Principal:    contract.Principal{UserID: "bob"},
	}
	obj := buildCtxObject(ctx, call)
	if obj["session_id"] != "s-4" || obj["framework"] != "native" || obj["agent_name"] != "child" {
		t.Fatalf("unexpected identity fields: %#v", obj)
	}
	if obj["parent_agent_name"] != "parent" || obj["depth"] != 2 || obj["is_root"] != false {
		t.Fatalf("unexpected hierarchy fields: %#v", obj)
	}
	if obj["idempotency_key"] != "run-1:c-9" {
		t.Fatalf("unexpected idempotency_key: %#v", obj["idempotency_key"])
	}
	meta, ok := obj["metadata"].(map[string]any)
	if !ok || meta["env"] != "test" {
		t.Fatalf("unexpected metadata field: %#v", obj["metadata"])
	}
}

type pySkillLearner struct {
	pyExtCallbacks
	outcomes []bool
	proposed bool
	lastName string
	lastWhy  string
}

// SkillRecordOutcome captures skill outcome signals for pyunit assertions.
func (c *pySkillLearner) SkillRecordOutcome(_ context.Context, successful bool) error {
	c.outcomes = append(c.outcomes, successful)
	return nil
}

// SkillPropose captures skill proposals and returns the configured boolean result.
func (c *pySkillLearner) SkillPropose(_ context.Context, name, reason string) (bool, error) {
	c.lastName = name
	c.lastWhy = reason
	return c.proposed, nil
}

// callPyReverse invokes dispatchReverseCall with a single inline protocol frame.
func callPyReverse(exec *Executor, entry pendingCall, op string, args map[string]any) map[string]any {
	return exec.dispatchReverseCall(entry, protocolFrame{Call: &struct {
		Seq  int64          `json:"seq"`
		Op   string         `json:"op"`
		Args map[string]any `json:"args"`
	}{Seq: 7, Op: op, Args: args}})
}

// TestSkillLearningCallbacks verifies pyunit dispatches skill.record_outcome and skill.propose with validation and fallback.
func TestSkillLearningCallbacks(t *testing.T) {
	cb := &pySkillLearner{proposed: false}
	exec := &Executor{cfg: Config{Callbacks: cb}}
	entry := pendingCall{ctx: context.Background(), call: contract.ToolCallRequest{SessionID: "s1"}}
	if reply := callPyReverse(exec, entry, "skill.record_outcome", map[string]any{"successful": false}); reply["error"] != nil {
		t.Fatalf("skill.record_outcome failed: %+v", reply)
	}
	reply := callPyReverse(exec, entry, "skill.propose", map[string]any{"name": "summarize", "reason": "often used"})
	if !reflect.DeepEqual(reply["ok"], map[string]any{"proposed": false}) {
		t.Fatalf("unexpected skill.propose reply: %+v", reply)
	}
	if len(cb.outcomes) != 1 || cb.outcomes[0] || cb.lastName != "summarize" || cb.lastWhy != "often used" {
		t.Fatalf("unexpected callback args: outcomes=%v name=%q reason=%q", cb.outcomes, cb.lastName, cb.lastWhy)
	}
	if bad := callPyReverse(exec, entry, "skill.record_outcome", map[string]any{"successful": "yes"}); bad["error"] == nil {
		t.Fatalf("expected non-bool successful error, got %+v", bad)
	}
	if bad := callPyReverse(exec, entry, "skill.propose", map[string]any{"name": ""}); bad["error"] == nil {
		t.Fatalf("expected blank name error, got %+v", bad)
	}
	baseOnly := &Executor{cfg: Config{Callbacks: &struct {
		contract.UnimplementedCallbacks
		pyBaseOnlyStub
	}{}}}
	unavail := callPyReverse(baseOnly, entry, "skill.record_outcome", map[string]any{"successful": true})
	errMap, _ := unavail["error"].(map[string]any)
	if errMap["kind"] != "unavailable" {
		t.Fatalf("expected unavailable error without learner interface, got %+v", unavail)
	}
}

type pyBaseOnlyStub struct{}

// CallTool satisfies contract.HarnessCallbacks for base-only fallback testing.
func (pyBaseOnlyStub) CallTool(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// RequestApproval satisfies contract.HarnessCallbacks.
func (pyBaseOnlyStub) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{}, nil
}

// RequestClientTool satisfies contract.HarnessCallbacks.
func (pyBaseOnlyStub) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// GetState satisfies contract.HarnessCallbacks.
func (pyBaseOnlyStub) GetState(context.Context, string) (map[string]any, error) { return nil, nil }

// GetJournal satisfies contract.HarnessCallbacks.
func (pyBaseOnlyStub) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}

// PutJournal satisfies contract.HarnessCallbacks.
func (pyBaseOnlyStub) PutJournal(context.Context, string, string, any) error { return nil }
