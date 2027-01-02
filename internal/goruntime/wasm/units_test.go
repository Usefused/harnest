// Unit tests verifying principal/deadline_ms wire encoding and ExecuteHook/ExecuteTask/ExecuteCron in wasm.
package wasm

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestEncodeCallInputPrincipalAndDeadline verifies principal is string|null and deadline_ms is populated.
func TestEncodeCallInputPrincipalAndDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	ctxUser := encodeAndExtractCtx(t, ctx, contract.ToolCallRequest{
		Name:      "t1",
		Principal: contract.Principal{UserID: "alice", Claims: map[string]any{"role": "admin"}},
	})
	// Confirm principal encodes as a bare string rather than the Go struct object.
	if ctxUser["principal"] != "alice" {
		t.Fatalf("expected principal string 'alice', got %#v", ctxUser["principal"])
	}
	dl, ok := ctxUser["deadline_ms"].(float64)
	if !ok || dl <= 0 || dl > 2100 {
		t.Fatalf("expected positive deadline_ms <= 2100, got %#v", ctxUser["deadline_ms"])
	}

	ctxNil := encodeAndExtractCtx(t, context.Background(), contract.ToolCallRequest{Name: "t2"})
	if ctxNil["principal"] != nil || ctxNil["deadline_ms"] != nil {
		t.Fatalf("expected null principal and deadline_ms, got %#v", ctxNil)
	}
}

// encodeAndExtractCtx encodes a call envelope and returns its decoded ctx object map.
func encodeAndExtractCtx(t *testing.T, ctx context.Context, call contract.ToolCallRequest) map[string]any {
	t.Helper()
	raw, err := encodeCallInput(ctx, call)
	if err != nil {
		t.Fatalf("encodeCallInput failed: %v", err)
	}
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	return env["ctx"].(map[string]any)
}

// TestExecuteHookTaskAndCron verifies WASM ExecuteHook, ExecuteTask, and ExecuteCron invoke the module cleanly.
func TestExecuteHookTaskAndCron(t *testing.T) {
	ctx := context.Background()
	exec, err := NewExecutor(ctx, Config{
		ModuleBytes: buildWasiTransformWasm(),
		ModuleName:  "default_mod",
		Timeout:     3 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}
	defer func() { _ = exec.Close(ctx) }()

	assertWasmExecuteTask(t, ctx, exec)
	assertWasmExecuteCron(t, ctx, exec)
	assertWasmExecuteHook(t, ctx)
}

// assertWasmExecuteTask verifies ExecuteTask forwards task name, input, principal string, and deadline_ms.
func assertWasmExecuteTask(t *testing.T, ctx context.Context, exec *Executor) {
	t.Helper()
	taskRes, err := exec.ExecuteTask(ctx, "send_email", map[string]any{"to": "a@b.com"}, contract.ToolCallRequest{
		InvocationID: "inv-t",
		CallID:       "call-t",
		Principal:    contract.Principal{UserID: "bob"},
	})
	if err != nil || taskRes.IsErr {
		t.Fatalf("ExecuteTask failed: res=%+v err=%v", taskRes, err)
	}
	taskOut := taskRes.Output.(map[string]any)
	if taskOut["input"].(map[string]any)["to"] != "a@b.com" {
		t.Fatalf("unexpected task input echo: %#v", taskOut)
	}
	taskCtx := taskOut["ctx"].(map[string]any)
	if taskCtx["tool_name"] != "send_email" || taskCtx["principal"] != "bob" || taskCtx["deadline_ms"] == nil {
		t.Fatalf("unexpected task ctx: %#v", taskCtx)
	}
}

// assertWasmExecuteCron verifies ExecuteCron sends an empty input object and uses the cron name.
func assertWasmExecuteCron(t *testing.T, ctx context.Context, exec *Executor) {
	t.Helper()
	cronRes, err := exec.ExecuteCron(ctx, "nightly_sync", contract.ToolCallRequest{InvocationID: "inv-c", CallID: "call-c"})
	if err != nil || cronRes.IsErr {
		t.Fatalf("ExecuteCron failed: res=%+v err=%v", cronRes, err)
	}
	cronOut := cronRes.Output.(map[string]any)
	if cronOut["ctx"].(map[string]any)["tool_name"] != "nightly_sync" {
		t.Fatalf("unexpected cron ctx: %#v", cronOut)
	}
}

// assertWasmExecuteHook verifies ExecuteHook maps structured JSON hook fields into contract.HookResponse.
func assertWasmExecuteHook(t *testing.T, ctx context.Context) {
	t.Helper()
	hookExec, err := NewExecutor(ctx, Config{
		ModuleBytes: buildWasiStaticStdoutWasm([]byte(`{"output":{"model_override":"gpt-5","drop_event":true,"headers":{"x-ok":"1"}}}` + "\n")),
		ModuleName:  "hook_mod",
	})
	if err != nil {
		t.Fatalf("NewExecutor hook failed: %v", err)
	}
	defer func() { _ = hookExec.Close(ctx) }()
	hookResp, err := hookExec.ExecuteHook(ctx, contract.HookRequest{Phase: "before_model", InvocationID: "inv-h", CallID: "call-h"})
	if err != nil {
		t.Fatalf("ExecuteHook failed: %v", err)
	}
	if hookResp.ModelOverride != "gpt-5" || !hookResp.DropEvent || hookResp.Headers["x-ok"] != "1" {
		t.Fatalf("unexpected hook response: %+v", hookResp)
	}
}
