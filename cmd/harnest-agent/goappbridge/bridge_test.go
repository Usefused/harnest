// Unit tests for Go App metadata persistence, wirePrincipal credential propagation, and loopback HTTP bridge proxies.
package goappbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestMetadataRoundTripAndAbsentLoad verifies WriteMetadata and LoadMetadata round-trip capabilities and return ok=false when absent.
func TestMetadataRoundTripAndAbsentLoad(t *testing.T) {
	emptyDir := t.TempDir()
	meta, ok, err := LoadMetadata(emptyDir)
	// Confirm non-Go-app bundles return ok=false without errors.
	if err != nil || ok || meta != nil {
		t.Fatalf("expected absent LoadMetadata=(nil,false,nil), got (%v,%v,%v)", meta, ok, err)
	}

	outDir := t.TempDir()
	want := Metadata{
		Capabilities: Capabilities{
			Phases:             []string{contract.PhaseBeforeInvoke},
			CredentialProvider: true,
			CustomStores:       []string{"audit"},
		},
	}
	// Persist metadata and confirm default binary path is populated automatically.
	if err := WriteMetadata(outDir, want); err != nil {
		t.Fatalf("WriteMetadata failed: %v", err)
	}
	got, ok, err := LoadMetadata(outDir)
	// Require persisted metadata to reload with canonical binary path and capabilities.
	if err != nil || !ok || got.Binary != DefaultBinaryRelPath() || !got.Capabilities.CredentialProvider {
		t.Fatalf("unexpected reloaded metadata: ok=%v err=%v got=%+v", ok, err, got)
	}
}

// TestBridgeProxiesPropagateCredentialsAndStores verifies loopback proxies forward Principal.Credentials, stores, skills, and sandboxes.
func TestBridgeProxiesPropagateCredentialsAndStores(t *testing.T) {
	const token = "bridge-secret-token"
	srv := newMockAppBridgeServer(t, token)
	defer srv.Close()

	bridge := &Bridge{
		baseURL:      srv.URL,
		token:        token,
		httpClient:   srv.Client(),
		streamClient: srv.Client(),
	}
	var opts goruntime.BuildOptions
	doc := &agentir.Document{
		Tools: map[string]agentir.ToolSpec{
			"calc": {Name: "calc", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
		},
	}
	caps := Capabilities{
		Phases:             []string{contract.PhaseBeforeInvoke},
		CredentialProvider: true,
		CustomStores:       []string{"kv"},
		SkillSources:       []string{"remote"},
		SandboxProviders:   []string{"firecracker"},
		TelemetryExporter:  true,
	}
	bridge.populateBuildOptions(doc, caps, &opts)
	verifyWiredBridgeProxies(t, opts)
}

// newMockAppBridgeServer creates a loopback HTTP test server validating Bearer tokens and answering bridge RPC routes.
func newMockAppBridgeServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reject unauthenticated bridge requests to confirm Bearer token enforcement.
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		routeMockBridgePath(w, r.URL.Path, body)
	}))
}

// routeMockBridgePath writes deterministic mock responses for each exercised bridge RPC path.
func routeMockBridgePath(w http.ResponseWriter, path string, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	// Dispatch mock responses by loopback bridge endpoint.
	switch path {
	case "/credential/resolve":
		principal, _ := body["principal"].(map[string]any)
		creds, _ := principal["credentials"].(map[string]any)
		_ = json.NewEncoder(w).Encode(map[string]any{"credential": creds["oauth"]})
	case "/tool/execute":
		_ = json.NewEncoder(w).Encode(contract.ToolCallResult{Output: map[string]any{"sum": 7}})
	case "/store/custom":
		_ = json.NewEncoder(w).Encode(map[string]any{"result": "stored"})
	case "/skill/list":
		_ = json.NewEncoder(w).Encode(contract.SkillPage{Items: []contract.SkillDescriptor{{ID: "s1"}}})
	case "/sandbox/run":
		_ = json.NewEncoder(w).Encode(contract.SandboxRunResult{Stdout: "sandbox-ok"})
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}
}

// verifyWiredBridgeProxies exercises CredentialProvider, NativeGoTools, CustomStores, SkillSources, Sandboxes, and SpanExporters.
func verifyWiredBridgeProxies(t *testing.T, opts goruntime.BuildOptions) {
	t.Helper()
	ctx := context.Background()
	p := contract.Principal{UserID: "u1", Credentials: map[string]string{"oauth": "ephemeral-tok"}}

	cred, err := opts.CredentialProvider.ResolveCredential(ctx, "aud", []string{"read"}, p)
	// Confirm ephemeral Principal.Credentials survived JSON serialization across the loopback bridge.
	if err != nil || cred != "ephemeral-tok" {
		t.Fatalf("ResolveCredential got (%q, %v), want ephemeral-tok", cred, err)
	}
	toolRes, err := opts.NativeGoTools["calc"].Execute(ctx, contract.ToolCallRequest{Name: "calc", Principal: p})
	// Confirm NativeGoTools proxy decoded ToolCallResult cleanly.
	if err != nil || toolRes.IsErr {
		t.Fatalf("NativeGoTools[calc] failed: res=%+v err=%v", toolRes, err)
	}
	verifyStoreSkillSandboxAndTelemetryProxies(t, ctx, opts)
}

// verifyStoreSkillSandboxAndTelemetryProxies exercises custom store, skill source, sandbox, and telemetry proxies on opts.
func verifyStoreSkillSandboxAndTelemetryProxies(t *testing.T, ctx context.Context, opts goruntime.BuildOptions) {
	t.Helper()
	storeVal, err := opts.CustomStores["kv"].Call(ctx, "get", map[string]any{"k": "1"})
	// Confirm CustomStores proxy returned decoded result.
	if err != nil || storeVal != "stored" {
		t.Fatalf("CustomStores[kv] got (%v, %v)", storeVal, err)
	}
	page, err := opts.SkillSources["remote"].ListSkills(ctx, "", "", 10)
	// Confirm SkillSources proxy returned paginated items.
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("SkillSources[remote] got (%+v, %v)", page, err)
	}
	sbRes, err := opts.SandboxProviders["firecracker"].Run(ctx, contract.SandboxRunRequest{Code: "echo"})
	// Confirm SandboxProviders proxy returned stdout.
	if err != nil || sbRes.Stdout != "sandbox-ok" {
		t.Fatalf("SandboxProviders[firecracker] got (%+v, %v)", sbRes, err)
	}
	// Confirm SpanExporters proxy exports non-empty span batches without error.
	if err := opts.SpanExporters[0].ExportSpans(ctx, []contract.ExportedSpan{{Name: "turn"}}); err != nil {
		t.Fatalf("SpanExporters[0] failed: %v", err)
	}
}

type bridgeReverseCallbacks struct {
	contract.UnimplementedCallbacks
}

// CallTool echoes the requested tool name for reverse callback bridge assertions.
func (bridgeReverseCallbacks) CallTool(_ context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: map[string]any{"called": req.Name, "user": req.Principal.UserID}}, nil
}

// RequestApproval approves reverse callback requests in bridge tests.
func (bridgeReverseCallbacks) RequestApproval(context.Context, contract.ApprovalRequest) (contract.ApprovalDecision, error) {
	return contract.ApprovalDecision{Approved: true}, nil
}

// RequestClientTool returns an empty client-tool result in bridge tests.
func (bridgeReverseCallbacks) RequestClientTool(context.Context, contract.ClientToolRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{}, nil
}

// GetState returns a deterministic session state map for reverse callback bridge assertions.
func (bridgeReverseCallbacks) GetState(_ context.Context, sess string) (map[string]any, error) {
	return map[string]any{"session": sess}, nil
}

// GetJournal returns not-found for journal queries in bridge tests.
func (bridgeReverseCallbacks) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}

// PutJournal succeeds for journal writes in bridge tests.
func (bridgeReverseCallbacks) PutJournal(context.Context, string, string, any) error { return nil }

// TestReverseCallbackHandlerDispatchesHostOps verifies reverseCallbackHandler enforces Bearer auth and routes extended ops via hostops.
func TestReverseCallbackHandlerDispatchesHostOps(t *testing.T) {
	b := &Bridge{callbacks: func() contract.HarnessCallbacks { return bridgeReverseCallbacks{} }}
	h := b.reverseCallbackHandler("cb-tok")
	b.activeCalls.Store("first", activeCallback{context.Background(), contract.ToolCallRequest{SessionID: "s1", Principal: contract.Principal{UserID: "u1"}}})

	unauthReq := httptest.NewRequest(http.MethodPost, "/callback", bytes.NewBufferString(`{"op":"state.get"}`))
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	// Reject missing or wrong Bearer tokens with HTTP 401.
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing callback token, got %d", unauthRec.Code)
	}

	okBody := `{"op":"state.get","session_id":"spoof","principal":{"user_id":"u1"}}`
	okReq := httptest.NewRequest(http.MethodPost, "/callback?id=first", bytes.NewBufferString(okBody))
	okReq.Header.Set("Authorization", "Bearer cb-tok")
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	var okReply map[string]any
	_ = json.Unmarshal(okRec.Body.Bytes(), &okReply)
	// Confirm extended state.get reverse callback succeeds via hostops delegation.
	if okRec.Code != http.StatusOK || okReply["ok"].(map[string]any)["session"] != "s1" {
		t.Fatalf("unexpected state.get callback reply: code=%d body=%s", okRec.Code, okRec.Body.String())
	}

	crossBody := `{"op":"state.get","session_id":"s1","args":{"session_id":"s2"}}`
	crossReq := httptest.NewRequest(http.MethodPost, "/callback?id=first", bytes.NewBufferString(crossBody))
	crossReq.Header.Set("Authorization", "Bearer cb-tok")
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	var crossReply map[string]any
	_ = json.Unmarshal(crossRec.Body.Bytes(), &crossReply)
	errMap, _ := crossReply["error"].(map[string]any)
	// Confirm cross-session access preserves hostops' canonical "forbidden" error kind.
	if errMap["kind"] != "forbidden" {
		t.Fatalf("expected forbidden cross-session kind, got %#v", crossReply)
	}
}

// TestSDKParityLocalCallbacks keeps standalone Go tools on their own handlers without a host.
func TestSDKParityLocalCallbacks(t *testing.T) {
	bridge := &Bridge{}
	url, token, release := bridge.bindCallback(t.Context(), contract.ToolCallRequest{})
	defer release()
	// A query string with no origin still appears to be a callback URL to the SDK.
	if url != "" || token != "" {
		t.Error("bridge advertised an unavailable callback")
	}
}
