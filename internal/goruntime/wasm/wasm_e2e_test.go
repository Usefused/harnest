// Package wasm owns the pure-Go wazero WebAssembly executor for Fused tools.
package wasm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const goWasiGuestSource = `package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"unsafe"
)

//go:wasmimport harnest host_call
func hostCall(reqPtr, reqLen, respPtr, respCap uint32) int32

type envelope struct {
	Input map[string]any ` + "`json:\"input\"`" + `
	Ctx   map[string]any ` + "`json:\"ctx\"`" + `
}

// invokeHost marshals a reverse-call payload and copies the JSON reply from host linear memory.
func invokeHost(payload map[string]any) (map[string]any, error) {
	reqBytes, err := json.Marshal(payload)
	// Return encoding errors before touching host_call.
	if err != nil {
		return nil, err
	}
	respBuf := make([]byte, 4096)
	n := hostCall(
		uint32(uintptr(unsafe.Pointer(&reqBytes[0]))),
		uint32(len(reqBytes)),
		uint32(uintptr(unsafe.Pointer(&respBuf[0]))),
		uint32(len(respBuf)),
	)
	// Reject negative host_call status codes returned on memory/buffer errors.
	if n < 0 {
		return nil, fmt.Errorf("host_call failed with code %d", n)
	}
	var decoded map[string]any
	if err := json.Unmarshal(respBuf[:n], &decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

func writeResult(payload map[string]any) {
	raw, _ := json.Marshal(payload)
	_, _ = os.Stdout.Write(append(raw, '\n'))
}

func main() {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		writeResult(map[string]any{"error": err.Error()})
		return
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		writeResult(map[string]any{"error": err.Error()})
		return
	}
	mode, _ := env.Input["mode"].(string)
	if mode == "spin" {
		for {
		}
	}
	if mode == "host" {
		toolReply, err := invokeHost(map[string]any{
			"op":   "tool.call",
			"args": map[string]any{"name": "lookup_user", "input": map[string]any{"id": env.Input["id"]}},
		})
		if err != nil {
			writeResult(map[string]any{"error": err.Error()})
			return
		}
		_, err = invokeHost(map[string]any{
			"op":   "journal.put",
			"args": map[string]any{"key": "guest_key", "value": "guest_val"},
		})
		if err != nil {
			writeResult(map[string]any{"error": err.Error()})
			return
		}
		writeResult(map[string]any{"output": map[string]any{"host_reply": toolReply, "call_id": env.Ctx["call_id"]}})
		return
	}
	writeResult(map[string]any{
		"output": map[string]any{
			"echo":    env.Input["text"],
			"call_id": env.Ctx["call_id"],
		},
	})
}
`

// compileGoWasiGuest compiles the Go wasip1 guest binary into dir/tool.wasm.
func compileGoWasiGuest(t *testing.T, dir string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module guesttool\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(goWasiGuestSource), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	outPath := filepath.Join(dir, "tool.wasm")
	cmd := exec.Command("go", "build", "-o", outPath, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile wasip1 guest failed: %v\n%s", err, string(out))
	}
	return outPath
}

// TestCompiledGoWasiEndToEnd compiles a real Go WASI binary and tests IR wiring, callbacks, timeout, and memory limits.
func TestCompiledGoWasiEndToEnd(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	wasmPath := compileGoWasiGuest(t, tmpDir)
	relPath := "tool.wasm"
	timeoutSec := 10
	cb := &fakeCallbacks{state: map[string]any{"ok": true}}

	toolSpec := agentir.ToolSpec{
		Name: "wasi_guest",
		Runtime: agentir.ToolRuntimeSpec{
			Kind:       "wasm",
			Entrypoint: &relPath,
		},
		Options: &agentir.ToolOptionsSpec{
			TimeoutSeconds: &timeoutSec,
		},
	}

	// Verify agentir.ToolSpec wiring with realistic memory bound (512 pages = 32 MiB).
	exec, err := NewExecutorFromToolSpec(ctx, toolSpec, tmpDir, cb, 512)
	if err != nil {
		t.Fatalf("NewExecutorFromToolSpec failed: %v", err)
	}
	defer func() { _ = exec.Close(ctx) }()

	// 1. Standard stdin/stdout JSON round-trip.
	echoRes, err := exec.Execute(ctx, contract.ToolCallRequest{
		InvocationID: "inv-e2e-1",
		CallID:       "call-e2e-1",
		SessionID:    "sess-e2e",
		Name:         "wasi_guest",
		Input:        map[string]any{"text": "compiled wasip1"},
	})
	assertWasiEchoE2E(t, echoRes, err)

	// 2. Real harnest.host_call reverse callback round-trip.
	hostRes, err := exec.Execute(ctx, contract.ToolCallRequest{
		InvocationID: "inv-e2e-2",
		CallID:       "call-e2e-2",
		SessionID:    "sess-e2e",
		Name:         "wasi_guest",
		Input:        map[string]any{"mode": "host", "id": "u-99"},
	})
	assertWasiHostE2E(t, hostRes, err, cb)

	// 3. Memory limit enforcement on the compiled .wasm binary (2 pages < Go runtime initial memory).
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatalf("read tool.wasm: %v", err)
	}
	if _, memErr := NewExecutor(ctx, Config{ModuleBytes: wasmBytes, MemoryLimitPages: 2}); memErr == nil || !strings.Contains(memErr.Error(), "over limit") {
		t.Fatalf("expected memory limit rejection for compiled Go WASI binary, got: %v", memErr)
	}

	// 4. Timeout cancellation on the compiled .wasm binary.
	spinExec, err := NewExecutor(ctx, Config{
		ModuleBytes:      wasmBytes,
		MemoryLimitPages: 512,
		Timeout:          80 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewExecutor spin failed: %v", err)
	}
	defer func() { _ = spinExec.Close(ctx) }()

	if _, spinErr := spinExec.Execute(ctx, contract.ToolCallRequest{
		Name:  "wasi_guest",
		Input: map[string]any{"mode": "spin"},
	}); !errors.Is(spinErr, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded for compiled spin guest, got: %v", spinErr)
	}
}

// assertWasiEchoE2E validates the compiled Go WASI echo output and context forwarding.
func assertWasiEchoE2E(t *testing.T, res contract.ToolCallResult, err error) {
	t.Helper()
	if err != nil || res.IsErr {
		t.Fatalf("echo E2E failed: err=%v res=%#v", err, res)
	}
	outMap, ok := res.Output.(map[string]any)
	if !ok || outMap["echo"] != "compiled wasip1" || outMap["call_id"] != "call-e2e-1" {
		t.Fatalf("unexpected echo E2E output: %#v", res.Output)
	}
}

// assertWasiHostE2E validates reverse tool.call and journal.put callbacks from the compiled Go WASI guest.
func assertWasiHostE2E(t *testing.T, res contract.ToolCallResult, err error, cb *fakeCallbacks) {
	t.Helper()
	if err != nil || res.IsErr {
		t.Fatalf("host_call E2E failed: err=%v res=%#v", err, res)
	}
	outMap, ok := res.Output.(map[string]any)
	if !ok {
		t.Fatalf("expected map output, got %T (%v)", res.Output, res.Output)
	}
	if len(cb.calls) != 1 || cb.calls[0].Name != "lookup_user" {
		t.Fatalf("expected reverse call to lookup_user, got %#v", cb.calls)
	}
	if cb.journal["sess-e2e:guest_key"] != "guest_val" {
		t.Fatalf("expected guest journal_put to persist guest_val, got %#v", cb.journal)
	}
	if outMap["call_id"] != "call-e2e-2" {
		t.Fatalf("unexpected call_id in host_call E2E output: %#v", outMap)
	}
}
