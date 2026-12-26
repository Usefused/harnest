// Unit tests for shared reverse host-operation dispatch, permissions, wire decoding, and tail buffering.
package hostops

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

type fullTestCallbacks struct {
	contract.UnimplementedCallbacks
	contract.UnimplementedExtendedCallbacks
	state       map[string]any
	serverState map[string]any
	journal     map[string]any
	suspendNext bool
}

// CallTool echoes the nested tool name and input map.
func (c *fullTestCallbacks) CallTool(_ context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	// Simulate a nested tool error when callers invoke "fail".
	if req.Name == "fail" {
		return contract.ToolCallResult{IsErr: true, Error: "nested fail"}, nil
	}
	return contract.ToolCallResult{Output: map[string]any{"tool": req.Name, "user": req.Principal.UserID}}, nil
}

// RequestApproval returns ErrSuspendPending when suspendNext is set, otherwise approves.
func (c *fullTestCallbacks) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	// Exercise async suspension handling when requested by the test.
	if c.suspendNext {
		return contract.ApprovalDecision{}, contract.ErrSuspendPending
	}
	return contract.ApprovalDecision{Approved: true, Reason: "ok"}, nil
}

// RequestClientTool returns a base client tool reply.
func (c *fullTestCallbacks) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "base"}, nil
}

// ClientToolRequest overrides RequestClientTool and honors suspendNext.
func (c *fullTestCallbacks) ClientToolRequest(_ context.Context, req contract.ClientToolRequest) (contract.ToolCallResult, error) {
	// Exercise async client-tool suspension when requested by the test.
	if c.suspendNext {
		return contract.ToolCallResult{}, contract.ErrSuspendPending
	}
	return contract.ToolCallResult{Output: "ext:" + req.Name}, nil
}

// GetState returns the public session state map.
func (c *fullTestCallbacks) GetState(context.Context, string) (map[string]any, error) {
	return c.state, nil
}

// GetJournal reads a session-scoped journal entry.
func (c *fullTestCallbacks) GetJournal(_ context.Context, sess, key string) (any, bool, error) {
	v, ok := c.journal[sess+":"+key]
	return v, ok, nil
}

// PutJournal writes a session-scoped journal entry.
func (c *fullTestCallbacks) PutJournal(_ context.Context, sess, key string, val any) error {
	c.journal[sess+":"+key] = val
	return nil
}

// GetAsset returns nil for "missing" and a synthetic asset otherwise.
func (c *fullTestCallbacks) GetAsset(_ context.Context, id string) (*contract.AssetRecord, error) {
	// Simulate missing asset lookups for not_found kind verification.
	if id == "missing" {
		return nil, nil
	}
	return &contract.AssetRecord{ID: id, SessionID: "sess-1", UserID: "u-1", MimeType: "text/plain", Data: []byte("hi"), SizeBytes: 2}, nil
}

// PutAsset returns a synthetic stored AssetRecord.
func (c *fullTestCallbacks) PutAsset(_ context.Context, req contract.AssetPutRequest) (*contract.AssetRecord, error) {
	return &contract.AssetRecord{ID: "stored", MimeType: req.MimeType, SizeBytes: int64(len(req.Data))}, nil
}

// GetCredential returns a plain secret value.
func (c *fullTestCallbacks) GetCredential(_ context.Context, name string, _ contract.Principal) (string, error) {
	return "plain:" + name, nil
}

// ResolveCredentialWithScopes returns a scoped wrapped Credential.
func (c *fullTestCallbacks) ResolveCredentialWithScopes(_ context.Context, name string, scopes []string) (contract.Credential, error) {
	return contract.NewCredential("scoped:" + name + ":" + strings.Join(scopes, ",")), nil
}

// RunSandbox returns a deterministic sandbox run outcome.
func (c *fullTestCallbacks) RunSandbox(_ context.Context, req contract.SandboxRunRequest) (contract.SandboxRunResult, error) {
	return contract.SandboxRunResult{Status: "succeeded", Stdout: req.Name}, nil
}

// CallCustomStore echoes custom store call arguments.
func (c *fullTestCallbacks) CallCustomStore(_ context.Context, store, method string, args map[string]any) (any, error) {
	return map[string]any{"store": store, "method": method, "args": args}, nil
}

// DeferTask returns a synthetic task identifier.
func (c *fullTestCallbacks) DeferTask(_ context.Context, eff contract.DeferTaskEffect) (string, error) {
	return "tid:" + eff.Task, nil
}

// EmitUI accepts bounded UI event payloads.
func (c *fullTestCallbacks) EmitUI(context.Context, map[string]any) error { return nil }

// StateSet writes one key into public session state.
func (c *fullTestCallbacks) StateSet(_ context.Context, _, k string, v any) error {
	c.state[k] = v
	return nil
}

// StateUpdate merges keys into public session state.
func (c *fullTestCallbacks) StateUpdate(_ context.Context, _ string, updates map[string]any) error {
	for k, v := range updates {
		c.state[k] = v
	}
	return nil
}

// StateDelete removes a key from public session state.
func (c *fullTestCallbacks) StateDelete(_ context.Context, _, k string) error {
	delete(c.state, k)
	return nil
}

// ServerStateGet reads a server-private state key.
func (c *fullTestCallbacks) ServerStateGet(_ context.Context, _, k string) (any, bool, error) {
	v, ok := c.serverState[k]
	return v, ok, nil
}

// ServerStateSet writes a server-private state key.
func (c *fullTestCallbacks) ServerStateSet(_ context.Context, _, k string, v any) error {
	c.serverState[k] = v
	return nil
}

// ServerStateDelete removes a server-private state key.
func (c *fullTestCallbacks) ServerStateDelete(_ context.Context, _, k string) error {
	delete(c.serverState, k)
	return nil
}

// ServerStateSnapshot returns the server-private state map.
func (c *fullTestCallbacks) ServerStateSnapshot(context.Context, string) (map[string]any, error) {
	return c.serverState, nil
}

// AssetStat returns nil for "missing" and asset metadata otherwise.
func (c *fullTestCallbacks) AssetStat(_ context.Context, id string) (*contract.AssetRecord, error) {
	// Return nil without error so not_found handling is exercised.
	if id == "missing" {
		return nil, nil
	}
	return &contract.AssetRecord{ID: id, SessionID: "sess-1", UserID: "u-1"}, nil
}

// AssetDelete succeeds for test asset deletions.
func (c *fullTestCallbacks) AssetDelete(context.Context, string) error { return nil }

// AssetURL returns a signed URL stub.
func (c *fullTestCallbacks) AssetURL(_ context.Context, id string, _ int) (string, error) {
	return "https://assets/" + id, nil
}

// MemorySearch returns a deterministic search hit.
func (c *fullTestCallbacks) MemorySearch(context.Context, string, string, int) (map[string]any, error) {
	return map[string]any{"hit": true}, nil
}

// MemoryStore succeeds for test memory writes.
func (c *fullTestCallbacks) MemoryStore(context.Context, string, string, any) error { return nil }

// SkillLoad returns a test SkillDocument.
func (c *fullTestCallbacks) SkillLoad(_ context.Context, id, _ string) (contract.SkillDocument, error) {
	return contract.SkillDocument{Descriptor: contract.SkillDescriptor{ID: id}}, nil
}

// MCPCall echoes the target MCP server and tool.
func (c *fullTestCallbacks) MCPCall(_ context.Context, srv, tool string, _ map[string]any) (any, error) {
	return srv + "/" + tool, nil
}

// Resource echoes the requested resource URI.
func (c *fullTestCallbacks) Resource(_ context.Context, uri string) (any, error) {
	return "res:" + uri, nil
}

// SkillRecordOutcome accepts skill outcome signals.
func (c *fullTestCallbacks) SkillRecordOutcome(context.Context, bool) error { return nil }

// SkillPropose accepts skill proposals.
func (c *fullTestCallbacks) SkillPropose(context.Context, string, string) (bool, error) {
	return true, nil
}

// EvaluateDecisions says yes to every question.
func (c *fullTestCallbacks) EvaluateDecisions(_ context.Context, _ any, questions []contract.DecisionRequest) (map[string]contract.DecisionResult, error) {
	yes, answers := true, map[string]contract.DecisionResult{}
	for _, question := range questions {
		answers[question.Name] = contract.DecisionResult{Kind: question.Kind, Predicate: &yes}
	}
	return answers, nil
}

// TestDispatchUnionAndPolicies verifies core, extended, additive, and policy paths in Dispatch.
func TestDispatchUnionAndPolicies(t *testing.T) {
	cb := &fullTestCallbacks{
		state:       map[string]any{},
		serverState: map[string]any{},
		journal:     map[string]any{},
	}
	active := contract.ToolCallRequest{
		InvocationID: "inv-1",
		CallID:       "call-1",
		SessionID:    "sess-1",
		Name:         "caller",
		Principal:    contract.Principal{UserID: "u-1"},
	}
	assertDispatchSuccessOps(t, cb, active)
	assertDispatchPolicyAndErrors(t, cb, active)
}

// TestAssetCallbackScope rejects foreign reads, metadata, URLs, mutations and deletes equally.
func TestAssetCallbackScope(t *testing.T) {
	cb := &fullTestCallbacks{}
	// The callback fixture owns a1 under user u-1 and session sess-1.
	for _, active := range []contract.ToolCallRequest{
		{SessionID: "sess-2", Principal: contract.Principal{UserID: "u-1"}},
		{SessionID: "sess-1", Principal: contract.Principal{UserID: "u-2"}},
	} {
		// No reverse operation should let a supplied ID override the invocation's identity.
		for _, op := range []string{"asset.get", "asset.stat", "asset.url", "asset.put", "asset.delete"} {
			out, kind, _ := Dispatch(context.Background(), cb, active, nil, op, map[string]any{"id": "a1", "data": "sample"})
			// The same not_found result hides the owner and existence of the foreign file.
			if out != nil || kind != "not_found" {
				t.Fatalf("%s returned kind %q for foreign asset", op, kind)
			}
		}
	}
}

// assertDispatchSuccessOps exercises every supported reverse op on a full callback implementation.
func assertDispatchSuccessOps(t *testing.T, cb *fullTestCallbacks, active contract.ToolCallRequest) {
	t.Helper()
	b64 := base64.StdEncoding.EncodeToString([]byte("abc"))
	cases := []struct {
		op   string
		args map[string]any
	}{
		{"tool.call", map[string]any{"name": "echo"}},
		{"sandbox.run", map[string]any{"name": "py", "code": "1+1"}},
		{"storage.call", map[string]any{"name": "kv", "method": "list", "args": nil}},
		{"storage.call", map[string]any{"action": "state.get"}},
		{"storage.call", map[string]any{"action": "journal.put", "key": "k", "value": "v"}},
		{"storage.call", map[string]any{"action": "journal.get", "key": "k"}},
		{"state.get", nil},
		{"state.set", map[string]any{"key": "a", "value": 1}},
		{"state.update", map[string]any{"updates": map[string]any{"b": 2}}},
		{"state.delete", map[string]any{"key": "a"}},
		{"state.server_set", map[string]any{"key": "sk", "value": "sv"}},
		{"state.server_get", map[string]any{"key": "sk"}},
		{"state.server_snapshot", nil},
		{"state.server_delete", map[string]any{"key": "sk"}},
		{"journal.put", map[string]any{"key": "j", "value": 9}},
		{"journal.get", map[string]any{"key": "j"}},
		{"asset.put", map[string]any{"filename": "f.txt", "data_base64": b64}},
		{"asset.get", map[string]any{"id": "a1"}},
		{"asset.stat", map[string]any{"id": "a1"}},
		{"asset.url", map[string]any{"id": "a1", "ttl_seconds": 30}},
		{"asset.delete", map[string]any{"id": "a1"}},
		{"credential.get", map[string]any{"name": "K"}},
		{"credential.get", map[string]any{"name": "K", "scopes": []any{"r"}}},
		{"approval.request", map[string]any{"message": "ok?"}},
		{"client_tool.request", map[string]any{"name": "pick"}},
		{"task.defer", map[string]any{"task": "bg", "delay_ms": 50}},
		{"ui.emit", map[string]any{"event": map[string]any{"type": "toast"}}},
		{"memory.store", map[string]any{"scope": "u", "key": "m", "value": "v"}},
		{"memory.search", map[string]any{"scope": "u", "limit": 5}},
		{"skill.load", map[string]any{"id": "sk"}},
		{"skill.record_outcome", map[string]any{"successful": true}},
		{"skill.propose", map[string]any{"name": "triage"}},
		{"mcp.call", map[string]any{"server": "docs", "tool": "find"}},
		{"resource.get", map[string]any{"uri": "db://main"}},
		{"decision.evaluate", map[string]any{"input": "x", "questions": []any{map[string]any{"kind": "predicate", "name": "allow", "prompt": "ok?"}}}},
	}
	for _, tc := range cases {
		_, kind, msg := Dispatch(context.Background(), cb, active, nil, tc.op, tc.args)
		// Fail immediately if any valid reverse operation reports an error kind.
		if kind != "" {
			t.Fatalf("Dispatch(%s) failed: kind=%q msg=%q", tc.op, kind, msg)
		}
	}
}

// assertDispatchPolicyAndErrors verifies unavailable, denied, forbidden, not_found, suspend, and error kinds.
func assertDispatchPolicyAndErrors(t *testing.T, cb *fullTestCallbacks, active contract.ToolCallRequest) {
	t.Helper()
	ctx := context.Background()
	// Nil callbacks must report unavailable.
	if _, kind, _ := Dispatch(ctx, nil, active, nil, "tool.call", map[string]any{"name": "x"}); kind != "unavailable" {
		t.Fatalf("expected unavailable for nil callbacks, got %q", kind)
	}
	// AllowedOps policy must report denied for unlisted operations.
	if _, kind, _ := Dispatch(ctx, cb, active, []string{"tool.call"}, "sandbox.run", map[string]any{"name": "py"}); kind != "denied" {
		t.Fatalf("expected denied for disallowed op, got %q", kind)
	}
	// Cross-session storage overrides must report forbidden.
	if _, kind, _ := Dispatch(ctx, cb, active, nil, "state.get", map[string]any{"session_id": "other"}); kind != "forbidden" {
		t.Fatalf("expected forbidden for cross-session state.get, got %q", kind)
	}
	// Missing assets must report not_found.
	if _, kind, _ := Dispatch(ctx, cb, active, nil, "asset.get", map[string]any{"id": "missing"}); kind != "not_found" {
		t.Fatalf("expected not_found for missing asset, got %q", kind)
	}
	// Unknown reverse operations must report unavailable.
	if _, kind, _ := Dispatch(ctx, cb, active, nil, "unknown.op", nil); kind != "unavailable" {
		t.Fatalf("expected unavailable for unknown op, got %q", kind)
	}
	// Pending approval and client-tool waits must report suspend.
	cb.suspendNext = true
	defer func() { cb.suspendNext = false }()
	if _, kind, _ := Dispatch(ctx, cb, active, nil, "approval.request", nil); kind != "suspend" {
		t.Fatalf("expected suspend for pending approval, got %q", kind)
	}
	if _, kind, _ := Dispatch(ctx, cb, active, nil, "client_tool.request", map[string]any{"name": "pick"}); kind != "suspend" {
		t.Fatalf("expected suspend for pending client tool, got %q", kind)
	}
}

// TestWireHelpersAndTailBuffer verifies effects, suspend, hook mapping, env allow-sets, and bounded tail buffering.
func TestWireHelpersAndTailBuffer(t *testing.T) {
	assertEffectsAndSuspendHelpers(t)
	assertEnvAndTailBufferHelpers(t)
}

// assertEffectsAndSuspendHelpers checks array effect decoding and scalar suspend state wrapping.
func assertEffectsAndSuspendHelpers(t *testing.T) {
	t.Helper()
	eff := ParseEffects(json.RawMessage(`[{"defer_task":{"task":"t1","delay_ms":100}},{"ui_event":{"type":"done"}}]`))
	// Require both deferred task and UI event entries to decode from array effects.
	if eff == nil || len(eff.DeferTasks) != 1 || eff.DeferTasks[0].Delay != 100*time.Millisecond || len(eff.UIEvents) != 1 {
		t.Fatalf("unexpected array effects: %+v", eff)
	}
	susp := ParseSuspendMap(map[string]any{"message": "wait", "state": "scalar"}, "call-9")
	// Require default approval reason and callID continuation fallback.
	if susp == nil || susp.Reason != "approval" || susp.ContinuationID != "call-9" {
		t.Fatalf("unexpected suspend metadata: %+v", susp)
	}
	// Require scalar suspension state values to be wrapped under "value".
	if !reflect.DeepEqual(susp.State, map[string]any{"value": "scalar"}) {
		t.Fatalf("unexpected suspend state: %+v", susp.State)
	}
}

// assertEnvAndTailBufferHelpers checks environment allow-set trimming and TailBuffer ring eviction.
func assertEnvAndTailBufferHelpers(t *testing.T) {
	t.Helper()
	allow := BuildEnvAllowSet(&Permissions{AllowedEnv: []string{" PATH ", ""}})
	// Require trimmed env keys and omission of blank entries.
	if !allow["PATH"] || len(allow) != 1 {
		t.Fatalf("unexpected env allow set: %#v", allow)
	}
	tb := NewTailBuffer(5)
	_, _ = tb.Write([]byte("hello world"))
	// Confirm oldest bytes were evicted once writes exceeded 5 bytes.
	if tb.String() != "world" {
		t.Fatalf("expected tail 'world', got %q", tb.String())
	}
}
