// Package pyunit owns the supervised Python unit worker executor for Fused tools.
package pyunit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// fakeCallbacks records reverse tool and storage calls issued by Python unit workers.
type fakeCallbacks struct {
	state   map[string]any
	journal map[string]any
	calls   []contract.ToolCallRequest
}

// CallTool records nested tool calls and echoes input payloads.
func (f *fakeCallbacks) CallTool(_ context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	f.calls = append(f.calls, req)
	return contract.ToolCallResult{Output: map[string]any{"called": req.Name, "input": req.Input}}, nil
}

// RequestApproval returns an approved decision for interface completeness.
func (f *fakeCallbacks) RequestApproval(_ context.Context, _ contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{Approved: true}, nil
}

// RequestClientTool returns an empty result for interface completeness.
func (f *fakeCallbacks) RequestClientTool(_ context.Context, _ contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// GetState returns the configured session state map.
func (f *fakeCallbacks) GetState(_ context.Context, _ string) (map[string]any, error) {
	return f.state, nil
}

// GetJournal retrieves a journal entry by session ID and key.
func (f *fakeCallbacks) GetJournal(_ context.Context, sessionID, key string) (any, bool, error) {
	val, ok := f.journal[sessionID+":"+key]
	return val, ok, nil
}

// PutJournal stores a journal entry by session ID and key.
func (f *fakeCallbacks) PutJournal(_ context.Context, sessionID, key string, value any) error {
	// Initialize storage lazily for test fixtures.
	if f.journal == nil {
		f.journal = map[string]any{}
	}
	f.journal[sessionID+":"+key] = value
	return nil
}

// writeDummyExec creates an executable stub file in dir for interpreter resolution tests.
func writeDummyExec(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// TestResolvePython verifies interpreter resolution across host, embedded, container, and none modes.
func TestResolvePython(t *testing.T) {
	t.Run("host env override", func(t *testing.T) {
		tmp := t.TempDir()
		override := writeDummyExec(t, filepath.Join(tmp, "custom-py"))
		t.Setenv("HARNEST_PYTHON", override)
		got, err := ResolvePython(agentir.PythonRuntimeSpec{Required: true, Packaging: "host"}, tmp)
		if err != nil || got != override {
			t.Fatalf("expected %s, got %s (err=%v)", override, got, err)
		}
	})

	t.Run("host local venv", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("HARNEST_PYTHON", "")
		venvPy := writeDummyExec(t, filepath.Join(tmp, ".venv", "bin", "python"))
		got, err := ResolvePython(agentir.PythonRuntimeSpec{Required: true, Packaging: "host"}, tmp)
		if err != nil || got != venvPy {
			t.Fatalf("expected %s, got %s (err=%v)", venvPy, got, err)
		}
	})

	t.Run("embedded runtime", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("HARNEST_PYTHON", "")
		embPy := writeDummyExec(t, filepath.Join(tmp, "runtime", "python", "bin", "python3"))
		got, err := ResolvePython(agentir.PythonRuntimeSpec{Required: true, Packaging: "embedded"}, tmp)
		if err != nil || got != embPy {
			t.Fatalf("expected %s, got %s (err=%v)", embPy, got, err)
		}
		if _, err := ResolvePython(agentir.PythonRuntimeSpec{Required: true, Packaging: "embedded"}, t.TempDir()); err == nil {
			t.Fatalf("expected error when embedded python binary is missing")
		}
	})

	t.Run("none and invalid packaging", func(t *testing.T) {
		if _, err := ResolvePython(agentir.PythonRuntimeSpec{Packaging: "none"}, ""); err == nil {
			t.Fatalf("expected error for packaging=none")
		}
		if _, err := ResolvePython(agentir.PythonRuntimeSpec{Packaging: "bogus"}, ""); err == nil {
			t.Fatalf("expected error for unsupported packaging")
		}
	})
}

// repoRootOrSkip locates the Harnest repository root for finding .venv and sdk/python.
func repoRootOrSkip(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", "..", ".."))
	// Skip real Python tests only if no interpreter is available in the environment.
	if _, err := ResolvePython(agentir.PythonRuntimeSpec{Required: true, Packaging: "host"}, root); err != nil {
		t.Skipf("python interpreter unavailable: %v", err)
	}
	return root
}

// TestExecuteTempModuleAndReverseCallback runs a real Python serve worker with reverse callbacks.
func TestExecuteTempModuleAndReverseCallback(t *testing.T) {
	root := repoRootOrSkip(t)
	tmp := t.TempDir()
	modSource := `from __future__ import annotations
from unit import UnitContext, tool

@tool(name="compose", description="Call host tool and journal.")
async def compose(ctx: UnitContext, input_data: dict) -> dict:
    res = await ctx.tools.call("echo_tool", {"text": input_data["msg"]})
    await ctx.storage("journal").put(session_id="s1", key="last", value=input_data["msg"])
    saved = await ctx.storage("journal").get(session_id="s1", key="last")
    return {"tool_reply": res, "saved": saved}
`
	if err := os.WriteFile(filepath.Join(tmp, "sample_tools.py"), []byte(modSource), 0o644); err != nil {
		t.Fatalf("write module: %v", err)
	}

	modName := "sample_tools"
	symName := "compose"
	cb := &fakeCallbacks{}
	exec, err := NewExecutor(Config{
		Tool: agentir.ToolSpec{
			Name: "compose",
			Runtime: agentir.ToolRuntimeSpec{
				Kind:   "python_unit",
				Module: &modName,
				Symbol: &symName,
			},
		},
		PythonSpec: agentir.PythonRuntimeSpec{Required: true, Packaging: "host"},
		BaseDir:    root,
		SDKDir:     filepath.Join(root, "sdk", "python"),
		PythonPath: []string{tmp},
		Callbacks:  cb,
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}
	defer func() { _ = exec.Close() }()

	res, err := exec.Execute(context.Background(), contract.ToolCallRequest{
		InvocationID: "inv-py-1",
		CallID:       "call-py-1",
		SessionID:    "s1",
		Name:         "compose",
		Input:        map[string]any{"msg": "hello pyunit"},
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	assertComposeResult(t, res, cb)
}

// assertComposeResult verifies the composed tool output and recorded nested callback.
func assertComposeResult(t *testing.T, res contract.ToolCallResult, cb *fakeCallbacks) {
	t.Helper()
	if res.IsErr {
		t.Fatalf("expected non-error result, got: %s", res.Error)
	}
	outMap, ok := res.Output.(map[string]any)
	if !ok {
		t.Fatalf("expected map output, got %T (%v)", res.Output, res.Output)
	}
	savedMap, ok := outMap["saved"].(map[string]any)
	if !ok || savedMap["found"] != true || savedMap["value"] != "hello pyunit" {
		t.Fatalf("unexpected journal round-trip: %#v", outMap)
	}
	if len(cb.calls) != 1 || cb.calls[0].Name != "echo_tool" {
		t.Fatalf("expected 1 reverse tool.call to echo_tool, got %#v", cb.calls)
	}
}

// TestWorkerRestartOnCrash verifies the supervisor restarts an unexpectedly exited serve worker.
func TestWorkerRestartOnCrash(t *testing.T) {
	root := repoRootOrSkip(t)
	tmp := t.TempDir()
	modSource := `import os
def maybe_crash(crash: bool = False) -> dict:
    if crash:
        os._exit(1)
    return {"alive": True}
`
	if err := os.WriteFile(filepath.Join(tmp, "crasher.py"), []byte(modSource), 0o644); err != nil {
		t.Fatalf("write module: %v", err)
	}
	modName := "crasher"
	symName := "maybe_crash"
	exec, err := NewExecutor(Config{
		Tool: agentir.ToolSpec{
			Name:    "maybe_crash",
			Runtime: agentir.ToolRuntimeSpec{Kind: "python_unit", Module: &modName, Symbol: &symName},
		},
		PythonSpec: agentir.PythonRuntimeSpec{Required: true, Packaging: "host"},
		BaseDir:    root,
		SDKDir:     filepath.Join(root, "sdk", "python"),
		PythonPath: []string{tmp},
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}
	defer func() { _ = exec.Close() }()

	if _, err := exec.Execute(context.Background(), contract.ToolCallRequest{
		Name:  "maybe_crash",
		Input: map[string]any{"crash": true},
	}); err == nil {
		t.Fatalf("expected error when worker crashes via os._exit(1)")
	}

	res, err := exec.Execute(context.Background(), contract.ToolCallRequest{
		Name:  "maybe_crash",
		Input: map[string]any{"crash": false},
	})
	if err != nil {
		t.Fatalf("expected automatic worker restart to succeed, got: %v", err)
	}
	outMap, ok := res.Output.(map[string]any)
	if !ok || outMap["alive"] != true {
		t.Fatalf("unexpected restart output: %#v", res.Output)
	}
}

// TestTimeoutAndClose verifies per-call timeout enforcement and clean shutdown on Close.
func TestTimeoutAndClose(t *testing.T) {
	root := repoRootOrSkip(t)
	tmp := t.TempDir()
	modSource := `import time
def sleepy() -> dict:
    time.sleep(0.5)
    return {"done": True}
`
	if err := os.WriteFile(filepath.Join(tmp, "slow_mod.py"), []byte(modSource), 0o644); err != nil {
		t.Fatalf("write module: %v", err)
	}
	modName := "slow_mod"
	symName := "sleepy"
	exec, err := NewExecutor(Config{
		Tool: agentir.ToolSpec{
			Name:    "sleepy",
			Runtime: agentir.ToolRuntimeSpec{Kind: "python_unit", Module: &modName, Symbol: &symName},
		},
		PythonSpec: agentir.PythonRuntimeSpec{Required: true, Packaging: "host"},
		BaseDir:    root,
		SDKDir:     filepath.Join(root, "sdk", "python"),
		PythonPath: []string{tmp},
		Timeout:    60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}

	_, err = exec.Execute(context.Background(), contract.ToolCallRequest{Name: "sleepy"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded error, got: %v", err)
	}
	if err := exec.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	_, err = exec.Execute(context.Background(), contract.ToolCallRequest{Name: "sleepy"})
	if err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected closed executor error after Close(), got: %v", err)
	}
}

// writeTestFile writes content to path and fails the test immediately on I/O errors.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestToolsDirectorySyncAsyncAndLifecycleE2E exercises a real tools/*.py directory with sync, async, and reverse tool.call.
func TestToolsDirectorySyncAsyncAndLifecycleE2E(t *testing.T) {
	root := repoRootOrSkip(t)
	toolsDir := filepath.Join(t.TempDir(), "tools")
	writeTestFile(t, filepath.Join(toolsDir, "sync_math.py"), `def run(a: int, b: int) -> dict:
    """Multiply two numbers synchronously."""
    return {"product": a * b}
`)
	writeTestFile(t, filepath.Join(toolsDir, "async_bridge.py"), `from __future__ import annotations
from unit import UnitContext, tool

@tool(description="Async tool issuing live reverse tool.call.")
async def run(ctx: UnitContext, input_data: dict) -> dict:
    reply = await ctx.tools.call("ping_go", {"msg": input_data["msg"]})
    return {"reply": reply}
`)

	cb := &fakeCallbacks{}
	exec, err := NewExecutor(Config{
		Tool: agentir.ToolSpec{
			Runtime: agentir.ToolRuntimeSpec{Kind: "python_unit", Entrypoint: &toolsDir},
		},
		PythonSpec: agentir.PythonRuntimeSpec{Required: true, Packaging: "host"},
		BaseDir:    root,
		SDKDir:     filepath.Join(root, "sdk", "python"),
		Callbacks:  cb,
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewExecutor failed: %v", err)
	}
	defer func() { _ = exec.Close() }()
	assertToolsDirExecution(t, exec, cb)
}

// assertToolsDirExecution verifies both sync and async tools/*.py calls and reverse callbacks succeed.
func assertToolsDirExecution(t *testing.T, exec *Executor, cb *fakeCallbacks) {
	t.Helper()
	syncRes, err := exec.Execute(context.Background(), contract.ToolCallRequest{
		Name:  "sync_math",
		Input: map[string]any{"a": 6, "b": 7},
	})
	if err != nil || syncRes.IsErr {
		t.Fatalf("sync_math failed: err=%v res=%#v", err, syncRes)
	}
	if outMap, ok := syncRes.Output.(map[string]any); !ok || outMap["product"] != float64(42) {
		t.Fatalf("unexpected sync_math output: %#v", syncRes.Output)
	}

	asyncRes, err := exec.Execute(context.Background(), contract.ToolCallRequest{
		Name:  "async_bridge",
		Input: map[string]any{"msg": "e2e"},
	})
	if err != nil || asyncRes.IsErr {
		t.Fatalf("async_bridge failed: err=%v res=%#v", err, asyncRes)
	}
	if len(cb.calls) != 1 || cb.calls[0].Name != "ping_go" {
		t.Fatalf("expected live reverse call to ping_go, got %#v", cb.calls)
	}
}

// nopWriteCloser wraps a bytes.Buffer with a mutex for concurrent unit test writes.
type nopWriteCloser struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p under the buffer mutex.
func (n *nopWriteCloser) Write(p []byte) (int, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.buf.Write(p)
}

// Len returns the current captured byte count under the buffer mutex.
func (n *nopWriteCloser) Len() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.buf.Len()
}

// Snapshot returns a copy of the captured bytes under the buffer mutex.
func (n *nopWriteCloser) Snapshot() []byte {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]byte(nil), n.buf.Bytes()...)
}

// Close satisfies io.Closer without mutating the captured buffer.
func (n *nopWriteCloser) Close() error {
	return nil
}

// TestWorkerEnvInheritsHostAndAppliesPrecedence verifies env inheritance and forced serve/PYTHONPATH precedence.
func TestWorkerEnvInheritsHostAndAppliesPrecedence(t *testing.T) {
	t.Setenv("FUSED_TEST_HOST_SECRET", "db://host")
	t.Setenv("HARNEST_UNIT_MODE", "exec")
	exec := &Executor{
		sdkDir: "/sdk/python",
		cfg: Config{
			BaseDir: "/app",
			Env:     map[string]string{"FUSED_TEST_OVERRIDE": "yes", "HARNEST_UNIT_MODE": "exec"},
		},
	}
	envMap := map[string]string{}
	for _, entry := range exec.workerEnv() {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			envMap[k] = v
		}
	}
	if envMap["FUSED_TEST_HOST_SECRET"] != "db://host" {
		t.Fatalf("expected host env var to be inherited, got %q", envMap["FUSED_TEST_HOST_SECRET"])
	}
	if envMap["FUSED_TEST_OVERRIDE"] != "yes" {
		t.Fatalf("expected cfg.Env override to apply, got %q", envMap["FUSED_TEST_OVERRIDE"])
	}
	if envMap["HARNEST_UNIT_MODE"] != "serve" {
		t.Fatalf("expected HARNEST_UNIT_MODE=serve precedence, got %q", envMap["HARNEST_UNIT_MODE"])
	}
	if !strings.Contains(envMap["PYTHONPATH"], "/sdk/python") {
		t.Fatalf("expected PYTHONPATH to include sdkDir, got %q", envMap["PYTHONPATH"])
	}
}

// TestReverseCallPropagatesMetadataAndBlocksCrossSession verifies call metadata propagation and session isolation.
func TestReverseCallPropagatesMetadataAndBlocksCrossSession(t *testing.T) {
	cb := &fakeCallbacks{}
	exec := &Executor{cfg: Config{Callbacks: cb}}
	entry := pendingCall{
		ctx: context.Background(),
		call: contract.ToolCallRequest{
			InvocationID: "inv-meta",
			CallID:       "call-meta",
			SessionID:    "sess-owner",
			Principal:    contract.Principal{UserID: "u-42"},
		},
	}
	reply := exec.handleToolCall(entry, 1, map[string]any{"name": "child", "input": map[string]any{"x": 1}})
	if _, hasErr := reply["error"]; hasErr {
		t.Fatalf("unexpected tool.call error: %#v", reply)
	}
	if len(cb.calls) != 1 {
		t.Fatalf("expected 1 nested call, got %#v", cb.calls)
	}
	got := cb.calls[0]
	if got.InvocationID != "inv-meta" || got.CallID != "call-meta" || got.SessionID != "sess-owner" || got.Principal.UserID != "u-42" {
		t.Fatalf("expected full call metadata propagation, got %#v", got)
	}
	storageReply := exec.handleStorageCall(entry, 2, map[string]any{
		"method": "journal.get",
		"args":   map[string]any{"session_id": "sess-other", "key": "secret"},
	})
	errObj, ok := storageReply["error"].(map[string]any)
	if !ok || errObj["kind"] != "forbidden" {
		t.Fatalf("expected forbidden cross-session storage error, got %#v", storageReply)
	}
}

// TestProtocolFramingAndDeadWorkerGuards verifies HasDone, malformed/oversize frames, unknown reqID, and death race.
func TestProtocolFramingAndDeadWorkerGuards(t *testing.T) {
	// done:null must set HasDone=true.
	doneFrame, err := decodeProtocolFrame([]byte(`{"v":1,"id":"req-1","done":null}`))
	if err != nil || !doneFrame.HasDone {
		t.Fatalf("expected HasDone=true for done:null, got frame=%#v err=%v", doneFrame, err)
	}
	// Empty frames without outcome or call must fail.
	if _, err := decodeProtocolFrame([]byte(`{"v":1,"id":"req-1"}`)); err == nil {
		t.Fatalf("expected error for empty protocol frame")
	}
	if _, err := readBoundedLine(bufio.NewReader(strings.NewReader("0123456789abcdef\n")), 8); !errors.Is(err, errLineTooLong) {
		t.Fatalf("expected errLineTooLong, got %v", err)
	}
	assertUnknownReverseCallRejected(t)
}

// assertUnknownReverseCallRejected verifies unknown reqID reverse calls return errors and dead workers reject registration.
func assertUnknownReverseCallRejected(t *testing.T) {
	t.Helper()
	cb := &fakeCallbacks{}
	stdinBuf := &nopWriteCloser{}
	w := &workerProcess{
		stdin:   stdinBuf,
		pending: map[string]pendingCall{},
		done:    make(chan struct{}),
		stderr:  &tailBuffer{max: 1024},
	}
	exec := &Executor{cfg: Config{Callbacks: cb}}
	if err := exec.handleWorkerLine(w, []byte(`{"v":1,"id":"missing","call":{"seq":9,"op":"tool.call","args":{"name":"nope"}}}`)); err != nil {
		t.Fatalf("unexpected error for unknown reverse call: %v", err)
	}
	waitForBuffer(stdinBuf, 500*time.Millisecond)
	if len(cb.calls) != 0 {
		t.Fatalf("expected unknown reqID callback to be blocked, got %#v", cb.calls)
	}
	assertReverseErrorFrame(t, stdinBuf.Snapshot())
	// Dead worker must reject new pending registrations.
	w.markDeadAndFailPending()
	if err := w.registerPending("req-late", context.Background(), contract.ToolCallRequest{}, make(chan protocolFrame, 1)); err == nil {
		t.Fatalf("expected registerPending on dead worker to fail")
	}
}

// waitForBuffer polls buf briefly until async reverse-call error output is written or timeout elapses.
func waitForBuffer(buf *nopWriteCloser, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for buf.Len() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

// assertReverseErrorFrame asserts raw contains a valid protocol error reply envelope.
func assertReverseErrorFrame(t *testing.T, raw []byte) {
	t.Helper()
	var sent map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &sent); err != nil {
		t.Fatalf("expected JSON error reply for unknown reqID, got %q (%v)", string(raw), err)
	}
	replyMap, _ := sent["reply"].(map[string]any)
	if _, hasErr := replyMap["error"]; !hasErr {
		t.Fatalf("expected error reply for unknown reqID, got %#v", sent)
	}
}

// TestMalformedStdoutFrameFailsFast verifies corrupted stdout lines terminate the worker reader immediately.
func TestMalformedStdoutFrameFailsFast(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	w := &workerProcess{
		pending: map[string]pendingCall{},
		done:    make(chan struct{}),
		stderr:  &tailBuffer{max: 1024},
	}
	exec := &Executor{worker: w}
	ch := make(chan protocolFrame, 1)
	if err := w.registerPending("req-1", context.Background(), contract.ToolCallRequest{}, ch); err != nil {
		t.Fatalf("registerPending failed: %v", err)
	}
	// Simulate corrupted stdout frame directly in handleWorkerLine and confirm fatal error recording.
	lineErr := exec.handleWorkerLine(w, []byte("not-valid-json"))
	if lineErr == nil {
		t.Fatalf("expected error on non-JSON frame")
	}
	exec.failWorkerProtocol(w, lineErr)
	w.markDeadAndFailPending()
	if err := w.exitError(); err == nil || !strings.Contains(err.Error(), "invalid JSON frame") {
		t.Fatalf("expected invalid JSON frame diagnostic, got %v", err)
	}
	_ = pr.Close()
}

// TestResolverWindowsAndEmbeddedCandidates verifies Windows venv and versioned embedded Python discovery paths.
func TestResolverWindowsAndEmbeddedCandidates(t *testing.T) {
	joinedVenv := strings.Join(venvCandidates("/proj"), "|")
	if !strings.Contains(joinedVenv, filepath.Join(".venv", "Scripts", "python.exe")) {
		t.Fatalf("expected Windows venv path in %s", joinedVenv)
	}
	joinedEmb := strings.Join(embeddedCandidates("/proj"), "|")
	for _, want := range []string{"python3.14", "python3.13", "python3.12", "python3.11", "python.exe"} {
		if !strings.Contains(joinedEmb, want) {
			t.Fatalf("expected embedded candidate %q in %s", want, joinedEmb)
		}
	}
}
