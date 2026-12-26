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
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/pythonhost"
)

// TestSDKParity verifies real worker dispatch in addition to the language-neutral manifest.
func TestSDKParity(t *testing.T) {
	ensureTestEsbuildOnPath(t)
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
	var events []string
	res, err := rt.Entrypoint.Run(ctx, contract.RunRequest{RunID: "r", SessionID: "s", Input: "hello", Principal: contract.Principal{UserID: "ada"}}, func(e contract.StreamEvent) { events = append(events, e.Type) })
	// Final text is rewritten by the lifecycle after a streamed model response.
	if err != nil || res.Text != "answer!" || !slices.Contains(events, "text.delta") {
		t.Fatalf("turn: %+v %v events %v", res, err, events)
	}
	checkSDKPlainRun(t, ctx, rt)
	checkSDKServices(t, ctx, rt)
	checkSDKStorage(t, ctx, rt)
	checkSDKCodec(t, ctx, out)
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
	rt.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "/fixture", nil))
	// Check base64 decoding and HTTP status forwarding through the actual mux.
	if rec.Code != 201 || rec.Body.String() != "ok" {
		t.Errorf("route: %d %s", rec.Code, rec.Body.String())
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
	want := []string{"memory.save", "evals_improvement.judge", "resource.start", "model.before", "model.stream", "model.after", "model.close", "resource.close", "token.count", "token.observe", "token.select", "token.transform", "store.session.get", "store.session.put", "telemetry.export", "telemetry.shutdown"}
	// Exercise services with direct calls available to the compiled runtime.
	if compiled {
		want = append(want, "credential.resolve", "http.request", "store.custom", "store.asset.get", "store.memory.get", "store.durability.acquire_lease", "store.durability.encode", "store.durability.decode", "sandbox.run", "skill.list")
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
	cmd.Env = append(os.Environ(), "HARNEST_CONTRACT_CLI="+cli, "PYTHONPATH="+filepath.Join(root, "sdk/python"), "PARITY_NODE="+filepath.Join(root, "sdk/node/index.js"), "PARITY_TEMP="+t.TempDir(), "PARITY_TRACE="+trace)
	// A hung sidecar or failed assertion fails the job even on a successful compiler run.
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("embedded: %v\n%s", err, out)
	}
	checkSDKTrace(t, trace, false)
}
