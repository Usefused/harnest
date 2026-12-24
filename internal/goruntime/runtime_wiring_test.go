// Package goruntime verifies Wave 5B top-level runtime wiring end-to-end for Harnest by Fused.
package goruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/decisions"
	"harnest.dev/harnest/internal/goruntime/httpserver"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/goruntime/mcp"
	"harnest.dev/harnest/internal/goruntime/sandbox"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
)

// TestWave5BTelemetryNewFromIR verifies initTelemetry honors OTEL_* endpoints, headers, and logs export.
func TestWave5BTelemetryNewFromIR(t *testing.T) {
	var mu sync.Mutex
	var gotTraceAuth, gotLogAuth string
	var gotTrace, gotLog bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/v1/traces" {
			gotTrace = true
			gotTraceAuth = r.Header.Get("X-Trace-Key")
		}
		if r.URL.Path == "/v1/logs" {
			gotLog = true
			gotLogAuth = r.Header.Get("X-Log-Key")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", srv.URL+"/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "X-Trace-Key=trace-ok")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", srv.URL+"/v1/logs")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "X-Log-Key=log-ok")

	doc := newExtensionTestDoc(nil)
	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	spanCtx, sp := rt.Telemetry.StartSpan(context.Background(), "wave5b.op", nil)
	rt.Telemetry.RecordLog(spanCtx, "INFO", "hello otlp", nil)
	sp.End()
	if err := rt.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !gotTrace || !gotLog || gotTraceAuth != "trace-ok" || gotLogAuth != "log-ok" {
		t.Fatalf("unexpected OTLP export state: trace=%v(%q) log=%v(%q)", gotTrace, gotTraceAuth, gotLog, gotLogAuth)
	}
}

// TestWave5BSandboxNonInheritanceWithLearningOff verifies unconditional WithAgentName blocks child sandbox access when learning is off.
func TestWave5BSandboxNonInheritanceWithLearningOff(t *testing.T) {
	llmSrv := startTwoStepToolLLMServer(t)
	defer llmSrv.Close()

	doc := newExtensionTestDoc(nil)
	doc.Models = map[string]agentir.ModelSpec{
		"m": {Provider: "openai", Model: "gpt-4o", BaseURL: strPtr(llmSrv.URL), APIStyle: llm.APIStyleChatCompletions},
	}
	doc.Sandboxes = map[string]agentir.SandboxSpec{"py": {Name: "py"}}
	doc.Tools = map[string]agentir.ToolSpec{
		"run_sbx": {Name: "run_sbx", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
	}
	doc.Agents = map[string]agentir.AgentSpec{
		"main":  {Name: "main", Model: "m", Tools: []string{"run_sbx"}, Sandboxes: []string{"py"}},
		"child": {Name: "child", Model: "m", Tools: []string{"run_sbx"}},
	}

	var rtPtr *Runtime
	sbxTool := toolExecFunc(func(ctx context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
		_, err := rtPtr.Callbacks.RunSandbox(ctx, contract.SandboxRunRequest{Name: "py", Code: "print(1)"})
		if err != nil {
			return contract.ToolCallResult{IsErr: true, Error: err.Error()}, err
		}
		return contract.ToolCallResult{Output: "ok"}, nil
	})
	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{
		NativeGoTools:    map[string]contract.ToolExecutor{"run_sbx": sbxTool},
		SandboxProviders: map[string]contract.SandboxExecutor{"py": stubSandboxExec{}},
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()
	rtPtr = rt

	// Parent agent main has explicit sandbox grant and succeeds without manual WithAgentName.
	res, err := rt.Agents["main"].Run(context.Background(), contract.RunRequest{RunID: "p1", SessionID: "ps", Input: "go"}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("expected parent main run to succeed, got status=%s err=%v", res.Status, err)
	}
	// Child agent lacks sandbox grant and must fail with ErrSandboxAccessDenied even with learning off.
	_, err = rt.Agents["child"].Run(context.Background(), contract.RunRequest{RunID: "c1", SessionID: "cs", Input: "go"}, nil)
	if err != nil && !errors.Is(err, sandbox.ErrSandboxAccessDenied) {
		t.Fatalf("expected ErrSandboxAccessDenied for child, got %v", err)
	}
	// Verify child agent context directly rejects ungranted sandbox invocation.
	childCtx := rt.Agents["child"].(*agentContextRunnable)
	directCtx, release := childCtx.prepareAgentContext(context.Background(), nil)
	defer release()
	if _, directErr := rt.Callbacks.RunSandbox(directCtx, contract.SandboxRunRequest{Name: "py", Code: "print(1)"}); !errors.Is(directErr, sandbox.ErrSandboxAccessDenied) {
		t.Fatalf("expected ErrSandboxAccessDenied via child agentContextRunnable, got %v", directErr)
	}
}

// recordingSessionStore wraps store.MemoryStore to record initial Get/creation ordering.
type recordingSessionStore struct {
	*store.MemoryStore
	events *[]string
}

// recordingManagedResource records Start and Close lifecycle markers.
type recordingManagedResource struct {
	name   string
	events *[]string
}

// Start appends a start marker for the resource.
func (r *recordingManagedResource) Start(context.Context) error {
	*r.events = append(*r.events, "start:resource:"+r.name)
	return nil
}

// Close appends a close marker for the resource.
func (r *recordingManagedResource) Close(context.Context) error {
	*r.events = append(*r.events, "close:resource:"+r.name)
	return nil
}

// orderingExtension records start/stop and confirms runtime storage is already initialized during Start.
type orderingExtension struct {
	events *[]string
}

// Name returns the extension name.
func (e *orderingExtension) Name() string { return "order_ext" }

// Capabilities returns no special capabilities.
func (e *orderingExtension) Capabilities() []string { return nil }

// HasCapability reports false because no capabilities are declared.
func (e *orderingExtension) HasCapability(string) bool { return false }

// Start verifies storage_ready metadata is true before managed resources start.
func (e *orderingExtension) Start(_ context.Context, startCtx contract.ExtensionStartContext) error {
	// Assert storage initialization completed prior to extension startup using StartContext metadata.
	if ready, _ := startCtx.Metadata["storage_ready"].(bool); ready {
		*e.events = append(*e.events, "storage_ready_before_ext")
	}
	*e.events = append(*e.events, "start:ext:order_ext")
	return nil
}

// Stop records extension shutdown.
func (e *orderingExtension) Stop(context.Context) error {
	*e.events = append(*e.events, "stop:ext:order_ext")
	return nil
}

// TestWave5BStartupAndShutdownOrdering verifies storage -> extensions -> app resources startup and reverse teardown.
func TestWave5BStartupAndShutdownOrdering(t *testing.T) {
	var events []string
	sessStore := &recordingSessionStore{MemoryStore: store.NewMemoryStore(), events: &events}
	ext := &orderingExtension{events: &events}
	res := &recordingManagedResource{name: "app1", events: &events}

	doc := newExtensionTestDoc(map[string]agentir.ExtensionSpec{
		"order_ext": {Name: "order_ext", Version: "1.0.0", Path: "extensions/order_ext"},
	})
	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{
		SessionStore: sessStore,
		Extensions:   map[string]contract.ExtensionRuntime{"order_ext": ext},
		Resources:    []contract.ManagedResource{res},
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	// Confirm startup order placed storage ready before extension and extension before managed resource.
	wantStart := []string{"storage_ready_before_ext", "start:ext:order_ext", "start:resource:app1"}
	if !reflect.DeepEqual(events, wantStart) {
		t.Fatalf("unexpected startup order: got=%v want=%v", events, wantStart)
	}
	// Confirm storage was populated on Runtime prior to closing.
	if rt.Store == nil {
		t.Fatalf("expected storage to be initialized before extensions")
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	wantAll := []string{"storage_ready_before_ext", "start:ext:order_ext", "start:resource:app1", "close:resource:app1", "stop:ext:order_ext"}
	if !reflect.DeepEqual(events, wantAll) {
		t.Fatalf("unexpected full lifecycle order: got=%v want=%v", events, wantAll)
	}
}

// TestWave5BMCPAuthorizationCapabilitiesAndOpenAPI verifies bindMCPTools, AuthorizeTool, CapabilityTools, and FromOpenAPI.
func TestWave5BMCPAuthorizationCapabilitiesAndOpenAPI(t *testing.T) {
	apiSrv := startOpenAPIStubServer(t)
	defer apiSrv.Close()
	mcpSrv := startCapabilityMCPServer(t)
	defer mcpSrv.Close()

	baseDir := t.TempDir()
	specPath := filepath.Join(baseDir, "pet.json")
	specJSON := `{"openapi":"3.0.0","paths":{"/pets":{"get":{"operationId":"list_pets","summary":"List pets"}}}}`
	if err := os.WriteFile(specPath, []byte(specJSON), 0o600); err != nil {
		t.Fatalf("write openapi spec: %v", err)
	}
	perm := "pets:read"
	doc := newExtensionTestDoc(nil)
	doc.MCPServers = map[string]agentir.MCPServerSpec{
		"pets": {
			Transport:   "openapi",
			URL:         strPtr(apiSrv.URL),
			OpenAPISpec: strPtr("pet.json"),
			Permission:  &perm,
		},
		"caps": {
			Transport:      mcp.TransportStreamableHTTP,
			URL:            strPtr(mcpSrv.URL),
			Resources:      true,
			ResourcesAllow: []string{}, // non-nil empty denies all resources
			Prompts:        true,
			PromptsAllow:   nil, // nil allows all prompts
			Permission:     strPtr("caps:use"),
		},
	}
	mainAgent := doc.Agents["main"]
	mainAgent.MCP = []string{"pets", "caps"}
	doc.Agents["main"] = mainAgent

	rt, err := Build(context.Background(), doc, baseDir, BuildOptions{ApprovalOnDeny: mcp.ApprovalOnDenyMessage})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()

	assertOpenAPIAndCapabilityBindings(t, rt)
}

// assertOpenAPIAndCapabilityBindings validates OpenAPI execution, authorization denial policy, and nil vs [] allowlists.
func assertOpenAPIAndCapabilityBindings(t *testing.T, rt *Runtime) {
	t.Helper()
	bindings := rt.collectAgentTools(rt.Document.Agents["main"], nil)
	assertOpenAPIBindingAndDenial(t, rt, bindings)
	assertCapabilityAllowlists(t, bindings)
}

// assertOpenAPIBindingAndDenial verifies OpenAPI tool execution, FilterAuthorizedMCPTools, and ApprovalOnDeny=message.
func assertOpenAPIBindingAndDenial(t *testing.T, rt *Runtime, bindings map[string]loop.ToolBinding) {
	t.Helper()
	petTool, ok := bindings["list_pets"]
	if !ok {
		t.Fatalf("expected OpenAPI tool list_pets bound, got %v", keysOfToolBindings(bindings))
	}
	out, err := petTool.Executor.Execute(context.Background(), contract.ToolCallRequest{Name: "list_pets"})
	if err != nil || !strings.Contains(out.Output.(string), "fido") {
		t.Fatalf("unexpected OpenAPI result: out=%+v err=%v", out, err)
	}
	deniedPrincipal := contract.AgentRuntimePrincipal{Subject: "user-1", Permissions: []string{"other"}}
	if got := rt.FilterAuthorizedMCPTools("pets", deniedPrincipal); len(got) != 0 {
		t.Fatalf("expected no authorized tools for denied principal, got %+v", got)
	}
	denyCtx := WithAgentPrincipal(context.Background(), deniedPrincipal)
	denyRes, denyErr := petTool.Executor.Execute(denyCtx, contract.ToolCallRequest{Name: "list_pets"})
	if denyErr != nil || denyRes.IsErr || !strings.Contains(denyRes.Output.(string), "pets:read") {
		t.Fatalf("expected ApprovalOnDeny=message output, got res=%+v err=%v", denyRes, denyErr)
	}
}

// assertCapabilityAllowlists verifies CapabilityTools respect non-nil empty []string{} vs nil allowlists.
func assertCapabilityAllowlists(t *testing.T, bindings map[string]loop.ToolBinding) {
	t.Helper()
	resTool, ok := bindings["caps_list_resources"]
	if !ok {
		t.Fatalf("expected capability tool caps_list_resources bound, got %v", keysOfToolBindings(bindings))
	}
	resOut, err := resTool.Executor.Execute(context.Background(), contract.ToolCallRequest{Name: "caps_list_resources"})
	if err != nil {
		t.Fatalf("caps_list_resources failed: %v", err)
	}
	if items, _ := resOut.Output.([]mcp.Resource); len(items) != 0 {
		t.Fatalf("expected empty list for non-nil empty ResourcesAllow, got %+v", resOut.Output)
	}
	promptOut, err := bindings["caps_list_prompts"].Executor.Execute(context.Background(), contract.ToolCallRequest{Name: "caps_list_prompts"})
	if err != nil {
		t.Fatalf("caps_list_prompts failed: %v", err)
	}
	if items, _ := promptOut.Output.([]mcp.Prompt); len(items) != 1 || items[0].Name != "welcome" {
		t.Fatalf("expected welcome prompt for nil PromptsAllow, got %+v", promptOut.Output)
	}
}

// TestWave5BEvalEnvKillSwitchesAndWIRE022 verifies kill switches, sample rate 0, and 404 when unconfigured.
func TestWave5BEvalEnvKillSwitchesAndWIRE022(t *testing.T) {
	cases := []struct {
		name       string
		online     string
		capture    string
		sampleRate string
		want       bool
	}{
		{"unset", "", "", "", false},
		{"online_off", "off", "", "", false},
		{"online_false", "false", "", "", false},
		{"online_zero", "0", "", "", false},
		{"capture_zero_rate", "off", "1", "0", false},
		{"capture_positive_rate", "off", "1", "0.5", true},
		{"online_enabled", "1", "off", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HARNEST_EVAL_ONLINE", tc.online)
			t.Setenv("HARNEST_EVAL_CAPTURE", tc.capture)
			t.Setenv("HARNEST_EVAL_CAPTURE_SAMPLE_RATE", tc.sampleRate)
			if got := evalEnvEnabled(); got != tc.want {
				t.Fatalf("evalEnvEnabled()=%v want=%v", got, tc.want)
			}
		})
	}
	// Verify HEAD /evaluations/online returns 404 when unconfigured (WIRE022).
	t.Setenv("HARNEST_EVAL_ONLINE", "off")
	t.Setenv("HARNEST_EVAL_CAPTURE", "0")
	rt, err := Build(context.Background(), newExtensionTestDoc(nil), t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()
	if rt.Evals != nil {
		t.Fatalf("expected nil Evals when kill switches disable evals")
	}
	rec := httptest.NewRecorder()
	rt.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/evaluations/online", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for HEAD /evaluations/online, got %d", rec.Code)
	}
}

// TestWave5BLongTermMemoryRouting verifies MemorySearch and MemoryStore prefer LongTermMemory without shadowing.
func TestWave5BLongTermMemoryRouting(t *testing.T) {
	rt, err := Build(context.Background(), newExtensionTestDoc(nil), t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()

	// Seed LongTermMemory directly and confirm MemorySearch is not shadowed by rt.Memory.
	if _, err := rt.LongTermMemory.Put(context.Background(), store.MemoryRecord{
		Scope: store.MemoryScope{Namespace: "ns1"},
		Key:   "fact/color",
		Value: "emerald",
	}, nil); err != nil {
		t.Fatalf("LongTermMemory.Put failed: %v", err)
	}
	cb := rt.Callbacks.(*wiredCallbacks)
	hits, err := cb.MemorySearch(context.Background(), "ns1", "fact/", 10)
	if err != nil || hits["fact/color"] != "emerald" {
		t.Fatalf("expected MemorySearch to return LongTermMemory entry, got hits=%+v err=%v", hits, err)
	}
	// Seed legacy MemoryKVStore under a distinct scope and confirm fallback still works.
	if err := rt.Memory.Put(context.Background(), "legacy", "k1", "v1"); err != nil {
		t.Fatalf("Memory.Put failed: %v", err)
	}
	legacyHits, err := cb.MemorySearch(context.Background(), "legacy", "k", 10)
	if err != nil || legacyHits["k1"] != "v1" {
		t.Fatalf("expected fallback to MemoryKVStore, got hits=%+v err=%v", legacyHits, err)
	}
}

// TestWave5BHTTPConfigCoordinatorUISinkPrefixesAndLeases verifies remaining httpserver.Config hooks and asset leases.
func TestWave5BHTTPConfigCoordinatorUISinkPrefixesAndLeases(t *testing.T) {
	doc := newExtensionTestDoc(nil)
	doc.Runtime.Server.ProtectedStatePrefixes = []string{"_sec_"}
	customRoute := httpserver.CustomRoute{
		Pattern: "GET /custom/invoke",
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inv := httpserver.AgentInvokerFromContext(r.Context())
			if inv == nil {
				http.Error(w, "missing invoker", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("invoker:ok"))
		}),
	}
	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{CustomRoutes: []httpserver.CustomRoute{customRoute}})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()

	assertHTTPProtectedPrefixAndInvoker(t, rt)
	assertCoordinatorSignalAndUISink(t, rt)
	assertAssetLeaseLifecycleOnTurn(t, rt)
}

// assertHTTPProtectedPrefixAndInvoker checks ProtectedStatePrefixes 400 and AgentInvoker binding.
func assertHTTPProtectedPrefixAndInvoker(t *testing.T, rt *Runtime) {
	t.Helper()
	body := `{"state":{"_sec_token":"bad"}}`
	req := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	rt.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for protected state prefix _sec_, got %d body=%s", rec.Code, rec.Body.String())
	}
	invRec := httptest.NewRecorder()
	rt.Handler.ServeHTTP(invRec, httptest.NewRequest(http.MethodGet, "/custom/invoke", nil))
	if invRec.Code != http.StatusOK || invRec.Body.String() != "invoker:ok" {
		t.Fatalf("expected custom route AgentInvoker ok, got %d body=%q", invRec.Code, invRec.Body.String())
	}
}

// assertCoordinatorSignalAndUISink verifies RunCoordinator HTTP signal wake and AttachUIEventSink adapter.
func assertCoordinatorSignalAndUISink(t *testing.T, rt *Runtime) {
	t.Helper()
	var gotUI []map[string]any
	uiCtx := attachUIEventSink(context.Background(), func(_ context.Context, ev map[string]any) error {
		gotUI = append(gotUI, ev)
		return nil
	})
	if err := rt.Callbacks.EmitUI(uiCtx, map[string]any{"kind": "toast", "msg": "hi"}); err != nil || len(gotUI) != 1 {
		t.Fatalf("expected UI event sink delivery, got count=%d err=%v", len(gotUI), err)
	}
	assertCoordinatorSignalWake(t, rt)
}

// assertCoordinatorSignalWake seeds a Durability run record and wakes a WaitForSignal waiter over HTTP.
func assertCoordinatorSignalWake(t *testing.T, rt *Runtime) {
	t.Helper()
	runID := "run-sig-1"
	if err := rt.Durability.SaveRunStatus(context.Background(), contract.RunStatusRecord{
		RunID: runID, SessionID: "s1", UserID: security.AnonymousUserID, Status: "in_progress",
	}); err != nil {
		t.Fatalf("Durability.SaveRunStatus failed: %v", err)
	}
	resCh := startSignalWaiter(rt, runID, "approve")
	req := httptest.NewRequest(http.MethodPost, "/responses/"+runID+"/signals/approve", bytes.NewBufferString(`{"payload":{"ok":true}}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	rt.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK && rec.Code != http.StatusAccepted {
		t.Fatalf("expected signal HTTP acceptance, got %d body=%s", rec.Code, rec.Body.String())
	}
	select {
	case got := <-resCh:
		if got.err != nil || got.payload["ok"] != true {
			t.Fatalf("unexpected signal result: payload=%+v err=%v", got.payload, got.err)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for RunCoordinator signal wake")
	}
}

type signalWaitResult struct {
	payload map[string]any
	err     error
}

// startSignalWaiter launches a WaitForSignal goroutine and waits until the coordinator registers it.
func startSignalWaiter(rt *Runtime, runID, name string) <-chan signalWaitResult {
	resCh := make(chan signalWaitResult, 1)
	go func() {
		p, err := rt.RunCoordinator.WaitForSignal(context.Background(), runID, name, 2*time.Second)
		resCh <- signalWaitResult{payload: p, err: err}
	}()
	deadline := time.Now().Add(time.Second)
	for !rt.RunCoordinator.HasSignalWaiter(runID, name) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	return resCh
}

// assertAssetLeaseLifecycleOnTurn confirms assetLeaseRunnable binds during active turns and releases afterward.
func assertAssetLeaseLifecycleOnTurn(t *testing.T, rt *Runtime) {
	t.Helper()
	rec, err := rt.Assets.Put(context.Background(), contract.AssetPutRequest{
		Filename: "doc.txt", MimeType: "text/plain", Data: []byte("hello"),
	})
	if err != nil {
		t.Fatalf("Assets.Put failed: %v", err)
	}
	var heldDuringTurn bool
	probe := wrapWithAssetLeases(rt, stubRunnableFunc(func(context.Context, contract.RunRequest) (contract.RunResult, error) {
		heldDuringTurn = rt.AssetHasLeases(rec.ID)
		return contract.RunResult{Status: contract.StatusDone}, nil
	}))
	_, err = probe.Run(context.Background(), contract.RunRequest{
		RunID: "lease-run",
		Input: map[string]any{"asset_id": rec.ID},
	}, nil)
	if err != nil {
		t.Fatalf("probe.Run failed: %v", err)
	}
	if !heldDuringTurn {
		t.Fatalf("expected asset lease to be held during active turn")
	}
	if rt.AssetHasLeases(rec.ID) {
		t.Fatalf("expected asset lease to be released after turn completion")
	}
}

// TestWave5BSkillLearningPersistenceOverlapAndSelector verifies durable JSON persistence, overlap tracking, and MaxCandidates=30.
func TestWave5BSkillLearningPersistenceOverlapAndSelector(t *testing.T) {
	dir := t.TempDir()
	minCount := 1
	maxSkills := 2
	doc := newExtensionTestDoc(nil)
	doc.Runtime.Learning = &agentir.LearningRuntimeSpec{
		SkillsEnabled:   true,
		Scope:           skills.ScopeAgent,
		MinPatternCount: &minCount,
	}
	agentSpec := doc.Agents["main"]
	agentSpec.SkillSelection = &agentir.SkillSelectionSpec{Mode: "decision", MaxSkills: &maxSkills}
	doc.Agents["main"] = agentSpec

	rt, err := Build(context.Background(), doc, dir, BuildOptions{
		SkillLearningStorageDir:         dir,
		SkillSelectionInstructions:      "rank carefully",
		SkillSelectionTimeout:           3 * time.Second,
		SkillSelectionFallbackToKeyword: true,
		DecisionProvider:                decisions.NewFixtureDecisionProvider(),
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()
	assertSkillSelectorAndPersistence(t, rt, dir)
	assertObservationTrackerOverlap(t)
}

// assertSkillSelectorAndPersistence verifies DecisionSkillSelector defaults and JSONFileLearningPersistence writes.
func assertSkillSelectorAndPersistence(t *testing.T, rt *Runtime, dir string) {
	t.Helper()
	ds, ok := rt.SkillSelector.(skills.DecisionSkillSelector)
	if !ok || ds.MaxCandidates != 30 || ds.Instructions != "rank carefully" || ds.Timeout != 3*time.Second || !ds.FallbackToKeyword {
		t.Fatalf("unexpected DecisionSkillSelector config: %+v (ok=%v)", ds, ok)
	}
	if _, err := rt.SkillReviewPropose(context.Background(), "", skills.SkillCandidate{
		Name: "persisted-skill", Tools: []string{"search"}, Instructions: "do x",
	}); err != nil {
		t.Fatalf("SkillReviewPropose failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "learning_skills.json")); err != nil {
		t.Fatalf("expected durable learning_skills.json on disk: %v", err)
	}
}

// assertObservationTrackerOverlap verifies overlapping tool calls and is_error flags are captured.
func assertObservationTrackerOverlap(t *testing.T) {
	t.Helper()
	tr := newObservationTracker()
	tr.record(contract.StreamEvent{Type: "tool.call", Data: map[string]any{"call_id": "c1", "name": "a"}})
	tr.record(contract.StreamEvent{Type: "tool.call", Data: map[string]any{"call_id": "c2", "name": "b"}})
	tr.record(contract.StreamEvent{Type: "tool.result", Data: map[string]any{"call_id": "c1", "is_error": true}})
	tools, toolErr, overlap := tr.snapshot()
	if len(tools) != 2 || !toolErr || !overlap {
		t.Fatalf("unexpected tracker snapshot: tools=%v toolErr=%v overlap=%v", tools, toolErr, overlap)
	}
}

// stubRunnableFunc adapts a function into contract.Runnable for turn wrapper tests.
type stubRunnableFunc func(context.Context, contract.RunRequest) (contract.RunResult, error)

// Run invokes the underlying test function.
func (f stubRunnableFunc) Run(ctx context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
	return f(ctx, req)
}

// Resume returns an unsupported error for single-turn test stubs.
func (f stubRunnableFunc) Resume(context.Context, contract.ResumeRequest, contract.EmitFunc) (contract.RunResult, error) {
	return contract.RunResult{}, errors.New("unsupported")
}

// startTwoStepToolLLMServer returns a scripted OpenAI-compatible SSE server that calls run_sbx once then completes.
func startTwoStepToolLLMServer(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		calls++
		step := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if step == 1 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc1\",\"type\":\"function\",\"function\":{\"name\":\"run_sbx\",\"arguments\":\"{}\"}}]}}]}\n\n")
		} else {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
}

// startOpenAPIStubServer serves a single JSON list endpoint for FromOpenAPI runtime tests.
func startOpenAPIStubServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pets" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `["fido"]`)
			return
		}
		http.NotFound(w, r)
	}))
}

// startCapabilityMCPServer serves minimal streamable-HTTP MCP initialize, tools, resources, and prompts endpoints.
func startCapabilityMCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		result := capabilityRPCResult(req.Method)
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
}

// capabilityRPCResult returns the static JSON-RPC result payload for capability test methods.
func capabilityRPCResult(method string) map[string]any {
	switch method {
	case "initialize":
		return map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}}
	case "tools/list":
		return map[string]any{"tools": []any{}}
	case "resources/list":
		return map[string]any{"resources": []any{map[string]any{"uri": "docs://a", "name": "a"}}}
	case "prompts/list":
		return map[string]any{"prompts": []any{map[string]any{"name": "welcome", "description": "greet"}}}
	default:
		return map[string]any{}
	}
}

// keysOfToolBindings returns binding names for readable test diagnostics.
func keysOfToolBindings(m map[string]loop.ToolBinding) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestMemorySearchAfterRestartKeepsOlderEntries verifies units see entries from before and after a restart.
func TestMemorySearchAfterRestartKeepsOlderEntries(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	doc := newExtensionTestDoc(nil)
	path := filepath.Join(dir, "memory.db")
	doc.Runtime.Storage.Memory = &agentir.StorageBackendSpec{Kind: "sqlite", Path: &path}
	for _, key := range []string{"before", "after"} {
		rt, err := Build(ctx, doc, dir, BuildOptions{})
		if err != nil {
			t.Fatalf("Build failed: %v", err)
		}
		cb := rt.Callbacks.(*wiredCallbacks)
		if err := cb.MemoryStore(ctx, "user-1", key, "value"); err != nil {
			t.Fatal(err)
		}
		hits, err := cb.MemorySearch(ctx, "user-1", "", 10)
		if err != nil || hits["before"] != "value" || (key == "after" && hits["after"] != "value") {
			t.Fatalf("after saving %q: hits=%v err=%v", key, hits, err)
		}
		_ = rt.Close()
	}
}
