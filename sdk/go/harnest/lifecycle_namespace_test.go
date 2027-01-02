// Unit tests for the unified harnest.Lifecycle namespace covering all 22 typed providers,
// lifecycle features, phase hooks, omitted hook defaults, and duplicate/validation errors.
package harnest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// invokeProvider executes the private unit bound to (kind, name) with the goappbridge wire envelope.
func invokeProvider(t *testing.T, reg *Registry, kind, name, op string, input map[string]any) any {
	t.Helper()
	runner, err := newUnitRunner(reg, nil)
	// Surface runner setup failures immediately.
	if err != nil {
		t.Fatalf("newUnitRunner: %v", err)
	}
	defer runner.Close()
	key := fmt.Sprintf("provider_%s_%x", kind, name)
	res := runner.Execute(context.Background(), BridgeToolExecuteRequest{
		Name:         key,
		InvocationID: "inv-1",
		CallID:       "call-1",
		SessionID:    "sess-1",
		Input:        map[string]any{"name": name, "operation": op, "input": input},
	})
	// Fail immediately if the bound provider returned a handler error.
	if res.IsErr {
		t.Fatalf("%s/%s (%s) failed: %s", kind, name, op, res.Error)
	}
	return res.Output
}

// registerAllTestProviders binds every single one of the 22 typed providers on lc.
func registerAllTestProviders(lc LifecycleNamespace, sessions map[string]*SessionRecord, events *[]string) {
	registerModelAndStoreProviders(lc, sessions, events)
	registerServiceAndTokenProviders(lc, events)
}

// registerModelAndStoreProviders registers model, store, durability, and custom store providers on lc.
func registerModelAndStoreProviders(lc LifecycleNamespace, sessions map[string]*SessionRecord, events *[]string) {
	lc.ModelProvider("local", func(_ *Ctx, req ModelProviderRequest) (ModelStreamResult, error) {
		return ModelStreamResult{Text: fmt.Sprintf("echo:%s:%v", req.ModelID, req.Raw["prepared"])}, nil
	})
	lc.ModelLifecycle("", ModelLifecycleHooks{
		Before:  func(_ *Ctx, body map[string]any) (map[string]any, error) { body["prepared"] = true; return body, nil },
		After:   func(_ *Ctx, res ModelStreamResult) (ModelStreamResult, error) { res.Text += "!"; return res, nil },
		OnError: func(*Ctx) error { *events = append(*events, "model.error"); return nil },
		Close:   func(*Ctx) error { *events = append(*events, "model.close"); return nil },
	})
	lc.SessionStore(SessionStoreHooks{
		Put:        func(_ *Ctx, s *SessionRecord) error { sessions[s.ID] = s; return nil },
		Get:        func(_ *Ctx, id string) (*SessionRecord, error) { return sessions[id], nil },
		List:       func(*Ctx, string) ([]*SessionRecord, error) { return []*SessionRecord{{ID: "s1"}}, nil },
		Delete:     func(_ *Ctx, id string) error { delete(sessions, id); return nil },
		GetJournal: func(_ *Ctx, _, key string) (any, bool, error) { return "j:" + key, true, nil },
		PutJournal: func(_ *Ctx, _, key string, _ any) error { *events = append(*events, "journal:"+key); return nil },
	})
	lc.AssetStore(AssetStoreHooks{
		Get: func(_ *Ctx, id string) (*AssetRecord, error) { return &AssetRecord{ID: id}, nil },
		Put: func(_ *Ctx, req AssetPutRequest) (*AssetRecord, error) {
			return &AssetRecord{ID: "a1", MimeType: req.MimeType}, nil
		},
		Delete: func(_ *Ctx, id string) error { *events = append(*events, "asset.del:"+id); return nil },
	})
	lc.MemoryStore(MemoryStoreHooks{
		Get:    func(_ *Ctx, _, key string) (any, bool, error) { return "v:" + key, true, nil },
		Put:    func(_ *Ctx, _, key string, _ any) error { *events = append(*events, "mem.put:"+key); return nil },
		Search: func(*Ctx, string, string, int) (map[string]any, error) { return map[string]any{"k1": "v1"}, nil },
		Delete: func(_ *Ctx, _, key string) error { *events = append(*events, "mem.del:"+key); return nil },
	})
	lc.DurabilityStore(DurabilityStoreHooks{
		SaveRunStatus: func(_ *Ctx, rec RunStatusRecord) error { *events = append(*events, "run:"+rec.RunID); return nil },
		GetRunStatus: func(_ *Ctx, id string) (*RunStatusRecord, error) {
			return &RunStatusRecord{RunID: id, Status: "done"}, nil
		},
		AcquireLease: func(*Ctx, string, string, time.Duration) (bool, error) { return true, nil },
	})
	lc.DurabilityCodec(DurabilityCodecHooks{
		Encode: func(_ *Ctx, v any) ([]byte, error) { return json.Marshal(v) },
		Decode: func(_ *Ctx, b []byte) (any, error) { var out any; return out, json.Unmarshal(b, &out) },
	})
	oauthTokens := map[string]*MCPOAuthToken{}
	lc.MCPOAuthStore(MCPOAuthStoreHooks{
		GetToken:        func(_ *Ctx, uid, sid string) (*MCPOAuthToken, error) { return oauthTokens[uid+":"+sid], nil },
		PutToken:        func(_ *Ctx, uid, sid string, tok *MCPOAuthToken) error { oauthTokens[uid+":"+sid] = tok; return nil },
		DeleteToken:     func(_ *Ctx, uid, sid string) error { delete(oauthTokens, uid+":"+sid); return nil },
		ListUserServers: func(_ *Ctx, uid string) ([]string, error) { return []string{"github"}, nil },
	})
	lc.CustomStore("records", func(_ *Ctx, req CustomStoreRequest) (any, error) {
		return "custom:" + req.Method, nil
	})
}

// registerServiceAndTokenProviders registers credentials, skills, telemetry, sandbox, HTTP, resources, token, interaction, and eval providers.
func registerServiceAndTokenProviders(lc LifecycleNamespace, events *[]string) {
	lc.Credentials(func(_ *Ctx, req CredentialRequest) (string, error) { return "secret:" + req.Audience, nil })
	lc.SkillSource("lib", SkillSourceHooks{
		List: func(*Ctx, string, string, int) (SkillPage, error) {
			return SkillPage{Items: []SkillDescriptor{{ID: "s1", Name: "s1"}}}, nil
		},
		Load: func(_ *Ctx, id, _ string) (SkillDocument, error) {
			return SkillDocument{Descriptor: SkillDescriptor{ID: id}, Content: "#"}, nil
		},
		Resource: func(_ *Ctx, _, path, _ string) (SkillResource, error) {
			return SkillResource{Content: "res:" + path}, nil
		},
	})
	lc.Telemetry(TelemetryHooks{
		Export: func(_ *Ctx, spans []ExportedSpan) error {
			*events = append(*events, fmt.Sprintf("spans:%d", len(spans)))
			return nil
		},
		Shutdown: func(*Ctx) error { *events = append(*events, "telemetry.shutdown"); return nil },
	})
	lc.SandboxProvider("box", func(_ *Ctx, req SandboxRequest) (SandboxResult, error) {
		return SandboxResult{Status: "succeeded", Stdout: req.Code}, nil
	})
	lc.HTTPRoute("/ping", func(*Ctx, HTTPRouteRequest) (HTTPRouteResponse, error) {
		return HTTPRouteResponse{Status: 201, Body: []byte("ok")}, nil
	})
	lc.Resource("db", ResourceHooks{
		Start: func(*Ctx) error { *events = append(*events, "db.start"); return nil },
		Get:   func(*Ctx) (any, error) { return map[string]any{"ready": true}, nil },
		Close: func(*Ctx) error { *events = append(*events, "db.close"); return nil },
	})
	lc.TokenCounter("review", func(*Ctx, []ModelMessage, []ModelToolSchema) (TokenCount, error) { return TokenCount{Tokens: 7}, nil })
	lc.TokenObserver("review", func(_ *Ctx, rep TokenReport) error { *events = append(*events, "obs:"+rep.Phase); return nil })
	lc.ToolSelector("review", func(_ *Ctx, _ []ModelMessage, tools []ModelToolSchema) ([]ModelToolSchema, error) { return tools, nil })
	lc.RequestTransform("review", func(_ *Ctx, msgs []ModelMessage, tools []ModelToolSchema) ([]ModelMessage, []ModelToolSchema, error) {
		return msgs, tools, nil
	})
	lc.TokenScope("review", func(*Ctx, TokenScopeRequest) (TokenPolicy, error) { return TokenPolicy{MaxModelCalls: 4}, nil })
	lc.Interaction(InteractionHooks{
		Approve: func(*Ctx, ApprovalRequest) (ApprovalDecision, error) { return ApprovalDecision{Approved: true}, nil },
		ClientTool: func(_ *Ctx, req ClientToolRequest) (ClientToolResult, error) {
			return ClientToolResult{Output: "client:" + req.Name}, nil
		},
	})
	lc.OnlineEvaluator(func(*Ctx, map[string]any) (map[string]any, error) { return map[string]any{"passed": 1}, nil })
	lc.EvalExporter(func(_ *Ctx, ev map[string]any) error {
		*events = append(*events, fmt.Sprintf("eval:%v", ev["type"]))
		return nil
	})
}

// TestLifecycleNamespaceRegistersAll22Providers verifies all 22 IR binding kinds emit and dispatch cleanly.
func TestLifecycleNamespaceRegistersAll22Providers(t *testing.T) {
	reg := NewRegistry()
	sessions := map[string]*SessionRecord{}
	var events []string
	registerAllTestProviders(reg.Lifecycle(), sessions, &events)

	manifest, err := reg.BuildManifest(nil)
	if err != nil {
		t.Fatalf("BuildManifest: %v", err)
	}
	var gotKinds []string
	for _, spec := range manifest.IR.Runtime.Bindings {
		gotKinds = append(gotKinds, spec.Kind)
	}
	slices.Sort(gotKinds)
	wantKinds := []string{
		"assetStore", "credentialProvider", "customStore", "durabilityCodec", "durabilityStore",
		"evalExporter", "httpRoute", "interaction", "mcpOAuthStore", "memoryStore", "modelLifecycle", "modelProvider",
		"onlineEvaluator", "requestTransform", "resource", "sandboxProvider", "sessionStore",
		"skillSource", "spanExporter", "tokenCounter", "tokenObserver", "tokenScope", "toolSelector",
	}
	if !slices.Equal(gotKinds, wantKinds) {
		t.Fatalf("binding kinds mismatch:\n got %v\nwant %v", gotKinds, wantKinds)
	}
	assertProviderDispatches(t, reg, &events)
}

// assertProviderDispatches verifies typed wire round-tripping across single-op and multi-op providers.
func assertProviderDispatches(t *testing.T, reg *Registry, events *[]string) {
	t.Helper()
	prep := invokeProvider(t, reg, "modelLifecycle", "default", "model.before", map[string]any{"model_id": "m1"}).(map[string]any)
	streamed := invokeProvider(t, reg, "modelProvider", "local", "model.stream", prep).(map[string]any)
	if streamed["text"] != "echo:m1:true" {
		t.Fatalf("modelProvider got %+v", streamed)
	}
	after := invokeProvider(t, reg, "modelLifecycle", "default", "model.after", streamed).(map[string]any)
	if after["text"] != "echo:m1:true!" {
		t.Fatalf("modelLifecycle.after got %+v", after)
	}
	invokeProvider(t, reg, "sessionStore", "default", "store.session.put", map[string]any{"session": map[string]any{"id": "s1"}})
	gotSess := invokeProvider(t, reg, "sessionStore", "default", "store.session.get", map[string]any{"session_id": "s1"}).(map[string]any)
	if gotSess["session"].(map[string]any)["id"] != "s1" {
		t.Fatalf("sessionStore.get got %+v", gotSess)
	}
	gotCred := invokeProvider(t, reg, "credentialProvider", "default", "credential.resolve", map[string]any{"audience": "api"}).(map[string]any)
	if gotCred["credential"] != "secret:api" {
		t.Fatalf("credentials got %+v", gotCred)
	}
	gotCustom := invokeProvider(t, reg, "customStore", "records", "store.custom", map[string]any{"store": "records", "method": "read"}).(map[string]any)
	if gotCustom["result"] != "custom:read" {
		t.Fatalf("customStore got %+v", gotCustom)
	}
	enc := invokeProvider(t, reg, "durabilityCodec", "default", "store.durability.encode", map[string]any{"value": map[string]any{"ok": 1}}).(map[string]any)
	dec := invokeProvider(t, reg, "durabilityCodec", "default", "store.durability.decode", enc).(map[string]any)
	if dec["value"].(map[string]any)["ok"].(float64) != 1 {
		t.Fatalf("durabilityCodec round-trip got %+v", dec)
	}
	invokeProvider(t, reg, "mcpOAuthStore", "default", "store.mcp_oauth.put_token", map[string]any{"user_id": "u1", "server_id": "github", "token": map[string]any{"access_token": "tok-1"}})
	gotTok := invokeProvider(t, reg, "mcpOAuthStore", "default", "store.mcp_oauth.get_token", map[string]any{"user_id": "u1", "server_id": "github"}).(map[string]any)
	if gotTok["token"].(map[string]any)["access_token"] != "tok-1" {
		t.Fatalf("mcpOAuthStore.get_token got %+v", gotTok)
	}
	gotFlow := invokeProvider(t, reg, "mcpOAuthStore", "default", "store.mcp_oauth.pop_flow", map[string]any{"state": "st1"}).(map[string]any)
	if gotFlow["unsupported"] != true {
		t.Fatalf("expected omitted pop_flow to report unsupported=true, got %+v", gotFlow)
	}
	invokeProvider(t, reg, "spanExporter", "default", "telemetry.export", map[string]any{"spans": []map[string]any{{"name": "s"}}})
	invokeProvider(t, reg, "spanExporter", "default", "telemetry.shutdown", nil)
	if !slices.Contains(*events, "spans:1") || !slices.Contains(*events, "telemetry.shutdown") {
		t.Fatalf("expected telemetry events, got %v", *events)
	}
}

// TestLifecycleNamespacePackageDefaultAndValidation verifies dynamic DefaultRegistry lookup, optional defaults, and duplicate rejection.
func TestLifecycleNamespacePackageDefaultAndValidation(t *testing.T) {
	ResetDefaultRegistry()
	defer ResetDefaultRegistry()

	Lifecycle.OutputPolicy(OutputPolicy{Thinking: true})
	Lifecycle.BeforeModel(func(_ context.Context, _ ModelContext, req ModelCallRequest) (ModelCallRequest, error) {
		return req, nil
	})
	Lifecycle.SessionStore(SessionStoreHooks{})
	manifest, err := DefaultRegistry().BuildManifest(nil)
	if err != nil {
		t.Fatalf("BuildManifest: %v", err)
	}
	if manifest.Capabilities.OutputPolicy == nil || !manifest.Capabilities.OutputPolicy.Thinking || DefaultRegistry().HookCount(PhaseBeforeModel) != 1 {
		t.Fatalf("unexpected default lifecycle state: %+v", manifest.Capabilities)
	}
	gotJournal := invokeProvider(t, DefaultRegistry(), "sessionStore", "default", "store.session.get_journal", map[string]any{"session_id": "s", "key": "k"}).(map[string]any)
	if gotJournal["found"] != false {
		t.Fatalf("expected default found=false, got %+v", gotJournal)
	}

	// Duplicate provider registrations must fail manifest compilation.
	Lifecycle.SessionStore(SessionStoreHooks{})
	if _, err := DefaultRegistry().BuildManifest(nil); err == nil || !strings.Contains(err.Error(), "duplicate provider") {
		t.Fatalf("expected duplicate provider error, got %v", err)
	}
}
