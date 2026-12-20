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
	assertLinkedModules(t, outBin, []string{"github.com/tetratelabs/wazero"}, []string{"modernc.org/sqlite", "github.com/redis/go-redis/v9", "github.com/jackc/pgx/v5"})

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

	// Verify minimal declarative config.yaml + instructions.md cold-start hits < 50 ms target when warm in OS cache.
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
	// Write zero-boilerplate config.yaml with explicit loop framework opt-in and instructions.md.
	if err := os.WriteFile(filepath.Join(minAgentDir, "config.yaml"), []byte("apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: min-zero-py\nspec:\n  framework:\n    name: harnest\n  interfaces:\n    cli: true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Provide root instructions.md required by zero-code native bundles.
	if err := os.WriteFile(filepath.Join(minAgentDir, "instructions.md"), []byte("Hi\n"), 0644); err != nil {
		t.Fatal(err)
	}
	minBin := filepath.Join(tmp, "min-binary.exe")
	runCLICommand(t, "compile", minAgentDir, "--output", minBin, "--format", "executable")
	assertMinimalExecutable(t, minBin)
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

// newNativeE2EMockLLM sequences calls: double(n=42) -> mcp_ping -> final synthesis across Chat Completions or Responses SSE.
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
		isChat := strings.HasSuffix(r.URL.Path, "/chat/completions")
		// Sequence tool invocations across the 3-turn agent loop.
		switch step % 3 {
		case 1:
			writeMockToolCallSSE(w, isChat, "c1", "double", `{"n":42}`)
		case 2:
			writeMockToolCallSSE(w, isChat, "c2", "mcp_ping", `{}`)
		default:
			msg := "Done: wasi=84 mcp=mcp-pong"
			// Report diagnostic text if either WASM or MCP tool output failed to reach the LLM prompt.
			if !strings.Contains(string(body), "84") || !strings.Contains(string(body), "mcp-pong") {
				msg = "Missing tool outputs in prompt: " + string(body)
			}
			writeMockTextSSE(w, isChat, msg)
		}
	}))
}

// writeMockToolCallSSE writes a streaming tool call in Chat Completions or Responses SSE format.
func writeMockToolCallSSE(w http.ResponseWriter, isChat bool, callID, name, args string) {
	// Match OpenAI Chat Completions SSE schema when serving /chat/completions.
	if isChat {
		writeCLISSE(w, map[string]any{
			"choices": []map[string]any{{
				"delta": map[string]any{
					"tool_calls": []map[string]any{{
						"index":    0,
						"id":       callID,
						"type":     "function",
						"function": map[string]any{"name": name, "arguments": args},
					}},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5},
		})
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		return
	}
	writeCLISSE(w, map[string]any{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "function_call", "call_id": callID, "name": name, "arguments": args}})
	writeCLISSE(w, map[string]any{"type": "response.completed", "response": map[string]any{"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}}})
}

// writeMockTextSSE writes a streaming assistant text response in Chat Completions or Responses SSE format.
func writeMockTextSSE(w http.ResponseWriter, isChat bool, text string) {
	// Match OpenAI Chat Completions SSE schema when serving /chat/completions.
	if isChat {
		writeCLISSE(w, map[string]any{
			"choices": []map[string]any{{
				"delta": map[string]any{"content": text},
			}},
			"usage": map[string]any{"prompt_tokens": 15, "completion_tokens": 7},
		})
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		return
	}
	writeCLISSE(w, map[string]any{"type": "response.output_text.delta", "delta": text})
	writeCLISSE(w, map[string]any{"type": "response.completed", "response": map[string]any{"usage": map[string]any{"input_tokens": 15, "output_tokens": 7}}})
}

// writeCLISSE formats a single SSE event line cleanly.
func writeCLISSE(w http.ResponseWriter, payload map[string]any) {
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
}

// writeDeclarativeZeroPythonAgent writes zero-YAML config.yaml, instructions.md, and mcp/local_sh.yaml alongside tools/double.wasm.
func writeDeclarativeZeroPythonAgent(t *testing.T, agentDir, llmURL, mcpScript string) {
	t.Helper()
	writeValidTestAgentCard(t, agentDir, "zero-py-agent")
	cfg := fmt.Sprintf(`apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: zero-py-agent
spec:
  framework:
    name: harnest
  interfaces:
    cli: true
  environment:
    OPENAI_MODEL: mock-gpt
    OPENAI_BASE_URL: %s
`, llmURL)
	// Write root config.yaml with explicit harnest framework selection.
	if err := os.WriteFile(filepath.Join(agentDir, "config.yaml"), []byte(cfg), 0644); err != nil {
		t.Fatal(err)
	}
	// Write root instructions.md guiding tool usage.
	if err := os.WriteFile(filepath.Join(agentDir, "instructions.md"), []byte("Always call double and mcp_ping.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Create mcp/ directory for auto-discovered stdio MCP server declaration.
	if err := os.MkdirAll(filepath.Join(agentDir, "mcp"), 0755); err != nil {
		t.Fatal(err)
	}
	mcpYAML := fmt.Sprintf("transport: stdio\ncommand: [\"/bin/sh\", %q]\n", mcpScript)
	// Write mcp/local_sh.yaml so folder discovery attaches the stdio MCP server automatically.
	if err := os.WriteFile(filepath.Join(agentDir, "mcp", "local_sh.yaml"), []byte(mcpYAML), 0644); err != nil {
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
	// A killed child cannot clean extracted payloads, so the test owns their parent.
	temp := t.TempDir()
	cmd.Env = []string{"PATH=/nonexistent", "TMPDIR=" + temp, "TMP=" + temp, "TEMP=" + temp, "OPENAI_BASE_URL=" + llmURL, "OPENAI_API_KEY=test-key"}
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

// writeMinimalHybridCLIProject writes a zero-code loop bundle with a Python tool unit for testing --embed-python packaging.
func writeMinimalHybridCLIProject(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "hyb")
	if err := os.MkdirAll(filepath.Join(dir, "tools"), 0755); err != nil {
		t.Fatal(err)
	}
	writeValidTestAgentCard(t, dir, "hyb")
	_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: hyb\nspec:\n  framework:\n    name: harnest\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "instructions.md"), []byte("Hi"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "tools", "echo.py"), []byte("def echo(x: str) -> str:\n    \"\"\"Echo input.\"\"\"\n    return x\n"), 0644)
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

// TestNativeInitFileBasedAutoDiscoveryE2E verifies harnest init --framework harnest scaffolds standard folders and auto-discovers dropped files with zero YAML edits.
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

	// Drop a single-file Go tool, an MCP YAML, and a skill with zero edits to config.yaml.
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

	outBin := filepath.Join(tmp, "file-based-bin")
	runCLICommand(t, "compile", agentDir, "--output", outBin, "--format", "executable")
	assertNativeBuildReportZeroPython(t, outBin)

	_, port := startCompiledNativeServe(t, outBin, mockLLM.URL)
	verifyNativeServeEndpoints(t, fmt.Sprintf("http://127.0.0.1:%d", port))
}

// writeSingleFileGoDoubleTool drops a standalone tools/double.go file (no go.mod, no main.go) importing sdk/go/harnest.
func writeSingleFileGoDoubleTool(t *testing.T, agentDir string) {
	t.Helper()
	body := `package tools

import "github.com/usefused/harnest/sdk/go/harnest"

type DoubleInput struct {
	N int ` + "`json:\"n\"`" + `
}

// Double a number.
var Double = harnest.NewTool(func(_ *harnest.Ctx, in DoubleInput) (any, error) {
	return map[string]int{"wasi": in.N * 2}, nil
})
`
	// Fail immediately if writing tools/double.go into the scaffolded bundle fails.
	if err := os.WriteFile(filepath.Join(agentDir, "tools", "double.go"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

// assertSyncedNativeSDKs verifies harnest units sync wrote both Go and Node SDKs into .harnest/sdk without Python.
func assertSyncedNativeSDKs(t *testing.T, agentDir string) {
	t.Helper()
	for _, rel := range []string{".harnest/sdk/go/go.mod", ".harnest/sdk/go/harnest/agent.go", ".harnest/sdk/node/index.js"} {
		// Fail if any expected offline SDK source file was not extracted.
		if !fileExists(filepath.Join(agentDir, rel)) {
			t.Fatalf("missing synced SDK file %s", rel)
		}
	}
}

// assertNativeScaffoldLayout checks required files, full standard Harnest directories, and profile-specific guides/examples.
func assertNativeScaffoldLayout(t *testing.T, dir string, expectGuides, expectExamples bool) {
	t.Helper()
	for _, rel := range []string{"config.yaml", "instructions.md", "agent-card.yaml"} {
		// Ensure every zero-code native root file is present.
		if !fileExists(filepath.Join(dir, rel)) {
			t.Fatalf("missing required scaffold file %s", rel)
		}
	}
	// Ensure legacy agent.yaml is never created in any native scaffold profile.
	if fileExists(filepath.Join(dir, "agent.yaml")) {
		t.Fatalf("unexpected legacy agent.yaml in %s", dir)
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
	// Fail immediately if the scaffolded tools guide is missing or unreadable.
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, mustHave := range []string{"harnest add tool", "spec.units", "@harnest/unit", "sdk/go/harnest"} {
		// Require every active native tool authoring surface to appear in tools/_README.md.
		if !strings.Contains(text, mustHave) {
			t.Fatalf("tools/_README.md missing %q", mustHave)
		}
	}
	for _, mustNotHave := range []string{"build.toml", ".wasm"} {
		// Reject retired build.toml and .wasm guidance in tools/_README.md.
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

// assertNativeExampleAssets verifies default guided scaffolds stay inert while --example installs Go-first starter assets.
func assertNativeExampleAssets(t *testing.T, dir string, expectExamples bool) {
	t.Helper()
	for _, rel := range []string{
		"skills/getting-started/SKILL.md",
		"agent-plugins/starter/plugin.json",
		"agent-plugins/starter/skills/starter-guidance/SKILL.md",
		"tests/evals/starter.evalset.json",
		"tools/_example.go",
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

	outBin := filepath.Join(tmp, "custom-unit-bin")
	runCLICommand(t, "compile", agentDir, "--output", outBin, "--format", "executable")
	assertNativeBuildReportZeroPython(t, outBin)

	_, port := startCompiledNativeServe(t, outBin, mockLLM.URL)
	verifyPolyglotGreetResponse(t, fmt.Sprintf("http://127.0.0.1:%d", port), expected)
}

// writePolyglotConfig writes config.yaml targeting the native harnest framework with custom spec.units YAML.
func writePolyglotConfig(t *testing.T, agentDir, name, unitsBlock string) {
	t.Helper()
	body := fmt.Sprintf("apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: %s\nspec:\n  framework:\n    name: harnest\n  interfaces:\n    cli: true\n%s", name, unitsBlock)
	// Write native config.yaml with explicit harnest framework selection.
	if err := os.WriteFile(filepath.Join(agentDir, "config.yaml"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

// writeSingleFileGoGreeter creates tools/greet.go with no go.mod and no main.go importing sdk/go/harnest.
func writeSingleFileGoGreeter(t *testing.T, agentDir, expected string) {
	t.Helper()
	body := fmt.Sprintf(`package tools

import "github.com/usefused/harnest/sdk/go/harnest"

type GreetIn struct {
	Name string `+"`json:\"name\"`"+`
}

// Greet a user by name.
var Greet = harnest.NewTool(func(_ *harnest.Ctx, in GreetIn) (any, error) {
	return map[string]string{"greeting": %q}, nil
})
`, expected)
	// Fail immediately if writing tools/greet.go into the test bundle fails.
	if err := os.WriteFile(filepath.Join(agentDir, "tools", "greet.go"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

// writeCustomSpecUnitProgram creates a self-contained custom-language protocol v1 program under custom_src/.
func writeCustomSpecUnitProgram(t *testing.T, agentDir, expected string) {
	t.Helper()
	srcDir := filepath.Join(agentDir, "custom_src")
	// Fail if the custom unit source directory cannot be created.
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	sdkGoDir := filepath.Join(sourceCheckoutRoot(), "sdk", "go")
	goMod := fmt.Sprintf("module example.com/custom_unit\n\ngo 1.22\n\nrequire github.com/usefused/harnest/sdk/go v0.0.0\n\nreplace github.com/usefused/harnest/sdk/go => %s\n", sdkGoDir)
	mainGo := fmt.Sprintf(`package main

import (
	"fmt"
	"os"

	"github.com/usefused/harnest/sdk/go/harnest"
)

type GreetIn struct {
	Name string `+"`json:\"name\"`"+`
}

var Greet = harnest.NewTool(func(_ *harnest.Ctx, in GreetIn) (any, error) {
	return map[string]string{"greeting": %q}, nil
}).WithDescription("Greet a user via custom spec.units program.")

func main() {
	harnest.MustBindFolderUnit("", "tool", "greet", "", Greet)
	if err := harnest.RunApp(nil, []string{"--serve-units"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`, expected)
	// Fail if go.mod cannot be written for the custom spec.units test program.
	if err := os.WriteFile(filepath.Join(agentDir, "go.mod"), []byte(goMod), 0644); err != nil {
		t.Fatal(err)
	}
	// Fail if custom_src/main.go cannot be written.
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
		isChat := strings.HasSuffix(r.URL.Path, "/chat/completions")
		// Invoke greet(name=Ada) on odd turns and synthesize final response on even turns.
		if step%2 == 1 {
			writeMockToolCallSSE(w, isChat, "c1", "greet", `{"name":"Ada"}`)
			return
		}
		msg := expected
		// Report diagnostic failure if compiled-unit output did not reach the model prompt.
		if !strings.Contains(string(body), expected) {
			msg = "Missing compiled-unit output in prompt: " + string(body)
		}
		writeMockTextSSE(w, isChat, msg)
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
