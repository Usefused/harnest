// Package goruntime tests end-to-end wiring for all lifecycle hook phases and pluggable BuildOptions provider factories.
package goruntime

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/durability"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/store"
)

// trackedResource records Start and Close events in a shared slice to verify deterministic LIFO teardown.
type trackedResource struct {
	name     string
	fail     bool
	mu       *sync.Mutex
	timeline *[]string
}

// Start records resource startup and optionally fails to test partial-build rollback.
func (tr *trackedResource) Start(_ context.Context) error {
	// Simulate startup failure before marking this resource as started.
	if tr.fail {
		return fmt.Errorf("resource %s failed to start", tr.name)
	}
	tr.mu.Lock()
	*tr.timeline = append(*tr.timeline, "start:"+tr.name)
	tr.mu.Unlock()
	return nil
}

// Close records resource teardown in the shared timeline.
func (tr *trackedResource) Close(_ context.Context) error {
	tr.mu.Lock()
	*tr.timeline = append(*tr.timeline, "close:"+tr.name)
	tr.mu.Unlock()
	return nil
}

// TestManagedResourceOrderingAndRollback verifies forward Start ordering, reverse Close ordering, and partial-start rollback.
func TestManagedResourceOrderingAndRollback(t *testing.T) {
	var mu sync.Mutex
	var events []string
	doc := minimalProviderTestDoc("http://127.0.0.1:9", "")
	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{
		NativeGoTools: map[string]contract.ToolExecutor{"probe": noopProviderTool{}},
		Resources: []contract.ManagedResource{
			&trackedResource{name: "r1", mu: &mu, timeline: &events},
			&trackedResource{name: "r2", mu: &mu, timeline: &events},
		},
	})
	if err != nil {
		t.Fatalf("Build with ManagedResources: %v", err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	want := "start:r1,start:r2,close:r2,close:r1"
	if got := strings.Join(events, ","); got != want {
		t.Fatalf("unexpected ManagedResource lifecycle order: got %q, want %q", got, want)
	}

	// Verify already-started resources close in reverse order when a later resource fails Start.
	var rollbackEvents []string
	_, err = Build(context.Background(), doc, t.TempDir(), BuildOptions{
		NativeGoTools: map[string]contract.ToolExecutor{"probe": noopProviderTool{}},
		Resources: []contract.ManagedResource{
			&trackedResource{name: "a", mu: &mu, timeline: &rollbackEvents},
			&trackedResource{name: "b", mu: &mu, timeline: &rollbackEvents},
			&trackedResource{name: "c", fail: true, mu: &mu, timeline: &rollbackEvents},
		},
	})
	if err == nil {
		t.Fatalf("expected Build error when ManagedResource Start fails")
	}
	wantRollback := "start:a,start:b,close:b,close:a"
	if got := strings.Join(rollbackEvents, ","); got != wantRollback {
		t.Fatalf("unexpected partial-start rollback order: got %q, want %q", got, wantRollback)
	}
}

// noopProviderTool satisfies contract.ToolExecutor for lightweight assembly tests.
type noopProviderTool struct{}

// Execute returns a static ok result.
func (noopProviderTool) Execute(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "ok"}, nil
}

// minimalProviderTestDoc builds a valid IR Document with optional MCP server URL and online eval/feedback flags.
func minimalProviderTestDoc(llmURL, mcpURL string) *agentir.Document {
	apiKeyEnv := "PROVIDER_TEST_UNUSED_KEY"
	secretEnv := "PROVIDER_TEST_DECLARED_SECRET"
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "fused-provider-agent"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models: map[string]agentir.ModelSpec{
			"gateway": {
				Provider:  "openai_compatible",
				Model:     "gateway-gpt",
				BaseURL:   &llmURL,
				APIKeyEnv: &apiKeyEnv,
				APIStyle:  llm.APIStyleChatCompletions,
			},
		},
		Tools: map[string]agentir.ToolSpec{
			"probe": {
				Name:    "probe",
				Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"},
			},
		},
		Agents: map[string]agentir.AgentSpec{
			"main": {
				Name:  "main",
				Model: "gateway",
				Tools: []string{"probe"},
				// Explicitly grant fast_py because per-agent sandbox grants are enforced even when skill learning is off.
				Sandboxes: []string{"fast_py"},
			},
		},
		Runtime: agentir.RuntimeSpec{
			Python:    agentir.PythonRuntimeSpec{Packaging: "none"},
			Server:    agentir.ServerRuntimeSpec{Feedback: true, OnlineEval: true},
			Telemetry: agentir.TelemetryRuntimeSpec{Enabled: true},
			Secrets: []agentir.SecretBindingSpec{
				{EnvironmentVariable: secretEnv, SecretRef: secretEnv},
			},
		},
	}
	// Attach HTTP MCP server declaration when an upstream test MCP URL is provided.
	if mcpURL != "" {
		doc.MCPServers = map[string]agentir.MCPServerSpec{
			"ext_mcp": {Transport: "streamable_http", URL: &mcpURL},
		}
		mainSpec := doc.Agents["main"]
		mainSpec.MCP = []string{"ext_mcp"}
		doc.Agents["main"] = mainSpec
	}
	return doc
}

// fullSuiteHooks records every invoked phase and drives all 27 lifecycle hook behaviors in providers_test.go.
type fullSuiteHooks struct {
	mu          sync.Mutex
	seenPhases  map[string]int
	lastBeforeM contract.HookRequest
}

// record increments the invocation counter for phase under lock.
func (h *fullSuiteHooks) record(phase string) {
	h.mu.Lock()
	if h.seenPhases == nil {
		h.seenPhases = make(map[string]int)
	}
	h.seenPhases[phase]++
	h.mu.Unlock()
}

// hasPhase reports whether phase was observed at least once.
func (h *fullSuiteHooks) hasPhase(phase string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seenPhases[phase] > 0
}

// RunPhase dispatches test behavior across HTTP, auth, session, model, tool, MCP, feedback, and online_eval phases.
func (h *fullSuiteHooks) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	h.record(req.Phase)
	// Route HTTP, authentication, and session policy phases to dedicated helpers to keep complexity low.
	switch req.Phase {
	case contract.PhaseFeedbackConfigure:
		ttl := 1800.0
		return contract.HookResponse{TTLSeconds: &ttl}, nil
	case contract.PhaseHTTPScope:
		return contract.HookResponse{Headers: map[string]string{"X-HTTP-Scope": "active"}}, nil
	case contract.PhaseBeforeHTTP, contract.PhaseAfterHTTP:
		return h.handleHTTPPhase(req), nil
	case contract.PhaseAuthenticate, contract.PhaseHTTPAgentPrincipal:
		return h.handleAuthPhase(req), nil
	case contract.PhaseBeforeCreateSession, contract.PhaseBeforeListSessions:
		return h.handleSessionPhase(req), nil
	default:
		return h.handleExecutionAndReviewPhase(req), nil
	}
}

// handleHTTPPhase implements before_http early rejection/headers and after_http header enrichment.
func (h *fullSuiteHooks) handleHTTPPhase(req contract.HookRequest) contract.HookResponse {
	// Reject /blocked-by-hook requests early in before_http with 403.
	if req.Phase == contract.PhaseBeforeHTTP {
		if req.Path == "/blocked-by-hook" {
			return contract.HookResponse{StatusCode: http.StatusForbidden, Error: "blocked by before_http"}
		}
		return contract.HookResponse{Headers: map[string]string{"X-Before-HTTP": "1"}}
	}
	return contract.HookResponse{Headers: map[string]string{"X-After-HTTP": fmt.Sprint(req.Payload["status_code"])}}
}

// handleAuthPhase implements PhaseAuthenticate ephemeral credential injection and PhaseHTTPAgentPrincipal claim refinement.
func (h *fullSuiteHooks) handleAuthPhase(req contract.HookRequest) contract.HookResponse {
	// Require X-Auth-Token header during PhaseAuthenticate and mint ephemeral Principal.Credentials.
	if req.Phase == contract.PhaseAuthenticate {
		tok := req.Headers["X-Auth-Token"]
		if tok != "valid-token" {
			return contract.HookResponse{StatusCode: http.StatusUnauthorized, Error: "invalid token"}
		}
		return contract.HookResponse{
			Principal: &contract.HookPrincipal{
				UserID: "alice",
				Claims: map[string]any{"role": "engineer"},
				Credentials: map[string]string{
					"ephem_seed":   "seed-xyz",
					"direct_ephem": "direct-val",
				},
			},
		}
	}
	// Refine principal claims in PhaseHTTPAgentPrincipal to grant online evaluation and feedback review rights.
	return contract.HookResponse{
		Principal: &contract.HookPrincipal{
			Claims: map[string]any{
				"harnest:evals:review":    true,
				"harnest:feedback:review": true,
			},
		},
	}
}

// handleSessionPhase implements before_create_session policy assignment and before_list_sessions hidden toggle.
func (h *fullSuiteHooks) handleSessionPhase(req contract.HookRequest) contract.HookResponse {
	// Populate ServerState, Hidden, TTLSeconds, and trusted StateDelta on new sessions.
	if req.Phase == contract.PhaseBeforeCreateSession {
		hidden := req.Metadata["make_hidden"] == true
		ttl := 120.0
		return contract.HookResponse{
			ServerState: map[string]any{"internal_surface": "mtls-gateway"},
			Hidden:      &hidden,
			TTLSeconds:  &ttl,
			StateDelta:  map[string]any{"_verified_surface": "trusted-server"},
		}
	}
	inc := req.Headers["X-Include-Hidden"] == "true"
	return contract.HookResponse{IncludeHidden: &inc}
}

// handleExecutionAndReviewPhase handles model, MCP, feedback, and online_eval hook phases.
func (h *fullSuiteHooks) handleExecutionAndReviewPhase(req contract.HookRequest) contract.HookResponse {
	switch req.Phase {
	case contract.PhaseBeforeModel:
		return h.handleBeforeModelPhase(req)
	case contract.PhaseBeforeMCP:
		return contract.HookResponse{Payload: map[string]any{"input": map[string]any{"q": "hook-mutated"}}}
	case contract.PhaseAfterMCP:
		return contract.HookResponse{Payload: map[string]any{"output": "mcp-hook-transformed"}}
	case contract.PhaseFeedbackBefore:
		// Reject feedback comments containing "reject-me" to exercise PhaseFeedbackOnError.
		if req.Payload["comment"] == "reject-me" {
			return contract.HookResponse{StatusCode: http.StatusBadRequest, Error: "comment rejected by hook"}
		}
		return contract.HookResponse{}
	case contract.PhaseOnlineEval:
		return contract.HookResponse{Scores: map[string]any{"helpfulness": 0.98}}
	default:
		return contract.HookResponse{}
	}
}

// handleBeforeModelPhase captures HookRequest context and supports ShortCircuitText when input metadata requests it.
func (h *fullSuiteHooks) handleBeforeModelPhase(req contract.HookRequest) contract.HookResponse {
	h.mu.Lock()
	h.lastBeforeM = req
	h.mu.Unlock()
	// Allow deterministic short-circuit completion without dialing the LLM when requested via metadata.
	if req.Metadata["short_circuit"] == true {
		txt := "short-circuit-via-hook"
		return contract.HookResponse{ShortCircuitText: &txt}
	}
	return contract.HookResponse{
		SystemDirectives: []string{"GATEWAY_DIRECTIVE: verified"},
	}
}

// e2eModelLifecycle implements llm.ModelLifecycle with mTLS client transport and Close tracking.
type e2eModelLifecycle struct {
	hc      *http.Client
	mu      sync.Mutex
	closed  bool
	onError int
}

// CreateTransport supplies the mTLS-configured HTTP client.
func (l *e2eModelLifecycle) CreateTransport(_ context.Context, _ llm.ModelConfig) (*http.Client, error) {
	return l.hc, nil
}

// BeforeRequest strips Authorization and injects a custom gateway header.
func (l *e2eModelLifecycle) BeforeRequest(_ context.Context, req *http.Request, body map[string]any, _ llm.ModelConfig) (map[string]any, error) {
	req.Header.Del("Authorization")
	req.Header.Set("X-Gateway-MTLS", "enabled")
	return body, nil
}

// AfterResponse returns the completed stream result unchanged.
func (l *e2eModelLifecycle) AfterResponse(_ context.Context, res llm.StreamResult, _ llm.ModelConfig) (llm.StreamResult, error) {
	return res, nil
}

// OnError counts upstream model failures.
func (l *e2eModelLifecycle) OnError(_ context.Context, _ error, _ llm.ModelConfig) {
	l.mu.Lock()
	l.onError++
	l.mu.Unlock()
}

// Close records that Runtime.Close tore down the ModelLifecycle.
func (l *e2eModelLifecycle) Close(_ context.Context, _ llm.ModelConfig) error {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	return nil
}

// e2eCredentialProvider exchanges ephemeral auth-hook credentials for scoped audience tokens.
type e2eCredentialProvider struct{}

// ResolveCredential validates audience, scopes, and Principal.Credentials before minting a scoped token.
func (e2eCredentialProvider) ResolveCredential(_ context.Context, audience string, scopes []string, p contract.Principal) (string, error) {
	// Mint a scoped token only for the github audience when the auth hook supplied ephem_seed.
	if audience == "github" && p.Credentials["ephem_seed"] == "seed-xyz" {
		return "ghs_" + strings.Join(scopes, "+"), nil
	}
	return "", errors.New("unhandled audience")
}

// e2eCustomStore implements contract.CustomStore for host callback verification.
type e2eCustomStore struct{}

// Call returns a deterministic ticket record for lookup calls.
func (e2eCustomStore) Call(_ context.Context, method string, args map[string]any) (any, error) {
	return fmt.Sprintf("%s:%v", method, args["id"]), nil
}

// e2eSandboxExecutor implements contract.SandboxExecutor for SandboxProviders verification.
type e2eSandboxExecutor struct{}

// Run returns a synthetic stdout payload confirming profile routing.
func (e2eSandboxExecutor) Run(_ context.Context, req contract.SandboxRunRequest) (contract.SandboxRunResult, error) {
	return contract.SandboxRunResult{Status: "ok", ExitCode: 0, Stdout: "sandbox:" + req.Name}, nil
}

// e2eSkillSource implements contract.SkillSource for runtime SkillSources verification.
type e2eSkillSource struct{}

// ListSkills returns one dynamic skill descriptor with a supporting resource.
func (e2eSkillSource) ListSkills(context.Context, string, string, int) (contract.SkillPage, error) {
	return contract.SkillPage{
		Items: []contract.SkillDescriptor{{
			ID: "playbook", Name: "Playbook", Description: "Ops playbook", Resources: []string{"guide.md"},
		}},
	}, nil
}

// LoadSkill returns the playbook markdown content.
func (e2eSkillSource) LoadSkill(_ context.Context, id, _ string) (contract.SkillDocument, error) {
	if id != "playbook" {
		return contract.SkillDocument{}, fmt.Errorf("missing %q", id)
	}
	return contract.SkillDocument{Descriptor: contract.SkillDescriptor{ID: "playbook"}, Content: "Playbook body"}, nil
}

// LoadSkillResource returns the supporting guide.md resource.
func (e2eSkillSource) LoadSkillResource(_ context.Context, id, path, _ string) (contract.SkillResource, error) {
	if id != "playbook" || path != "guide.md" {
		return contract.SkillResource{}, fmt.Errorf("missing %s/%s", id, path)
	}
	return contract.SkillResource{SkillID: "playbook", Path: "guide.md", Content: "Guide step 1"}, nil
}

// e2eSpanExporter captures exported spans and shutdown status.
type e2eSpanExporter struct {
	mu       sync.Mutex
	spans    []contract.ExportedSpan
	shutdown bool
}

// ExportSpans appends completed spans under lock.
func (e *e2eSpanExporter) ExportSpans(_ context.Context, spans []contract.ExportedSpan) error {
	e.mu.Lock()
	e.spans = append(e.spans, spans...)
	e.mu.Unlock()
	return nil
}

// Shutdown records exporter shutdown on Runtime.Close().
func (e *e2eSpanExporter) Shutdown(_ context.Context) error {
	e.mu.Lock()
	e.shutdown = true
	e.mu.Unlock()
	return nil
}

// e2eCodec wraps JSONCodec while counting Encode/Decode invocations to verify DurabilityCodec wiring.
type e2eCodec struct {
	mu      sync.Mutex
	encodes int
}

// Encode increments encodes and marshals v as JSON.
func (c *e2eCodec) Encode(v any) ([]byte, error) {
	c.mu.Lock()
	c.encodes++
	c.mu.Unlock()
	return json.Marshal(v)
}

// Decode unmarshals JSON bytes into target.
func (c *e2eCodec) Decode(data []byte, target any) error {
	return json.Unmarshal(data, target)
}

// TestAllProviderFactoriesAndLifecycleHooksE2E exercises all 27 hook phases and all 14+ provider factories end-to-end.
func TestAllProviderFactoriesAndLifecycleHooksE2E(t *testing.T) {
	t.Setenv("PROVIDER_TEST_DECLARED_SECRET", "env-secret-77")
	llmSrv, mTLSClient, failNextLLM := startScriptedMTLSLLMServer(t)
	defer llmSrv.Close()
	mcpSrv, failNextMCP := startScriptedMCPServer(t)
	defer mcpSrv.Close()

	hooks := &fullSuiteHooks{}
	modelLC := &e2eModelLifecycle{hc: mTLSClient}
	spanExp := &e2eSpanExporter{}
	codec := &e2eCodec{}
	customSessStore := store.NewMemoryStore()
	customAssetStore := assets.NewMemoryAssetStore(assets.Config{})
	customMemStore := store.NewMemoryKVStore()
	customDurStore := durability.NewMemoryStore(codec)

	var rtRef *Runtime
	probeTool := buildProbeNativeTool(&rtRef)
	doc := minimalProviderTestDoc(llmSrv.URL, mcpSrv.URL)
	rt, err := BuildFull(context.Background(), doc, t.TempDir(), BuildOptions{
		NativeGoTools:      map[string]contract.ToolExecutor{"probe": probeTool},
		GlobalHooks:        hooks,
		ModelLifecycles:    map[string]llm.ModelLifecycle{"*": modelLC},
		SessionStore:       customSessStore,
		ProtectedStateKeys: []string{"_verified_surface"},
		AssetStore:         customAssetStore,
		MemoryStore:        customMemStore,
		DurabilityStore:    customDurStore,
		DurabilityCodec:    codec,
		EvalStore:          evals.NewMemoryStore(),
		CustomStores:       map[string]contract.CustomStore{"tickets": e2eCustomStore{}},
		CredentialProvider: e2eCredentialProvider{},
		SkillSources:       map[string]contract.SkillSource{"ops": e2eSkillSource{}},
		OutputPolicy:       &contract.OutputPolicy{Thinking: false},
		FeedbackConfig:     &contract.FeedbackConfig{Enabled: true, Form: map[string]any{"prompt": "Custom Fused Prompt", "maxCommentLength": 2000}},
		SpanExporters:      []contract.SpanExporter{spanExp},
		SandboxProviders:   map[string]contract.SandboxExecutor{"fast_py": e2eSandboxExecutor{}},
	})
	if err != nil {
		t.Fatalf("BuildFull failed: %v", err)
	}
	rtRef = rt.Runtime
	ts := httptest.NewServer(rt.Handler)

	verifyHTTPAuthAndSessionPolicies(t, ts.Client(), ts.URL)
	respID := verifyFullAgentTurnAndOnlineEval(t, ts.Client(), ts.URL, hooks)
	verifyFeedbackLifecycleHooks(t, ts.Client(), ts.URL, respID)
	verifyErrorLifecyclePhases(t, ts.Client(), ts.URL, failNextLLM, failNextMCP)

	ts.Close()
	if err := rt.Close(); err != nil {
		t.Fatalf("WiredRuntime.Close: %v", err)
	}
	assertAllLifecyclePhasesAndShutdown(t, hooks, modelLC, spanExp, rt.Runtime, customSessStore, customAssetStore, customMemStore, customDurStore)
}

// buildProbeNativeTool creates a native Go tool exercising CredentialProvider, Principal.Credentials, Secrets, CustomStore, and SandboxProviders.
func buildProbeNativeTool(rtRef **Runtime) contract.ToolExecutor {
	return toolExecFunc(func(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
		// Trigger a tool error when requested so PhaseOnToolError is exercised deterministically.
		if call.Input["fail"] == true {
			return contract.ToolCallResult{IsErr: true, Error: "probe forced error"}, nil
		}
		cb := (*rtRef).Callbacks
		scopedTok, err := cb.GetCredential(ctx, "github|repo:read,issues:write", call.Principal)
		if err != nil {
			return contract.ToolCallResult{}, err
		}
		directTok, err := cb.GetCredential(ctx, "direct_ephem", call.Principal)
		if err != nil {
			return contract.ToolCallResult{}, err
		}
		envTok, err := cb.GetCredential(ctx, "PROVIDER_TEST_DECLARED_SECRET", call.Principal)
		if err != nil {
			return contract.ToolCallResult{}, err
		}
		ticket, err := cb.CallCustomStore(ctx, "tickets", "fetch", map[string]any{"id": "42"})
		if err != nil {
			return contract.ToolCallResult{}, err
		}
		sbx, err := cb.RunSandbox(ctx, contract.SandboxRunRequest{Name: "fast_py", Code: "print(1)"})
		if err != nil {
			return contract.ToolCallResult{}, err
		}
		return contract.ToolCallResult{
			Output: fmt.Sprintf("%s|%s|%s|%v|%s", scopedTok, directTok, envTok, ticket, sbx.Stdout),
		}, nil
	})
}

// toolExecFunc adapts a Go function into contract.ToolExecutor.
type toolExecFunc func(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error)

// Execute invokes the underlying function.
func (f toolExecFunc) Execute(ctx context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return f(ctx, req)
}

// verifyHTTPAuthAndSessionPolicies tests HTTP hooks, 401 auth rejection, ProtectedStateKeys, Hidden sessions, and ServerState privacy.
func verifyHTTPAuthAndSessionPolicies(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	// Unauthenticated requests to protected routes must return 401 before HTTP hooks run.
	unauthBlocked := doProviderReq(t, hc, http.MethodGet, baseURL+"/blocked-by-hook", nil, nil)
	if unauthBlocked.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 before auth on /blocked-by-hook, got status=%d", unauthBlocked.StatusCode)
	}
	_ = unauthBlocked.Body.Close()

	// Authenticated requests reach before_http and receive the hook's 403 rejection.
	authHdr := map[string]string{"X-Auth-Token": "valid-token"}
	blockedResp := doProviderReq(t, hc, http.MethodGet, baseURL+"/blocked-by-hook", authHdr, nil)
	if blockedResp.StatusCode != http.StatusForbidden || blockedResp.Header.Get("X-HTTP-Scope") != "active" {
		t.Fatalf("expected 403 from before_http, got status=%d", blockedResp.StatusCode)
	}
	_ = blockedResp.Body.Close()

	unauth := doProviderReq(t, hc, http.MethodGet, baseURL+"/sessions", nil, nil)
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 from authenticate hook, got %d", unauth.StatusCode)
	}
	_ = unauth.Body.Close()

	verifySessionProtectedStateAndVisibility(t, hc, baseURL)
}

// verifySessionProtectedStateAndVisibility verifies ProtectedStateKeys stripping, ServerState privacy, and IncludeHidden listing.
func verifySessionProtectedStateAndVisibility(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	authHdr := map[string]string{"X-Auth-Token": "valid-token"}
	created := decodeProviderJSON(t, doProviderReq(t, hc, http.MethodPost, baseURL+"/sessions", authHdr, map[string]any{
		"id":       "sess_hidden",
		"state":    map[string]any{"_verified_surface": "client-forged", "theme": "dark"},
		"metadata": map[string]any{"make_hidden": true},
	}), http.StatusCreated)
	stMap := created["state"].(map[string]any)
	if stMap["_verified_surface"] != "trusted-server" || created["serverState"] != nil || created["server_state"] != nil {
		t.Fatalf("unexpected created session payload: %+v", created)
	}

	patched := decodeProviderJSON(t, doProviderReq(t, hc, http.MethodPatch, baseURL+"/sessions/sess_hidden", authHdr, map[string]any{
		"stateDelta": map[string]any{"_verified_surface": "tampered", "lang": "go"},
	}), http.StatusOK)
	if patched["state"].(map[string]any)["_verified_surface"] != "trusted-server" {
		t.Fatalf("ProtectedStateKeys failed to block PATCH overwrite: %+v", patched)
	}

	defaultList := decodeProviderJSON(t, doProviderReq(t, hc, http.MethodGet, baseURL+"/sessions", authHdr, nil), http.StatusOK)
	incHdr := map[string]string{"X-Auth-Token": "valid-token", "X-Include-Hidden": "true"}
	incList := decodeProviderJSON(t, doProviderReq(t, hc, http.MethodGet, baseURL+"/sessions", incHdr, nil), http.StatusOK)
	if len(defaultList["sessions"].([]any)) != 0 || len(incList["sessions"].([]any)) != 1 {
		t.Fatalf("unexpected hidden session listing: default=%+v inc=%+v", defaultList, incList)
	}
}

// verifyFullAgentTurnAndOnlineEval runs an end-to-end turn calling probe, MCP, and SkillSource tools, then verifies online_eval scores.
func verifyFullAgentTurnAndOnlineEval(t *testing.T, hc *http.Client, baseURL string, hooks *fullSuiteHooks) string {
	t.Helper()
	authHdr := map[string]string{"X-Auth-Token": "valid-token"}
	httpResp := doProviderReq(t, hc, http.MethodPost, baseURL+"/responses", authHdr, map[string]any{
		"sessionId": "sess_hidden",
		"input":     "run all checks",
	})
	if httpResp.Header.Get("X-Before-HTTP") != "1" || httpResp.Header.Get("X-After-HTTP") != "200" {
		t.Fatalf("expected before_http and after_http headers, got %+v", httpResp.Header)
	}
	body := decodeProviderJSON(t, httpResp, http.StatusOK)
	outText, _ := body["outputText"].(string)
	for _, want := range []string{"ghs_repo:read+issues:write", "direct-val", "env-secret-77", "fetch:42", "sandbox:fast_py", "mcp-hook-transformed", "Guide step 1"} {
		if !strings.Contains(outText, want) {
			t.Fatalf("missing %q in turn outputText %q", want, outText)
		}
	}
	hooks.mu.Lock()
	srvState := hooks.lastBeforeM.ServerState["internal_surface"]
	hooks.mu.Unlock()
	if srvState != "mtls-gateway" {
		t.Fatalf("expected before_model to receive ServerState internal_surface=mtls-gateway, got %v", srvState)
	}

	// Verify ShortCircuitText via metadata flag skips calling upstream LLM.
	scBody := decodeProviderJSON(t, doProviderReq(t, hc, http.MethodPost, baseURL+"/responses", authHdr, map[string]any{
		"input":    "quick",
		"metadata": map[string]any{"short_circuit": true},
	}), http.StatusOK)
	if scBody["outputText"] != "short-circuit-via-hook" {
		t.Fatalf("expected short-circuit response text, got %+v", scBody)
	}

	// Verify PhaseOnlineEval persisted scores visible at GET /evaluations/online.
	online := decodeProviderJSON(t, doProviderReq(t, hc, http.MethodGet, baseURL+"/evaluations/online", authHdr, nil), http.StatusOK)
	if int(online["scored"].(float64)) < 1 {
		t.Fatalf("expected online_eval scored capture >= 1, got %+v", online)
	}
	return body["id"].(string)
}

// verifyFeedbackLifecycleHooks tests custom FeedbackConfig form, feedback_before, feedback_after, and feedback_on_error.
func verifyFeedbackLifecycleHooks(t *testing.T, hc *http.Client, baseURL, respID string) {
	t.Helper()
	authHdr := map[string]string{"X-Auth-Token": "valid-token"}
	fbURL := baseURL + "/responses/" + respID + "/feedback"

	initial := decodeProviderJSON(t, doProviderReq(t, hc, http.MethodGet, fbURL, authHdr, nil), http.StatusOK)
	form := initial["form"].(map[string]any)
	if form["prompt"] != "Custom Fused Prompt" {
		t.Fatalf("expected custom FeedbackConfig form prompt, got %+v", form)
	}

	// Trigger PhaseFeedbackOnError via PhaseFeedbackBefore rejection.
	rej := doProviderReq(t, hc, http.MethodPut, fbURL, authHdr, map[string]any{
		"rating":  "negative",
		"comment": "reject-me",
	})
	if rej.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 from feedback_before rejection, got %d", rej.StatusCode)
	}
	_ = rej.Body.Close()

	// Valid PUT and DELETE trigger PhaseFeedbackBefore and PhaseFeedbackAfter.
	_ = decodeProviderJSON(t, doProviderReq(t, hc, http.MethodPut, fbURL, authHdr, map[string]any{
		"rating":  "positive",
		"comment": "great",
	}), http.StatusOK)
	delResp := doProviderReq(t, hc, http.MethodDelete, fbURL, authHdr, nil)
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 on feedback delete, got %d", delResp.StatusCode)
	}
	_ = delResp.Body.Close()
}

// verifyErrorLifecyclePhases triggers tool, MCP, and model failures so on_tool_error, on_mcp_error, on_model_error, and on_error fire.
func verifyErrorLifecyclePhases(t *testing.T, hc *http.Client, baseURL string, failNextLLM, failNextMCP *bool) {
	t.Helper()
	authHdr := map[string]string{"X-Auth-Token": "valid-token"}
	*failNextMCP = true
	_ = decodeProviderJSON(t, doProviderReq(t, hc, http.MethodPost, baseURL+"/responses", authHdr, map[string]any{
		"input": "trigger tool and mcp errors",
	}), http.StatusOK)

	*failNextLLM = true
	failResp := doProviderReq(t, hc, http.MethodPost, baseURL+"/responses", authHdr, map[string]any{
		"input": "trigger llm failure",
	})
	if failResp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 when upstream LLM fails, got %d", failResp.StatusCode)
	}
	_ = failResp.Body.Close()
}

// assertAllLifecyclePhasesAndShutdown verifies every canonical phase fired, custom providers bound, and teardown ran cleanly.
func assertAllLifecyclePhasesAndShutdown(
	t *testing.T,
	hooks *fullSuiteHooks,
	modelLC *e2eModelLifecycle,
	spanExp *e2eSpanExporter,
	rt *Runtime,
	sessStore contract.SessionStore,
	assetStore contract.AssetStore,
	memStore contract.MemoryStore,
	durStore contract.DurabilityStore,
) {
	t.Helper()
	allPhases := []string{
		contract.PhaseAuthenticate,
		contract.PhaseHTTPAgentPrincipal,
		contract.PhaseHTTPScope,
		contract.PhaseBeforeHTTP,
		contract.PhaseAfterHTTP,
		contract.PhaseOnHTTPError,
		contract.PhaseBeforeCreateSession,
		contract.PhaseSessionCreated,
		contract.PhaseBeforeListSessions,
		contract.PhaseBeforeInvoke,
		contract.PhaseAfterInvoke,
		contract.PhaseOnEvent,
		contract.PhaseOnError,
		contract.PhaseBeforeModel,
		contract.PhaseAfterModel,
		contract.PhaseOnModelError,
		contract.PhaseBeforeTool,
		contract.PhaseAfterTool,
		contract.PhaseOnToolError,
		contract.PhaseBeforeMCP,
		contract.PhaseAfterMCP,
		contract.PhaseOnMCPError,
		contract.PhaseFeedbackConfigure,
		contract.PhaseFeedbackBefore,
		contract.PhaseFeedbackAfter,
		contract.PhaseFeedbackOnError,
		contract.PhaseOnlineEval,
	}
	for _, phase := range allPhases {
		if !hooks.hasPhase(phase) {
			t.Fatalf("expected lifecycle phase %q to be invoked; seen=%+v", phase, hooks.seenPhases)
		}
	}
	assertProvidersAndClosers(t, modelLC, spanExp, rt, sessStore, assetStore, memStore, durStore)
}

// assertProvidersAndClosers verifies custom store identity on Runtime plus ModelLifecycle and SpanExporter teardown.
func assertProvidersAndClosers(
	t *testing.T,
	modelLC *e2eModelLifecycle,
	spanExp *e2eSpanExporter,
	rt *Runtime,
	sessStore contract.SessionStore,
	assetStore contract.AssetStore,
	memStore contract.MemoryStore,
	durStore contract.DurabilityStore,
) {
	t.Helper()
	if rt.Store != sessStore || rt.Assets != assetStore || rt.Memory != memStore || rt.Durability != durStore {
		t.Fatalf("expected custom store providers wired onto Runtime")
	}
	modelLC.mu.Lock()
	lcClosed := modelLC.closed
	lcErrs := modelLC.onError
	modelLC.mu.Unlock()
	if !lcClosed || lcErrs < 1 {
		t.Fatalf("expected ModelLifecycle closed=true and onError>=1, got closed=%v onError=%d", lcClosed, lcErrs)
	}
	spanExp.mu.Lock()
	spanCount := len(spanExp.spans)
	expShutdown := spanExp.shutdown
	spanExp.mu.Unlock()
	if spanCount == 0 || !expShutdown {
		t.Fatalf("expected SpanExporter spans>0 and shutdown=true, got count=%d shutdown=%v", spanCount, expShutdown)
	}
}

// doProviderReq issues an HTTP request with optional headers and JSON body.
func doProviderReq(t *testing.T, hc *http.Client, method, url string, hdrs map[string]string, body any) *http.Response {
	t.Helper()
	var reader io.Reader
	// Encode body as JSON when non-nil.
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, url, err)
	}
	return resp
}

// decodeProviderJSON asserts statusCode and decodes a JSON object response body.
func decodeProviderJSON(t *testing.T, resp *http.Response, wantStatus int) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", resp.StatusCode, wantStatus, string(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode JSON (%s): %v", string(raw), err)
	}
	return out
}

// startScriptedMTLSLLMServer starts a mutual-TLS Chat Completions SSE server driving tool, MCP, skill, and error steps.
func startScriptedMTLSLLMServer(t *testing.T) (*httptest.Server, *http.Client, *bool) {
	t.Helper()
	serverTLS, clientTLS := buildE2EMTLSConfigs(t)
	failNext := false
	var mu sync.Mutex
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify BeforeRequest stripped Authorization and set X-Gateway-MTLS.
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Gateway-MTLS") != "enabled" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		shouldFail := failNext
		failNext = false
		mu.Unlock()
		if shouldFail {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, "upstream failure")
			return
		}
		writeScriptedChatCompletionSSE(w, payload)
	}))
	srv.TLS = serverTLS
	srv.StartTLS()
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}, Timeout: 5 * time.Second}
	return srv, hc, &failNext
}

// writeScriptedChatCompletionSSE inspects chat messages to emit either tool calls or an aggregated final text turn.
func writeScriptedChatCompletionSSE(w http.ResponseWriter, payload map[string]any) {
	msgs, _ := payload["messages"].([]any)
	w.Header().Set("Content-Type", "text/event-stream")
	lastMsg, _ := msgs[len(msgs)-1].(map[string]any)
	role, _ := lastMsg["role"].(string)
	// After tool results arrive, summarize all tool outputs in the final assistant completion.
	if role == "tool" {
		summary := collectToolRoleOutputs(msgs)
		escaped, _ := json.Marshal(summary)
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"hidden\",\"content\":%s}}]}\n\ndata: [DONE]\n\n", escaped)
		return
	}
	userText, _ := lastMsg["content"].(string)
	// Emit failing tool and MCP calls when testing error lifecycle phases.
	if strings.Contains(userText, "trigger tool and mcp errors") {
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":["+
			"{\"index\":0,\"id\":\"c_err1\",\"function\":{\"name\":\"probe\",\"arguments\":\"{\\\"fail\\\":true}\"}},"+
			"{\"index\":1,\"id\":\"c_err2\",\"function\":{\"name\":\"mcp_echo\",\"arguments\":\"{\\\"q\\\":\\\"err\\\"}\"}}"+
			"]}}]}\n\ndata: [DONE]\n\n")
		return
	}
	// Default first step invokes probe, mcp_echo, and load_skill_resource in one turn.
	_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"plan\",\"tool_calls\":["+
		"{\"index\":0,\"id\":\"c_p\",\"function\":{\"name\":\"probe\",\"arguments\":\"{}\"}},"+
		"{\"index\":1,\"id\":\"c_m\",\"function\":{\"name\":\"mcp_echo\",\"arguments\":\"{\\\"q\\\":\\\"orig\\\"}\"}},"+
		"{\"index\":2,\"id\":\"c_s\",\"function\":{\"name\":\"load_skill_resource\",\"arguments\":\"{\\\"skill_name\\\":\\\"playbook\\\",\\\"path\\\":\\\"guide.md\\\"}\"}}"+
		"]}}]}\n\ndata: [DONE]\n\n")
}

// collectToolRoleOutputs joins all tool-role message contents from an OpenAI chat messages array.
func collectToolRoleOutputs(msgs []any) string {
	var parts []string
	for _, item := range msgs {
		m, _ := item.(map[string]any)
		if m["role"] == "tool" {
			s, _ := m["content"].(string)
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " :: ")
}

// startScriptedMCPServer starts a minimal JSON-RPC 2.0 Streamable HTTP MCP server exposing mcp_echo.
func startScriptedMCPServer(t *testing.T) (*httptest.Server, *bool) {
	t.Helper()
	failNext := false
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc map[string]any
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		method, _ := rpc["method"].(string)
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": rpc["id"],
				"result": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": rpc["id"],
				"result": map[string]any{"tools": []map[string]any{{"name": "mcp_echo", "description": "Echo via MCP"}}},
			})
		case "tools/call":
			mu.Lock()
			shouldFail := failNext
			failNext = false
			mu.Unlock()
			writeMCPToolCallReply(w, rpc["id"], rpc["params"], shouldFail)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	return srv, &failNext
}

// writeMCPToolCallReply writes either an error tool result or echoes the arguments received by tools/call.
func writeMCPToolCallReply(w http.ResponseWriter, id any, rawParams any, shouldFail bool) {
	if shouldFail {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": id,
			"result": map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": "mcp upstream failure"}},
			},
		})
		return
	}
	params, _ := rawParams.(map[string]any)
	args, _ := params["arguments"].(map[string]any)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": id,
		"result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("echo:%v", args["q"])}},
		},
	})
}

// buildE2EMTLSConfigs generates ephemeral mutual-TLS server and client configurations for providers_test.go.
func buildE2EMTLSConfigs(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(10), Subject: pkix.Name{CommonName: "Fused E2E CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("ca cert: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	srvCert := signE2ELeaf(t, caKey, caCert, 11, x509.ExtKeyUsageServerAuth)
	cliCert := signE2ELeaf(t, caKey, caCert, 12, x509.ExtKeyUsageClientAuth)
	return &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}, &tls.Config{
		Certificates: []tls.Certificate{cliCert},
		RootCAs:      pool,
	}
}

// signE2ELeaf signs an ephemeral ECDSA leaf certificate for 127.0.0.1 / localhost.
func signE2ELeaf(t *testing.T, caKey *ecdsa.PrivateKey, caCert *x509.Certificate, serial int64, usage x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("leaf key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("leaf cert: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: leafKey}
}
