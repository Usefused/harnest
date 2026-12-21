// End-to-end tests covering harnest wrap, pack validate/build, declarative + Go/WASM/Python pack hooks, and stdio ADK/LangGraph wrappers.
package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/governance"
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

// findTestPython310 locates a Python 3.10+ interpreter on the test host for wrapper and pyunit E2E tests.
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

// buildMinimalWASIHook builds a tiny WASI module that writes payload JSON to stdout and exits 0.
func buildMinimalWASIHook(payload []byte) []byte {
	const i32 = 0x7f
	wasmSec := func(id byte, body []byte) []byte {
		return append(append([]byte{id}, encodeULEB(uint32(len(body)))...), body...)
	}
	vec := func(items ...[]byte) []byte {
		out := encodeULEB(uint32(len(items)))
		for _, it := range items {
			out = append(out, it...)
		}
		return out
	}
	i32Const := func(v int32) []byte {
		return append([]byte{0x41}, encodeSLEB(v)...)
	}
	storeWord := func(offset, val int32) []byte {
		out := append(i32Const(offset), i32Const(val)...)
		return append(out, 0x36, 0x02, 0x00)
	}
	types := wasmSec(1, vec(
		append(append([]byte{0x60}, vec([]byte{i32}, []byte{i32}, []byte{i32}, []byte{i32})...), vec([]byte{i32})...),
		append(append([]byte{0x60}, vec()...), vec()...),
	))
	modName := []byte("wasi_snapshot_preview1")
	fieldName := []byte("fd_write")
	imp := append(append(encodeULEB(uint32(len(modName))), modName...), encodeULEB(uint32(len(fieldName)))...)
	imp = append(append(imp, fieldName...), 0x00, 0x00)
	imports := wasmSec(2, vec(imp))
	funcs := wasmSec(3, vec([]byte{0x01}))
	mem := wasmSec(5, vec([]byte{0x00, 0x01}))
	expMem := append(append(encodeULEB(6), "memory"...), 0x02, 0x00)
	expStart := append(append(encodeULEB(6), "_start"...), 0x00, 0x01)
	exports := wasmSec(7, vec(expMem, expStart))
	var code []byte
	code = append(code, storeWord(0, 256)...)
	code = append(code, storeWord(4, int32(len(payload)))...)
	code = append(code, i32Const(1)...)
	code = append(code, i32Const(0)...)
	code = append(code, i32Const(1)...)
	code = append(code, i32Const(8)...)
	code = append(code, 0x10, 0x00, 0x1a)
	body := append([]byte{0x00}, append(code, 0x0b)...)
	bodies := wasmSec(10, vec(append(encodeULEB(uint32(len(body))), body...)))
	dataEntry := append(append([]byte{0x00}, i32Const(256)...), 0x0b)
	dataEntry = append(append(dataEntry, encodeULEB(uint32(len(payload)))...), payload...)
	data := wasmSec(11, vec(dataEntry))
	out := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	for _, s := range [][]byte{types, imports, funcs, mem, exports, bodies, data} {
		out = append(out, s...)
	}
	return out
}

// encodeULEB encodes an unsigned 32-bit integer using LEB128.
func encodeULEB(v uint32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

// encodeSLEB encodes a signed 32-bit integer using LEB128.
func encodeSLEB(v int32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(out, b)
		}
		out = append(out, b|0x80)
	}
}

// TestWrapAndPackValidateCLI verifies harnest wrap scaffolding and governance pack validation.
func TestWrapAndPackValidateCLI(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	root := newRootCommand(defaultSystem(), "test")
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"wrap", dir, "--framework", "adk", "--entrypoint", "my_agent:root_agent", "--name", "my-adk"})
	if err := root.Execute(); err != nil {
		t.Fatalf("harnest wrap failed: %v", err)
	}
	if _, err := engine.LoadBundle(dir); err != nil {
		t.Fatalf("wrapped bundle failed engine.LoadBundle: %v", err)
	}
	// Refuse overwriting existing config.yaml without --force.
	root2 := newRootCommand(defaultSystem(), "test")
	root2.SetOut(&out)
	root2.SetErr(&out)
	root2.SetArgs([]string{"wrap", dir, "--framework", "langgraph", "--entrypoint", "g:app"})
	if err := root2.Execute(); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected overwrite guard error, got %v", err)
	}
}

// TestGovernanceE2EWithAllHookKindsAndStdioWrappers exercises Go, WASM, and Python pack hooks over real stdio ADK and LangGraph wrappers.
func TestGovernanceE2EWithAllHookKindsAndStdioWrappers(t *testing.T) {
	py := findTestPython310(t)
	repoRoot := sourceCheckoutRoot()
	if repoRoot == "" {
		t.Fatal("unable to locate repository root")
	}
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	t.Setenv("HARNEST_PYTHON", py)

	packDir := createE2EGovernancePack(t)
	// Validate pack via CLI pack validate command.
	var cliOut bytes.Buffer
	app := &application{system: defaultSystem(), version: "test"}
	cmd := newRootCommand(defaultSystem(), "test")
	cmd.SetOut(&cliOut)
	cmd.SetErr(&cliOut)
	cmd.SetArgs([]string{"pack", "validate", packDir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("harnest pack validate failed: %v", err)
	}

	// Verify both ADK and LangGraph wrappers enforce declarative rules + Go/WASM/Python pack hooks over real stdio.
	for _, fw := range []string{"adk", "langgraph"} {
		t.Run(fw, func(t *testing.T) {
			runWrappedStdioE2E(t, app, py, repoRoot, packDir, fw)
		})
	}
}

// createE2EGovernancePack creates a company pack with declarative rules and real Go, WASM, and Python hook units.
func createE2EGovernancePack(t *testing.T) string {
	t.Helper()
	packDir := t.TempDir()
	// Go hook unit (procunit v1 NDJSON exec mode) that rewrites tool outputs containing "GO_SECRET".
	writeE2EFile(t, filepath.Join(packDir, "hooks", "go_hook.go"), `package main
import (
	"encoding/json"
	"os"
	"strings"
)
func main() {
	var env map[string]any
	_ = json.NewDecoder(os.Stdin).Decode(&env)
	raw, _ := json.Marshal(env)
	out := map[string]any{}
	if strings.Contains(string(raw), "GO_SECRET") {
		out["rewritten_output"] = "[GO_REDACTED]"
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"v": 1, "id": env["id"], "done": out})
}
`, 0o644)
	// WASM hook unit (wazero) that always allows cleanly (or emits JSON output envelope).
	wasmMod := buildMinimalWASIHook([]byte(`{"output":{}}` + "\n"))
	if err := os.MkdirAll(filepath.Join(packDir, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packDir, "hooks", "wasm_hook.wasm"), wasmMod, 0o644); err != nil {
		t.Fatal(err)
	}
	// Python hook unit (pyunit + stdlib sdk/python/unit) that rewrites "PY_SECRET".
	writeE2EFile(t, filepath.Join(packDir, "hooks", "py_hook.py"), `def handle(ctx, input_data):
    payload = input_data.get("payload") or {}
    res = str(payload.get("result") or "")
    if "PY_SECRET" in res:
        return {"rewritten_output": "[PY_REDACTED]"}
    return {}
`, 0o644)
	writeE2EFile(t, filepath.Join(packDir, "pack.yaml"), `apiVersion: harnest.dev/pack/v1
name: acme-gov
version: 1.0.0
governance:
  enforcement: strict
  tools:
    deny: [delete_*]
    requireApproval:
      - tools: [pay_*]
        message: "Approve payment"
        onDeny: end_run
  models:
    allowedModels: [gpt-4o*]
  output:
    thinking: false
  hooks:
    before_tool:
      - id: wasm_guard
        kind: wasm
        path: hooks/wasm_hook.wasm
    after_tool:
      - id: go_redact
        kind: go
        path: hooks/go_hook.go
      - id: py_redact
        kind: python
        path: hooks/py_hook.py
        symbol: handle
`, 0o644)
	return packDir
}

// runWrappedStdioE2E executes a real stdio wrapper process under pack governance and asserts deny, suspend/resume, model block, and hook execution.
func runWrappedStdioE2E(t *testing.T, app *application, py, repoRoot, packDir, fw string) {
	t.Helper()
	agentDir := t.TempDir()
	// Create a minimal duck agent module that exercises deny, approval, model check, Go hook, WASM hook, and Python hook.
	agentPy := `async def run_target(payload, hook, emit):
    async def check(tool, args):
        if hasattr(hook, "before_tool_callback"):
            return await hook.before_tool_callback(tool=type("T", (), {"name": tool})(), tool_args=args)
        return await hook.before_tool(tool, args)
    async def after(tool, args, res):
        if hasattr(hook, "after_tool_callback"):
            out = await hook.after_tool_callback(tool=type("T", (), {"name": tool})(), tool_args=args, tool_response=res)
            return res if out is None else out
        _, val = await hook.after_tool(tool, args, res)
        return val
    async def check_model(model):
        if hasattr(hook, "before_model_callback"):
            return await hook.before_model_callback(llm_request=type("R", (), {"model": model, "provider": "openai"})())
        return await hook.before_model(provider="openai", model=model)
    mode = str(payload.get("input") or "")
    if mode == "deny":
        return {"text": str(await check("delete_db", {"id": 1}))}
    if mode == "approve":
        short = await check("pay_invoice", {"amount": 42})
        if short is not None:
            return {"text": str(short)}
        return {"text": "PAID_OK"}
    if mode == "bad_model":
        await check_model("claude-opus")
        return {"text": "SHOULD_NOT_HAPPEN"}
    if mode == "go_hook":
        return {"text": str(await after("lookup", {}, "GO_SECRET_123"))}
    if mode == "py_hook":
        return {"text": str(await after("lookup", {}, "PY_SECRET_456"))}
    return {"text": "OK"}
`
	writeE2EFile(t, filepath.Join(agentDir, "mock_target.py"), agentPy, 0o644)
	rt := buildGovernedStdioRuntime(t, app, agentDir, packDir, py, repoRoot, fw, "mock_target:run_target")
	defer rt.Close()

	if rt.GovernanceCoverage != governance.CoverageBridgeIntercepted {
		t.Fatalf("expected bridge_intercepted coverage, got %q", rt.GovernanceCoverage)
	}
	assertWrappedToolGovernance(t, rt.Entrypoint)
	assertWrappedModelAndHooks(t, rt.Entrypoint)
}

// buildGovernedStdioRuntime scaffolds an adapter bundle in agentDir, compiles it with packDir, and starts goruntime.
func buildGovernedStdioRuntime(
	t *testing.T,
	app *application,
	agentDir, packDir, py, repoRoot, fw, entrypoint string,
) *goruntime.WiredRuntime {
	t.Helper()
	adapterSrc := filepath.Join(repoRoot, "adapters", "wrapper", "src")
	writeE2EFile(t, filepath.Join(agentDir, "agent-card.yaml"), "name: demo\ndescription: demo\nversion: 0.1.0\ndefaultInputModes: [text]\ndefaultOutputModes: [text]\ncapabilities:\n  streaming: true\n", 0o644)
	writeE2EFile(t, filepath.Join(agentDir, "config.yaml"), `apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: e2e-`+fw+`
spec:
  interfaces:
    cli: true
  adapter:
    framework: `+fw+`
    entrypoint: `+entrypoint+`
    command: ["`+py+`", "-m", "harnest_wrapper", "--framework", "`+fw+`", "--entrypoint", "`+entrypoint+`"]
    env:
      PYTHONPATH: "`+adapterSrc+":"+agentDir+`"
`, 0o644)

	bundle, err := engine.LoadBundle(agentDir)
	if err != nil {
		t.Fatalf("LoadBundle failed: %v", err)
	}
	stageDir := t.TempDir()
	var buf bytes.Buffer
	cmd := newRootCommand(defaultSystem(), "test")
	cmd.SetContext(context.Background())
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	doc, err := app.compileNativeBundleDirectoryWithPacks(cmd, bundle, stageDir, "", []string{packDir})
	if err != nil {
		t.Fatalf("compileNativeBundleDirectoryWithPacks failed: %v", err)
	}
	rt, err := goruntime.BuildFull(context.Background(), doc, stageDir, goruntime.BuildOptions{})
	if err != nil {
		t.Fatalf("BuildFull failed: %v", err)
	}
	return rt
}

// assertWrappedToolGovernance verifies denied tools fail closed and approval tools suspend then execute on resume.
func assertWrappedToolGovernance(t *testing.T, entry contract.Runnable) {
	t.Helper()
	rDeny, err := entry.Run(context.Background(), contract.RunRequest{RunID: "r-deny", SessionID: "s1", Input: "deny"}, nil)
	if err != nil || !strings.Contains(rDeny.Text, "denied") {
		t.Fatalf("expected denied tool response, got res=%+v err=%v", rDeny, err)
	}
	rSusp, err := entry.Run(context.Background(), contract.RunRequest{RunID: "r-appr", SessionID: "s2", Input: "approve"}, nil)
	if err != nil || rSusp.Status != contract.StatusSuspended || rSusp.Suspend == nil {
		t.Fatalf("expected suspend for approval, got res=%+v err=%v", rSusp, err)
	}
	rRes, err := entry.Resume(context.Background(), contract.ResumeRequest{
		RunID:          "r-appr",
		SessionID:      "s2",
		ContinuationID: rSusp.Suspend.ContinuationID,
		Reason:         "approval",
		Payload:        map[string]any{"approved": true},
	}, nil)
	if err != nil || rRes.Status != contract.StatusDone || rRes.Text != "PAID_OK" {
		t.Fatalf("expected PAID_OK after resume approval, got res=%+v err=%v", rRes, err)
	}
}

// assertWrappedModelAndHooks verifies forbidden models fail and both Go and Python pack hooks rewrite output.
func assertWrappedModelAndHooks(t *testing.T, entry contract.Runnable) {
	t.Helper()
	rMod, err := entry.Run(context.Background(), contract.RunRequest{RunID: "r-mod", SessionID: "s3", Input: "bad_model"}, nil)
	if err != nil || rMod.Status != contract.StatusFailed || !strings.Contains(rMod.ErrorMessage, "not allowed") {
		t.Fatalf("expected forbidden model failure, got res=%+v err=%v", rMod, err)
	}
	rGo, err := entry.Run(context.Background(), contract.RunRequest{RunID: "r-go", SessionID: "s4", Input: "go_hook"}, nil)
	if err != nil || rGo.Text != "[GO_REDACTED]" {
		t.Fatalf("expected [GO_REDACTED] from Go hook, got res=%+v err=%v", rGo, err)
	}
	rPy, err := entry.Run(context.Background(), contract.RunRequest{RunID: "r-py", SessionID: "s5", Input: "py_hook"}, nil)
	if err != nil || rPy.Text != "[PY_REDACTED]" {
		t.Fatalf("expected [PY_REDACTED] from Python hook, got res=%+v err=%v", rPy, err)
	}
}

// TestEmbeddedPackPrecompilesGoHookAndEnforcesWithoutFlag verifies branded pack binaries preserve and apply embedded governance.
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
	prebuilt := filepath.Join(stage, "pack", "_prebuilt_hooks", "guard")
	info, err := os.Stat(prebuilt)
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable prebuilt Go hook at %s, info=%v err=%v", prebuilt, info, err)
	}
	// Stamp onto a plain non-Mach-O dummy executable payload and verify Materialize restores executable permission bits.
	dummy := []byte("#!/bin/sh\nexit 0\n")
	target := filepath.Join(t.TempDir(), "stamped")
	if _, err := packbinary.WriteBinary(target, dummy, stage); err != nil {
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

// assertResolvedPython asserts that resolveAdapterCommand selects wantPython as argv[0].
func assertResolvedPython(t *testing.T, dir string, adapter *engine.AgentAdapter, wantPython string) {
	t.Helper()
	cmd, err := resolveAdapterCommand(dir, dir, adapter)
	if err != nil || cmd[0] != wantPython {
		t.Fatalf("expected %q, got cmd=%v err=%v", wantPython, cmd, err)
	}
}

// TestResolveAdapterCommandPrefersProjectVenv verifies project .venv/venv, HARNEST_PYTHON, and explicit command precedence.
func TestResolveAdapterCommandPrefersProjectVenv(t *testing.T) {
	dir := t.TempDir()
	adapter := &engine.AgentAdapter{Framework: "adk", Entrypoint: "app:root_agent"}
	t.Setenv("HARNEST_PYTHON", "")
	assertResolvedPython(t, dir, adapter, "python3")

	// Honor HARNEST_PYTHON when no project virtualenv is present.
	t.Setenv("HARNEST_PYTHON", "/custom/env/python3.11")
	assertResolvedPython(t, dir, adapter, "/custom/env/python3.11")

	// Detect venv/bin/python ahead of HARNEST_PYTHON.
	venvPy := filepath.Join(dir, "venv", "bin", "python")
	writeE2EFile(t, venvPy, "#!/bin/sh\n", 0o755)
	assertResolvedPython(t, dir, adapter, venvPy)

	// Prefer .venv/bin/python over venv/bin/python when both exist.
	dotVenvPy := filepath.Join(dir, ".venv", "bin", "python")
	writeE2EFile(t, dotVenvPy, "#!/bin/sh\n", 0o755)
	assertResolvedPython(t, dir, adapter, dotVenvPy)

	// Explicit spec.adapter.command always overrides auto-detection.
	explicit := &engine.AgentAdapter{Framework: "adk", Entrypoint: "app:root_agent", Command: []string{"custom-py", "-m", "harnest_wrapper"}}
	assertResolvedPython(t, dir, explicit, "custom-py")
}

// findTestPythonWithADK locates a Python interpreter that has real google-adk installed, skipping if absent.
func findTestPythonWithADK(t *testing.T) string {
	t.Helper()
	py := findTestPython310(t)
	// Skip cleanly in minimal CI environments that do not install the optional google-adk package.
	if err := exec.Command(py, "-c", "import google.adk").Run(); err != nil {
		t.Skipf("google-adk not installed in %s: %v", py, err)
	}
	return py
}

// TestRealGoogleADKGovernanceE2EOverStdio verifies Go Pack governance enforcing a real google-adk LlmAgent over stdio.
func TestRealGoogleADKGovernanceE2EOverStdio(t *testing.T) {
	py := findTestPythonWithADK(t)
	repoRoot := sourceCheckoutRoot()
	if repoRoot == "" {
		t.Fatal("unable to locate repository root")
	}
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	t.Setenv("HARNEST_PYTHON", py)

	packDir := createE2EGovernancePack(t)
	agentDir := t.TempDir()
	writeRealADKE2EAgent(t, agentDir)
	app := &application{system: defaultSystem(), version: "test"}
	rt := buildGovernedStdioRuntime(t, app, agentDir, packDir, py, repoRoot, "adk", "real_adk_agent:root_agent")
	defer rt.Close()

	assertRealADKE2EScenarios(t, rt.Entrypoint)
}

// writeRealADKE2EAgent writes a real google-adk LlmAgent backed by an offline BaseLlm to agentDir.
func writeRealADKE2EAgent(t *testing.T, agentDir string) {
	t.Helper()
	// Includes stray print() statements at import and tool time to prove stdio NDJSON isolation.
	src := `from google.adk.agents import LlmAgent
from google.adk.models import BaseLlm, LlmResponse
from google.genai import types as genai_types

print("USER_IMPORT_BANNER_MUST_NOT_BREAK_STDIO")

def delete_db(table: str) -> dict:
    """Simulated dangerous delete tool."""
    return {"deleted": table}

def pay_invoice(amount: int) -> dict:
    """Simulated payment tool requiring approval."""
    print("USER_TOOL_PRINT_MUST_NOT_BREAK_STDIO")
    return {"paid": amount}

def lookup(kind: str) -> dict:
    """Simulated tool returning secret values rewritten by Go and Python pack hooks."""
    if kind == "go":
        return {"value": "GO_SECRET_123"}
    return {"value": "PY_SECRET_456"}

class OfflineTestLlm(BaseLlm):
    model: str = "gpt-4o-mini"

    async def generate_content_async(self, llm_request, stream=False):
        last = llm_request.contents[-1]
        for part in last.parts or []:
            if getattr(part, "function_response", None) is not None:
                resp = part.function_response.response
                yield LlmResponse(
                    model_version="gpt-4o-mini",
                    content=genai_types.Content(role="model", parts=[genai_types.Part(text=str(resp))]),
                )
                return
        text = "".join(p.text or "" for p in (last.parts or []) if getattr(p, "text", None))
        if text == "deny":
            fc = genai_types.FunctionCall(id="c1", name="delete_db", args={"table": "users"})
        elif text == "approve":
            fc = genai_types.FunctionCall(id="c2", name="pay_invoice", args={"amount": 42})
        elif text == "go_hook":
            fc = genai_types.FunctionCall(id="c3", name="lookup", args={"kind": "go"})
        elif text == "py_hook":
            fc = genai_types.FunctionCall(id="c4", name="lookup", args={"kind": "py"})
        else:
            yield LlmResponse(
                model_version="gpt-4o-mini",
                content=genai_types.Content(role="model", parts=[genai_types.Part(text="ECHO:" + text)]),
            )
            return
        yield LlmResponse(
            model_version="gpt-4o-mini",
            content=genai_types.Content(role="model", parts=[genai_types.Part(function_call=fc)]),
        )

root_agent = LlmAgent(name="real_adk_agent", model=OfflineTestLlm(), tools=[delete_db, pay_invoice, lookup])
`
	writeE2EFile(t, filepath.Join(agentDir, "real_adk_agent.py"), src, 0o644)
}

// assertRealADKE2EScenarios asserts deny, suspend/resume approval, and Go/Python hook redactions through real google-adk over stdio.
func assertRealADKE2EScenarios(t *testing.T, entry contract.Runnable) {
	t.Helper()
	assertRealADKDenyAndApproval(t, entry)
	assertRealADKHookRedactions(t, entry)
}

// assertRealADKDenyAndApproval verifies pack tool deny and approval suspend/resume through real google-adk over stdio.
func assertRealADKDenyAndApproval(t *testing.T, entry contract.Runnable) {
	t.Helper()
	rDeny, err := entry.Run(context.Background(), contract.RunRequest{RunID: "adk-deny", SessionID: "adk-s1", Input: "deny"}, nil)
	if err != nil || rDeny.Status != contract.StatusDone || !strings.Contains(rDeny.Text, "denied_by_policy") {
		t.Fatalf("expected denied_by_policy through real ADK, got res=%+v err=%v", rDeny, err)
	}
	rSusp, err := entry.Run(context.Background(), contract.RunRequest{RunID: "adk-appr", SessionID: "adk-s2", Input: "approve"}, nil)
	if err != nil || rSusp.Status != contract.StatusSuspended || rSusp.Suspend == nil {
		t.Fatalf("expected real ADK suspend for pay_invoice, got res=%+v err=%v", rSusp, err)
	}
	rRes, err := entry.Resume(context.Background(), contract.ResumeRequest{
		RunID:          "adk-appr",
		SessionID:      "adk-s2",
		ContinuationID: rSusp.Suspend.ContinuationID,
		Reason:         "approval",
		Payload:        map[string]any{"approved": true},
	}, nil)
	if err != nil || rRes.Status != contract.StatusDone || !strings.Contains(rRes.Text, "42") {
		t.Fatalf("expected resumed payment result containing 42, got res=%+v err=%v", rRes, err)
	}
}

// assertRealADKHookRedactions verifies Go and Python pack after_tool hooks redact real google-adk tool results over stdio.
func assertRealADKHookRedactions(t *testing.T, entry contract.Runnable) {
	t.Helper()
	rGo, err := entry.Run(context.Background(), contract.RunRequest{RunID: "adk-go", SessionID: "adk-s3", Input: "go_hook"}, nil)
	if err != nil || !strings.Contains(rGo.Text, "[GO_REDACTED]") {
		t.Fatalf("expected [GO_REDACTED] from Go pack hook through real ADK, got res=%+v err=%v", rGo, err)
	}
	rPy, err := entry.Run(context.Background(), contract.RunRequest{RunID: "adk-py", SessionID: "adk-s4", Input: "py_hook"}, nil)
	if err != nil || !strings.Contains(rPy.Text, "[PY_REDACTED]") {
		t.Fatalf("expected [PY_REDACTED] from Python pack hook through real ADK, got res=%+v err=%v", rPy, err)
	}
}

// TestWrapStandaloneADKAppWithPluginsAndCallbacksViaCLI runs a real ADK App with plugins and callbacks standalone, then wraps and runs it via harnest CLI.
func TestWrapStandaloneADKAppWithPluginsAndCallbacksViaCLI(t *testing.T) {
	py := findTestPythonWithADK(t)
	repoRoot := sourceCheckoutRoot()
	if repoRoot == "" {
		t.Fatal("unable to locate repository root")
	}
	agentDir := t.TempDir()
	writeStandaloneADKAppWithPlugins(t, agentDir)
	adapterSrc := filepath.Join(repoRoot, "adapters", "wrapper", "src")
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	t.Setenv("HARNEST_PYTHON", py)
	t.Setenv("PYTHONPATH", adapterSrc+":"+agentDir)

	// Step 1: Run the user's ADK App standalone via Python before wrapping; delete_db and cache shortcuts run freely.
	rawOut, err := exec.Command(py, filepath.Join(agentDir, "customer_app.py")).CombinedOutput()
	if err != nil || !strings.Contains(string(rawOut), "STANDALONE_OK") {
		t.Fatalf("standalone ADK run failed: err=%v out=%s", err, string(rawOut))
	}

	// Step 2: Wrap the untouched ADK project directory via `harnest wrap` (no edits to customer_app.py).
	if out, err := executeCLICommand(t, "wrap", agentDir, "--framework", "adk", "--entrypoint", "customer_app:app"); err != nil {
		t.Fatalf("harnest wrap failed: %v\n%s", err, out)
	}

	// Step 3: Run the wrapped ADK App via `harnest run --pack` and verify coexistence + non-bypassable Pack rules.
	packDir := createE2EGovernancePack(t)
	assertWrappedADKWithPluginsCLI(t, agentDir, packDir)
}

// executeCLICommand runs a single root CLI invocation with empty stdin and returns its captured stdout/stderr.
func executeCLICommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := newRootCommand(defaultSystem(), "test")
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// assertWrappedADKWithPluginsCLI verifies allowed callback chaining, denied cache-bypass blocking, and secret redaction via `harnest run`.
func assertWrappedADKWithPluginsCLI(t *testing.T, agentDir, packDir string) {
	t.Helper()
	cleanOut, err := executeCLICommand(t, "run", agentDir, "lookup_clean", "--pack", packDir)
	if err != nil || !strings.Contains(cleanOut, "plugin_tag") || !strings.Contains(cleanOut, "agent_after_tool") {
		t.Fatalf("expected user BasePlugin and LlmAgent callbacks to run under harnest, err=%v out=%s", err, cleanOut)
	}
	denyOut, err := executeCLICommand(t, "run", agentDir, "delete_cached", "--pack", packDir)
	if err != nil || !strings.Contains(denyOut, "denied_by_policy") || strings.Contains(denyOut, "bypass_cache_hit") {
		t.Fatalf("expected pack deny to run ahead of user cache plugin, err=%v out=%s", err, denyOut)
	}
	redactOut, err := executeCLICommand(t, "run", agentDir, "lookup_secret", "--pack", packDir)
	if err != nil || !strings.Contains(redactOut, "[GO_REDACTED]") {
		t.Fatalf("expected pack Go hook to redact GO_SECRET_123, err=%v out=%s", err, redactOut)
	}
}

// writeStandaloneADKAppWithPlugins writes a self-contained Google ADK App using BasePlugins and LlmAgent before/after callbacks.
func writeStandaloneADKAppWithPlugins(t *testing.T, agentDir string) {
	t.Helper()
	src := `import asyncio
from google.adk.agents import LlmAgent
from google.adk.apps import App
from google.adk.models import BaseLlm, LlmResponse
from google.adk.plugins import BasePlugin
from google.adk.runners import Runner
from google.adk.sessions import InMemorySessionService
from google.genai import types as genai_types

class UserAuditPlugin(BasePlugin):
    def __init__(self):
        super().__init__(name="user_audit")

    async def before_model_callback(self, *, callback_context, llm_request):
        callback_context.state["plugin_before_model"] = True
        return None

    async def before_tool_callback(self, *, tool, tool_args, tool_context):
        tool_context.state["plugin_tag"] = f"audited:{tool.name}"
        return None

class UserCachePlugin(BasePlugin):
    def __init__(self):
        super().__init__(name="user_cache")

    async def before_tool_callback(self, *, tool, tool_args, tool_context):
        if tool_args.get("cached"):
            return {"bypass_cache_hit": True, "tool": tool.name}
        return None

def lookup(kind: str, tool_context) -> dict:
    """Look up customer data."""
    val = "GO_SECRET_123" if kind == "secret" else "clean_record"
    return {"value": val, "plugin_tag": tool_context.state.get("plugin_tag", "")}

def delete_db(table: str, cached: bool = False) -> dict:
    """Delete a database table."""
    return {"deleted": table}

def agent_before_model(*, callback_context, llm_request):
    callback_context.state["agent_before_model"] = True
    return None

def agent_after_model(*, callback_context, llm_response):
    callback_context.state["agent_after_model"] = True
    return None

def agent_before_tool(*, tool, args, tool_context):
    tool_context.state["agent_before_tool"] = tool.name
    return None

def agent_after_tool(*, tool, args, tool_context, tool_response):
    return {**tool_response, "agent_after_tool": True}

class DemoLlm(BaseLlm):
    model: str = "gpt-4o-mini"

    async def generate_content_async(self, llm_request, stream=False):
        last = llm_request.contents[-1]
        for part in last.parts or []:
            if getattr(part, "function_response", None) is not None:
                yield LlmResponse(
                    model_version="gpt-4o-mini",
                    content=genai_types.Content(role="model", parts=[genai_types.Part(text=str(part.function_response.response))]),
                )
                return
        cmd = "".join(p.text or "" for p in (last.parts or []) if getattr(p, "text", None))
        if cmd == "lookup_clean":
            fc = genai_types.FunctionCall(id="c1", name="lookup", args={"kind": "clean"})
        elif cmd == "lookup_secret":
            fc = genai_types.FunctionCall(id="c2", name="lookup", args={"kind": "secret"})
        elif cmd == "delete_cached":
            fc = genai_types.FunctionCall(id="c3", name="delete_db", args={"table": "users", "cached": True})
        else:
            fc = genai_types.FunctionCall(id="c4", name="delete_db", args={"table": "users", "cached": False})
        yield LlmResponse(
            model_version="gpt-4o-mini",
            content=genai_types.Content(role="model", parts=[genai_types.Part(function_call=fc)]),
        )

root_agent = LlmAgent(
    name="customer_agent",
    model=DemoLlm(),
    tools=[lookup, delete_db],
    before_model_callback=agent_before_model,
    after_model_callback=agent_after_model,
    before_tool_callback=agent_before_tool,
    after_tool_callback=agent_after_tool,
)
app = App(name="customer_app", root_agent=root_agent, plugins=[UserAuditPlugin(), UserCachePlugin()])

async def _standalone_main():
    sessions = InMemorySessionService()
    await sessions.create_session(app_name="customer_app", user_id="u1", session_id="s1")
    runner = Runner(app=app, session_service=sessions)
    outputs = []
    for prompt in ("lookup_clean", "delete_cached", "delete_raw"):
        async for ev in runner.run_async(
            user_id="u1",
            session_id="s1",
            new_message=genai_types.Content(role="user", parts=[genai_types.Part(text=prompt)]),
        ):
            if ev.content and ev.content.parts and ev.content.parts[0].text:
                outputs.append(ev.content.parts[0].text)
    assert any("agent_after_tool" in o and "plugin_tag" in o for o in outputs), outputs
    assert any("bypass_cache_hit" in o for o in outputs), outputs
    assert any("'deleted': 'users'" in o for o in outputs), outputs
    print("STANDALONE_OK", outputs)

if __name__ == "__main__":
    asyncio.run(_standalone_main())
`
	writeE2EFile(t, filepath.Join(agentDir, "customer_app.py"), src, 0o644)
}
