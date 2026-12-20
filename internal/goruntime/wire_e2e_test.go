// Package goruntime assembles the native Go runtime (store, MCP, skills, tools, loops, graphs, and HTTP server) from agent-ir.
package goruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/store"
)

// TestE2EZeroCodePythonUnitDiscoveryAndExecution loads a zero-code loop bundle with tools/*.py via unit describe and serves HTTP /responses.
func TestE2EZeroCodePythonUnitDiscoveryAndExecution(t *testing.T) {
	pythonExe := findRepoTestPython(t)
	root := t.TempDir()
	agentDir := writeZeroCodePythonUnitFixture(t, root)

	mockLLM := newSequentialResponsesMockServer(t, "refund_order", map[string]any{"order_id": "ORD-99", "cents": 1500})
	defer mockLLM.Close()
	t.Setenv("OPENAI_BASE_URL", mockLLM.URL)
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("HARNEST_PYTHON", pythonExe)

	doc, err := agentir.LoadDeclarativeBundle(agentDir, "")
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle %s: %v", agentDir, err)
	}
	// Verify Python requirement detection and host packaging default from discovered tools/*.py.
	if !doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "host" {
		t.Fatalf("unexpected Python runtime metadata: %+v", doc.Runtime.Python)
	}
	// Match the mock SSE server's Responses API wire format explicitly.
	m := doc.Models["default"]
	m.APIStyle = "responses"
	doc.Models["default"] = m
	rt, err := BuildFull(context.Background(), doc, agentDir, BuildOptions{})
	if err != nil {
		t.Fatalf("BuildFull: %v", err)
	}
	defer rt.Close()

	baseURL, stop := startTCPTestServer(t, rt.Handler)
	defer stop()

	resp := postJSON(t, baseURL+"/responses", map[string]any{
		"sessionId": "hybrid-sess-1",
		"input":     "Refund ORD-99 for 1500 cents",
	})
	if !strings.Contains(fmt.Sprint(resp), "ORD-99") || !strings.Contains(fmt.Sprint(resp), "1500") {
		t.Fatalf("expected Python tool result reflected in final response, got: %v", resp)
	}
}

// writeZeroCodePythonUnitFixture writes a zero-code loop bundle with a Python tool unit.
func writeZeroCodePythonUnitFixture(t *testing.T, root string) string {
	t.Helper()
	agentDir := filepath.Join(root, "zero-code-py-unit")
	if err := os.MkdirAll(filepath.Join(agentDir, "tools"), 0755); err != nil {
		t.Fatal(err)
	}
	writeFileTest(t, filepath.Join(agentDir, "config.yaml"), `apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: zero-code-py-unit
spec:
  framework:
    name: harnest
  environment:
    OPENAI_MODEL: mock-gpt
    OPENAI_BASE_URL: ${OPENAI_BASE_URL}
    OPENAI_API_KEY: ${OPENAI_API_KEY}
`)
	writeFileTest(t, filepath.Join(agentDir, "instructions.md"), "Help with refunds cleanly.")
	writeFileTest(t, filepath.Join(agentDir, "tools", "refund_order.py"), `def refund_order(order_id: str, cents: int) -> dict[str, object]:
    """Refund an order in cents."""
    return {"status": "refunded", "order_id": order_id, "cents": cents}
`)
	return agentDir
}

// writeLoopBridgeFixtures writes untouched-style ADK App and LangGraph Pregel fixtures in a temp directory.
func newSequentialResponsesMockServer(t *testing.T, toolName string, args map[string]any) *httptest.Server {
	t.Helper()
	var calls int
	var mu sync.Mutex
	argBytes, _ := json.Marshal(args)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls++
		step := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if step == 1 {
			writeSSEData(w, map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "function_call", "call_id": "call_1", "name": toolName, "arguments": string(argBytes)}})
			writeSSEData(w, map[string]any{"type": "response.completed", "response": map[string]any{"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}}})
			return
		}
		writeSSEData(w, map[string]any{"type": "response.output_text.delta", "delta": "Processed result: " + string(body)})
		writeSSEData(w, map[string]any{"type": "response.completed", "response": map[string]any{"usage": map[string]any{"input_tokens": 12, "output_tokens": 6}}})
	}))
}

// writeSSEData writes one JSON payload formatted as an SSE data frame.
func writeSSEData(w http.ResponseWriter, payload map[string]any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
}

// startTCPTestServer binds a real loopback TCP listener for handler and returns base URL + cleanup.
func startTCPTestServer(t *testing.T, handler http.Handler) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String(), func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
	}
}

// postJSON posts payload to endpoint and decodes the JSON object response.
func postJSON(t *testing.T, endpoint string, payload map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(payload)
	resp, err := http.Post(endpoint, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST %s: %v", endpoint, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		t.Fatalf("POST %s returned %d: %s", endpoint, resp.StatusCode, body)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode JSON from %s: %v (%s)", endpoint, err, body)
	}
	return out
}

// postSSE posts payload to an SSE endpoint and reads the complete stream body.
func postSSE(t *testing.T, endpoint string, payload map[string]any) string {
	t.Helper()
	raw, _ := json.Marshal(payload)
	resp, err := http.Post(endpoint, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST SSE %s: %v", endpoint, err)
	}
	defer resp.Body.Close()
	var buf strings.Builder
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		buf.WriteString(scanner.Text())
		buf.WriteByte('\n')
	}
	return buf.String()
}

// findRepoRoot locates the Harnest checkout root from the test working directory.
func findRepoRoot(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		if filepath.Dir(dir) == dir {
			t.Fatal("repo go.mod not found")
		}
	}
}

// findRepoTestPython returns .venv/bin/python when present or skips if unavailable.
func findRepoTestPython(t *testing.T) string {
	t.Helper()
	candidate := filepath.Join(findRepoRoot(t), ".venv", "bin", "python")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	t.Skip(".venv/bin/python not present")
	return ""
}

// pythonHasPackage reports whether module can be imported in pythonExe cleanly.
func pythonHasPackage(pythonExe, module string) bool {
	return exec.Command(pythonExe, "-c", "import "+module).Run() == nil
}

// writeFileTest creates parent directories if needed and writes fixture bytes.
func writeFileTest(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

type nativeFuncTool func(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error)

// Execute invokes the test function directly as a contract.ToolExecutor.
func (f nativeFuncTool) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return f(ctx, call)
}

// TestWiredCallbacksSuspendAndMissingState verifies ErrSuspendPending returns and nil-safe GetState behavior.
func TestWiredCallbacksSuspendAndMissingState(t *testing.T) {
	rt := &Runtime{
		Document:   &agentir.Document{},
		Tools:      map[string]contract.ToolExecutor{},
		MCPClients: map[string]mcpClient{},
	}
	cb := &wiredCallbacks{rt: &rt}
	// Approval and client-tool callbacks must wrap contract.ErrSuspendPending when no custom handler is set.
	if _, err := cb.RequestApproval(context.Background(), contract.ApprovalRequest{ToolName: "refund"}); !errors.Is(err, contract.ErrSuspendPending) {
		t.Fatalf("expected ErrSuspendPending from RequestApproval, got %v", err)
	}
	if _, err := cb.RequestClientTool(context.Background(), contract.ClientToolRequest{Name: "prompt"}); !errors.Is(err, contract.ErrSuspendPending) {
		t.Fatalf("expected ErrSuspendPending from RequestClientTool, got %v", err)
	}
	// Missing session store must yield an empty state map without panicking.
	state, err := cb.GetState(context.Background(), "missing")
	if err != nil || len(state) != 0 {
		t.Fatalf("expected empty state map for nil store, got state=%v err=%v", state, err)
	}
	// Verify empty session lookup against real MemoryStore also returns empty map safely.
	rt.Store = store.NewMemoryStore()
	state, err = cb.GetState(context.Background(), "does-not-exist")
	if err != nil || len(state) != 0 {
		t.Fatalf("expected empty state map for missing session, got state=%v err=%v", state, err)
	}
	assertWiredCallbacksUnavailableErrors(t, cb)
}

// assertWiredCallbacksUnavailableErrors checks new Wave 2 callback methods fail cleanly when subsystems are unset.
func assertWiredCallbacksUnavailableErrors(t *testing.T, cb *wiredCallbacks) {
	t.Helper()
	// Missing optional subsystems must yield descriptive errors rather than nil-pointer panics.
	if _, err := cb.GetAsset(context.Background(), "a1"); err == nil {
		t.Fatalf("expected error from GetAsset when Assets is nil")
	}
	if _, err := cb.PutAsset(context.Background(), contract.AssetPutRequest{ID: "a1"}); err == nil {
		t.Fatalf("expected error from PutAsset when Assets is nil")
	}
	if _, err := cb.GetCredential(context.Background(), "TOKEN", contract.Principal{}); err == nil {
		t.Fatalf("expected error from GetCredential when Secrets is nil")
	}
	if _, err := cb.RunSandbox(context.Background(), contract.SandboxRunRequest{Name: "py"}); err == nil {
		t.Fatalf("expected error from RunSandbox when Sandboxes is nil")
	}
	if _, err := cb.CallCustomStore(context.Background(), "kv", "get", nil); err == nil {
		t.Fatalf("expected error from CallCustomStore when CustomStores is nil")
	}
	if _, err := cb.DeferTask(context.Background(), contract.DeferTaskEffect{Task: "t1"}); err == nil {
		t.Fatalf("expected error from DeferTask when Work is nil")
	}
	if err := cb.EmitUI(context.Background(), map[string]any{"kind": "toast"}); err != nil {
		t.Fatalf("expected EmitUI without custom sink to be a no-op, got %v", err)
	}
}

// TestBuildBuiltinToolExecutorClientToolAndHTTPEnv verifies client-tool short-circuit and HTTP URL env expansion.
func TestBuildBuiltinToolExecutorClientToolAndHTTPEnv(t *testing.T) {
	t.Setenv("TEST_HTTP_TOOL_URL", "")
	emptyURL := "${TEST_HTTP_TOOL_URL}"
	// Client tools must short-circuit to (nil, nil) without attempting HTTP URL validation.
	exec, err := buildBuiltinToolExecutor(context.Background(), &agentir.Document{}, agentir.ToolSpec{
		Name:    "browser_tool",
		Options: &agentir.ToolOptionsSpec{ClientTool: true},
		Runtime: agentir.ToolRuntimeSpec{Kind: "http", URL: &emptyURL},
	}, "", nil, nil, nil)
	if err != nil || exec != nil {
		t.Fatalf("expected client tool short-circuit (nil, nil), got exec=%v err=%v", exec, err)
	}
	// Non-client HTTP tool whose env var expands to empty string must fail explicitly.
	if _, err := buildBuiltinToolExecutor(context.Background(), &agentir.Document{}, agentir.ToolSpec{
		Name:    "bad_http",
		Runtime: agentir.ToolRuntimeSpec{Kind: "http", URL: &emptyURL},
	}, "", nil, nil, nil); err == nil {
		t.Fatalf("expected error for empty expanded HTTP tool URL")
	}
}

// TestExposedToolsRunnablePopulatesResume verifies exposed tools are injected on both Run and Resume.
func TestExposedToolsRunnablePopulatesResume(t *testing.T) {
	var seenRun, seenResume int
	inner := &captureToolsRunnable{
		onRun:    func(req contract.RunRequest) { seenRun = len(req.Tools) },
		onResume: func(req contract.ResumeRequest) { seenResume = len(req.Tools) },
	}
	doc := &agentir.Document{
		Tools: map[string]agentir.ToolSpec{"t1": {Name: "tool_one"}},
	}
	wrapped := &exposedToolsRunnable{inner: inner, doc: doc}
	_, _ = wrapped.Run(context.Background(), contract.RunRequest{}, nil)
	_, _ = wrapped.Resume(context.Background(), contract.ResumeRequest{}, nil)
	if seenRun != 1 || seenResume != 1 {
		t.Fatalf("expected 1 exposed tool on Run and Resume, got run=%d resume=%d", seenRun, seenResume)
	}
}

type captureToolsRunnable struct {
	onRun    func(contract.RunRequest)
	onResume func(contract.ResumeRequest)
}

// Run records the RunRequest passed to the inner runnable.
func (c *captureToolsRunnable) Run(_ context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
	c.onRun(req)
	return contract.RunResult{Status: contract.StatusDone}, nil
}

// Resume records the ResumeRequest passed to the inner runnable.
func (c *captureToolsRunnable) Resume(_ context.Context, req contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
	c.onResume(req)
	return contract.RunResult{Status: contract.StatusDone}, nil
}
