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
	"harnest.dev/harnest/internal/goruntime/mcp"
	"harnest.dev/harnest/internal/goruntime/store"
)

// TestE2EHybridPythonAuthoringViaIREmit compiles real agent.py + tools/*.py via ir_emit and serves HTTP /responses.
func TestE2EHybridPythonAuthoringViaIREmit(t *testing.T) {
	pythonExe := findRepoTestPython(t)
	root := t.TempDir()
	agentDir := writeHybridPythonFixture(t, root)
	irPath := filepath.Join(root, "agent-ir.json")
	runPythonIREmitCLI(t, pythonExe, agentDir, irPath)

	mockLLM := newSequentialResponsesMockServer(t, "refund_order", map[string]any{"order_id": "ORD-99", "cents": 1500})
	defer mockLLM.Close()
	t.Setenv("OPENAI_BASE_URL", mockLLM.URL)
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("HARNEST_PYTHON", pythonExe)

	doc, err := agentir.LoadFile(irPath)
	if err != nil {
		t.Fatalf("LoadFile %s: %v", irPath, err)
	}
	// Verify Python requirement detection and host packaging default from ir_emit.
	if !doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "host" {
		t.Fatalf("unexpected Python runtime metadata: %+v", doc.Runtime.Python)
	}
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

// TestE2ELoopProtocolFullStackADKAndLangGraph routes HTTP /responses via loopclient to ADK & LangGraph sidecars.
func TestE2ELoopProtocolFullStackADKAndLangGraph(t *testing.T) {
	pythonExe := findRepoTestPython(t)
	if !pythonHasPackage(pythonExe, "google.adk") || !pythonHasPackage(pythonExe, "langgraph") {
		t.Skip("google.adk or langgraph not installed in test python")
	}
	repoRoot := findRepoRoot(t)
	bridgeDir := writeLoopBridgeFixtures(t)
	pyPath := strings.Join([]string{
		filepath.Join(repoRoot, "packages", "harnest-loop-adk", "src"),
		filepath.Join(repoRoot, "packages", "harnest-loop-langgraph", "src"),
		bridgeDir,
	}, string(os.PathListSeparator))

	verifyBridgeOverHTTP(t, "adk", pythonExe, pyPath, bridgeDir, "adk_bridge_agent:app")
	verifyBridgeOverHTTP(t, "langgraph", pythonExe, pyPath, bridgeDir, "lg_bridge_graph:graph")
}

// verifyBridgeOverHTTP starts goruntime.BuildFull with one external_loop and exercises JSON, SSE, reverse tool, and suspend/resume.
func verifyBridgeOverHTTP(t *testing.T, fw, pythonExe, pyPath, workDir, entrypoint string) {
	t.Helper()
	modName := "harnest_loop_adk"
	if fw == "langgraph" {
		modName = "harnest_loop_langgraph"
	}
	doc := buildExternalLoopTestDoc(fw, pythonExe, pyPath, modName, entrypoint)
	var toolCalls []string
	var mu sync.Mutex
	rt, err := BuildFull(context.Background(), doc, workDir, BuildOptions{
		NativeGoTools: map[string]contract.ToolExecutor{
			"lookup_policy": nativeFuncTool(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
				mu.Lock()
				toolCalls = append(toolCalls, fmt.Sprintf("%s:%v", call.Name, call.Input["topic"]))
				mu.Unlock()
				return contract.ToolCallResult{Output: map[string]any{"rule": "approved-within-30-days"}}, nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("BuildFull (%s): %v", fw, err)
	}
	defer rt.Close()

	baseURL, stop := startTCPTestServer(t, rt.Handler)
	defer stop()

	// Exercise SSE streaming with live reverse tool callback back into Go NativeGoTools.
	sseBody := postSSE(t, baseURL+"/responses", map[string]any{
		"sessionId": fw + "-sess-1",
		"input":     "check refund policy",
		"stream":    true,
	})
	if !strings.Contains(sseBody, "approved-within-30-days") {
		t.Fatalf("%s SSE missing reverse tool output: %s", fw, sseBody)
	}
	mu.Lock()
	called := len(toolCalls)
	mu.Unlock()
	if called == 0 {
		t.Fatalf("%s did not invoke reverse Go tool lookup_policy", fw)
	}

	// LangGraph interrupt() also verifies HTTP suspend -> resume round-trip end-to-end.
	if fw == "langgraph" {
		suspended := postJSON(t, baseURL+"/responses", map[string]any{
			"sessionId": "lg-suspend-1",
			"input":     "PAUSE_NOW",
		})
		if suspended["status"] != "requires_action" {
			t.Fatalf("expected requires_action on interrupt, got: %v", suspended)
		}
		reqAction, _ := suspended["requiredAction"].(map[string]any)
		contID, _ := reqAction["continuationId"].(string)
		if contID == "" {
			t.Fatalf("missing requiredAction.continuationId in %v", suspended)
		}
		resumed := postJSON(t, baseURL+"/responses", map[string]any{
			"sessionId":      "lg-suspend-1",
			"continuationId": contID,
			"payload":        map[string]any{"answer": "confirmed"},
		})
		if !strings.Contains(fmt.Sprint(resumed), "confirmed") {
			t.Fatalf("expected resumed payload in final response, got: %v", resumed)
		}
	}
}

// buildExternalLoopTestDoc constructs an agentir Document pointing entrypoint at one external_loop sidecar.
func buildExternalLoopTestDoc(fw, pythonExe, pyPath, modName, entrypoint string) *agentir.Document {
	desc := "Harnest Go policy lookup tool"
	return &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: fw + "-bridge-e2e"},
		Entrypoint: agentir.Entrypoint{Kind: "external_loop", ID: "ext"},
		Tools: map[string]agentir.ToolSpec{
			"lookup_policy": {
				Name:        "lookup_policy",
				Description: &desc,
				Runtime:     agentir.ToolRuntimeSpec{Kind: "native_go"},
			},
		},
		ExternalLoops: map[string]agentir.ExternalLoopSpec{
			"ext": {
				Name:      "ext",
				Framework: fw,
				Transport: agentir.ExternalLoopTransportSpec{
					Kind:    "stdio",
					Command: []string{pythonExe, "-m", modName, "--entrypoint", entrypoint},
					Env:     map[string]string{"PYTHONPATH": pyPath},
				},
				ExposeHarnessTools: true,
			},
		},
		Runtime: agentir.RuntimeSpec{
			Storage: agentir.StorageRuntimeSpec{Sessions: &agentir.StorageBackendSpec{Kind: "memory"}},
			Python:  agentir.PythonRuntimeSpec{Required: true, Packaging: "host"},
		},
	}
}

// writeHybridPythonFixture writes a minimal agent.py + tools/refund.py targeting Harnest's native loop.
func writeHybridPythonFixture(t *testing.T, root string) string {
	t.Helper()
	agentDir := filepath.Join(root, "hybrid-agent")
	if err := os.MkdirAll(filepath.Join(agentDir, "tools"), 0755); err != nil {
		t.Fatal(err)
	}
	writeFileTest(t, filepath.Join(agentDir, "config.yaml"), `apiVersion: harnest.dev/v1
kind: Agent
metadata:
  name: hybrid-python
spec:
  entrypoint: agent:root_agent
  runtime:
    version: "3.12"
`)
	writeFileTest(t, filepath.Join(agentDir, "instructions.md"), "Help with refunds cleanly.")
	writeFileTest(t, filepath.Join(agentDir, "tools", "refund.py"), `def refund_order(order_id: str, cents: int) -> dict[str, object]:
    """Refund an order in cents."""
    return {"status": "refunded", "order_id": order_id, "cents": cents}
`)
	writeFileTest(t, filepath.Join(agentDir, "agent.py"), `from pathlib import Path
from harnest.agent import Agent
from harnest.model import LiteLLMModel
from tools.refund import refund_order

root_agent = Agent(
    name="hybrid_responder",
    model=LiteLLMModel(model="openai/mock-gpt", api_base="${OPENAI_BASE_URL}", api_key="${OPENAI_API_KEY}"),
    instruction="Help with refunds cleanly.",
    tools=[refund_order],
)
`)
	return agentDir
}

// writeLoopBridgeFixtures writes untouched-style ADK App and LangGraph Pregel fixtures in a temp directory.
func writeLoopBridgeFixtures(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFileTest(t, filepath.Join(dir, "adk_bridge_agent.py"), `from google.adk.agents import BaseAgent
from google.adk.apps import App
from google.adk.events import Event
from google.genai import types

class PolicyAgent(BaseAgent):
    tools: list = []

    async def _run_async_impl(self, ctx):
        tool = next((t for t in getattr(self, "tools", []) if getattr(t, "name", "") == "lookup_policy"), None)
        if tool is not None:
            out = await tool.run_async(args={"topic": "refunds"}, tool_context=None)
            text = f"ADK policy: {out['rule']}"
        else:
            text = "ADK no tool"
        yield Event(author=self.name, content=types.Content(role="model", parts=[types.Part(text=text)]))

app = App(name="adk_e2e_app", root_agent=PolicyAgent(name="policy_agent"))
`)
	writeFileTest(t, filepath.Join(dir, "lg_bridge_graph.py"), `from typing import TypedDict
from langchain_core.runnables import RunnableConfig
from langgraph.checkpoint.memory import InMemorySaver
from langgraph.graph import END, START, StateGraph
from langgraph.types import interrupt

class FlowState(TypedDict, total=False):
    input: str
    output: str

async def run_node(state: FlowState, config: RunnableConfig) -> FlowState:
    text = str(state.get("input", ""))
    if "PAUSE_NOW" in text:
        decision = interrupt({"prompt": "confirm?"})
        return {"output": f"LangGraph resumed: {decision}"}
    tools = config.get("configurable", {}).get("harnest_tools", {})
    out = await tools["lookup_policy"].ainvoke({"topic": "refunds"})
    return {"output": f"LangGraph policy: {out['rule']}"}

builder = StateGraph(FlowState)
builder.add_node("step", run_node)
builder.add_edge(START, "step")
builder.add_edge("step", END)
graph = builder.compile(checkpointer=InMemorySaver())
`)
	return dir
}

// runPythonIREmitCLI invokes python -m harnest.ir_emit to compile agentDir into irPath.
func runPythonIREmitCLI(t *testing.T, pythonExe, agentDir, irPath string) {
	t.Helper()
	repoRoot := findRepoRoot(t)
	cmd := exec.Command(pythonExe, "-m", "harnest.ir_emit", agentDir, "--output", irPath)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(repoRoot, "src"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("python -m harnest.ir_emit failed: %v\n%s", err, out)
	}
}

// newSequentialResponsesMockServer responds with a tool call on step 1 and final text echoing tool output on step 2.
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
		MCPClients: map[string]*mcp.Client{},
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
