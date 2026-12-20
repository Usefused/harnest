// Package goruntime verifies Wave 9B parity: MCP+loop auth, per-server onDeny, skill learning persistence, policy checks, extensions, and scoped credentials.
package goruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/mcp"
	"harnest.dev/harnest/internal/goruntime/remotea2a"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/telemetry"
)

// scriptedWave9LLM returns queued StreamResults and captures tool schemas offered per step.
type scriptedWave9LLM struct {
	steps   []llm.StreamResult
	seen    [][]string
	stepIdx int
}

// Stream emits the next scripted model response while recording offered tool names.
func (s *scriptedWave9LLM) Stream(_ context.Context, req llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	names := make([]string, 0, len(req.Tools))
	for _, tool := range req.Tools {
		names = append(names, tool.Name)
	}
	s.seen = append(s.seen, names)
	if s.stepIdx >= len(s.steps) {
		return llm.StreamResult{Text: "done"}, nil
	}
	out := s.steps[s.stepIdx]
	s.stepIdx++
	return out, nil
}

// startWave9MCPServer serves static, dynamic-classifier, and denied MCP tools over streamable HTTP.
func startWave9MCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  wave9MCPRPCResult(req.Method, req.Params),
		})
	}))
}

// wave9MCPRPCResult returns deterministic MCP responses for Wave 9B authorization tests.
func wave9MCPRPCResult(method string, params map[string]any) map[string]any {
	switch method {
	case "initialize":
		return map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}}
	case "tools/list":
		ro := true
		return map[string]any{"tools": []map[string]any{
			{"name": "static_ok", "description": "static"},
			{"name": "dyn_ok", "description": "dynamic", "annotations": map[string]any{"readOnlyHint": ro}},
			{"name": "secret_bad", "description": "denied"},
		}}
	case "tools/call":
		name, _ := params["name"].(string)
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "ran:" + name}}}
	default:
		return map[string]any{}
	}
}

// TestWave9BMCPLoopAuthAndPerServerOnDeny verifies static+dynamic MCP tools succeed under active principal, unauthorized fail closed, and per-server onDeny overrides default.
func TestWave9BMCPLoopAuthAndPerServerOnDeny(t *testing.T) {
	srv := startWave9MCPServer(t)
	defer srv.Close()

	staticPerm := "mcp:static"
	badPerm := "mcp:admin"
	serverOnDeny := mcp.ApprovalOnDenyMessage
	client, err := mcp.ConnectWithOptions(context.Background(), "srv", agentir.MCPServerSpec{
		Transport:       mcp.TransportStreamableHTTP,
		URL:             strPtr(srv.URL),
		ToolPermissions: map[string]string{"static_ok": staticPerm, "secret_bad": badPerm},
		Approval:        &agentir.ApprovalSpec{OnDeny: &serverOnDeny},
	}, srv.Client(), mcp.ClientOptions{
		ApprovalOnDeny: mcp.ApprovalOnDenyError,
		PermissionClassifier: func(name string, ann mcp.MCPToolAnnotations) string {
			if name == "dyn_ok" && ann.ReadOnlyHint != nil && *ann.ReadOnlyHint {
				return "mcp:dyn"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("ConnectWithOptions failed: %v", err)
	}
	defer client.Close()

	if client.ApprovalOnDenyForTool("secret_bad") != mcp.ApprovalOnDenyMessage {
		t.Fatalf("expected per-server onDeny=message, got %q", client.ApprovalOnDenyForTool("secret_bad"))
	}
	assertWave9BMCPLoopExecution(t, client, srv.URL, serverOnDeny)
}

// assertWave9BMCPLoopExecution runs a loop turn under an active AgentRuntimePrincipal verifying schema filtering and call-time checks.
func assertWave9BMCPLoopExecution(t *testing.T, client *mcp.Client, srvURL, serverOnDeny string) {
	t.Helper()
	fakeLLM := &scriptedWave9LLM{steps: []llm.StreamResult{
		{ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "static_ok"},
			{ID: "c2", Name: "dyn_ok"},
			{ID: "c3", Name: "secret_bad"},
		}},
		{Text: "finished"},
	}}
	doc := minimalRuntimeTestDoc()
	doc.MCPServers = map[string]agentir.MCPServerSpec{
		"srv": {
			Transport: mcp.TransportStreamableHTTP,
			URL:       strPtr(srvURL),
			Approval:  &agentir.ApprovalSpec{OnDeny: &serverOnDeny},
		},
	}
	ag := doc.Agents["main"]
	ag.MCP = []string{"srv"}
	doc.Agents["main"] = ag

	rt := &Runtime{
		Document:       doc,
		Agents:         make(map[string]contract.Runnable),
		MCPClients:     map[string]mcpClient{"srv": client},
		Telemetry:      telemetry.NewFromIR(agentir.TelemetryRuntimeSpec{}, "wave9b"),
		approvalOnDeny: mcp.ApprovalOnDenyError,
	}
	bindings := rt.collectAgentTools(ag, nil)
	if bindings["secret_bad"].Options == nil || bindings["secret_bad"].Options.OnDeny == nil || *bindings["secret_bad"].Options.OnDeny != mcp.ApprovalOnDenyMessage {
		t.Fatalf("expected per-server onDeny propagated onto ToolBinding.Options, got %+v", bindings["secret_bad"].Options)
	}
	if err := rt.initAgents(BuildOptions{LLMClient: fakeLLM}); err != nil {
		t.Fatalf("initAgents failed: %v", err)
	}
	var results []contract.StreamEvent
	ctx := contract.WithAgentPrincipal(context.Background(), &contract.AgentRuntimePrincipal{
		Subject:     "svc-user",
		Permissions: []string{"mcp:static", "mcp:dyn"},
	})
	res, err := rt.Agents["main"].Run(ctx, contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "hi"}, func(ev contract.StreamEvent) {
		if ev.Type == "tool.result" {
			results = append(results, ev)
		}
	})
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("expected StatusDone, got status=%s err=%v", res.Status, err)
	}
	assertFilteredSchemasAndResults(t, fakeLLM.seen[0], results)
}

// assertFilteredSchemasAndResults verifies unauthorized MCP tools stay hidden from schema and fail closed if called.
func assertFilteredSchemasAndResults(t *testing.T, schema []string, results []contract.StreamEvent) {
	t.Helper()
	joined := strings.Join(schema, ",")
	if !strings.Contains(joined, "static_ok") || !strings.Contains(joined, "dyn_ok") || strings.Contains(joined, "secret_bad") {
		t.Fatalf("unexpected visible tool schemas: %v", schema)
	}
	byName := make(map[string]contract.StreamEvent, len(results))
	for _, ev := range results {
		byName[ev.Data["name"].(string)] = ev
	}
	if byName["static_ok"].Data["is_error"] != false || byName["static_ok"].Data["output"] != "ran:static_ok" {
		t.Fatalf("expected static_ok success, got %+v", byName["static_ok"].Data)
	}
	if byName["dyn_ok"].Data["is_error"] != false || byName["dyn_ok"].Data["output"] != "ran:dyn_ok" {
		t.Fatalf("expected dyn_ok success, got %+v", byName["dyn_ok"].Data)
	}
	if byName["secret_bad"].Data["is_error"] != true {
		t.Fatalf("expected secret_bad rejected fail-closed, got %+v", byName["secret_bad"].Data)
	}
}

// TestWave9BSkillLearningDefaultPersistenceAndTracker checks default JSON persistence and tracker-backed outcome recording.
func TestWave9BSkillLearningDefaultPersistenceAndTracker(t *testing.T) {
	baseDir := t.TempDir()
	minRuns := 1
	doc := minimalRuntimeTestDoc()
	doc.Tools = map[string]agentir.ToolSpec{
		"search": {Name: "search", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
	}
	ag := doc.Agents["main"]
	ag.Tools = []string{"search"}
	doc.Agents["main"] = ag
	doc.Runtime.Learning = &agentir.LearningRuntimeSpec{
		SkillsEnabled:     true,
		Scope:             skills.ScopeAgent,
		MinSuccessfulRuns: minRuns,
	}
	rt, err := Build(context.Background(), doc, baseDir, BuildOptions{
		NativeGoTools: map[string]contract.ToolExecutor{"search": stubToolExec{}},
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer func() { _ = rt.Close() }()

	tracker := &contract.ActiveRunTracker{InvocationID: "inv-real-99"}
	tracker.RecordTool("search")
	ctx := contract.WithActiveRunTracker(context.Background(), tracker)
	cb := rt.Callbacks.(*wiredCallbacks)
	if err := cb.SkillRecordOutcome(ctx, true); err != nil {
		t.Fatalf("SkillRecordOutcome failed: %v", err)
	}
	defaultPath := filepath.Join(baseDir, ".harnest", "learning", "skills.json")
	if _, err := os.Stat(defaultPath); err != nil {
		t.Fatalf("expected default durable learning store at %s: %v", defaultPath, err)
	}
	proposed, err := cb.SkillPropose(ctx, "incident-triage", "draft from tracker")
	if err != nil || !proposed {
		t.Fatalf("SkillPropose failed: proposed=%v err=%v", proposed, err)
	}
	cands, err := rt.SkillReviewList(ctx, "")
	if err != nil || len(cands) < 2 {
		t.Fatalf("expected outcome draft + proposed candidate in SkillReview.List, got len=%d err=%v", len(cands), err)
	}
}

// TestWave9BSecurityPoliciesExtensionsAndScopedCreds verifies URL/read/write policy checks, extension capabilities, and typed credential errors.
func TestWave9BSecurityPoliciesExtensionsAndScopedCreds(t *testing.T) {
	assertURLAndFilesystemPolicies(t)
	assertExtensionContributionCapabilityCheck(t)
	assertScopedCredentialResolutionAndErrors(t)
}

// assertURLAndFilesystemPolicies tests outbound URL blocking on LLM/remotea2a clients, skill AllowRead, and asset AllowWrite.
func assertURLAndFilesystemPolicies(t *testing.T) {
	t.Helper()
	// Verify wrapped HTTP transport blocks disallowed URLs.
	hc := wrapHTTPClientWithURLPolicy(&http.Client{}, func(raw string) error {
		return errors.New("blocked:" + raw)
	})
	if _, err := hc.Get("https://evil.example.com/v1"); err == nil || !strings.Contains(err.Error(), "outbound url denied") {
		t.Fatalf("expected outbound url denied error, got %v", err)
	}
	// Verify remotea2a rejects disallowed endpoint via ClientOptions.URLChecker.
	if _, err := remotea2a.NewClientWithOptions(agentir.RemoteAgentSpec{Name: "ra", URL: "https://evil.example.com"}, nil, remotea2a.ClientOptions{
		URLChecker: func(string) error { return errors.New("nope") },
	}); err == nil || !strings.Contains(err.Error(), "url denied") {
		t.Fatalf("expected remotea2a url denied error, got %v", err)
	}
	assertSkillAndAssetFilesystemPolicies(t)
}

// assertSkillAndAssetFilesystemPolicies confirms skill AllowRead and filesystem asset AllowWrite enforce configured roots.
func assertSkillAndAssetFilesystemPolicies(t *testing.T) {
	t.Helper()
	baseDir := t.TempDir()
	allowedDir := filepath.Join(baseDir, "allowed")
	deniedAssets := filepath.Join(baseDir, "denied_assets")
	_ = os.MkdirAll(allowedDir, 0o755)
	_ = os.MkdirAll(deniedAssets, 0o755)

	doc := minimalRuntimeTestDoc()
	doc.Runtime.Permissions = &agentir.PermissionsSpec{FilesystemReadOnly: []string{allowedDir}}
	doc.Skills = map[string]agentir.SkillSpec{"bad": {Name: "bad", Path: filepath.Join(baseDir, "secret_skill")}}
	if _, err := Build(context.Background(), doc, baseDir, BuildOptions{}); err == nil || !strings.Contains(err.Error(), "read denied") {
		t.Fatalf("expected skill read denied error, got %v", err)
	}

	assetDoc := minimalRuntimeTestDoc()
	assetDoc.Runtime.Permissions = &agentir.PermissionsSpec{FilesystemReadOnly: []string{allowedDir}}
	assetDoc.Runtime.Storage.Assets = &agentir.StorageBackendSpec{Kind: "filesystem", Path: &deniedAssets}
	rt, err := Build(context.Background(), assetDoc, baseDir, BuildOptions{})
	if err != nil {
		t.Fatalf("Build asset policy doc failed: %v", err)
	}
	defer func() { _ = rt.Close() }()
	if _, err := rt.Assets.Put(context.Background(), contract.AssetPutRequest{ID: "a1", Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "asset write denied") {
		t.Fatalf("expected asset write denied error, got %v", err)
	}
}

// assertExtensionContributionCapabilityCheck ensures extensions contributing hooks/tools require canonical capabilities.
func assertExtensionContributionCapabilityCheck(t *testing.T) {
	t.Helper()
	doc := newExtensionTestDoc(map[string]agentir.ExtensionSpec{
		"bad_ext": {
			Name:        "bad_ext",
			Contributes: map[string][]string{"hooks": {"before_model"}},
		},
	})
	if _, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{}); err == nil || !strings.Contains(err.Error(), "lifecycle") {
		t.Fatalf("expected missing lifecycle capability error, got %v", err)
	}
	toolDoc := newExtensionTestDoc(map[string]agentir.ExtensionSpec{
		"bad_tools": {
			Name:        "bad_tools",
			Contributes: map[string][]string{"tools": {"tools/"}},
		},
	})
	if _, err := Build(context.Background(), toolDoc, t.TempDir(), BuildOptions{}); err == nil || !strings.Contains(err.Error(), "content.tools") {
		t.Fatalf("expected missing content.tools capability error, got %v", err)
	}
}

// fakeScopedCredProvider implements both CredentialProvider and ScopedCredentialProvider.
type fakeScopedCredProvider struct {
	gotReq contract.CredentialRequest
	tok    string
	err    error
}

// ResolveCredential should never be called when ResolveScopedCredential is implemented.
func (f *fakeScopedCredProvider) ResolveCredential(context.Context, string, []string, contract.Principal) (string, error) {
	return "legacy", nil
}

// ResolveScopedCredential captures the request and returns configured token or error.
func (f *fakeScopedCredProvider) ResolveScopedCredential(_ context.Context, req contract.CredentialRequest) (contract.Credential, error) {
	f.gotReq = req
	if f.err != nil {
		return contract.Credential{}, f.err
	}
	return contract.NewCredential(f.tok), nil
}

// assertScopedCredentialResolutionAndErrors verifies ScopedCredentialProvider preference and sanitized typed errors.
func assertScopedCredentialResolutionAndErrors(t *testing.T) {
	t.Helper()
	prov := &fakeScopedCredProvider{tok: "scoped-tok-123"}
	rt := &Runtime{CredentialProvider: prov}
	ctx := WithAgentName(context.Background(), "agent-alpha")
	ctx = contract.WithActiveRunTracker(ctx, &contract.ActiveRunTracker{InvocationID: "inv-7"})
	tok, err := resolveRuntimeCredential(ctx, rt, "api.example.com|read,write", contract.Principal{UserID: "u1"})
	if err != nil || tok != "scoped-tok-123" || prov.gotReq.AgentName != "agent-alpha" || prov.gotReq.InvocationID != "inv-7" {
		t.Fatalf("unexpected scoped credential result: tok=%q err=%v req=%+v", tok, err, prov.gotReq)
	}
	// Provider errors must wrap into CredentialProviderError without leaking raw secret strings.
	prov.err = errors.New("raw-secret-value-leak")
	_, pErr := resolveRuntimeCredential(ctx, rt, "api.example.com|read", contract.Principal{})
	var cpe *contract.CredentialProviderError
	if !errors.As(pErr, &cpe) || strings.Contains(pErr.Error(), "raw-secret-value-leak") {
		t.Fatalf("expected sanitized CredentialProviderError, got %T %v", pErr, pErr)
	}
	// Missing credentials must return CredentialUnavailableError.
	_, uErr := resolveRuntimeCredential(ctx, &Runtime{}, "missing_key", contract.Principal{})
	var cue *contract.CredentialUnavailableError
	if !errors.As(uErr, &cue) {
		t.Fatalf("expected CredentialUnavailableError, got %T %v", uErr, uErr)
	}
}
