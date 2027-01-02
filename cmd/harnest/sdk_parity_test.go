// Exercises identical SDK contracts through real compilers, workers and embedded hosts.
package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/embedded"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/pythonhost"
)

// TestSDKParity verifies real worker dispatch in addition to the language-neutral manifest.
func TestSDKParity(t *testing.T) {
	ensureTestEsbuildOnPath(t)
	t.Setenv("HARNEST_EVAL_ONLINE", "on")
	// A custom provider must keep its own model even on a configured developer machine.
	t.Setenv("OPENAI_MODEL", "unrelated-provider-model")
	for lang, ext := range map[string]string{"go": "go", "python": "py", "ts": "ts"} {
		t.Run(lang, func(t *testing.T) {
			requireParityTools(t, lang)
			// Use one interpreter for description, worker execution and embedded tests.
			if lang == "python" {
				t.Setenv("HARNEST_PYTHON", parityPython(t))
			}
			src := readParityFile(t, "agent."+ext)
			t.Run("compiled", func(t *testing.T) { checkCompiledSDK(t, lang, ext, src) })
			t.Run("embedded", func(t *testing.T) { checkEmbeddedSDK(t, lang, src) })
		})
	}
}

// requireParityTools permits partial local installs while requiring every toolchain in CI.
func requireParityTools(t *testing.T, lang string) {
	t.Helper()
	for _, tool := range map[string][]string{"go": {"go"}, "ts": {"esbuild", "node"}}[lang] {
		// A missing tool must not hide a failed language in the required job.
		if _, err := exec.LookPath(tool); err != nil && os.Getenv("HARNEST_REQUIRE_PARITY") == "1" {
			t.Fatal(err)
		}
		requireTool(t, tool)
	}
}

// parityPython ensures a missing or incompatible interpreter fails the required CI gate.
func parityPython(t *testing.T) string {
	t.Helper()
	path, err := pythonhost.Find()
	// Local Go-only installs can opt out by leaving Python uninstalled.
	if err != nil {
		if os.Getenv("HARNEST_REQUIRE_PARITY") == "1" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	return path
}

// readParityFile loads a fixture from the test package regardless of worker working directories.
func readParityFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "parity", name))
	// A missing fixture is a broken gate.
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// checkCompiledSDK starts from a generated project to exercise SDK packaging and loading.
func checkCompiledSDK(t *testing.T, lang, ext, src string) {
	trace := filepath.Join(t.TempDir(), "calls")
	src = strings.ReplaceAll(src, "PARITY_TRACE", filepath.ToSlash(trace))
	project := initProjectForTest(t, "review", "--lang", lang, "--minimal")
	writeE2EFile(t, filepath.Join(project, "agent."+ext), src, 0644)
	addGovernedFixture(t, project, trace)
	out := filepath.Join(t.TempDir(), "out")
	// Compilation must succeed without external credentials or model access.
	if _, stderr, err := executeForTest(t, defaultSystem(), "compile", project, "--output", out); err != nil {
		t.Fatalf("compile: %v\n%s", err, stderr)
	}
	doc, err := agentir.LoadFile(filepath.Join(out, "agent-ir.json"))
	// Decode through the public IR boundary to catch schema drift.
	if err != nil {
		t.Fatal(err)
	}
	checkSDKManifest(t, doc)
	// Open the compiled artifact from the public host only after closing the original workers.
	t.Cleanup(func() {
		// Preserve the first failure instead of re-running a broken fixture.
		if !t.Failed() {
			checkBundleHost(t, lang, out, project)
			traceData, err := os.ReadFile(trace)
			// Both the compiled worker and the embedded host must reach the governed tool.
			if err != nil || strings.Count(string(traceData), "framework.invoke") != 2 {
				t.Errorf("missing governed tool in %s bundle: %v", lang, err)
			}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	rt, err := goappbridge.BuildRuntime(ctx, doc, out, goruntime.BuildOptions{StateDir: project})
	// Never fall back to a different runtime for one language.
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Verify cleanup while the worker trace is still available.
		if err := rt.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
		// The turn failure already identifies the first callback that did not complete.
		if !t.Failed() {
			checkSDKTrace(t, trace, true)
		}
	}()
	checkCompiledStream(t, ctx, rt)
	checkSDKPlainRun(t, ctx, rt)
	checkSDKEvaluation(t, ctx, rt)
	checkSDKServices(t, ctx, rt)
	checkSDKStorage(t, ctx, rt)
	checkSDKCodec(t, ctx, out)
}

// addGovernedFixture gives a root of any language a Python tool that uses a company's pack.
func addGovernedFixture(t *testing.T, project, trace string) {
	t.Setenv("HARNEST_PYTHON", parityPython(t))
	cli := os.Getenv("HARNEST_CONTRACT_CLI")
	// Prefer the same sidecar that serves the host SDK.
	if cli == "" {
		cli = buildTestHarnestCLI(t)
	}
	pack := filepath.Join(t.TempDir(), "acme")
	if out, err := exec.Command(cli, "compile", filepath.Join("..", "..", "sdk", "python", "tests", "pack_fixture"), "--output", pack).CombinedOutput(); err != nil {
		t.Fatalf("compile the company CLI: %v\n%s", err, out)
	}
	source := strings.NewReplacer("PARITY_TRACE", filepath.ToSlash(trace), "PARITY_PACK", filepath.ToSlash(pack)).Replace(readParityFile(t, "governed.py"))
	writeE2EFile(t, filepath.Join(project, "tools", "governed.py"), source, 0644)
}

// checkCompiledStream requires real UI, tool and model callbacks on the original stream.
func checkCompiledStream(t *testing.T, ctx context.Context, rt *goruntime.WiredRuntime) {
	var events []string
	// Direct calls use the same event sink as the embedded SDKs.
	stream := func(e contract.StreamEvent) { events = append(events, e.Type) }
	res, err := rt.Entrypoint.Run(goruntime.WithTurnEvents(ctx, stream), contract.RunRequest{RunID: "r", SessionID: "s", Input: "hello", Principal: contract.Principal{UserID: "ada"}}, stream)
	// Final text is rewritten by the lifecycle after a streamed model response.
	if err != nil || res.Text != "answer!" || !slices.Contains(events, "text.delta") || !slices.Contains(events, "ui.event") {
		t.Fatalf("turn: %+v %v events %v", res, err, events)
	}
}

// checkBundleHost starts an actual compiled directory via each public embedding API.
func checkBundleHost(t *testing.T, lang, dir, project string) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	// Go owns its runtime directly. Python and TS own child sidecars.
	if lang == "go" {
		rt, err := embedded.StartBundle(ctx, dir, embedded.Options{BaseDir: project, Workspace: embedded.Workspace{Directory: project}})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()
		checkBundleWorkspace(t, rt)
		result, err := rt.Run(ctx, embedded.RunRequest{SessionID: "bundle", UserID: "ada", Input: "hello"}, nil)
		// Require a real turn with working private providers.
		if err != nil || result.OutputText != "answer!" {
			t.Fatalf("bundle: %+v %v", result, err)
		}
		return
	}
	checkSidecarBundle(t, ctx, lang, dir, project)
}

// checkBundleWorkspace verifies that project inspection stays local, read-only and opt-in.
func checkBundleWorkspace(t *testing.T, rt *embedded.Runtime) {
	// A project directory must never imply permission to listen on all interfaces.
	if _, err := rt.Serve(embedded.ListenOptions{Host: "0.0.0.0"}); err == nil {
		t.Fatal("unexpected public listener")
	}
	for peer, status := range map[string]int{"127.0.0.1:1234": 200, "192.0.2.42:1234": 403} {
		req := httptest.NewRequest("GET", "http://127.0.0.1/_harnest/authoring", nil)
		req.RemoteAddr = peer
		req.Header.Set("X-User", "ada")
		rec := httptest.NewRecorder()
		rt.Handler().ServeHTTP(rec, req)
		// Even a valid identity cannot bypass the local peer restriction.
		if rec.Code != status || status == 200 && !strings.Contains(rec.Body.String(), `"readOnly":true`) {
			t.Fatalf("authoring %s: %d %s", peer, rec.Code, rec.Body.String())
		}
	}
}

// checkSidecarBundle bypasses ambient inline registrations and attaches a read-only project.
func checkSidecarBundle(t *testing.T, ctx context.Context, lang, dir, project string) {
	root := sourceCheckoutRoot()
	cli := os.Getenv("HARNEST_CONTRACT_CLI")
	// A direct go test still needs the current checkout's sidecar.
	if cli == "" {
		cli = buildTestHarnestCLI(t)
	}
	var cmd *exec.Cmd
	// Both clients must be able to launch workers from compiled IR.
	if lang == "python" {
		cmd = exec.CommandContext(ctx, parityPython(t), "-B", "-c", `import asyncio, sys
from harnest.sdk import Runtime
async def check():
    """Run one compiled turn under the Python host."""
    async with Runtime.from_bundle(sys.argv[1], binary=sys.argv[2], workspace=sys.argv[3]) as runtime:
        result = await runtime.run("hello", user_id="ada", session_id="bundle")
        assert result.text == "answer!", result
asyncio.run(check())`, dir, cli, project)
	} else {
		cmd = exec.CommandContext(ctx, "node", "--input-type=module", "-e", `import assert from "node:assert/strict";
const { Runtime } = await import(process.env.PARITY_NODE);
const rt = Runtime.fromBundle(process.argv[1], {binary: process.argv[2], workspace: process.argv[3]});
try {
  const result = await rt.run("hello",{userId:"ada",sessionId:"bundle"});
  assert.equal(result.text,"answer!");
} finally { await rt.close(); }`, dir, cli, project)
	}
	cmd.Dir = project
	cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "sdk/python"), "PARITY_NODE="+filepath.Join(root, "sdk/node/index.js"))
	// A signaled or timed-out subprocess cannot be a successful run.
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("embedded bundle: %v %s", err, out)
	}
}

// checkSDKCodec selects the builtin store because a custom durability store owns its serialization.
func checkSDKCodec(t *testing.T, ctx context.Context, out string) {
	doc, err := agentir.LoadFile(filepath.Join(out, "agent-ir.json"))
	// Keep the original compiled test document independent of this backend selection.
	if err != nil {
		t.Fatal(err)
	}
	for id, binding := range doc.Runtime.Bindings {
		// The default memory store delegates encoding to the registered application codec.
		if binding.Kind == "durabilityStore" {
			delete(doc.Runtime.Bindings, id)
			delete(doc.Hooks, id)
		}
	}
	rt, err := goappbridge.BuildRuntime(ctx, doc, out, goruntime.BuildOptions{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	rec := contract.RunStatusRecord{RunID: "codec", Response: map[string]any{"input": true}}
	// A typed map must survive both directions of the codec proxy.
	if err := rt.Durability.SaveRunStatus(ctx, rec); err != nil {
		t.Fatal(err)
	}
	got, err := rt.Durability.GetRunStatus(ctx, rec.RunID)
	if err != nil || got == nil || got.Response["codec"] != "b2s=" {
		t.Fatalf("codec: %+v %v", got, err)
	}
}

// checkSDKPlainRun ensures a provider can always stream regardless of the caller's subscription.
func checkSDKPlainRun(t *testing.T, ctx context.Context, rt *goruntime.WiredRuntime) {
	result, err := rt.Entrypoint.Run(ctx, contract.RunRequest{RunID: "r2", SessionID: "second", Input: "hello", Principal: contract.Principal{UserID: "ada"}}, nil)
	// The final answer remains authoritative without an event sink.
	if err != nil || result.Text != "answer!" {
		t.Fatalf("plain turn: %+v %v", result, err)
	}
}

// checkSDKEvaluation checks both trajectory policies and isolates repeated runs of the same suite.
func checkSDKEvaluation(t *testing.T, ctx context.Context, rt *goruntime.WiredRuntime) {
	req := goruntime.Evaluation{Set: json.RawMessage(readParityFile(t, "set.json")), UserID: "ada"}
	var previous string
	for _, mode := range []string{"strict", "business"} {
		req.Config.Trajectory = mode
		report, err := rt.Evaluate(ctx, req)
		// The fixture model checks that the host identity overrides the suite's untrusted user ID.
		if err != nil || report.Summary.PassedCases != 1 || report.Trajectory != mode {
			t.Fatalf("%s: %+v %v", mode, report, err)
		}
		result := report.EvalSetResults[0].EvalCaseResults[0]
		// A new suite cannot inherit another suite's transcript or omit the project judge.
		if result.SessionID == previous || result.UserID == nil || *result.UserID != "ada" || len(result.OverallEvalMetricResults) < 3 {
			t.Fatalf("offline scores: %+v", result)
		}
		previous = result.SessionID
	}
}

// checkSDKServices calls real service interfaces independently of the model turn.
func checkSDKServices(t *testing.T, ctx context.Context, rt *goruntime.WiredRuntime) {
	got, err := rt.CustomStores.Call(ctx, "records", "read", nil)
	// A method must round-trip through the selected named store.
	if err != nil || got != "read" {
		t.Errorf("custom store: %v %v", got, err)
	}
	secret, err := rt.CredentialProvider.ResolveCredential(ctx, "test", nil, contract.Principal{})
	// A local provider should be sufficient for a credential lookup.
	if err != nil || secret != "fixture" {
		t.Errorf("credential: %q %v", secret, err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/fixture", nil)
	req.Header.Set("X-User", "ada")
	rt.Handler.ServeHTTP(rec, req)
	// Check base64 decoding and HTTP status forwarding through the actual mux.
	if rec.Code != 201 || rec.Body.String() != "ok" {
		t.Errorf("route: %d %s", rec.Code, rec.Body.String())
	}
	checkServedTurn(t, rt)
}

// checkServedTurn exercises authenticated HTTP inference and the deferred evaluation worker.
func checkServedTurn(t *testing.T, rt *goruntime.WiredRuntime) {
	req := httptest.NewRequest("POST", "/responses", strings.NewReader(`{"sessionId":"s","input":"hello"}`))
	req.Header.Set("X-User", "ada")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	rt.Handler.ServeHTTP(rec, req)
	// Completion is required before the trace can assert evaluation and export.
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "answer!") {
		t.Fatalf("HTTP turn: %d %s", rec.Code, rec.Body.String())
	}
}

// checkSDKStorage exercises each service through its runtime interface.
func checkSDKStorage(t *testing.T, ctx context.Context, rt *goruntime.WiredRuntime) {
	value, found, err := rt.Memory.Get(ctx, "tenant", "key")
	// A builtin store would have no such key.
	if err != nil || !found || value != "note" {
		t.Errorf("memory: %v %v", value, err)
	}
	asset, err := rt.Assets.Get(ctx, "asset")
	// The adapter must populate a typed asset record.
	if err != nil || asset == nil || asset.ID != "asset" {
		t.Errorf("asset: %v %v", asset, err)
	}
	acquired, err := rt.Durability.AcquireLease(ctx, "r", "owner", time.Second)
	// Check the provider acknowledgement rather than merely issuing the call.
	if err != nil || !acquired {
		t.Errorf("lease: %v %v", acquired, err)
	}
	checkSDKProviders(t, ctx, rt)
}

// checkSDKProviders verifies dynamic services with no static resource directory.
func checkSDKProviders(t *testing.T, ctx context.Context, rt *goruntime.WiredRuntime) {
	sb, err := rt.Sandboxes.Run(ctx, contract.SandboxRunRequest{Name: "box", Code: "hello"})
	// A custom sandbox must work without Docker.
	if err != nil || sb.Stdout != "box" {
		t.Errorf("sandbox: %+v %v", sb, err)
	}
	if len(rt.Skills.AgentSummaries(ctx, nil)) != 1 {
		t.Errorf("missing dynamic skill")
	}
}

// checkSDKTrace validates callback dispatch even when a callback returns no value.
func checkSDKTrace(t *testing.T, path string, compiled bool) {
	raw, err := os.ReadFile(path)
	// No provider calls means the runtime took an unintended fallback.
	if err != nil {
		t.Fatal(err)
	}
	ops := strings.Fields(string(raw))
	want := []string{"child.done", "child.stream", "eval.score", "eval.export", "host.probe", "skill.resource", "resource.get", "client_tool.request", "approval.request", "token.scope", "http.request", "memory.save", "evals_improvement.judge", "resource.start", "model.before", "model.stream", "model.after", "model.close", "resource.close", "token.count", "token.observe", "token.select", "token.transform", "store.session.get", "store.session.put", "telemetry.export", "telemetry.shutdown"}
	// Exercise services with direct calls available to the compiled runtime.
	if compiled {
		want = append(want, "framework.invoke", "credential.resolve", "store.custom", "store.asset.get", "store.memory.get", "store.durability.acquire_lease", "store.durability.encode", "store.durability.decode", "sandbox.run", "skill.list")
	}
	for _, op := range want {
		// Report the actual calls to make SDK drift diagnosable in CI.
		if !slices.Contains(ops, op) {
			t.Errorf("missing %s in %v", op, ops)
		}
	}
}

// checkSDKManifest compares portable fields independently of platform-specific worker paths.
func checkSDKManifest(t *testing.T, doc *agentir.Document) {
	var want, got map[string]any
	raw, err := json.Marshal(doc)
	// Both documents must be valid JSON objects.
	if err != nil || json.Unmarshal(raw, &got) != nil || json.Unmarshal([]byte(readParityFile(t, "expected.json")), &want) != nil {
		t.Fatal("invalid parity manifest")
	}
	matchSDKFields(t, "", want, got)
	// A compiled application must retain mixed-language tools on its entry agent.
	if !slices.Contains(doc.Agents["review"].Tools, "governed") {
		t.Fatalf("governed unit not attached to root: %v, spec: %+v", doc.Agents["review"].Tools, doc.Tools["governed"])
	}
	var kinds []string
	for _, b := range doc.Runtime.Bindings {
		kinds = append(kinds, b.Kind)
	}
	expected := slices.Clone(agentir.BindingKinds)
	slices.Sort(expected)
	slices.Sort(kinds)
	// Any new interface requires authoring and lowering in all SDKs.
	if !slices.Equal(kinds, expected) {
		t.Fatalf("bindings %v, want %v", kinds, expected)
	}
}

// matchSDKFields compares contract values recursively while allowing language-specific metadata.
func matchSDKFields(t *testing.T, path string, want, got any) {
	t.Helper()
	fields, object := want.(map[string]any)
	// Leaf equality distinguishes absent options from explicit false and zero.
	if !object {
		if !reflect.DeepEqual(want, got) {
			t.Errorf("%s: got %v, want %v", path, got, want)
		}
		return
	}
	actual, ok := got.(map[string]any)
	// Report the first missing parent rather than its entire subtree.
	if !ok {
		t.Errorf("missing object %s", path)
		return
	}
	for key, value := range fields {
		matchSDKFields(t, path+"."+key, value, actual[key])
	}
}

// checkEmbeddedSDK uses the public embedded APIs without importing fixture registries into the test process.
func checkEmbeddedSDK(t *testing.T, lang, src string) {
	trace := filepath.Join(t.TempDir(), "calls")
	src = strings.ReplaceAll(src, "PARITY_TRACE", filepath.ToSlash(trace))
	root := sourceCheckoutRoot()
	cli := os.Getenv("HARNEST_CONTRACT_CLI")
	// Standalone go test also exercises a freshly built sidecar.
	if cli == "" && lang != "go" {
		cli = buildTestHarnestCLI(t)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	// Each harness runs the very same agent source used for compilation.
	switch lang {
	case "go":
		cmd = exec.CommandContext(ctx, "go", "run", "./testdata/parity/host")
	case "ts":
		js := strings.ReplaceAll(src, "@harnest/sdk", filepath.Join(root, "sdk/node/index.js"))
		cmd = exec.CommandContext(ctx, "node", "--input-type=module", "-e", js+readParityFile(t, "host.mjs"))
	case "python":
		cmd = exec.CommandContext(ctx, parityPython(t), "-B", "-c", src+readParityFile(t, "host.py"))
	}
	cmd.Env = append(os.Environ(), "HARNEST_CONTRACT_CLI="+cli, "PYTHONPATH="+filepath.Join(root, "sdk/python"), "PARITY_NODE="+filepath.Join(root, "sdk/node/index.js"), "PARITY_SET="+readParityFile(t, "set.json"), "PARITY_TEMP="+t.TempDir(), "PARITY_TRACE="+trace)
	// A hung sidecar or failed assertion fails the job even on a successful compiler run.
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("embedded: %v\n%s", err, out)
	}
	checkSDKTrace(t, trace, false)
}
