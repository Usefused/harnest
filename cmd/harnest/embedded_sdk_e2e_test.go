// End-to-end tests of agents that run inside Python and Node programs, with SDKs that the CLI installed.
package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/pythonhost"
)

// writeE2EFile creates parent directories and writes content to path with mode.
func writeE2EFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// findTestPython locates a supported Python interpreter on the test host for sidecar and ADK E2E tests.
func findTestPython(t *testing.T) string {
	t.Helper()
	path, err := pythonhost.Find()
	if err != nil {
		t.Skip(err)
	}
	return path
}

// buildTestHarnestCLI builds a temporary harnest executable for real sidecar subprocess E2E tests.
func buildTestHarnestCLI(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "harnest")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build test harnest CLI failed: %v\n%s", err, string(out))
	}
	return binPath
}

// TestEmbeddedPythonAndNodeRuntimeLiveClosuresViaSidecarE2E verifies Python and Node embedded Runtime execute live closures via sidecar.
func TestEmbeddedPythonAndNodeRuntimeLiveClosuresViaSidecarE2E(t *testing.T) {
	py := findTestPython(t)
	harnestBin := buildTestHarnestCLI(t)
	mockLLM := newEmbeddedMockLLM(t)
	defer mockLLM.Close()

	siteDir := t.TempDir()
	if out, err := exec.Command(harnestBin, "sdk", "install", "python", "--target", siteDir).CombinedOutput(); err != nil {
		t.Fatalf("sdk install python failed: %v\n%s", err, string(out))
	}
	pyScript := `import asyncio
from harnest.sdk import Agent, Model, Runtime, lifecycle, tool
state = {"count": 0, "hook_ran": False}
@tool(description="Increment live host counter")
def inc_live() -> dict:
    state["count"] += 1
    return {"count": state["count"]}
@lifecycle.before_model
def add_dir(req):
    state["hook_ran"] = True
    return {"system_directives": ["PY_EMBEDDED_HOOK"]}
app = Agent(name="py_emb", model=Model(provider="openai", model="gpt-4o"), tools=[inc_live])
async def main():
    async with Runtime(app) as rt:
        res = await rt.run("go", session_id="s1")
        assert res.status == "done" and "counter=1" in res.text, res
        assert state["count"] == 1 and state["hook_ran"], state
        print("PY_RUNTIME_OK")
asyncio.run(main())
`
	pyCmd := exec.Command(py, "-c", pyScript)
	pyCmd.Env = append(os.Environ(),
		"PYTHONPATH="+siteDir,
		"PYTHONDONTWRITEBYTECODE=1",
		"OPENAI_API_KEY=k",
		"OPENAI_MODEL=gpt-4o",
		"OPENAI_BASE_URL="+mockLLM.URL,
	)
	if out, err := pyCmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "PY_RUNTIME_OK") {
		t.Fatalf("Python embedded Runtime E2E failed: err=%v out=%s", err, string(out))
	}

	verifyNodeEmbeddedRuntimeE2E(t, harnestBin, mockLLM.URL)
}

// verifyNodeEmbeddedRuntimeE2E installs @harnest/sdk offline and runs Runtime.start() with a live JS closure.
func verifyNodeEmbeddedRuntimeE2E(t *testing.T, harnestBin, llmURL string) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	nodeProject := t.TempDir()
	if out, err := exec.Command(harnestBin, "sdk", "install", "node", "--project", nodeProject).CombinedOutput(); err != nil {
		t.Fatalf("sdk install node failed: %v\n%s", err, string(out))
	}
	writeE2EFile(t, filepath.Join(nodeProject, "package.json"), `{"type":"module"}`, 0o644)
	jsScript := `import { Runtime, agent, model, tool } from "@harnest/sdk";
let count = 0;
const inc = tool({ name: "inc_live", description: "Inc live", async run() { count += 1; return { count }; } });
const root = agent({ name: "node_emb", model: model({ provider: "openai", model: "gpt-4o" }), tools: [inc] });
const rt = await Runtime.start(root);
try {
  const res = await rt.run("go", { sessionId: "s1" });
  if (res.status !== "done" || !res.text.includes("counter=1") || count !== 1) throw new Error(JSON.stringify({ res, count }));
  console.log("NODE_RUNTIME_OK");
} finally {
  await rt.close();
}
`
	writeE2EFile(t, filepath.Join(nodeProject, "run.mjs"), jsScript, 0o644)
	cmd := exec.Command("node", "run.mjs")
	cmd.Dir = nodeProject
	cmd.Env = append(os.Environ(), "OPENAI_API_KEY=k", "OPENAI_MODEL=gpt-4o", "OPENAI_BASE_URL="+llmURL)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "NODE_RUNTIME_OK") {
		t.Fatalf("Node embedded Runtime E2E failed: err=%v out=%s", err, string(out))
	}
}

// newEmbeddedMockLLM serves a 2-step OpenAI SSE conversation calling inc_live once and reporting counter=1.
func newEmbeddedMockLLM(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	counts := map[string]int{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		key := "default"
		if strings.Contains(body, "PY_EMBEDDED_HOOK") {
			key = "py"
		}
		mu.Lock()
		counts[key]++
		n := counts[key]
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc_1\",\"type\":\"function\",\"function\":{\"name\":\"inc_live\",\"arguments\":\"{}\"}}]}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		} else {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"counter=1\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}
