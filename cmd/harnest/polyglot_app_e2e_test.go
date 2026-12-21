// End-to-end runtime tests executing Python (agent.py, Graph, lifecycle/*.py), TypeScript (agent.ts, lifecycle/*.ts), and custom spec.units (Java-style describe.app) apps on the pure-Go Harnest loop.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// startScriptedOpenAIServer starts an in-process OpenAI chat/completions test server driving one tool call then final echo.
func startScriptedOpenAIServer(t *testing.T, toolName string, toolArgs map[string]any, sawDirective *atomic.Bool, directiveSubstr string) *httptest.Server {
	t.Helper()
	argsBytes, _ := json.Marshal(toolArgs)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBody, _ := json.Marshal(body)
		if directiveSubstr != "" && strings.Contains(string(rawBody), directiveSubstr) {
			sawDirective.Store(true)
		}
		msgs, _ := body["messages"].([]any)
		stream, _ := body["stream"].(bool)
		// Return final assistant response once the tool result message is present in history.
		for _, rawMsg := range msgs {
			m, _ := rawMsg.(map[string]any)
			if m["role"] == "tool" {
				content, _ := m["content"].(string)
				writeOpenAITextReply(w, "FINAL:"+content, stream)
				return
			}
		}
		writeOpenAIToolCallReply(w, toolName, string(argsBytes), stream)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// writeOpenAIToolCallReply writes a deterministic OpenAI chat completion (SSE or JSON) requesting one tool call.
func writeOpenAIToolCallReply(w http.ResponseWriter, toolName, argsJSON string, stream bool) {
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		chunk, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion.chunk", "model": "gpt-4o-mini",
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "tool_calls",
				"delta": map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "call-1", "type": "function", "function": map[string]any{"name": toolName, "arguments": argsJSON}}}},
			}},
		})
		_, _ = w.Write(append(append([]byte("data: "), chunk...), []byte("\n\ndata: [DONE]\n\n")...))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "chatcmpl-1",
		"object":  "chat.completion",
		"model":   "gpt-4o-mini",
		"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "call-1", "type": "function", "function": map[string]any{"name": toolName, "arguments": argsJSON}}}}}},
	})
}

// writeOpenAITextReply writes a deterministic OpenAI chat completion (SSE or JSON) carrying final assistant text.
func writeOpenAITextReply(w http.ResponseWriter, text string, stream bool) {
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		chunk, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-2", "object": "chat.completion.chunk", "model": "gpt-4o-mini",
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "delta": map[string]any{"role": "assistant", "content": text}}},
		})
		_, _ = w.Write(append(append([]byte("data: "), chunk...), []byte("\n\ndata: [DONE]\n\n")...))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "chatcmpl-2",
		"object":  "chat.completion",
		"model":   "gpt-4o-mini",
		"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": text}}},
	})
}

// compileAndStartPolyglotRuntime compiles agentDir into a fresh staging directory and starts goruntime.WiredRuntime.
func compileAndStartPolyglotRuntime(t *testing.T, agentDir string) *goruntime.WiredRuntime {
	t.Helper()
	bundle, err := engine.LoadBundle(agentDir)
	if err != nil {
		t.Fatalf("LoadBundle(%s) failed: %v", agentDir, err)
	}
	stageDir := t.TempDir()
	app := &application{system: defaultSystem(), version: "test"}
	var buf bytes.Buffer
	cmd := newRootCommand(defaultSystem(), "test")
	cmd.SetContext(context.Background())
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	doc, err := app.compileNativeBundleDirectoryWithPacks(cmd, bundle, stageDir, "", nil)
	if err != nil {
		t.Fatalf("compileNativeBundleDirectoryWithPacks failed: %v", err)
	}
	rt, err := goruntime.BuildFull(context.Background(), doc, stageDir, goruntime.BuildOptions{})
	if err != nil {
		t.Fatalf("BuildFull failed: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

// writePolyglotAgentCardAndConfig writes minimal config.yaml and agent-card.yaml pointing at baseURL.
func writePolyglotAgentCardAndConfig(t *testing.T, dir, name, baseURL, extraSpecYAML string) {
	t.Helper()
	writeE2EFile(t, filepath.Join(dir, "agent-card.yaml"), renderNativeStarterAgentCardYAML(name), 0o644)
	cfg := "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: " + name + "\nspec:\n  framework:\n    name: harnest\n  interfaces:\n    cli: true\n" + extraSpecYAML
	writeE2EFile(t, filepath.Join(dir, "config.yaml"), cfg, 0o644)
	t.Setenv("OPENAI_BASE_URL", baseURL)
	t.Setenv("OPENAI_MODEL", "gpt-4o-mini")
	t.Setenv("OPENAI_API_KEY", "test-key")
}

// TestPythonAgentGraphAndLifecycleRunOnGoLoop verifies code-first Python Agent, Graph, and @lifecycle hooks run on the Go loop.
func TestPythonAgentGraphAndLifecycleRunOnGoLoop(t *testing.T) {
	py := findTestPython310(t)
	t.Setenv("HARNEST_PYTHON", py)
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")

	var sawDirective atomic.Bool
	llmSrv := startScriptedOpenAIServer(t, "lookup_order", map[string]any{"order_id": "ORD-7"}, &sawDirective, "PYTHON_LIFECYCLE_DIRECTIVE")

	// 1. Code-first Python Agent + inline tool + @lifecycle.before_model + lifecycle/post.py @lifecycle.after_invoke.
	agentDir := t.TempDir()
	writePolyglotAgentCardAndConfig(t, agentDir, "py-loop-agent", llmSrv.URL, "")
	writeE2EFile(t, filepath.Join(agentDir, "agent.py"), `from harnest import Agent, lifecycle

@lifecycle.before_model
def add_policy_directive(ctx, req):
    return {"system_directives": ["PYTHON_LIFECYCLE_DIRECTIVE"]}

def lookup_order(order_id: str) -> dict:
    """Look up an order by ID."""
    return {"order_id": order_id, "status": "delivered"}

root_agent = Agent(
    "py-loop-agent",
    instructions="Assist with orders.",
    tools=[lookup_order],
)
`, 0o644)
	writeE2EFile(t, filepath.Join(agentDir, "lifecycle", "post.py"), `from harnest import lifecycle

@lifecycle.after_invoke
def stamp_python_lifecycle(ctx, req):
    text = str((req.get("payload") or {}).get("text") or "")
    return {"rewritten_output": text + "|PY_AFTER_INVOKE"}
`, 0o644)

	rt := compileAndStartPolyglotRuntime(t, agentDir)
	res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "where is ORD-7"}, nil)
	if err != nil || !sawDirective.Load() || !strings.Contains(res.Text, "delivered") || !strings.HasSuffix(res.Text, "|PY_AFTER_INVOKE") {
		t.Fatalf("unexpected Python Agent run result: sawDirective=%v res=%+v err=%v", sawDirective.Load(), res, err)
	}

	// 2. Code-first Python Graph + unit nodes + @lifecycle.after_invoke executed by the Go graph engine.
	graphDir := t.TempDir()
	writePolyglotAgentCardAndConfig(t, graphDir, "py-loop-graph", llmSrv.URL, "")
	writeE2EFile(t, filepath.Join(graphDir, "agent.py"), `from harnest import END, START, Graph, lifecycle

@lifecycle.after_invoke
def wrap_graph_output(ctx, req):
    return {"rewritten_output": "GRAPH_GOVERNED"}

def step_enrich(ctx, data):
    """Enrich workflow payload."""
    return {"enriched": True}

app = (
    Graph("py-loop-graph")
    .add_unit("enrich", step_enrich)
    .add_edge(START, "enrich")
    .add_edge("enrich", END)
)
`, 0o644)
	graphRT := compileAndStartPolyglotRuntime(t, graphDir)
	gRes, err := graphRT.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "g1", SessionID: "gs1", Input: map[string]any{"x": 1}}, nil)
	if err != nil || gRes.Status != contract.StatusDone {
		t.Fatalf("unexpected Python Graph run result: res=%+v err=%v", gRes, err)
	}
}

// TestTypeScriptAgentAndLifecycleRunOnGoLoop verifies code-first agent.ts + lifecycle/audit.ts + tools/bonus.ts run on the Go loop.
func TestTypeScriptAgentAndLifecycleRunOnGoLoop(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed on host")
	}
	ensureTestEsbuildOnPath(t)
	if _, err := findEsbuildBinary("."); err != nil {
		t.Skipf("esbuild not installed on host: %v", err)
	}
	var sawDirective atomic.Bool
	llmSrv := startScriptedOpenAIServer(t, "calc_total", map[string]any{"amount": 25}, &sawDirective, "TS_LIFECYCLE_DIRECTIVE")

	tsDir := t.TempDir()
	writePolyglotAgentCardAndConfig(t, tsDir, "ts-loop-agent", llmSrv.URL, "")
	writeE2EFile(t, filepath.Join(tsDir, "tools", "bonus.ts"), `import { s, tool } from "@harnest/unit";
export default tool({
  description: "Apply bonus.",
  input: { code: s.string("Promo code") },
  async run(_ctx, input) { return { bonus: input.code }; },
});
`, 0o644)
	writeE2EFile(t, filepath.Join(tsDir, "lifecycle", "audit.ts"), `import { lifecycle } from "@harnest/sdk";
export default lifecycle.afterInvoke(async (_ctx, req) => {
  const payload = (req.payload ?? {}) as { text?: string };
  return { rewritten_output: (payload.text ?? "") + "|TS_AFTER_INVOKE" };
});
`, 0o644)
	writeE2EFile(t, filepath.Join(tsDir, "agent.ts"), `import { agent, lifecycle, s, tool } from "@harnest/sdk";

lifecycle.beforeModel({
  name: "ts_policy",
  async run() {
    return { system_directives: ["TS_LIFECYCLE_DIRECTIVE"] };
  },
});

const calcTotal = tool({
  name: "calc_total",
  description: "Calculate invoice total.",
  input: { amount: s.number("Base amount") },
  async run(_ctx, input) {
    return { total: input.amount * 2 };
  },
});

export default agent({
  name: "ts-loop-agent",
  instructions: "Calculate totals accurately.",
  tools: [calcTotal, "bonus"],
});
`, 0o644)

	rt := compileAndStartPolyglotRuntime(t, tsDir)
	res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "ts1", SessionID: "tss1", Input: "double 25"}, nil)
	if err != nil || !sawDirective.Load() || !strings.Contains(res.Text, "50") || !strings.HasSuffix(res.Text, "|TS_AFTER_INVOKE") {
		t.Fatalf("unexpected TypeScript Agent run result: sawDirective=%v res=%+v err=%v", sawDirective.Load(), res, err)
	}
}

// TestCustomSpecUnitsDescribeAppRunsOnGoLoop verifies a compiled spec.units.java-style binary implementing describe.app runs on the Go loop.
func TestCustomSpecUnitsDescribeAppRunsOnGoLoop(t *testing.T) {
	var sawDirective atomic.Bool
	llmSrv := startScriptedOpenAIServer(t, "java_quote", map[string]any{"sku": "SKU-9"}, &sawDirective, "")

	customDir := t.TempDir()
	extraYAML := `  units:
    java:
      sourceDir: java_src
      build: ["go", "build", "-C", "java_src", "-o", "../build/java_worker", "."]
      artifact: build/java_worker
      mode: exec
`
	writePolyglotAgentCardAndConfig(t, customDir, "java-loop-agent", llmSrv.URL, extraYAML)
	writeCustomDescribeAppWorkerSource(t, filepath.Join(customDir, "java_src", "main.go"))

	rt := compileAndStartPolyglotRuntime(t, customDir)
	res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "j1", SessionID: "js1", Input: "quote SKU-9"}, nil)
	if err != nil || !strings.Contains(res.Text, "SKU-9:199") || !strings.HasSuffix(res.Text, "|JAVA_AFTER_INVOKE") {
		t.Fatalf("unexpected custom describe.app run result: res=%+v err=%v", res, err)
	}
}

// ensureTestEsbuildOnPath adds a sibling workspace node_modules/.bin directory to PATH when global esbuild is absent.
func ensureTestEsbuildOnPath(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("esbuild"); err == nil {
		return
	}
	repoRoot := sourceCheckoutRoot()
	if repoRoot == "" {
		return
	}
	parent := filepath.Dir(repoRoot)
	for _, rel := range []string{"homepage/node_modules/.bin", "execution/node_modules/.bin", "engine-release/ui/node_modules/.bin"} {
		cand := filepath.Join(parent, filepath.FromSlash(rel))
		if fileExists(filepath.Join(cand, "esbuild")) {
			t.Setenv("PATH", cand+string(filepath.ListSeparator)+os.Getenv("PATH"))
			return
		}
	}
}

// writeCustomDescribeAppWorkerSource writes a zero-dependency UnitProtocol v1 worker simulating a compiled Java describe.app binary.
func writeCustomDescribeAppWorkerSource(t *testing.T, mainGoPath string) {
	t.Helper()
	writeE2EFile(t, filepath.Join(filepath.Dir(mainGoPath), "go.mod"), "module customworker\n\ngo 1.24\n", 0o644)
	writeE2EFile(t, mainGoPath, `package main

import (
	"encoding/json"
	"os"
)

func main() {
	var req map[string]any
	_ = json.NewDecoder(os.Stdin).Decode(&req)
	id, _ := req["id"].(string)
	op, _ := req["op"].(string)
	units := []any{
		map[string]any{
			"name": "java_quote", "kind": "tool", "description": "Quote SKU.",
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{"sku": map[string]any{"type": "string"}}},
		},
		map[string]any{
			"name": "java_stamp", "kind": "hook", "description": "Stamp output.",
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
	if op == "describe.app" {
		app := map[string]any{
			"apiVersion": "harnest.dev/ir/v1",
			"metadata": map[string]any{"name": "java-loop-agent"},
			"entrypoint": map[string]any{"kind": "agent", "id": "java-loop-agent"},
			"models": map[string]any{"default": map[string]any{"provider": "openai_compatible", "model": "gpt-4o", "apiStyle": "chat_completions", "baseUrlEnv": "OPENAI_BASE_URL", "apiKeyEnv": "OPENAI_API_KEY", "modelEnv": "OPENAI_MODEL"}},
			"agents": map[string]any{"java-loop-agent": map[string]any{"name": "java-loop-agent", "model": "default", "instruction": map[string]any{"inline": "Quote SKUs."}, "tools": []string{"java_quote"}}},
			"runtime": map[string]any{"hooks": map[string]any{"after_invoke": []any{map[string]any{"unit": "java_stamp", "order": 0}}}},
			"capabilities": map[string]any{"phases": []string{"after_invoke"}},
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"v": 1, "id": id, "describe": map[string]any{"units": units, "app": app}})
		return
	}
	if op == "describe" {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"v": 1, "id": id, "describe": map[string]any{"units": units}})
		return
	}
	unitName, _ := req["unit"].(string)
	input, _ := req["input"].(map[string]any)
	if unitName == "java_quote" {
		sku, _ := input["sku"].(string)
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"v": 1, "id": id, "done": map[string]any{"quote": sku + ":199"}})
		return
	}
	payload, _ := input["payload"].(map[string]any)
	txt, _ := payload["text"].(string)
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"v": 1, "id": id, "done": map[string]any{"rewritten_output": txt + "|JAVA_AFTER_INVOKE"}})
}
`, 0o644)
}
