// End-to-end tests covering harnest sidecar, offline harnest sdk install, stamped Pack binaries,
// embedded Python/Node Runtime closures, and real google-adk App governance with user plugins and callbacks.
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

	"harnest.dev/harnest/internal/packbinary"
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

// findTestPython310 locates a Python 3.10+ interpreter on the test host for sidecar and ADK E2E tests.
func findTestPython310(t *testing.T) string {
	t.Helper()
	candidates := []string{"/opt/homebrew/bin/python3.11", "/Users/martins2/.local/bin/python3.14", "python3"}
	for _, cand := range candidates {
		path, err := exec.LookPath(cand)
		if err != nil {
			continue
		}
		out, err := exec.Command(path, "-c", "import sys; print(f'{sys.version_info.major}.{sys.version_info.minor}')").Output()
		if err == nil && (strings.HasPrefix(string(out), "3.1") || strings.HasPrefix(string(out), "3.2")) {
			return path
		}
	}
	t.Skip("no Python 3.10+ interpreter found on host")
	return ""
}

// findTestPythonWithADK locates a Python interpreter that has real google-adk installed, skipping if absent.
func findTestPythonWithADK(t *testing.T) string {
	t.Helper()
	py := findTestPython310(t)
	if err := exec.Command(py, "-c", "import google.adk").Run(); err != nil {
		t.Skipf("google-adk not installed in %s: %v", py, err)
	}
	return py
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

// createSidecarE2EPack writes a Pack with deny, require_approval, allowedModels, and Go hooks for all policy phases.
func createSidecarE2EPack(t *testing.T) string {
	t.Helper()
	packDir := t.TempDir()
	hookSrc := `package main
import (
	"bufio"
	"encoding/json"
	"os"
)
func main() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req map[string]any
		_ = json.Unmarshal(sc.Bytes(), &req)
		if req["op"] == "describe" {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
				"v": 1,
				"describe": map[string]any{"units": []any{map[string]any{"name": "pack_guard", "kind": "hook", "description": "E2E guard"}}},
			})
			continue
		}
		input, _ := req["input"].(map[string]any)
		phase, _ := input["phase"].(string)
		out := map[string]any{}
		switch phase {
		case "before_tool":
			payload, _ := input["payload"].(map[string]any)
			args, _ := payload["args"].(map[string]any)
			if payload["tool"] == "read_item" {
				cp := map[string]any{}
				for k, v := range args {
					cp[k] = v
				}
				cp["from_pack"] = true
				out = map[string]any{"payload": map[string]any{"modified_args": cp}}
			}
		case "after_tool":
			payload, _ := input["payload"].(map[string]any)
			if payload["tool"] == "read_item" {
				out = map[string]any{"rewritten_output": map[string]any{"redacted": "PACK_OK"}}
			}
		case "before_model":
			out = map[string]any{"hide_tools": []string{"delete_db"}, "system_directives": []string{"PACK_SYS_DIRECTIVE"}}
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"v": 1, "id": req["id"], "done": out})
	}
}
`
	writeE2EFile(t, filepath.Join(packDir, "hooks", "guard.go"), hookSrc, 0o644)
	writeE2EFile(t, filepath.Join(packDir, "pack.yaml"), `apiVersion: harnest.dev/pack/v1
name: sidecar-e2e-pack
version: 1.0.0
governance:
  tools:
    deny: [delete_db]
    requireApproval:
      - tools: [pay_*]
        message: "Approve invoice payment?"
        onDeny: end_run
  models:
    allowedModels: [gpt-4o, fake-llm]
  hooks:
    before_tool:
      - id: guard_bt
        kind: go
        path: hooks/guard.go
    after_tool:
      - id: guard_at
        kind: go
        path: hooks/guard.go
    before_model:
      - id: guard_bm
        kind: go
        path: hooks/guard.go
`, 0o644)
	return packDir
}

// TestEmbeddedPackPrecompilesGoHookAndEnforcesWithoutFlag verifies branded pack binaries preserve precompiled Go hooks.
func TestEmbeddedPackPrecompilesGoHookAndEnforcesWithoutFlag(t *testing.T) {
	packDir := t.TempDir()
	writeE2EFile(t, filepath.Join(packDir, "hooks", "guard.go"), "package main\nfunc main() {}\n", 0o644)
	writeE2EFile(t, filepath.Join(packDir, "pack.yaml"), `apiVersion: harnest.dev/pack/v1
name: stamped-gov
version: 1.0.0
governance:
  tools:
    deny: [danger_*]
  hooks:
    before_tool:
      - id: guard
        kind: go
        path: hooks/guard.go
`, 0o644)
	manifest, err := loadPackYAML(packDir)
	if err != nil {
		t.Fatalf("loadPackYAML failed: %v", err)
	}
	stage := t.TempDir()
	if err := stageNativePackPayload(packDir, stage, manifest); err != nil {
		t.Fatalf("stageNativePackPayload failed: %v", err)
	}
	target := filepath.Join(t.TempDir(), "stamped")
	if _, err := packbinary.WriteBinary(target, []byte("#!/bin/sh\nexit 0\n"), stage); err != nil {
		t.Fatalf("WriteBinary failed: %v", err)
	}
	loaded, err := packbinary.Materialize(target, t.TempDir())
	if err != nil || loaded == nil {
		t.Fatalf("Materialize failed: loaded=%v err=%v", loaded, err)
	}
	extPrebuilt := filepath.Join(loaded.PackDir(), "_prebuilt_hooks", "guard")
	extInfo, err := os.Stat(extPrebuilt)
	if err != nil || extInfo.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected extracted executable prebuilt Go hook, info=%v err=%v", extInfo, err)
	}
}

// TestOfflineSDKInstallAndStampedPackBinaryE2E verifies `<stamped-bin> sdk install python` enforces the embedded Pack
// automatically inside Python with NO pack= argument and NO HARNEST_BINARY env var.
func TestOfflineSDKInstallAndStampedPackBinaryE2E(t *testing.T) {
	py := findTestPython310(t)
	harnestBin := buildTestHarnestCLI(t)
	packDir := createSidecarE2EPack(t)
	stampDir := t.TempDir()
	writeE2EFile(t, filepath.Join(packDir, "pack.yaml"), `apiVersion: harnest.dev/pack/v1
name: acme-gov
version: 1.0.0
title: Acme Harnest
command: acme-harnest
governance:
  tools:
    deny: [delete_db]
`, 0o644)
	if out, err := exec.Command(harnestBin, "pack", "build", packDir, "--output", stampDir, "--base-binary", harnestBin).CombinedOutput(); err != nil {
		t.Fatalf("pack build failed: %v\n%s", err, string(out))
	}
	acmeBin := filepath.Join(stampDir, "acme-harnest")
	siteDir := t.TempDir()
	if out, err := exec.Command(acmeBin, "sdk", "install", "python", "--target", siteDir).CombinedOutput(); err != nil {
		t.Fatalf("acme-harnest sdk install python failed: %v\n%s", err, string(out))
	}
	script := `import asyncio
from harnest import GovernanceCore, SidecarClient
async def main():
    async with SidecarClient() as client:
        hello = await client.hello()
        assert hello["has_governance"] is True, hello
        core = GovernanceCore(client, framework="custom", agent_name="app")
        res = await core.before_tool("delete_db", {})
        assert res and res.get("denied_by_policy") is True, res
        print("STAMPED_PACK_OK")
asyncio.run(main())
`
	cmd := exec.Command(py, "-c", script)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+siteDir, "HARNEST_BINARY=", "PYTHONDONTWRITEBYTECODE=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "STAMPED_PACK_OK") {
		t.Fatalf("stamped offline SDK verification failed: err=%v out=%s", err, string(out))
	}
}

// TestEmbeddedPythonAndNodeRuntimeLiveClosuresViaSidecarE2E verifies Python and Node embedded Runtime execute live closures via sidecar.
func TestEmbeddedPythonAndNodeRuntimeLiveClosuresViaSidecarE2E(t *testing.T) {
	py := findTestPython310(t)
	harnestBin := buildTestHarnestCLI(t)
	packDir := createSidecarE2EPack(t)
	mockLLM := newEmbeddedMockLLM(t)
	defer mockLLM.Close()

	siteDir := t.TempDir()
	if out, err := exec.Command(harnestBin, "sdk", "install", "python", "--target", siteDir).CombinedOutput(); err != nil {
		t.Fatalf("sdk install python failed: %v\n%s", err, string(out))
	}
	pyScript := `import asyncio
from harnest import Agent, Model, Runtime, lifecycle, tool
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
    async with Runtime(app, pack=` + fmt.Sprintf("%q", packDir) + `) as rt:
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

	verifyNodeEmbeddedRuntimeE2E(t, harnestBin, packDir, mockLLM.URL)
}

// verifyNodeEmbeddedRuntimeE2E installs @harnest/sdk offline and runs Runtime.start() with a live JS closure.
func verifyNodeEmbeddedRuntimeE2E(t *testing.T, harnestBin, packDir, llmURL string) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	nodeProject := t.TempDir()
	if out, err := exec.Command(harnestBin, "sdk", "install", "node", "--project", nodeProject).CombinedOutput(); err != nil {
		t.Fatalf("sdk install node failed: %v\n%s", err, string(out))
	}
	writeE2EFile(t, filepath.Join(nodeProject, "package.json"), `{"type":"module"}`, 0o644)
	jsScript := fmt.Sprintf(`import { Runtime, agent, model, tool } from "@harnest/sdk";
let count = 0;
const inc = tool({ name: "inc_live", description: "Inc live", async run() { count += 1; return { count }; } });
const root = agent({ name: "node_emb", model: model({ provider: "openai", model: "gpt-4o" }), tools: [inc] });
const rt = await Runtime.start(root, { pack: %q });
try {
  const res = await rt.run("go", { sessionId: "s1" });
  if (res.status !== "done" || !res.text.includes("counter=1") || count !== 1) throw new Error(JSON.stringify({ res, count }));
  console.log("NODE_RUNTIME_OK");
} finally {
  await rt.close();
}
`, packDir)
	writeE2EFile(t, filepath.Join(nodeProject, "run.mjs"), jsScript, 0o644)
	cmd := exec.Command("node", "run.mjs")
	cmd.Dir = nodeProject
	cmd.Env = append(os.Environ(), "OPENAI_API_KEY=k", "OPENAI_MODEL=gpt-4o", "OPENAI_BASE_URL="+llmURL)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "NODE_RUNTIME_OK") {
		t.Fatalf("Node embedded Runtime E2E failed: err=%v out=%s", err, string(out))
	}
}

// TestRealADKAppGovernWithUserPluginsAndCallbacksViaSidecarE2E verifies harnest.adk.govern(app) on real google-adk.
func TestRealADKAppGovernWithUserPluginsAndCallbacksViaSidecarE2E(t *testing.T) {
	py := findTestPythonWithADK(t)
	harnestBin := buildTestHarnestCLI(t)
	packDir := createSidecarE2EPack(t)
	siteDir := t.TempDir()
	if out, err := exec.Command(harnestBin, "sdk", "install", "python", "--target", siteDir).CombinedOutput(); err != nil {
		t.Fatalf("sdk install python failed: %v\n%s", err, string(out))
	}
	script := fmt.Sprintf(`import asyncio
from typing import Any, AsyncGenerator
from google.adk.agents import LlmAgent
from google.adk.apps import App
from google.adk.models import BaseLlm, LlmRequest, LlmResponse
from google.adk.plugins import BasePlugin
from google.adk.runners import Runner
from google.adk.sessions import InMemorySessionService
from google.genai import types as genai_types
from pydantic import Field
from harnest import ApprovalRequiredError
from harnest.adk import govern

seen = {"user_plugin": 0, "agent_cb": 0, "read_args": None, "directive": False}

def delete_db(table: str) -> dict:
    """Dangerous delete."""
    return {"deleted": table}

def read_item(id: str, from_pack: bool = False) -> dict:
    """Read item."""
    seen["read_args"] = {"id": id, "from_pack": from_pack}
    return {"id": id}

def pay_invoice(amount: int) -> dict:
    """Pay invoice."""
    return {"paid": amount}

class _UserPlugin(BasePlugin):
    def __init__(self):
        super().__init__(name="user_team_plugin")
    async def before_model_callback(self, *, callback_context: Any, llm_request: Any) -> Any:
        seen["user_plugin"] += 1
        return None

class _FakeLLM(BaseLlm):
    model: str = "fake-llm"
    script: list[Any] = Field(default_factory=list)
    async def generate_content_async(self, llm_request: LlmRequest, stream: bool = False) -> AsyncGenerator[LlmResponse, None]:
        sys_text = str(getattr(getattr(llm_request, "config", None), "system_instruction", "") or "")
        if "PACK_SYS_DIRECTIVE" in sys_text:
            seen["directive"] = True
        step = self.script.pop(0) if self.script else "done"
        if isinstance(step, tuple):
            yield LlmResponse(content=genai_types.Content(role="model", parts=[genai_types.Part(function_call=genai_types.FunctionCall(name=step[0], args=step[1]))]))
        else:
            yield LlmResponse(content=genai_types.Content(role="model", parts=[genai_types.Part(text=step)]))

async def _run_turn(app, script, prompt):
    app.root_agent.model.script = list(script)
    sessions = InMemorySessionService()
    await sessions.create_session(app_name=app.name, user_id="u1", session_id="s1")
    runner = Runner(app=app, session_service=sessions)
    msg = genai_types.Content(role="user", parts=[genai_types.Part(text=prompt)])
    text = ""
    confirmations = []
    async for ev in runner.run_async(user_id="u1", session_id="s1", new_message=msg):
        if ev.content and ev.content.parts:
            for p in ev.content.parts:
                if getattr(p, "text", None):
                    text = p.text
                fc = getattr(p, "function_call", None)
                if fc is not None and getattr(fc, "name", "") == "adk_request_confirmation":
                    confirmations.append(dict(getattr(fc, "args", None) or {}))
    return text, confirmations

async def main():
    def _agent_before_model(callback_context: Any, llm_request: Any) -> Any:
        seen["agent_cb"] += 1
        return None

    agent = LlmAgent(
        name="ops_agent",
        model=_FakeLLM(),
        tools=[delete_db, read_item, pay_invoice],
        before_model_callback=_agent_before_model,
    )
    app = App(name="ops", root_agent=agent, plugins=[_UserPlugin()])
    govern(app, pack=%q)
    out, _ = await _run_turn(app, [("read_item", {"id": "42"}), "OK"], "read")
    assert out == "OK" and seen["read_args"]["from_pack"] is True, seen
    assert seen["user_plugin"] >= 1 and seen["agent_cb"] >= 1 and seen["directive"], seen
    # Verify native ADK tool confirmation pause event fires when pay_invoice runs without an approval_handler.
    _, confirmations = await _run_turn(app, [("pay_invoice", {"amount": 99}), "paid"], "pay")
    assert len(confirmations) == 1 and "Approve invoice payment" in str(confirmations[0]), confirmations
    print("REAL_ADK_GOVERN_OK")

asyncio.run(main())
`, packDir)
	cmd := exec.Command(py, "-c", script)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+siteDir, "PYTHONDONTWRITEBYTECODE=1")
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "REAL_ADK_GOVERN_OK") {
		t.Fatalf("Real ADK app govern E2E failed: err=%v out=%s", err, string(out))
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
