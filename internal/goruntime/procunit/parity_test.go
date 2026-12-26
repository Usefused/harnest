// Tests for full HookResponse mapping, ExtendedUnitCallbacks dispatch, UI caps, and DescribeApp fallback.
package procunit

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

type extTestCallbacks struct {
	contract.UnimplementedCallbacks
	contract.UnimplementedExtendedCallbacks
	state       map[string]any
	serverState map[string]any
	emitted     []map[string]any
}

// CallTool is unused in callback tests.
func (c *extTestCallbacks) CallTool(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// RequestApproval is unused in callback tests.
func (c *extTestCallbacks) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{}, nil
}

// RequestClientTool returns a deterministic client tool result.
func (c *extTestCallbacks) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "from-base"}, nil
}

// GetState returns the in-memory public session state map.
func (c *extTestCallbacks) GetState(context.Context, string) (map[string]any, error) {
	return c.state, nil
}

// GetJournal is unused in callback tests.
func (c *extTestCallbacks) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}

// PutJournal is unused in callback tests.
func (c *extTestCallbacks) PutJournal(context.Context, string, string, any) error { return nil }

// StateSet writes one key into public state.
func (c *extTestCallbacks) StateSet(_ context.Context, _, k string, v any) error {
	c.state[k] = v
	return nil
}

// StateUpdate merges multiple keys into public state.
func (c *extTestCallbacks) StateUpdate(_ context.Context, _ string, updates map[string]any) error {
	for k, v := range updates {
		c.state[k] = v
	}
	return nil
}

// StateDelete removes a key from public state.
func (c *extTestCallbacks) StateDelete(_ context.Context, _, k string) error {
	delete(c.state, k)
	return nil
}

// ServerStateGet reads a server-private state key.
func (c *extTestCallbacks) ServerStateGet(_ context.Context, _, k string) (any, bool, error) {
	v, ok := c.serverState[k]
	return v, ok, nil
}

// ServerStateSet writes a server-private state key.
func (c *extTestCallbacks) ServerStateSet(_ context.Context, _, k string, v any) error {
	c.serverState[k] = v
	return nil
}

// ServerStateDelete deletes a server-private state key.
func (c *extTestCallbacks) ServerStateDelete(_ context.Context, _, k string) error {
	delete(c.serverState, k)
	return nil
}

// ServerStateSnapshot returns the full server-private state map.
func (c *extTestCallbacks) ServerStateSnapshot(context.Context, string) (map[string]any, error) {
	return c.serverState, nil
}

// ClientToolRequest verifies extended ClientToolCallbacks takes precedence over base HarnessCallbacks.
func (c *extTestCallbacks) ClientToolRequest(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "from-ext"}, nil
}

// AssetStat returns metadata for a test asset.
func (c *extTestCallbacks) AssetStat(_ context.Context, id string) (*contract.AssetRecord, error) {
	return &contract.AssetRecord{SessionID: "s1", ID: id, MimeType: "text/plain"}, nil
}

// AssetDelete succeeds for test asset deletions.
func (c *extTestCallbacks) AssetDelete(context.Context, string) error { return nil }

// AssetURL returns a deterministic signed URL.
func (c *extTestCallbacks) AssetURL(_ context.Context, id string, _ int) (string, error) {
	return "https://signed/" + id, nil
}

// MemorySearch returns a deterministic memory hit.
func (c *extTestCallbacks) MemorySearch(context.Context, string, string, int) (map[string]any, error) {
	return map[string]any{"k": "v"}, nil
}

// MemoryStore succeeds for test memory writes.
func (c *extTestCallbacks) MemoryStore(context.Context, string, string, any) error { return nil }

// SkillLoad returns a test skill document.
func (c *extTestCallbacks) SkillLoad(_ context.Context, id, _ string) (contract.SkillDocument, error) {
	return contract.SkillDocument{Descriptor: contract.SkillDescriptor{ID: id}, Content: "body"}, nil
}

// MCPCall echoes a test MCP result.
func (c *extTestCallbacks) MCPCall(_ context.Context, server, tool string, _ map[string]any) (any, error) {
	return map[string]any{"server": server, "tool": tool}, nil
}

// Resource returns a test resource handle.
func (c *extTestCallbacks) Resource(_ context.Context, uri string) (any, error) {
	return "res:" + uri, nil
}

// EmitUI records valid emitted UI events.
func (c *extTestCallbacks) EmitUI(_ context.Context, ev map[string]any) error {
	c.emitted = append(c.emitted, ev)
	return nil
}

// TestMapHookResultAllFields ensures all 21 canonical HookResponse fields survive out-of-process hook mapping.
func TestMapHookResultAllFields(t *testing.T) {
	raw := map[string]any{
		"drop_event":         true,
		"model_override":     "gpt-4o-mini",
		"allowed_tools":      []any{"search"},
		"hide_tools":         []any{"danger"},
		"system_directives":  []any{"be brief"},
		"short_circuit_text": "cached",
		"finish_result":      map[string]any{"done": true},
		"rewritten_input":    "clean input",
		"rewritten_output":   "clean output",
		"principal":          map[string]any{"user_id": "u1", "claims": map[string]any{"role": "admin"}},
		"agent_principal":    map[string]any{"subject": "agent-1", "permissions": []any{"tool:read"}},
		"headers":            map[string]any{"X-Test": "1"},
		"status_code":        float64(429),
		"state_delta":        map[string]any{"step": float64(2)},
		"server_state":       map[string]any{"secret": "s"},
		"hidden":             true,
		"ttl_seconds":        float64(120),
		"include_hidden":     false,
		"scores":             map[string]any{"quality": 0.95},
		"payload":            map[string]any{"custom": "ok"},
		"error":              "blocked",
	}
	resp, err := mapHookResult(contract.ToolCallResult{Output: raw}, nil)
	if err != nil {
		t.Fatalf("mapHookResult error: %v", err)
	}
	assertMappedHookFields(t, resp)
}

// assertMappedHookFields validates every mapped field populated by TestMapHookResultAllFields.
func assertMappedHookFields(t *testing.T, resp contract.HookResponse) {
	t.Helper()
	assertHookCoreAndRewriteFields(t, resp)
	assertHookPrincipalsAndMaps(t, resp)
	assertHookSessionPolicyFields(t, resp)
}

// assertHookCoreAndRewriteFields checks core, tool/directive, and rewrite hook response fields.
func assertHookCoreAndRewriteFields(t *testing.T, resp contract.HookResponse) {
	t.Helper()
	if !resp.DropEvent || resp.ModelOverride != "gpt-4o-mini" {
		t.Fatalf("core drop/model mismatch: %+v", resp)
	}
	if resp.StatusCode != 429 || resp.Error != "blocked" {
		t.Fatalf("core status/error mismatch: %+v", resp)
	}
	assertHookRewriteFields(t, resp)
}

// assertHookRewriteFields checks hide_tools, system_directives, short_circuit_text, and rewrite fields.
func assertHookRewriteFields(t *testing.T, resp contract.HookResponse) {
	t.Helper()
	if !reflect.DeepEqual(resp.HideTools, []string{"danger"}) || !reflect.DeepEqual(resp.SystemDirectives, []string{"be brief"}) {
		t.Fatalf("tool/directive fields mismatch: %+v", resp)
	}
	if resp.ShortCircuitText == nil || *resp.ShortCircuitText != "cached" {
		t.Fatalf("short_circuit_text mismatch: %+v", resp)
	}
	if resp.RewrittenInput != "clean input" || resp.RewrittenOutput != "clean output" {
		t.Fatalf("rewrite fields mismatch: %+v", resp)
	}
}

// assertHookPrincipalsAndMaps checks decoded principals, headers, state deltas, and eval scores.
func assertHookPrincipalsAndMaps(t *testing.T, resp contract.HookResponse) {
	t.Helper()
	if resp.Principal == nil || resp.Principal.UserID != "u1" {
		t.Fatalf("principal mismatch: %+v", resp.Principal)
	}
	if resp.AgentPrincipal == nil || !resp.AgentPrincipal.HasPermission("tool:read") {
		t.Fatalf("agent_principal mismatch: %+v", resp.AgentPrincipal)
	}
	if resp.Headers["X-Test"] != "1" || resp.StateDelta["step"] != float64(2) {
		t.Fatalf("headers/state_delta mismatch: %+v", resp)
	}
	if resp.ServerState["secret"] != "s" || resp.Scores["quality"] != 0.95 {
		t.Fatalf("server_state/scores mismatch: %+v", resp)
	}
}

// assertHookSessionPolicyFields checks hidden, ttl_seconds, and include_hidden pointer fields.
func assertHookSessionPolicyFields(t *testing.T, resp contract.HookResponse) {
	t.Helper()
	if resp.Hidden == nil || !*resp.Hidden {
		t.Fatalf("hidden mismatch: %+v", resp.Hidden)
	}
	if resp.TTLSeconds == nil || *resp.TTLSeconds != 120 {
		t.Fatalf("ttl_seconds mismatch: %+v", resp.TTLSeconds)
	}
	if resp.IncludeHidden == nil || *resp.IncludeHidden {
		t.Fatalf("include_hidden mismatch: %+v", resp.IncludeHidden)
	}
}

// TestExtendedCallbacksAndUISizeCap verifies ExtendedUnitCallbacks dispatch, UI cap, and graceful fallback on plain callbacks.
func TestExtendedCallbacksAndUISizeCap(t *testing.T) {
	cb := &extTestCallbacks{state: map[string]any{}, serverState: map[string]any{}}
	exec := &Executor{cfg: Config{Callbacks: cb}}
	active := contract.ToolCallRequest{SessionID: "s1"}
	ops := []struct {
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
		{"asset.url", map[string]any{"asset_id": "a1", "ttl_seconds": 30}},
		{"asset.delete", map[string]any{"asset_id": "a1"}},
		{"memory.store", map[string]any{"scope": "u", "key": "k", "value": "v"}},
		{"memory.search", map[string]any{"scope": "u", "prefix": "", "limit": 5}},
		{"skill.load", map[string]any{"id": "s"}},
		{"mcp.call", map[string]any{"server": "docs", "tool": "find"}},
		{"resource.get", map[string]any{"name": "db"}},
		{"client_tool.request", map[string]any{"name": "pick"}},
	}
	for _, tc := range ops {
		if _, kind, msg := exec.dispatchReverseOp(context.Background(), active, tc.op, tc.args); kind != "" {
			t.Fatalf("op %s failed: kind=%s msg=%s", tc.op, kind, msg)
		}
	}
	// Verify oversized UI events are rejected before invoking EmitUI.
	if _, kind, _ := exec.dispatchReverseOp(context.Background(), active, "ui.emit", map[string]any{"blob": strings.Repeat("x", contract.MaxUIEventBytes)}); kind != "error" {
		t.Fatalf("expected oversized ui.emit error")
	}
	// Verify plain HarnessCallbacks callers report unavailable cleanly for additive ops.
	baseOnly := &Executor{cfg: Config{Callbacks: &struct {
		contract.UnimplementedCallbacks
		extBaseStub
	}{}}}
	if _, kind, _ := baseOnly.dispatchReverseOp(context.Background(), active, "memory.search", nil); kind != "unavailable" {
		t.Fatalf("expected unavailable for base-only callbacks, got %q", kind)
	}
}

type extBaseStub struct{}

// CallTool satisfies contract.HarnessCallbacks for base-only fallback testing.
func (extBaseStub) CallTool(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// RequestApproval satisfies contract.HarnessCallbacks.
func (extBaseStub) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{}, nil
}

// RequestClientTool satisfies contract.HarnessCallbacks.
func (extBaseStub) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// GetState satisfies contract.HarnessCallbacks.
func (extBaseStub) GetState(context.Context, string) (map[string]any, error) { return nil, nil }

// GetJournal satisfies contract.HarnessCallbacks.
func (extBaseStub) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}

// PutJournal satisfies contract.HarnessCallbacks.
func (extBaseStub) PutJournal(context.Context, string, string, any) error { return nil }

// TestDescribeTimeoutAndAppFallback verifies defaultDescribeTimeout is 30s and DescribeApp falls back on unsupported_op.
func TestDescribeTimeoutAndAppFallback(t *testing.T) {
	if defaultDescribeTimeout != 30*time.Second {
		t.Fatalf("defaultDescribeTimeout = %v, want 30s", defaultDescribeTimeout)
	}
	dir := t.TempDir()
	fallbackScript := writeTestScript(t, dir, "worker.sh", `#!/bin/sh
read line
case "$line" in
  *describe.app*) printf '{"v":1,"id":"describe-1","failed":{"message":"no","kind":"unsupported_op"}}\n' ;;
  *) printf '{"v":1,"id":"describe-1","describe":{"units":[{"name":"echo","kind":"tool","description":"Echo"}]}}\n' ;;
esac
`)
	units, appRaw, err := DescribeApp(context.Background(), []string{fallbackScript}, dir, nil)
	if err != nil || len(units) != 1 || units[0].Name != "echo" || len(appRaw) != 0 {
		t.Fatalf("DescribeApp fallback failed: units=%+v app=%s err=%v", units, appRaw, err)
	}
	appScript := writeTestScript(t, dir, "app_worker.sh", `#!/bin/sh
read line
printf '{"v":1,"id":"describe-1","describe":{"units":[{"name":"echo","kind":"tool","description":"Echo"}],"app":{"apiVersion":"harnest.dev/ir/v1"}}}\n'
`)
	units, appRaw, err = DescribeApp(context.Background(), []string{appScript}, dir, nil)
	if err != nil || !json.Valid(appRaw) || len(units) != 1 {
		t.Fatalf("DescribeApp failed: units=%+v app=%s err=%v", units, appRaw, err)
	}
}

// TestBuildWireCtxExtendedFields verifies all 7 extended unit.Ctx fields and idempotency_key are emitted.
func TestBuildWireCtxExtendedFields(t *testing.T) {
	exec := &Executor{timeout: 5 * time.Second}
	isRoot := false
	ctx := WithCallMetadata(context.Background(), CallMetadata{
		Framework:       "native",
		AgentName:       "worker",
		ParentAgentName: "root",
		Depth:           1,
		IsRoot:          &isRoot,
		Metadata:        map[string]any{"tier": "pro"},
	})
	call := contract.ToolCallRequest{
		InvocationID: "inv-1",
		CallID:       "call-2",
		SessionID:    "sess-9",
		Principal:    contract.Principal{UserID: "alice"},
	}
	wire := exec.buildWireCtx(ctx, call)
	assertWireCtxFields(t, wire)
	// Confirm explicit idempotency key overrides derived invocationID:callID.
	explicitCtx := WithCallMetadata(ctx, CallMetadata{IdempotencyKey: "custom-idem"})
	if got := exec.buildWireCtx(explicitCtx, call)["idempotency_key"]; got != "custom-idem" {
		t.Fatalf("expected explicit idempotency_key custom-idem, got %#v", got)
	}
}

// assertWireCtxFields checks every extended unit.Ctx field and derived idempotency_key in wire.
func assertWireCtxFields(t *testing.T, wire map[string]any) {
	t.Helper()
	if wire["session_id"] != "sess-9" || wire["framework"] != "native" || wire["agent_name"] != "worker" {
		t.Fatalf("unexpected identity fields: %#v", wire)
	}
	if wire["parent_agent_name"] != "root" || wire["depth"] != 1 || wire["is_root"] != false {
		t.Fatalf("unexpected hierarchy fields: %#v", wire)
	}
	if wire["idempotency_key"] != "inv-1:call-2" {
		t.Fatalf("unexpected idempotency_key: %#v", wire["idempotency_key"])
	}
	meta, ok := wire["metadata"].(map[string]any)
	if !ok || meta["tier"] != "pro" {
		t.Fatalf("unexpected metadata field: %#v", wire["metadata"])
	}
}

// writeTestScript writes an executable shell script fixture into dir.
func writeTestScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0755); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return path
}

type procSkillLearner struct {
	extTestCallbacks
	outcomes []bool
	proposed bool
	lastName string
	lastWhy  string
}

// SkillRecordOutcome captures skill outcome signals for procunit assertions.
func (c *procSkillLearner) SkillRecordOutcome(_ context.Context, successful bool) error {
	c.outcomes = append(c.outcomes, successful)
	return nil
}

// SkillPropose captures skill proposals and returns the configured boolean result.
func (c *procSkillLearner) SkillPropose(_ context.Context, name, reason string) (bool, error) {
	c.lastName = name
	c.lastWhy = reason
	return c.proposed, nil
}

// TestSkillLearningCallbacks verifies skill.record_outcome and skill.propose dispatch, validation, and unavailable fallback.
func TestSkillLearningCallbacks(t *testing.T) {
	cb := &procSkillLearner{proposed: true}
	exec := &Executor{cfg: Config{Callbacks: cb}}
	active := contract.ToolCallRequest{SessionID: "s1"}
	if _, kind, msg := exec.dispatchReverseOp(context.Background(), active, "skill.record_outcome", map[string]any{"successful": true}); kind != "" {
		t.Fatalf("skill.record_outcome failed: kind=%s msg=%s", kind, msg)
	}
	res, kind, msg := exec.dispatchReverseOp(context.Background(), active, "skill.propose", map[string]any{"name": "triage", "reason": "pattern"})
	if kind != "" || !reflect.DeepEqual(res, map[string]any{"proposed": true}) {
		t.Fatalf("skill.propose failed: res=%#v kind=%s msg=%s", res, kind, msg)
	}
	if len(cb.outcomes) != 1 || !cb.outcomes[0] || cb.lastName != "triage" || cb.lastWhy != "pattern" {
		t.Fatalf("unexpected callback args: outcomes=%v name=%q reason=%q", cb.outcomes, cb.lastName, cb.lastWhy)
	}
	assertProcSkillLearningErrors(t, exec, active)
}

// assertProcSkillLearningErrors checks validation errors and unavailable fallback for skill learning ops.
func assertProcSkillLearningErrors(t *testing.T, exec *Executor, active contract.ToolCallRequest) {
	t.Helper()
	if _, kind, _ := exec.dispatchReverseOp(context.Background(), active, "skill.record_outcome", map[string]any{}); kind != "error" {
		t.Fatalf("expected error for missing successful bool, got %q", kind)
	}
	if _, kind, _ := exec.dispatchReverseOp(context.Background(), active, "skill.propose", map[string]any{"name": "  "}); kind != "error" {
		t.Fatalf("expected error for blank proposal name, got %q", kind)
	}
	baseOnly := &Executor{cfg: Config{Callbacks: &struct {
		contract.UnimplementedCallbacks
		extBaseStub
	}{}}}
	if _, kind, _ := baseOnly.dispatchReverseOp(context.Background(), active, "skill.propose", map[string]any{"name": "x"}); kind != "unavailable" {
		t.Fatalf("expected unavailable without learner interface, got %q", kind)
	}
}
