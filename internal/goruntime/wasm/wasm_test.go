// Package wasm owns the pure-Go wazero WebAssembly executor for Fused tools.
package wasm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// fakeCallbacks records reverse host calls from WASM tools during unit tests.
type fakeCallbacks struct {
	contract.UnimplementedCallbacks
	state       map[string]any
	journal     map[string]any
	calls       []contract.ToolCallRequest
	lastSandbox contract.SandboxRunRequest
	lastStore   string
	lastMethod  string
	lastAsset   contract.AssetPutRequest
	lastCred    string
	lastTask    contract.DeferTaskEffect
	lastUI      map[string]any
}

// RunSandbox records sandbox run requests and returns a succeeded stub result.
func (f *fakeCallbacks) RunSandbox(_ context.Context, req contract.SandboxRunRequest) (contract.SandboxRunResult, error) {
	f.lastSandbox = req
	return contract.SandboxRunResult{Status: "succeeded", Stdout: "sandbox-ok"}, nil
}

// CallCustomStore records custom store method invocations.
func (f *fakeCallbacks) CallCustomStore(_ context.Context, storeName, method string, args map[string]any) (any, error) {
	f.lastStore = storeName
	f.lastMethod = method
	return map[string]any{"store": storeName, "method": method, "args": args}, nil
}

// GetAsset returns a stub asset record.
func (f *fakeCallbacks) GetAsset(_ context.Context, assetID string) (*contract.AssetRecord, error) {
	return &contract.AssetRecord{ID: assetID, SessionID: "s-1", UserID: "u-w", MimeType: "text/plain", Data: []byte("wasm-bytes"), SizeBytes: 10}, nil
}

// PutAsset records uploaded asset bytes.
func (f *fakeCallbacks) PutAsset(_ context.Context, req contract.AssetPutRequest) (*contract.AssetRecord, error) {
	f.lastAsset = req
	return &contract.AssetRecord{ID: "asset-w", MimeType: req.MimeType, SizeBytes: int64(len(req.Data))}, nil
}

// GetCredential records credential lookups and returns a deterministic secret stub.
func (f *fakeCallbacks) GetCredential(_ context.Context, name string, _ contract.Principal) (string, error) {
	f.lastCred = name
	return "wsec-" + name, nil
}

// DeferTask records deferred task requests.
func (f *fakeCallbacks) DeferTask(_ context.Context, effect contract.DeferTaskEffect) (string, error) {
	f.lastTask = effect
	return "task-w", nil
}

// EmitUI records emitted UI events.
func (f *fakeCallbacks) EmitUI(_ context.Context, event map[string]any) error {
	f.lastUI = event
	return nil
}

// CallTool records nested tool invocations and returns a deterministic echo payload.
func (f *fakeCallbacks) CallTool(_ context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	f.calls = append(f.calls, req)
	// Simulate a tool-level error when asked to call "fail_tool".
	if req.Name == "fail_tool" {
		return contract.ToolCallResult{IsErr: true, Error: "nested failure"}, nil
	}
	return contract.ToolCallResult{Output: map[string]any{"tool": req.Name, "echo": req.Input}}, nil
}

// RequestApproval returns an approved decision for stub completeness.
func (f *fakeCallbacks) RequestApproval(_ context.Context, _ contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{Approved: true}, nil
}

// RequestClientTool returns an empty result for stub completeness.
func (f *fakeCallbacks) RequestClientTool(_ context.Context, _ contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// GetState returns the configured session state map.
func (f *fakeCallbacks) GetState(_ context.Context, _ string) (map[string]any, error) {
	return f.state, nil
}

// GetJournal retrieves a journal entry by key.
func (f *fakeCallbacks) GetJournal(_ context.Context, sessionID, key string) (any, bool, error) {
	val, ok := f.journal[sessionID+":"+key]
	return val, ok, nil
}

// PutJournal stores a journal entry by key.
func (f *fakeCallbacks) PutJournal(_ context.Context, sessionID, key string, value any) error {
	// Initialize map lazily so minimal test fixtures need no setup boilerplate.
	if f.journal == nil {
		f.journal = map[string]any{}
	}
	f.journal[sessionID+":"+key] = value
	return nil
}

// TestWasiEchoTransform verifies WASI stdin/stdout JSON invocation and error envelope handling.
func TestWasiEchoTransform(t *testing.T) {
	ctx := context.Background()
	exec, err := NewExecutor(ctx, Config{ModuleBytes: buildWasiTransformWasm()})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}
	defer func() { _ = exec.Close(ctx) }()

	res, err := exec.Execute(ctx, contract.ToolCallRequest{
		InvocationID: "inv-1",
		CallID:       "call-1",
		SessionID:    "sess-1",
		Name:         "echo",
		Input:        map[string]any{"msg": "hello wasm"},
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if res.IsErr {
		t.Fatalf("expected non-error result, got error: %s", res.Error)
	}
	outMap, ok := res.Output.(map[string]any)
	if !ok {
		t.Fatalf("expected map output, got %T (%v)", res.Output, res.Output)
	}
	inMap, ok := outMap["input"].(map[string]any)
	if !ok || inMap["msg"] != "hello wasm" {
		t.Fatalf("unexpected echoed input: %#v", outMap)
	}
}

// TestWasiErrorEnvelope verifies that JSON {"error": "..."} on WASI stdout yields IsErr=true.
func TestWasiErrorEnvelope(t *testing.T) {
	ctx := context.Background()
	wasmBytes := buildWasiStaticStdoutWasm([]byte(`{"error":"bad input payload"}` + "\n"))
	exec, err := NewExecutor(ctx, Config{ModuleBytes: wasmBytes})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}
	defer func() { _ = exec.Close(ctx) }()

	res, err := exec.Execute(ctx, contract.ToolCallRequest{Name: "failer"})
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if !res.IsErr || res.Error != "bad input payload" {
		t.Fatalf("expected IsErr=true with 'bad input payload', got %#v", res)
	}
}

// TestWasmTimeoutCancellation verifies infinite loops abort when the per-call deadline expires.
func TestWasmTimeoutCancellation(t *testing.T) {
	ctx := context.Background()
	exec, err := NewExecutor(ctx, Config{
		ModuleBytes: buildInfiniteLoopWasm(),
		Timeout:     40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}
	defer func() { _ = exec.Close(ctx) }()

	_, err = exec.Execute(ctx, contract.ToolCallRequest{Name: "spinner"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded error, got: %v", err)
	}
}

// TestWasmMemoryBounds verifies both initial memory limit rejection and memory.grow capping.
func TestWasmMemoryBounds(t *testing.T) {
	ctx := context.Background()

	// Part 1: Initial memory above MemoryLimitPages must fail compilation or instantiation.
	execTooBig, err := NewExecutor(ctx, Config{
		ModuleBytes:      buildMemoryMinPagesWasm(4),
		MemoryLimitPages: 2,
	})
	if err == nil {
		defer func() { _ = execTooBig.Close(ctx) }()
		if _, execErr := execTooBig.Execute(ctx, contract.ToolCallRequest{Name: "too_big"}); execErr == nil {
			t.Fatalf("expected memory limit error when module requires 4 pages > limit 2")
		}
	} else if !strings.Contains(err.Error(), "over limit") {
		t.Fatalf("expected memory limit error, got: %v", err)
	}

	// Part 2: memory.grow beyond MemoryLimitPages must fail (returning -1, mapped to exit code 42).
	execGrow, err := NewExecutor(ctx, Config{
		ModuleBytes:      buildMemoryGrowWasm(3),
		MemoryLimitPages: 2,
	})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}
	defer func() { _ = execGrow.Close(ctx) }()

	res, err := execGrow.Execute(ctx, contract.ToolCallRequest{Name: "grow_fail"})
	if err != nil {
		t.Fatalf("Execute returned unexpected Go error: %v", err)
	}
	if !res.IsErr || !strings.Contains(res.Error, "42") {
		t.Fatalf("expected memory.grow rejection exit code 42, got %#v", res)
	}
}

// TestWasmHostCallReverseCallbacks verifies harnest.host_call dispatches tool.call, state.get, and journal ops.
func TestWasmHostCallReverseCallbacks(t *testing.T) {
	ctx := context.Background()
	cb := &fakeCallbacks{
		state:   map[string]any{"step": float64(3)},
		journal: map[string]any{"sess-1:k1": "v1"},
	}

	cases := []struct {
		name      string
		reqJSON   string
		checkFunc func(t *testing.T, out map[string]any)
	}{
		{
			name:    "tool.call",
			reqJSON: `{"op":"tool.call","args":{"name":"lookup","input":{"id":"42"}}}`,
			checkFunc: func(t *testing.T, out map[string]any) {
				okMap := out["ok"].(map[string]any)
				if okMap["tool"] != "lookup" {
					t.Fatalf("unexpected tool.call reply: %#v", okMap)
				}
			},
		},
		{
			name:    "state.get",
			reqJSON: `{"op":"state.get","args":{}}`,
			checkFunc: func(t *testing.T, out map[string]any) {
				okMap := out["ok"].(map[string]any)
				if okMap["step"] != float64(3) {
					t.Fatalf("unexpected state.get reply: %#v", okMap)
				}
			},
		},
		{
			name:    "journal.put",
			reqJSON: `{"op":"journal.put","args":{"key":"k2","value":"v2"}}`,
			checkFunc: func(t *testing.T, out map[string]any) {
				if cb.journal["sess-1:k2"] != "v2" {
					t.Fatalf("expected journal entry k2=v2, got %#v", cb.journal)
				}
			},
		},
		{
			name:    "journal.get",
			reqJSON: `{"op":"journal.get","args":{"key":"k1"}}`,
			checkFunc: func(t *testing.T, out map[string]any) {
				okMap := out["ok"].(map[string]any)
				if okMap["found"] != true || okMap["value"] != "v1" {
					t.Fatalf("unexpected journal.get reply: %#v", okMap)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outMap := runHostCallCase(t, ctx, cb, tc.reqJSON)
			tc.checkFunc(t, outMap)
		})
	}
}

// runHostCallCase executes one host_call WASM fixture and returns its decoded JSON output map.
func runHostCallCase(t *testing.T, ctx context.Context, cb *fakeCallbacks, reqJSON string) map[string]any {
	t.Helper()
	exec, err := NewExecutor(ctx, Config{
		ModuleBytes: buildHostCallWasm([]byte(reqJSON)),
		Callbacks:   cb,
	})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}
	defer func() { _ = exec.Close(ctx) }()

	res, err := exec.Execute(ctx, contract.ToolCallRequest{
		InvocationID: "inv-h",
		CallID:       "call-h",
		SessionID:    "sess-1",
		Name:         "caller",
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	// Verify no unexpected tool-level error occurred before decoding output map.
	if res.IsErr {
		t.Fatalf("unexpected IsErr: %s", res.Error)
	}
	outMap, ok := res.Output.(map[string]any)
	// Enforce map output shape for host_call wrapper fixtures.
	if !ok {
		t.Fatalf("expected map output, got %T (%v)", res.Output, res.Output)
	}
	return outMap
}

// TestResolveWasmPathContainment enforces canonical baseDir containment including symlink escapes.
func TestResolveWasmPathContainment(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	insideFile := filepath.Join(base, "ok.wasm")
	outsideFile := filepath.Join(outside, "escape.wasm")
	if err := os.WriteFile(insideFile, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write inside file: %v", err)
	}
	if err := os.WriteFile(outsideFile, []byte("no"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	escapeLink := filepath.Join(base, "link.wasm")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}

	relOK := "ok.wasm"
	if _, err := resolveWasmPath(agentir.ToolSpec{Name: "t", Runtime: agentir.ToolRuntimeSpec{Module: &relOK}}, base); err != nil {
		t.Fatalf("expected relative path inside baseDir to succeed, got: %v", err)
	}
	for _, bad := range []string{outsideFile, filepath.Join("..", filepath.Base(outside), "escape.wasm"), "link.wasm"} {
		badCopy := bad
		if _, err := resolveWasmPath(agentir.ToolSpec{Name: "t", Runtime: agentir.ToolRuntimeSpec{Module: &badCopy}}, base); err == nil {
			t.Fatalf("expected path %q to be rejected as escaping baseDir", bad)
		}
	}
}

// TestWasiTruncatedStdoutIsError ensures truncated stdout returns an error result instead of partial text.
func TestWasiTruncatedStdoutIsError(t *testing.T) {
	ctx := context.Background()
	wasmBytes := buildWasiStaticStdoutWasm([]byte(`{"output":"0123456789abcdef"}` + "\n"))
	exec, err := NewExecutor(ctx, Config{ModuleBytes: wasmBytes, MaxOutputBytes: 10})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}
	defer func() { _ = exec.Close(ctx) }()

	res, err := exec.Execute(ctx, contract.ToolCallRequest{Name: "noisy"})
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if !res.IsErr || !strings.Contains(res.Error, "exceeded") {
		t.Fatalf("expected truncation error result, got %#v", res)
	}
}

// TestParseStdoutOutcomeNonZeroExit verifies non-zero exits fail unless error envelope is explicitly returned.
func TestParseStdoutOutcomeNonZeroExit(t *testing.T) {
	res := parseStdoutOutcome("tool_a", "call-1", []byte(`{"output":"looks ok"}`), true, 2, []byte("boom"))
	if !res.IsErr || !strings.Contains(res.Error, "boom") {
		t.Fatalf("expected non-zero exit with output envelope to fail, got %#v", res)
	}
	explicit := parseStdoutOutcome("tool_a", "call-1", []byte(`{"error":"bad arg"}`), true, 2, nil)
	if !explicit.IsErr || explicit.Error != "bad arg" {
		t.Fatalf("expected explicit error envelope to be preserved, got %#v", explicit)
	}
}

// TestWasmExtendedHostOpsPermissionsEffectsAndSuspend verifies new host ops, AllowedOps/AllowedPaths, effects, and suspend parsing.
func TestWasmExtendedHostOpsPermissionsEffectsAndSuspend(t *testing.T) {
	cb := &fakeCallbacks{state: map[string]any{"x": 1}, journal: map[string]any{"s-1:k": "v"}}
	ctx := withCallContext(context.Background(), contract.ToolCallRequest{
		InvocationID: "inv-w", CallID: "call-w", SessionID: "s-1", Name: "wtool", Principal: contract.Principal{UserID: "u-w"},
	}, cb)

	assertWasmHostOps(t, ctx, cb)
	assertWasmPoliciesAndOutcomes(t, cb)
}

// assertWasmHostOps exercises all extended host_call operations against fakeCallbacks.
func assertWasmHostOps(t *testing.T, ctx context.Context, cb *fakeCallbacks) {
	t.Helper()
	cases := []string{
		`{"op":"approval.request","args":{"message":"Approve?"}}`,
		`{"op":"client_tool.request","args":{"name":"pick"}}`,
		`{"op":"sandbox.run","args":{"name":"py","code":"print(1)"}}`,
		`{"op":"asset.get","args":{"asset_id":"a-1"}}`,
		`{"op":"asset.put","args":{"filename":"a.txt","data_base64":"` + base64.StdEncoding.EncodeToString([]byte("hi")) + `"}}`,
		`{"op":"credential.get","args":{"name":"KEY"}}`,
		`{"op":"task.defer","args":{"task":"t1","delay_ms":100}}`,
		`{"op":"ui.emit","args":{"event":{"type":"toast"}}}`,
		`{"op":"storage.call","args":{"name":"kv","method":"get","args":{"k":"v"}}}`,
		`{"op":"storage.call","args":{"method":"state.get"}}`,
	}
	for _, raw := range cases {
		reply := handleHostCall(ctx, []byte(raw))
		if reply.Error != nil {
			t.Fatalf("host op %s failed: %#v", raw, reply.Error)
		}
	}
	if cb.lastStore != "kv" || cb.lastCred != "KEY" || cb.lastTask.Delay != 100*time.Millisecond || cb.lastUI["type"] != "toast" {
		t.Fatalf("unexpected callback state: store=%s cred=%s task=%+v ui=%#v", cb.lastStore, cb.lastCred, cb.lastTask, cb.lastUI)
	}
}

// assertWasmPoliciesAndOutcomes verifies AllowedOps, mount parsing, effects, and suspend handling.
func assertWasmPoliciesAndOutcomes(t *testing.T, cb *fakeCallbacks) {
	t.Helper()
	restrictedCtx := withCallContext(context.Background(), contract.ToolCallRequest{SessionID: "s-1"}, cb, "tool.call")
	denied := handleHostCall(restrictedCtx, []byte(`{"op":"sandbox.run","args":{"name":"py"}}`))
	if denied.Error == nil || denied.Error.Kind != "denied" {
		t.Fatalf("expected denied reply, got %#v", denied)
	}
	h, g := splitMountSpec("/tmp/ro:/data")
	if h != "/tmp/ro" || g != "/data" {
		t.Fatalf("unexpected mount spec split: %q %q", h, g)
	}
	assertWasmEffectsAndSuspend(t)
}

// assertWasmEffectsAndSuspend verifies effects and suspend JSON envelope extraction.
func assertWasmEffectsAndSuspend(t *testing.T) {
	t.Helper()
	effRes := parseStdoutOutcome("t", "c-1", []byte(`{"output":"ok","effects":{"tasks":[{"task":"t2"}],"ui_events":[{"type":"e1"}]}}`), false, 0, nil)
	if effRes.Effects == nil || len(effRes.Effects.DeferTasks) != 1 || len(effRes.Effects.UIEvents) != 1 {
		t.Fatalf("unexpected wasm effects: %+v", effRes)
	}
	suspRes := parseStdoutOutcome("t", "c-2", []byte(`{"suspend":{"message":"Hold","state":{"id":9}}}`), false, 0, nil)
	if suspRes.IsErr || suspRes.Suspend == nil || suspRes.Suspend.ContinuationID != "c-2" || suspRes.Suspend.State["id"] != float64(9) {
		t.Fatalf("unexpected wasm suspend: %+v", suspRes)
	}
}

// TestHostCallCrossSessionDeniedAndReplySize verifies session isolation and negative required-size replies.
func TestHostCallCrossSessionDeniedAndReplySize(t *testing.T) {
	cb := &fakeCallbacks{
		state:   map[string]any{"ok": true},
		journal: map[string]any{"sess-2:secret": "nope"},
	}
	ctx := withCallContext(context.Background(), contract.ToolCallRequest{SessionID: "sess-1"}, cb)
	for _, req := range []string{
		`{"op":"state.get","args":{"session_id":"sess-2"}}`,
		`{"op":"journal.get","args":{"session_id":"sess-2","key":"secret"}}`,
		`{"op":"journal.put","args":{"session_id":"sess-2","key":"k","value":"v"}}`,
	} {
		reply := handleHostCall(ctx, []byte(req))
		if reply.Error == nil || reply.Error.Kind != "forbidden" {
			t.Fatalf("expected forbidden error for %s, got %#v", req, reply)
		}
	}
	if _, exists := cb.journal["sess-2:k"]; exists {
		t.Fatalf("cross-session journal.put mutated another session")
	}

	// Verify writeHostReply returns -len(encoded) when respCap is too small.
	rt := wazero.NewRuntime(context.Background())
	defer func() { _ = rt.Close(context.Background()) }()
	mod, err := rt.Instantiate(context.Background(), buildMemoryMinPagesWasm(1))
	if err != nil {
		t.Fatalf("instantiate memory fixture: %v", err)
	}
	reply := hostCallReply{OK: map[string]any{"value": "hello world"}}
	encoded, _ := json.Marshal(reply)
	got := writeHostReply(mod.Memory(), 0, 4, reply)
	if got != -int32(len(encoded)) {
		t.Fatalf("expected required negative size %d, got %d", -int32(len(encoded)), got)
	}
}

// --- Minimal pure-Go WebAssembly binary builder helpers for self-contained tests ---

// wasmSection encodes one WebAssembly binary section with its ID and length-prefixed payload.
func wasmSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = append(out, uleb128(uint32(len(payload)))...)
	return append(out, payload...)
}

// uleb128 encodes an unsigned 32-bit integer in WebAssembly LEB128 format.
func uleb128(v uint32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		// Set continuation bit when higher bits remain.
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

// sleb128 encodes a signed 32-bit integer in WebAssembly signed LEB128 format.
func sleb128(v int32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		done := (v == 0 && (b&0x40) == 0) || (v == -1 && (b&0x40) != 0)
		// Set continuation bit until sign bit matches remaining arithmetic shift bits.
		if !done {
			b |= 0x80
		}
		out = append(out, b)
		if done {
			return out
		}
	}
}

// wasmString encodes a length-prefixed UTF-8 WebAssembly name.
func wasmString(s string) []byte {
	out := uleb128(uint32(len(s)))
	return append(out, []byte(s)...)
}

// encodeFuncType encodes one WebAssembly function signature `(params...) -> (results...)`.
func encodeFuncType(params, results []byte) []byte {
	out := []byte{0x60}
	out = append(out, uleb128(uint32(len(params)))...)
	out = append(out, params...)
	out = append(out, uleb128(uint32(len(results)))...)
	return append(out, results...)
}

// encodeVector prefixes a count of encoded items for section payloads.
func encodeVector(items ...[]byte) []byte {
	out := uleb128(uint32(len(items)))
	for _, item := range items {
		out = append(out, item...)
	}
	return out
}

// encodeFuncImport encodes an imported function descriptor `(module, name, typeIdx)`.
func encodeFuncImport(mod, name string, typeIdx uint32) []byte {
	out := wasmString(mod)
	out = append(out, wasmString(name)...)
	out = append(out, 0x00)
	return append(out, uleb128(typeIdx)...)
}

// encodeExport encodes a named module export (`kind`: 0x00=func, 0x02=memory).
func encodeExport(name string, kind byte, idx uint32) []byte {
	out := wasmString(name)
	out = append(out, kind)
	return append(out, uleb128(idx)...)
}

// encodeBody encodes a function body with optional i32 locals and terminating `end` opcode.
func encodeBody(i32Locals uint32, code []byte) []byte {
	var body []byte
	// Declare packed i32 locals when requested by test functions.
	if i32Locals > 0 {
		body = append(body, 0x01)
		body = append(body, uleb128(i32Locals)...)
		body = append(body, 0x7f)
	} else {
		body = append(body, 0x00)
	}
	body = append(body, code...)
	body = append(body, 0x0b)
	out := uleb128(uint32(len(body)))
	return append(out, body...)
}

// encodeActiveData encodes an active memory data segment placed at a constant i32 offset.
func encodeActiveData(offset int32, data []byte) []byte {
	out := []byte{0x00, 0x41}
	out = append(out, sleb128(offset)...)
	out = append(out, 0x0b)
	out = append(out, uleb128(uint32(len(data)))...)
	return append(out, data...)
}

// assembleWasm prepends the WebAssembly magic header and version 1 to ordered sections.
func assembleWasm(sections ...[]byte) []byte {
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	for _, s := range sections {
		out = append(out, s...)
	}
	return out
}

// i32Const emits `i32.const <v>` bytecode.
func i32Const(v int32) []byte {
	return append([]byte{0x41}, sleb128(v)...)
}

// i32Store emits `i32.store` with natural alignment at static offset 0.
func i32Store() []byte {
	return []byte{0x36, 0x02, 0x00}
}

// i32Load emits `i32.load` with natural alignment at static offset 0.
func i32Load() []byte {
	return []byte{0x28, 0x02, 0x00}
}

// emitStoreWord emits instructions storing a constant i32 word at a constant memory address.
func emitStoreWord(addr, val int32) []byte {
	var code []byte
	code = append(code, i32Const(addr)...)
	code = append(code, i32Const(val)...)
	return append(code, i32Store()...)
}

// buildWasiTransformWasm builds a WASI command module that reads stdin and wraps it as `{"output":<stdin>}`.
func buildWasiTransformWasm() []byte {
	const i32 = 0x7f
	// Type 0: (i32, i32, i32, i32) -> i32; Type 1: () -> ()
	types := wasmSection(1, encodeVector(
		encodeFuncType([]byte{i32, i32, i32, i32}, []byte{i32}),
		encodeFuncType(nil, nil),
	))
	// Func 0: fd_read, Func 1: fd_write
	imports := wasmSection(2, encodeVector(
		encodeFuncImport("wasi_snapshot_preview1", "fd_read", 0),
		encodeFuncImport("wasi_snapshot_preview1", "fd_write", 0),
	))
	// Func 2: _start (type 1)
	funcs := wasmSection(3, encodeVector([]byte{0x01}))
	mem := wasmSection(5, encodeVector([]byte{0x00, 0x01}))
	exports := wasmSection(7, encodeVector(
		encodeExport("memory", 0x02, 0),
		encodeExport("_start", 0x00, 2),
	))

	var code []byte
	// Setup read iovec at 0: ptr=266, len=1024; fd_read(0, 0, 1, 8) -> drop.
	code = append(code, emitStoreWord(0, 266)...)
	code = append(code, emitStoreWord(4, 1024)...)
	code = append(code, i32Const(0)...)
	code = append(code, i32Const(0)...)
	code = append(code, i32Const(1)...)
	code = append(code, i32Const(8)...)
	code = append(code, 0x10, 0x00, 0x1a) // call fd_read; drop

	// Setup write iovecs at 16..39: `{"output":` + stdin[nread] + `}`.
	code = append(code, emitStoreWord(16, 256)...)
	code = append(code, emitStoreWord(20, 10)...)
	code = append(code, emitStoreWord(24, 266)...)
	code = append(code, i32Const(28)...)
	code = append(code, i32Const(8)...)
	code = append(code, i32Load()...)
	code = append(code, i32Store()...)
	code = append(code, emitStoreWord(32, 2048)...)
	code = append(code, emitStoreWord(36, 1)...)

	// fd_write(1, 16, 3, 40) -> drop.
	code = append(code, i32Const(1)...)
	code = append(code, i32Const(16)...)
	code = append(code, i32Const(3)...)
	code = append(code, i32Const(40)...)
	code = append(code, 0x10, 0x01, 0x1a)

	bodies := wasmSection(10, encodeVector(encodeBody(0, code)))
	data := wasmSection(11, encodeVector(
		encodeActiveData(256, []byte(`{"output":`)),
		encodeActiveData(2048, []byte(`}`)),
	))
	return assembleWasm(types, imports, funcs, mem, exports, bodies, data)
}

// buildWasiStaticStdoutWasm builds a WASI module that writes fixed bytes to stdout.
func buildWasiStaticStdoutWasm(payload []byte) []byte {
	const i32 = 0x7f
	types := wasmSection(1, encodeVector(
		encodeFuncType([]byte{i32, i32, i32, i32}, []byte{i32}),
		encodeFuncType(nil, nil),
	))
	imports := wasmSection(2, encodeVector(
		encodeFuncImport("wasi_snapshot_preview1", "fd_write", 0),
	))
	funcs := wasmSection(3, encodeVector([]byte{0x01}))
	mem := wasmSection(5, encodeVector([]byte{0x00, 0x01}))
	exports := wasmSection(7, encodeVector(
		encodeExport("memory", 0x02, 0),
		encodeExport("_start", 0x00, 1),
	))

	var code []byte
	code = append(code, emitStoreWord(0, 256)...)
	code = append(code, emitStoreWord(4, int32(len(payload)))...)
	code = append(code, i32Const(1)...)
	code = append(code, i32Const(0)...)
	code = append(code, i32Const(1)...)
	code = append(code, i32Const(8)...)
	code = append(code, 0x10, 0x00, 0x1a)

	bodies := wasmSection(10, encodeVector(encodeBody(0, code)))
	data := wasmSection(11, encodeVector(encodeActiveData(256, payload)))
	return assembleWasm(types, imports, funcs, mem, exports, bodies, data)
}

// buildInfiniteLoopWasm builds a module whose _start loops forever to test context timeouts.
func buildInfiniteLoopWasm() []byte {
	types := wasmSection(1, encodeVector(encodeFuncType(nil, nil)))
	funcs := wasmSection(3, encodeVector([]byte{0x00}))
	exports := wasmSection(7, encodeVector(encodeExport("_start", 0x00, 0)))
	// loop (br 0) end
	code := []byte{0x03, 0x40, 0x0c, 0x00, 0x0b}
	bodies := wasmSection(10, encodeVector(encodeBody(0, code)))
	return assembleWasm(types, funcs, exports, bodies)
}

// buildMemoryMinPagesWasm builds a module declaring minPages of initial linear memory.
func buildMemoryMinPagesWasm(minPages uint32) []byte {
	types := wasmSection(1, encodeVector(encodeFuncType(nil, nil)))
	funcs := wasmSection(3, encodeVector([]byte{0x00}))
	mem := wasmSection(5, encodeVector(append([]byte{0x00}, uleb128(minPages)...)))
	exports := wasmSection(7, encodeVector(
		encodeExport("memory", 0x02, 0),
		encodeExport("_start", 0x00, 0),
	))
	bodies := wasmSection(10, encodeVector(encodeBody(0, nil)))
	return assembleWasm(types, funcs, mem, exports, bodies)
}

// buildMemoryGrowWasm builds a module that attempts memory.grow(delta) and exits 42 if rejected.
func buildMemoryGrowWasm(delta uint32) []byte {
	const i32 = 0x7f
	types := wasmSection(1, encodeVector(
		encodeFuncType([]byte{i32}, nil),
		encodeFuncType(nil, nil),
	))
	imports := wasmSection(2, encodeVector(
		encodeFuncImport("wasi_snapshot_preview1", "proc_exit", 0),
	))
	funcs := wasmSection(3, encodeVector([]byte{0x01}))
	mem := wasmSection(5, encodeVector([]byte{0x00, 0x01}))
	exports := wasmSection(7, encodeVector(
		encodeExport("memory", 0x02, 0),
		encodeExport("_start", 0x00, 1),
	))

	// If (memory.grow delta) == -1 then proc_exit(42) else proc_exit(0).
	var code []byte
	code = append(code, i32Const(int32(delta))...)
	code = append(code, 0x40, 0x00) // memory.grow 0
	code = append(code, i32Const(-1)...)
	code = append(code, 0x46)       // i32.eq
	code = append(code, 0x04, 0x40) // if
	code = append(code, i32Const(42)...)
	code = append(code, 0x10, 0x00) // proc_exit(42)
	code = append(code, 0x05)       // else
	code = append(code, i32Const(0)...)
	code = append(code, 0x10, 0x00) // proc_exit(0)
	code = append(code, 0x0b)       // end

	bodies := wasmSection(10, encodeVector(encodeBody(0, code)))
	return assembleWasm(types, imports, funcs, mem, exports, bodies)
}

// buildHostCallWasm builds a module calling harnest.host_call and writing `{"output":<reply>}` to stdout.
func buildHostCallWasm(reqJSON []byte) []byte {
	const i32 = 0x7f
	types := wasmSection(1, encodeVector(
		encodeFuncType([]byte{i32, i32, i32, i32}, []byte{i32}),
		encodeFuncType(nil, nil),
	))
	imports := wasmSection(2, encodeVector(
		encodeFuncImport("harnest", "host_call", 0),
		encodeFuncImport("wasi_snapshot_preview1", "fd_write", 0),
	))
	funcs := wasmSection(3, encodeVector([]byte{0x01}))
	mem := wasmSection(5, encodeVector([]byte{0x00, 0x01}))
	exports := wasmSection(7, encodeVector(
		encodeExport("memory", 0x02, 0),
		encodeExport("_start", 0x00, 2),
	))

	var code []byte
	// local 0 = host_call(256, len(reqJSON), 1024, 1000)
	code = append(code, i32Const(256)...)
	code = append(code, i32Const(int32(len(reqJSON)))...)
	code = append(code, i32Const(1024)...)
	code = append(code, i32Const(1000)...)
	code = append(code, 0x10, 0x00) // call host_call
	code = append(code, 0x21, 0x00) // local.set 0

	// Write `{"output":` + reply[local 0] + `}` using three iovecs at 16..39.
	code = append(code, emitStoreWord(16, 1014)...)
	code = append(code, emitStoreWord(20, 10)...)
	code = append(code, emitStoreWord(24, 1024)...)
	code = append(code, i32Const(28)...)
	code = append(code, 0x20, 0x00) // local.get 0
	code = append(code, i32Store()...)
	code = append(code, emitStoreWord(32, 2048)...)
	code = append(code, emitStoreWord(36, 1)...)

	code = append(code, i32Const(1)...)
	code = append(code, i32Const(16)...)
	code = append(code, i32Const(3)...)
	code = append(code, i32Const(40)...)
	code = append(code, 0x10, 0x01, 0x1a) // call fd_write; drop

	bodies := wasmSection(10, encodeVector(encodeBody(1, code)))
	data := wasmSection(11, encodeVector(
		encodeActiveData(256, reqJSON),
		encodeActiveData(1014, []byte(`{"output":`)),
		encodeActiveData(2048, []byte(`}`)),
	))
	return assembleWasm(types, imports, funcs, mem, exports, bodies, data)
}
