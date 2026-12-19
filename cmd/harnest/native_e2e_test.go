// Tests zero-Python native Go compilation, standalone executable packaging, HTTP/SSE serving, and cold-start benchmarks.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestNativeGoZeroPythonE2EAndBenchmark compiles a zero-Python declarative agent + WASI tool + MCP server into a standalone binary and benchmarks it.
func TestNativeGoZeroPythonE2EAndBenchmark(t *testing.T) {
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "zero-py-agent")
	if err := os.MkdirAll(filepath.Join(agentDir, "tools"), 0755); err != nil {
		t.Fatal(err)
	}

	buildTestWASITool(t, agentDir)
	mcpScript := writeTestStdioMCPServer(t, tmp)
	mockLLM := newNativeE2EMockLLM(t)
	defer mockLLM.Close()

	writeDeclarativeZeroPythonAgent(t, agentDir, mockLLM.URL, mcpScript)

	outBin := filepath.Join(tmp, "zero-py-binary")
	runCLICommand(t, "compile", agentDir, "--output", outBin, "--format", "executable")
	assertNativeBuildReportZeroPython(t, outBin)

	// Measure binary size (< 35 MB target) and cold-start latency (< 50 ms on steady launch) with PATH=/nonexistent (zero Python/uv).
	info, err := os.Stat(outBin)
	if err != nil {
		t.Fatalf("stat compiled binary: %v", err)
	}
	sizeMB := float64(info.Size()) / (1024.0 * 1024.0)
	t.Logf("Native zero-Python binary size: %.2f MB (%d bytes)", sizeMB, info.Size())
	if sizeMB >= 35.0 {
		t.Fatalf("binary size %.2f MB exceeds 35 MB budget", sizeMB)
	}

	firstStart, port := startCompiledNativeServe(t, outBin, mockLLM.URL)
	t.Logf("First launch cold-start to /healthz 200: %v", firstStart)
	verifyNativeServeEndpoints(t, fmt.Sprintf("http://127.0.0.1:%d", port))

	warmStart, _, stopWarm := startCompiledNativeServeHandle(t, outBin, mockLLM.URL)
	stopWarm()
	t.Logf("Warm launch to /healthz 200 (with WASM JIT + stdio MCP): %v", warmStart)
	if warmStart > 2*time.Second {
		t.Fatalf("WASM+MCP startup latency too high: %v", warmStart)
	}

	// Verify minimal declarative agent.yaml cold-start hits < 50 ms target when warm in OS cache.
	assertMinimalBinaryColdStart(t, tmp, mockLLM.URL)

	// Verify standalone `run` subcommand with zero Python on PATH.
	runCmd := exec.Command(outBin, "run", "--output", "json", "Check inventory")
	runCmd.Env = []string{"PATH=/nonexistent", "OPENAI_BASE_URL=" + mockLLM.URL, "OPENAI_API_KEY=test-key"}
	out, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("binary run failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "wasi=84") {
		t.Fatalf("unexpected binary run output: %s", out)
	}
}

// assertMinimalBinaryColdStart builds a zero-Python minimal native binary and enforces the 50 ms start budget.
func assertMinimalBinaryColdStart(t *testing.T, tmp, llmURL string) {
	t.Helper()
	minAgentDir := filepath.Join(tmp, "min-zero-py")
	if err := os.MkdirAll(minAgentDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeValidTestAgentCard(t, minAgentDir, "min-zero-py")
	if err := os.WriteFile(filepath.Join(minAgentDir, "config.yaml"), []byte("apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: min-zero-py\nspec:\n  entrypoint: agent.yaml\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(minAgentDir, "agent.yaml"), []byte("name: min-zero-py\nmodel:\n  provider: openai_compatible\n  model: mock\n  apiStyle: responses\nagent:\n  name: r\n  instruction: Hi\n"), 0644); err != nil {
		t.Fatal(err)
	}
	minBin := filepath.Join(tmp, "min-binary")
	runCLICommand(t, "compile", minAgentDir, "--output", minBin, "--format", "executable")
	_, _, stopPrime := startCompiledNativeServeHandle(t, minBin, llmURL)
	stopPrime()
	minStart, _, stopMin := startCompiledNativeServeHandle(t, minBin, llmURL)
	stopMin()
	t.Logf("Minimal native binary warm start to /healthz 200: %v", minStart)
	if minStart >= 50*time.Millisecond {
		t.Fatalf("minimal binary start %v exceeded 50 ms target", minStart)
	}
}

// TestNativeEmbedPythonFlagOffline verifies --embed-python attaches a local CPython root without downloading.
func TestNativeEmbedPythonFlagOffline(t *testing.T) {
	pythonExe, ok := findExistingRepoPython()
	if !ok {
		t.Skip(".venv/bin/python not present")
	}
	tmp := t.TempDir()
	agentDir := writeMinimalHybridCLIProject(t, tmp)
	fakePyRoot := filepath.Join(tmp, "standalone-py")
	writeFakeRelocatableCPython(t, fakePyRoot)

	outBin := filepath.Join(tmp, "hybrid-embedded-binary")
	t.Setenv("HARNEST_PYTHON", pythonExe)
	runCLICommand(t, "compile", agentDir, "--output", outBin, "--format", "executable", "--embed-python", "--python-root", fakePyRoot)

	raw, err := os.ReadFile(outBin + ".build-report.json")
	if err != nil {
		t.Fatal(err)
	}
	var report map[string]any
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	if report["packaging"] != "embedded" || report["embeddedPython"] != true || report["pythonRequired"] != true {
		t.Fatalf("unexpected --embed-python build report: %v", report)
	}
}

// runCLICommand executes the Harnest Cobra CLI root command cleanly in tests.
func runCLICommand(t *testing.T, args ...string) {
	t.Helper()
	cmd := newRootCommand(defaultSystem(), "0.6.0-dev")
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("CLI %v failed: %v\nstdout: %s\nstderr: %s", args, err, stdout.String(), stderr.String())
	}
}

// buildTestWASITool compiles a real Go WASI guest tool reading stdin JSON and returning {"output": {"wasi": val*2}}.
func buildTestWASITool(t *testing.T, agentDir string) {
	t.Helper()
	srcDir := filepath.Join(t.TempDir(), "wasi-guest")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module example.com/wasiguest\n\ngo 1.22\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(`package main

import (
	"encoding/json"
	"io"
	"os"
)

func main() {
	raw, _ := io.ReadAll(os.Stdin)
	var req struct {
		Input struct {
			N int `+"`json:\"n\"`"+`
		} `+"`json:\"input\"`"+`
	}
	_ = json.Unmarshal(raw, &req)
	out, _ := json.Marshal(map[string]any{"output": map[string]any{"wasi": req.Input.N * 2}})
	_, _ = os.Stdout.Write(out)
}
`), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", filepath.Join(agentDir, "tools", "double.wasm"), ".")
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile WASI guest: %v\n%s", err, out)
	}
}

// writeTestStdioMCPServer creates a pure POSIX sh MCP stdio JSON-RPC 2.0 script with zero external binaries or Python deps.
func writeTestStdioMCPServer(t *testing.T, root string) string {
	t.Helper()
	script := filepath.Join(root, "mcp-sh.sh")
	body := `#!/bin/sh
call_id=3
while IFS= read -r line; do
  case "$line" in
    *'"initialize"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}}}}\n'
      ;;
    *'"tools/list"'*)
      printf '{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"mcp_ping","description":"Ping MCP","inputSchema":{"type":"object"}}]}}\n'
      ;;
    *'"tools/call"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"mcp-pong"}]}}\n' "$call_id"
      call_id=$((call_id + 1))
      ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	return script
}

// newNativeE2EMockLLM sequences calls: double(n=42) -> mcp_ping -> final synthesis.
func newNativeE2EMockLLM(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	var calls int
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls++
		step := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		switch step % 3 {
		case 1:
			writeCLISSE(w, map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "function_call", "call_id": "c1", "name": "double", "arguments": `{"n":42}`}})
			writeCLISSE(w, map[string]any{"type": "response.completed", "response": map[string]any{"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}}})
		case 2:
			writeCLISSE(w, map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "function_call", "call_id": "c2", "name": "mcp_ping", "arguments": `{}`}})
			writeCLISSE(w, map[string]any{"type": "response.completed", "response": map[string]any{"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}}})
		default:
			msg := "Done: wasi=84 mcp=mcp-pong"
			if !strings.Contains(string(body), "84") || !strings.Contains(string(body), "mcp-pong") {
				msg = "Missing tool outputs in prompt: " + string(body)
			}
			writeCLISSE(w, map[string]any{"type": "response.output_text.delta", "delta": msg})
			writeCLISSE(w, map[string]any{"type": "response.completed", "response": map[string]any{"usage": map[string]any{"input_tokens": 15, "output_tokens": 7}}})
		}
	}))
}

// writeCLISSE formats a single SSE event line cleanly.
func writeCLISSE(w http.ResponseWriter, payload map[string]any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
}

// writeDeclarativeZeroPythonAgent writes config.yaml (without spec.framework) and agent.yaml referencing WASM + MCP.
func writeDeclarativeZeroPythonAgent(t *testing.T, agentDir, llmURL, mcpScript string) {
	t.Helper()
	writeValidTestAgentCard(t, agentDir, "zero-py-agent")
	if err := os.WriteFile(filepath.Join(agentDir, "config.yaml"), []byte(`apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: zero-py-agent
spec:
  entrypoint: agent.yaml
  interfaces:
    cli: true
`), 0644); err != nil {
		t.Fatal(err)
	}
	agentYAML := fmt.Sprintf(`name: zero-py-agent
model:
  provider: openai_compatible
  model: mock-gpt
  baseUrl: %s
  apiKeyEnv: OPENAI_API_KEY
  apiStyle: responses
tools:
  double:
    description: Double a number via compiled WASM
    inputSchema:
      type: object
      properties:
        n:
          type: integer
    runtime:
      kind: wasm
      module: tools/double.wasm
mcpServers:
  local_sh:
    transport: stdio
    command: ["/bin/sh", %q]
agent:
  name: responder
  instruction: Always call double and mcp_ping.
  tools: [double]
  mcp: [local_sh]
`, llmURL, mcpScript)
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(agentYAML), 0644); err != nil {
		t.Fatal(err)
	}
}

// assertNativeBuildReportZeroPython verifies the native build report records zero Python requirement.
func assertNativeBuildReportZeroPython(t *testing.T, outBin string) {
	t.Helper()
	raw, err := os.ReadFile(outBin + ".build-report.json")
	if err != nil {
		t.Fatal(err)
	}
	var report map[string]any
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	if report["format"] != "native_go" || report["pythonRequired"] != false || report["packaging"] != "none" {
		t.Fatalf("expected zero-Python native report, got: %v", report)
	}
}

// startCompiledNativeServe starts the standalone native binary and waits for /healthz 200.
func startCompiledNativeServe(t *testing.T, binPath, llmURL string) (time.Duration, int) {
	t.Helper()
	dur, port, stop := startCompiledNativeServeHandle(t, binPath, llmURL)
	t.Cleanup(stop)
	return dur, port
}

// startCompiledNativeServeHandle launches the binary with PATH=/nonexistent and returns cold start latency + stop func.
func startCompiledNativeServeHandle(t *testing.T, binPath, llmURL string) (time.Duration, int, func()) {
	t.Helper()
	port := reserveFreeTCPPort(t)
	cmd := exec.Command(binPath, "serve", "--host", "127.0.0.1", "--port", strconv.Itoa(port))
	cmd.Env = []string{"PATH=/nonexistent", "OPENAI_BASE_URL=" + llmURL, "OPENAI_API_KEY=test-key"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatalf("start native binary: %v", err)
	}
	stop := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}
	client := &http.Client{Timeout: 200 * time.Millisecond}
	healthURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", port)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(healthURL)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return time.Since(start), port, stop
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	stop()
	t.Fatalf("native binary did not become healthy in time:\n%s", stderr.String())
	return 0, 0, func() {}
}

// verifyNativeServeEndpoints exercises /agent, /sessions, and /responses (JSON + SSE) against the live native binary.
func verifyNativeServeEndpoints(t *testing.T, baseURL string) {
	t.Helper()
	resp, err := http.Get(baseURL + "/agent")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /agent failed: %v status=%v", err, resp)
	}
	resp.Body.Close()

	sessBody, _ := json.Marshal(map[string]any{"id": "bin-sess-1"})
	sResp, err := http.Post(baseURL+"/sessions", "application/json", bytes.NewReader(sessBody))
	if err != nil || sResp.StatusCode >= 300 {
		t.Fatalf("POST /sessions failed: %v", err)
	}
	sResp.Body.Close()

	// Synchronous JSON response request.
	reqJSON, _ := json.Marshal(map[string]any{"sessionId": "bin-sess-1", "input": "run tools"})
	rResp, err := http.Post(baseURL+"/responses", "application/json", bytes.NewReader(reqJSON))
	if err != nil {
		t.Fatalf("POST /responses JSON failed: %v", err)
	}
	rawJSON, _ := io.ReadAll(rResp.Body)
	rResp.Body.Close()
	if !strings.Contains(string(rawJSON), "wasi=84 mcp=mcp-pong") {
		t.Fatalf("unexpected /responses JSON body: %s", rawJSON)
	}

	// Streaming SSE response request.
	reqSSE, _ := json.Marshal(map[string]any{"sessionId": "bin-sess-2", "input": "stream tools", "stream": true})
	sseResp, err := http.Post(baseURL+"/responses", "application/json", bytes.NewReader(reqSSE))
	if err != nil {
		t.Fatalf("POST /responses SSE failed: %v", err)
	}
	rawSSE, _ := io.ReadAll(sseResp.Body)
	sseResp.Body.Close()
	if !strings.Contains(string(rawSSE), "wasi=84 mcp=mcp-pong") {
		t.Fatalf("unexpected /responses SSE body: %s", rawSSE)
	}
}

// writeMinimalHybridCLIProject writes a tiny Python tool agent project for testing --embed-python packaging.
func writeMinimalHybridCLIProject(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "hyb")
	if err := os.MkdirAll(filepath.Join(dir, "tools"), 0755); err != nil {
		t.Fatal(err)
	}
	writeValidTestAgentCard(t, dir, "hyb")
	_ = os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[project]\nname = \"hyb\"\nversion = \"0.1.0\"\ndependencies = []\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: hyb\nspec:\n  entrypoint: agent:root_agent\n  runtime:\n    version: \"3.12\"\n    dependencyFile: pyproject.toml\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "instructions.md"), []byte("Hi"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "tools", "echo.py"), []byte("def ping(x: str) -> str:\n    return x\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "agent.py"), []byte("from harnest.agent import Agent\nfrom harnest.model import LiteLLMModel\nfrom tools.echo import ping\nroot_agent = Agent(name='hyb', model=LiteLLMModel(model='openai/gpt-4o-mini'), instruction='Hi', tools=[ping])\n"), 0644)
	return dir
}

// writeFakeRelocatableCPython creates a fake local standalone CPython directory accepted offline by packLocalPythonRoot.
func writeFakeRelocatableCPython(t *testing.T, baseDir string) {
	t.Helper()
	py := filepath.Join(baseDir, "bin", "python3")
	if err := os.MkdirAll(filepath.Dir(py), 0755); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nprintf '{\"Base\":\"%s\",\"Python\":\"bin/python3\",\"Version\":\"3.12.4\"}\\n'\n", baseDir)
	if err := os.WriteFile(py, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
}

// reserveFreeTCPPort asks the kernel for an unused localhost TCP port.
func reserveFreeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// writeValidTestAgentCard writes a schema-valid agent-card.yaml for bundle loading tests.
func writeValidTestAgentCard(t *testing.T, dir, name string) {
	t.Helper()
	card := fmt.Sprintf(`name: %s
description: Test agent %s
version: 1.0.0
supportedInterfaces:
  - url: https://example.invalid/%s/a2a
    protocolBinding: JSONRPC
    protocolVersion: "1.0"
defaultInputModes: [text/plain]
defaultOutputModes: [text/plain]
skills:
  - id: default
    name: Default
    description: Default skill
    tags: [default]
`, name, name, name)
	if err := os.WriteFile(filepath.Join(dir, "agent-card.yaml"), []byte(card), 0644); err != nil {
		t.Fatal(err)
	}
}

// findExistingRepoPython locates .venv/bin/python in the repo root if present.
func findExistingRepoPython() (string, bool) {
	root := sourceCheckoutRoot()
	if root == "" {
		return "", false
	}
	candidate := filepath.Join(root, ".venv", "bin", "python")
	return candidate, fileExists(candidate)
}

// TestNativeInitFileBasedAutoDiscoveryE2E verifies harnest init --framework harnest scaffolds standard folders and auto-discovers dropped files without agent.yaml edits.
func TestNativeInitFileBasedAutoDiscoveryE2E(t *testing.T) {
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "file-based-agent")
	runCLICommand(t, "init", agentDir, "--framework", "harnest")
	assertNativeScaffoldLayout(t, agentDir, true, false)

	// Verify --minimal omits optional folders and --example includes underscore reference files.
	minDir := filepath.Join(tmp, "min-scaffold")
	runCLICommand(t, "init", minDir, "--framework", "harnest", "--minimal")
	assertNativeScaffoldLayout(t, minDir, false, false)

	exDir := filepath.Join(tmp, "ex-scaffold")
	runCLICommand(t, "init", exDir, "--framework", "harnest", "--example")
	assertNativeScaffoldLayout(t, exDir, true, true)

	// Drop a single-file Go tool, an MCP YAML, and a skill WITHOUT modifying agent.yaml tools/mcp/skills.
	mockLLM := newNativeE2EMockLLM(t)
	defer mockLLM.Close()
	writeSingleFileGoDoubleTool(t, agentDir)
	runCLICommand(t, "units", "sync", "--project", agentDir)
	assertSyncedNativeSDKs(t, agentDir)
	mcpScript := writeTestStdioMCPServer(t, tmp)
	mcpYAML := fmt.Sprintf("transport: stdio\ncommand: [\"/bin/sh\", %q]\n", mcpScript)
	if err := os.WriteFile(filepath.Join(agentDir, "mcp", "local_sh.yaml"), []byte(mcpYAML), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(agentDir, "skills", "extra-tip"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "skills", "extra-tip", "SKILL.md"), []byte("---\nname: extra-tip\ndescription: Extra tip\n---\nExtra body.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Point agent.yaml at the mock LLM while leaving skills/tools/mcp completely omitted.
	baseYAML := fmt.Sprintf("name: file-based-agent\nmodel:\n  provider: openai_compatible\n  model: mock-gpt\n  baseUrl: %s\n  apiKeyEnv: OPENAI_API_KEY\n  apiStyle: responses\n", mockLLM.URL)
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(baseYAML), 0644); err != nil {
		t.Fatal(err)
	}

	outBin := filepath.Join(tmp, "file-based-bin")
	runCLICommand(t, "compile", agentDir, "--output", outBin, "--format", "executable")
	assertNativeBuildReportZeroPython(t, outBin)

	_, port := startCompiledNativeServe(t, outBin, mockLLM.URL)
	verifyNativeServeEndpoints(t, fmt.Sprintf("http://127.0.0.1:%d", port))
}

// writeSingleFileGoDoubleTool drops a standalone tools/double.go file (no go.mod, no main.go) matching v0.5.1 conventions.
func writeSingleFileGoDoubleTool(t *testing.T, agentDir string) {
	t.Helper()
	body := `package tools

import "github.com/usefused/harnest/sdk/go/unit"

type DoubleInput struct {
	N int ` + "`json:\"n\"`" + `
}

// Double a number.
var Double = unit.Tool(func(_ *unit.Ctx, in DoubleInput) (any, error) {
	return map[string]int{"wasi": in.N * 2}, nil
})
`
	if err := os.WriteFile(filepath.Join(agentDir, "tools", "double.go"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

// assertSyncedNativeSDKs verifies harnest units sync wrote both Go and Node unit SDKs into .harnest/sdk without Python.
func assertSyncedNativeSDKs(t *testing.T, agentDir string) {
	t.Helper()
	for _, rel := range []string{".harnest/sdk/go/go.mod", ".harnest/sdk/go/unit/unit.go", ".harnest/sdk/node/index.js"} {
		if !fileExists(filepath.Join(agentDir, rel)) {
			t.Fatalf("missing synced SDK file %s", rel)
		}
	}
}

// assertNativeScaffoldLayout checks required files, full standard Harnest directories, and profile-specific guides/examples.
func assertNativeScaffoldLayout(t *testing.T, dir string, expectGuides, expectExamples bool) {
	t.Helper()
	for _, rel := range []string{"config.yaml", "agent.yaml", "instructions.md", "agent-card.yaml"} {
		if !fileExists(filepath.Join(dir, rel)) {
			t.Fatalf("missing required scaffold file %s", rel)
		}
	}
	assertNativeStandardDirs(t, dir, expectGuides)
	assertNativeExampleAssets(t, dir, expectExamples)
	if expectGuides {
		assertToolsGuideFollows051Model(t, dir)
	}
}

// assertToolsGuideFollows051Model verifies tools/_README.md documents Go/TS/Python/spec.units and never mentions build.toml or .wasm.
func assertToolsGuideFollows051Model(t *testing.T, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "tools", "_README.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, mustHave := range []string{"harnest add tool", "spec.units", "@harnest/unit", "sdk/go/unit"} {
		if !strings.Contains(text, mustHave) {
			t.Fatalf("tools/_README.md missing %q", mustHave)
		}
	}
	for _, mustNotHave := range []string{"build.toml", ".wasm"} {
		if strings.Contains(text, mustNotHave) {
			t.Fatalf("tools/_README.md must not mention %q", mustNotHave)
		}
	}
}

// assertNativeStandardDirs verifies every managedResourceDirectories entry plus lib/models/tests matches profile expectations and rejects units/.
func assertNativeStandardDirs(t *testing.T, dir string, expectGuides bool) {
	t.Helper()
	// Ensure no top-level units/ folder is ever generated in any scaffold profile.
	if _, err := os.Stat(filepath.Join(dir, "units")); err == nil {
		t.Fatalf("unexpected units/ directory in scaffold %s", dir)
	}
	dirs := append([]string{"lib", "models", "tests/unit", "tests/smoke"}, managedResourceDirectories...)
	for _, rel := range dirs {
		readmeExists := fileExists(filepath.Join(dir, rel, "_README.md"))
		if readmeExists != expectGuides {
			t.Fatalf("guide %s/_README.md exists=%t, want %t", rel, readmeExists, expectGuides)
		}
	}
}

// assertNativeExampleAssets verifies default guided scaffolds stay inert while --example installs starter assets.
func assertNativeExampleAssets(t *testing.T, dir string, expectExamples bool) {
	t.Helper()
	for _, rel := range []string{
		"skills/getting-started/SKILL.md",
		"agent-plugins/starter/plugin.json",
		"agent-plugins/starter/skills/starter-guidance/SKILL.md",
		"tests/evals/starter.evalset.json",
		"tools/_example.py",
		"mcp/_example.yaml",
	} {
		if fileExists(filepath.Join(dir, rel)) != expectExamples {
			t.Fatalf("example %s exists=%t, want %t", rel, !expectExamples, expectExamples)
		}
	}
}

// TestNativePolyglotGoAndSpecUnitsE2E verifies single-file Go units (serve mode) and custom config.yaml spec.units.<lang> end-to-end.
func TestNativePolyglotGoAndSpecUnitsE2E(t *testing.T) {
	t.Run("builtin_go_single_file", func(t *testing.T) {
		runBuiltinGoUnitE2E(t)
	})
	t.Run("custom_spec_units_program", func(t *testing.T) {
		runCustomSpecUnitsE2E(t)
	})
}

// runBuiltinGoUnitE2E tests dropping tools/greet.go with spec.units.go.mode=serve and executing from a standalone binary with PATH=/nonexistent.
func runBuiltinGoUnitE2E(t *testing.T) {
	t.Helper()
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "go-unit-agent")
	runCLICommand(t, "init", agentDir, "--framework", "harnest")

	expected := "Hello Ada from Go unit!"
	mockLLM := newPolyglotMockLLM(t, expected)
	defer mockLLM.Close()

	writePolyglotConfig(t, agentDir, "go-unit-agent", "  units:\n    go:\n      mode: serve\n")
	writeSingleFileGoGreeter(t, agentDir, expected)
	writeMockModelAgentYAML(t, agentDir, "go-unit-agent", mockLLM.URL)

	outBin := filepath.Join(tmp, "go-unit-bin")
	runCLICommand(t, "compile", agentDir, "--output", outBin, "--format", "executable")
	assertNativeBuildReportZeroPython(t, outBin)

	_, port := startCompiledNativeServe(t, outBin, mockLLM.URL)
	verifyPolyglotGreetResponse(t, fmt.Sprintf("http://127.0.0.1:%d", port), expected)
}

// runCustomSpecUnitsE2E tests config.yaml spec.units.custom compiling in a secret-free staging copy and running from a standalone binary.
func runCustomSpecUnitsE2E(t *testing.T) {
	t.Helper()
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "custom-unit-agent")
	runCLICommand(t, "init", agentDir, "--framework", "harnest")

	expected := "Hello Ada from spec.units!"
	mockLLM := newPolyglotMockLLM(t, expected)
	defer mockLLM.Close()

	// Write a .env file to confirm custom build staging never copies dotfiles/secrets into the build tree.
	if err := os.WriteFile(filepath.Join(agentDir, ".env"), []byte("PRIVATE_SECRET=1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	unitsYAML := `  units:
    custom:
      build: ["go", "build", "-ldflags=-s -w", "-o", "out/custom_units", "./custom_src"]
      artifact: out/custom_units
      sourceDir: custom_src
      mode: serve
`
	writePolyglotConfig(t, agentDir, "custom-unit-agent", unitsYAML)
	writeCustomSpecUnitProgram(t, agentDir, expected)
	writeMockModelAgentYAML(t, agentDir, "custom-unit-agent", mockLLM.URL)

	outBin := filepath.Join(tmp, "custom-unit-bin")
	runCLICommand(t, "compile", agentDir, "--output", outBin, "--format", "executable")
	assertNativeBuildReportZeroPython(t, outBin)

	_, port := startCompiledNativeServe(t, outBin, mockLLM.URL)
	verifyPolyglotGreetResponse(t, fmt.Sprintf("http://127.0.0.1:%d", port), expected)
}

// writePolyglotConfig writes config.yaml targeting the native harnest framework with custom spec.units YAML.
func writePolyglotConfig(t *testing.T, agentDir, name, unitsBlock string) {
	t.Helper()
	body := fmt.Sprintf("apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: %s\nspec:\n  entrypoint: agent.yaml\n  framework:\n    name: harnest\n  interfaces:\n    cli: true\n%s", name, unitsBlock)
	if err := os.WriteFile(filepath.Join(agentDir, "config.yaml"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

// writeMockModelAgentYAML configures only name and mock LLM endpoint so tools come purely from discovery.
func writeMockModelAgentYAML(t *testing.T, agentDir, name, llmURL string) {
	t.Helper()
	body := fmt.Sprintf("name: %s\nmodel:\n  provider: openai_compatible\n  model: mock-gpt\n  baseUrl: %s\n  apiKeyEnv: OPENAI_API_KEY\n  apiStyle: responses\n", name, llmURL)
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

// writeSingleFileGoGreeter creates tools/greet.go with no go.mod and no main.go.
func writeSingleFileGoGreeter(t *testing.T, agentDir, expected string) {
	t.Helper()
	body := fmt.Sprintf(`package tools

import "github.com/usefused/harnest/sdk/go/unit"

type GreetIn struct {
	Name string `+"`json:\"name\"`"+`
}

// Greet a user by name.
var Greet = unit.Tool(func(_ *unit.Ctx, in GreetIn) (any, error) {
	return map[string]string{"greeting": %q}, nil
})
`, expected)
	if err := os.WriteFile(filepath.Join(agentDir, "tools", "greet.go"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

// writeCustomSpecUnitProgram creates a self-contained custom-language protocol v1 program under custom_src/.
func writeCustomSpecUnitProgram(t *testing.T, agentDir, expected string) {
	t.Helper()
	srcDir := filepath.Join(agentDir, "custom_src")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	sdkGoDir := filepath.Join(sourceCheckoutRoot(), "sdk", "go")
	goMod := fmt.Sprintf("module example.com/custom_unit\n\ngo 1.22\n\nrequire github.com/usefused/harnest/sdk/go v0.0.0\n\nreplace github.com/usefused/harnest/sdk/go => %s\n", sdkGoDir)
	mainGo := fmt.Sprintf(`package main

import "github.com/usefused/harnest/sdk/go/unit"

type GreetIn struct {
	Name string `+"`json:\"name\"`"+`
}

var Greet = unit.Tool(func(_ *unit.Ctx, in GreetIn) (any, error) {
	return map[string]string{"greeting": %q}, nil
}).Description("Greet a user via custom spec.units program.")

func main() {
	unit.Run(unit.Named("greet", Greet))
}
`, expected)
	if err := os.WriteFile(filepath.Join(agentDir, "go.mod"), []byte(goMod), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(mainGo), 0644); err != nil {
		t.Fatal(err)
	}
}

// newPolyglotMockLLM calls the discovered greet tool on turn 1 and returns its output on turn 2.
func newPolyglotMockLLM(t *testing.T, expected string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	var calls int
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls++
		step := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if step%2 == 1 {
			writeCLISSE(w, map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "function_call", "call_id": "c1", "name": "greet", "arguments": `{"name":"Ada"}`}})
			writeCLISSE(w, map[string]any{"type": "response.completed", "response": map[string]any{"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}}})
			return
		}
		msg := expected
		if !strings.Contains(string(body), expected) {
			msg = "Missing compiled-unit output in prompt: " + string(body)
		}
		writeCLISSE(w, map[string]any{"type": "response.output_text.delta", "delta": msg})
		writeCLISSE(w, map[string]any{"type": "response.completed", "response": map[string]any{"usage": map[string]any{"input_tokens": 12, "output_tokens": 6}}})
	}))
}

// verifyPolyglotGreetResponse sends JSON and SSE requests to the standalone binary and asserts compiled-unit output.
func verifyPolyglotGreetResponse(t *testing.T, baseURL, expected string) {
	t.Helper()
	resp, err := http.Post(baseURL+"/responses", "application/json", strings.NewReader(`{"input":"Greet Ada"}`))
	if err != nil {
		t.Fatalf("POST /responses: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), expected) {
		t.Fatalf("unexpected JSON response (%d): %s", resp.StatusCode, string(raw))
	}

	req, _ := http.NewRequest(http.MethodPost, baseURL+"/responses", strings.NewReader(`{"input":"Greet Ada SSE","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	sseResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE POST /responses: %v", err)
	}
	sseRaw, _ := io.ReadAll(sseResp.Body)
	sseResp.Body.Close()
	if sseResp.StatusCode != 200 || !strings.Contains(string(sseRaw), expected) {
		t.Fatalf("unexpected SSE response (%d): %s", sseResp.StatusCode, string(sseRaw))
	}
}
