// Unit tests covering AgentRuntimePrincipal hooks, reserved _harnest* state guards,
// cloud/thinking ModelConfig IR emission, agent token/output policy IR emission,
// RegisterModelProvider bridge wiring, and RemoteAgent/A2AClient helpers.
package harnest_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/unit"
)

// TestHTTPAgentRuntimePrincipalAndLegacyCompat verifies both AgentRuntimePrincipal and *AuthPrincipal work on PhaseHTTPAgentPrincipal.
func TestHTTPAgentRuntimePrincipalAndLegacyCompat(t *testing.T) {
	reg := harnest.NewRegistry()
	reg.HTTPAgentRuntimePrincipal(func(_ context.Context, _ *harnest.HTTPHookContext) (*harnest.AgentRuntimePrincipal, error) {
		return &harnest.AgentRuntimePrincipal{
			Subject:     "svc:agent",
			Permissions: []string{"tool:read"},
			Scopes:      []string{"docs"},
		}, nil
	})
	reg.HTTPAgentPrincipal(func(_ context.Context, _ *harnest.HTTPHookContext) (*harnest.AuthPrincipal, error) {
		return &harnest.AuthPrincipal{UserID: "user-1"}, nil
	})
	resp := reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseHTTPAgentPrincipal})
	// Runtime principal must be recorded separately from caller AuthPrincipal.
	if resp.AgentPrincipal == nil || resp.AgentPrincipal.Subject != "svc:agent" || !resp.AgentPrincipal.HasPermission("tool:read") {
		t.Fatalf("unexpected AgentPrincipal: %+v", resp.AgentPrincipal)
	}
	if resp.Principal == nil || resp.Principal.UserID != "user-1" {
		t.Fatalf("unexpected legacy Principal: %+v", resp.Principal)
	}
}

// TestReservedHarnestStateKeysRejected verifies local state writes and deletes reject _harnest* keys atomically.
func TestReservedHarnestStateKeysRejected(t *testing.T) {
	reg := harnest.ResetDefaultRegistry()
	store := &memSessionStore{sessions: map[string]*harnest.SessionRecord{}, journal: map[string]any{}}
	reg.RegisterSessionStore(store)
	tool := harnest.Tool("state_guard", "Verify reserved key rejection", func(ctx *unit.Ctx, _ struct{}) (any, error) {
		if err := ctx.Session().Set("_harnest_secret", "nope"); err == nil {
			t.Fatalf("expected state.set _harnest* rejection")
		}
		if err := ctx.Session().Update(map[string]any{"ok": "skip", "_harnest_internal": true}); err == nil {
			t.Fatalf("expected state.update _harnest* rejection")
		}
		if err := ctx.Session().Delete("_harnest_meta"); err == nil {
			t.Fatalf("expected state.delete _harnest* rejection")
		}
		if err := ctx.Session().SetServer("_harnest_token", "nope"); err == nil {
			t.Fatalf("expected state.server_set _harnest* rejection")
		}
		if err := ctx.Session().DeleteServer("_harnest_token"); err == nil {
			t.Fatalf("expected state.server_delete _harnest* rejection")
		}
		return map[string]any{"checked": true}, nil
	})
	agent := harnest.NewAgent(harnest.AgentConfig{Name: "guard_agent", Instruction: "Check.", Tools: []*harnest.ToolDef{tool}})
	srv, err := reg.StartServer(context.Background(), agent, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("StartServer failed: %v", err)
	}
	defer srv.Shutdown(context.Background())
	callBridgeTool(t, srv.Addr(), "state_guard", "")
	// Atomic validation must prevent sibling keys in the rejected state.update from persisting.
	if rec := store.sessions["s1"]; rec != nil && rec.State["ok"] != nil {
		t.Fatalf("expected rejected state.update not to persist sibling key, got %+v", rec.State)
	}
}

// TestCloudModelAndAgentPoliciesInIR verifies cloud/thinking model fields and agent token/output policies emit into IR and describe.app.
func TestCloudModelAndAgentPoliciesInIR(t *testing.T) {
	reg := harnest.NewRegistry()
	model := harnest.BedrockModel("anthropic.claude-sonnet", func(c *harnest.ModelConfig) {
		c.ThinkingEnabled = harnest.Bool(true)
		c.ThinkingBudget = harnest.Int(2048)
		c.ProviderPackage = "bedrock-pkg"
		c.AzureDeployment = "az-dep"
		c.AzureAPIVersion = "2025-01-01"
		c.BedrockRegion = "us-east-1"
		c.VertexProject = "gcp-proj"
		c.VertexLocation = "us-central1"
		c.CredentialsFile = "/var/run/creds/vertex.json"
	})
	pol := harnest.DefaultOutputPolicy()
	pol.AgentMetadataMode = harnest.AgentMetadataModeRaw
	agent := harnest.NewAgent(harnest.AgentConfig{
		Name:         "cloud_agent",
		Instruction:  "Work.",
		Model:        model,
		TokenPolicy:  &harnest.TokenPolicy{MaxInputTokens: 4000, MaxOutputTokens: 1000, MaxTotalTokens: 5000, KeepRecentTurns: 6, MaxToolResultChars: 2048, OnExceed: "truncate", DryRun: true},
		OutputPolicy: &pol,
	})
	desc, err := reg.BuildAppDescription(agent)
	if err != nil {
		t.Fatalf("BuildAppDescription failed: %v", err)
	}
	assertCloudModelIR(t, desc.Models["bedrock"])
	assertAgentPolicyIR(t, desc.Agents["cloud_agent"])
}

// assertOptString verifies an optional *string IR field equals want.
func assertOptString(t *testing.T, field string, got *string, want string) {
	t.Helper()
	// Fail clearly when pointer is nil or disagrees with expected value.
	if got == nil || *got != want {
		t.Fatalf("%s = %v, want %q", field, got, want)
	}
}

// assertOptInt verifies an optional *int IR field equals want.
func assertOptInt(t *testing.T, field string, got *int, want int) {
	t.Helper()
	// Fail clearly when pointer is nil or disagrees with expected value.
	if got == nil || *got != want {
		t.Fatalf("%s = %v, want %d", field, got, want)
	}
}

// assertOptBool verifies an optional *bool IR field equals want.
func assertOptBool(t *testing.T, field string, got *bool, want bool) {
	t.Helper()
	// Fail clearly when pointer is nil or disagrees with expected value.
	if got == nil || *got != want {
		t.Fatalf("%s = %v, want %t", field, got, want)
	}
}

// assertCloudModelIR checks all 8 cloud and thinking fields on the emitted IRModelSpec.
func assertCloudModelIR(t *testing.T, m harnest.IRModelSpec) {
	t.Helper()
	assertOptBool(t, "thinkingEnabled", m.ThinkingEnabled, true)
	assertOptInt(t, "thinkingBudget", m.ThinkingBudget, 2048)
	assertOptString(t, "providerPackage", m.ProviderPackage, "bedrock-pkg")
	assertOptString(t, "bedrockRegion", m.BedrockRegion, "us-east-1")
	assertOptString(t, "azureDeployment", m.AzureDeployment, "az-dep")
	assertOptString(t, "azureApiVersion", m.AzureAPIVersion, "2025-01-01")
	assertOptString(t, "vertexProject", m.VertexProject, "gcp-proj")
	assertOptString(t, "vertexLocation", m.VertexLocation, "us-central1")
	assertOptString(t, "credentialsFile", m.CredentialsFile, "/var/run/creds/vertex.json")
}

// assertAgentPolicyIR checks emitted tokenPolicy and outputPolicy blocks on IRAgentSpec.
func assertAgentPolicyIR(t *testing.T, a harnest.IRAgentSpec) {
	t.Helper()
	if a.TokenPolicy == nil || a.OutputPolicy == nil {
		t.Fatalf("expected non-nil tokenPolicy and outputPolicy: %+v", a)
	}
	assertOptInt(t, "maxTotalTokens", a.TokenPolicy.MaxTotalTokens, 5000)
	assertOptInt(t, "keepRecentTurns", a.TokenPolicy.KeepRecentTurns, 6)
	assertOptInt(t, "maxToolResultChars", a.TokenPolicy.MaxToolResultChars, 2048)
	assertOptString(t, "onExceed", a.TokenPolicy.OnExceed, "truncate")
	assertOptBool(t, "dryRun", a.TokenPolicy.DryRun, true)
	assertOptBool(t, "subagentMessages", a.OutputPolicy.SubagentMessages, false)
	assertOptString(t, "agentMetadataMode", a.OutputPolicy.AgentMetadataMode, harnest.AgentMetadataModeRaw)
}

// TestModelProviderBridgeAndCapabilities verifies RegisterModelProvider is advertised in capabilities and invoked by /model/stream.
func TestModelProviderBridgeAndCapabilities(t *testing.T) {
	reg := harnest.NewRegistry()
	called := false
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer sseSrv.Close()
	reg.RegisterModelProvider("acme", harnest.ModelProviderFunc(func(cfg harnest.ModelConfig) (*harnest.Model, error) {
		called = true
		cfg.BaseURL = sseSrv.URL
		cfg.AllowEmptyAPIKey = true
		return harnest.NewModel(cfg), nil
	}))
	manifest, err := reg.BuildManifest(nil)
	if err != nil || !reflect.DeepEqual(manifest.Capabilities.ModelProviders, []string{"acme"}) {
		t.Fatalf("expected modelProviders=[acme], got %+v (err=%v)", manifest.Capabilities.ModelProviders, err)
	}
	srv, err := reg.StartServer(context.Background(), nil, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("StartServer failed: %v", err)
	}
	defer srv.Shutdown(context.Background())
	body := `{"model_id":"dynamic","model":{"provider":"acme","model":"acme-1","api_style":"chat_completions"},"messages":[{"role":"user","text":"hello"}]}`
	resp, err := http.Post("http://"+srv.Addr()+"/model/stream", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /model/stream: %v", err)
	}
	defer resp.Body.Close()
	if !called {
		t.Fatalf("expected registered ModelProvider to be invoked for inline model config")
	}
}

// TestRemoteAgentAndA2AClient exercises RemoteAgent Audience/Scopes, AsTool/AsNode graph lowering, and A2AClient send/stream/cancel.
func TestRemoteAgentAndA2AClient(t *testing.T) {
	a2aSrv := httptest.NewServer(http.HandlerFunc(handleFakeA2A))
	defer a2aSrv.Close()

	// Non-loopback plain HTTP endpoints must be rejected unless AllowInsecure is set.
	if _, err := harnest.NewA2AClient("http://remote.example.com/a2a"); err == nil {
		t.Fatalf("expected plain HTTP non-loopback rejection")
	}
	client, err := harnest.NewA2AClient(a2aSrv.URL)
	if err != nil {
		t.Fatalf("NewA2AClient failed: %v", err)
	}
	assertA2AClientOps(t, client)

	reg := harnest.NewRegistry()
	remote := harnest.NewRemoteAgent(harnest.RemoteAgentConfig{
		Name:     "billing_remote",
		URL:      a2aSrv.URL,
		Audience: "billing-api",
		Scopes:   []string{"invoices:read"},
	})
	if remote.Config().Audience != "billing-api" || !reflect.DeepEqual(remote.Config().Scopes, []string{"invoices:read"}) {
		t.Fatalf("unexpected remote audience/scopes: %+v", remote.Config())
	}
	graph := harnest.NewGraph(harnest.GraphConfig{
		Name:  "remote_graph",
		Nodes: map[string]any{"billing": remote},
		Edges: []harnest.GraphEdge{harnest.Edge(harnest.START, "billing"), harnest.Edge("billing", harnest.END)},
	})
	manifest, err := reg.BuildManifest(graph)
	if err != nil || manifest.IR.Graphs["remote_graph"].Nodes["billing"].Kind != "unit" {
		t.Fatalf("expected RemoteAgent lowered as unit graph node, got %+v (err=%v)", manifest, err)
	}
	_ = remote.AsTool()
}

// assertA2AClientOps checks Send, SendStream, Cancel, and A2AResult.Terminal/AsMap against the mock A2A endpoint.
func assertA2AClientOps(t *testing.T, client *harnest.A2AClient) {
	t.Helper()
	res, err := client.Send(context.Background(), harnest.A2ASendRequest{Input: "hello", Token: "tok"})
	if err != nil || !res.Terminal() || res.Text != "done:hello" || res.AsMap()["taskId"] != "t-1" {
		t.Fatalf("unexpected Send result: %+v (err=%v)", res, err)
	}
	var updates []harnest.A2AUpdate
	streamRes, err := client.SendStream(context.Background(), harnest.A2ASendRequest{Input: "go"}, func(u harnest.A2AUpdate) {
		updates = append(updates, u)
	})
	if err != nil || len(updates) != 2 || streamRes.State != "completed" {
		t.Fatalf("unexpected SendStream result: %+v updates=%+v err=%v", streamRes, updates, err)
	}
	if err := client.Cancel(context.Background(), "t-1", "tok"); err != nil {
		t.Fatalf("Cancel failed: %v", err)
	}
}

// handleFakeA2A serves deterministic JSON-RPC 2.0 responses for message/send, message/stream, and tasks/cancel.
func handleFakeA2A(w http.ResponseWriter, r *http.Request) {
	var rpc map[string]any
	_ = json.NewDecoder(r.Body).Decode(&rpc)
	switch rpc["method"] {
	case "message/stream":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"result\":{\"id\":\"t-1\",\"status\":{\"state\":\"working\"}}}\n\n"))
		_, _ = w.Write([]byte("data: {\"result\":{\"id\":\"t-1\",\"status\":{\"state\":\"completed\"},\"parts\":[{\"kind\":\"text\",\"text\":\"streamed\"}]}}\n\n"))
	case "tasks/cancel":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"id":"t-1","status":{"state":"canceled"}}}`))
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"id":"t-1","contextId":"c-1","status":{"state":"completed"},"parts":[{"kind":"text","text":"done:hello"}]}}`))
	}
}

// TestPrivateInputIREmission verifies harnest.PrivateInput sets options.privateInput in emitted IR.
func TestPrivateInputIREmission(t *testing.T) {
	reg := harnest.NewRegistry()
	priv := harnest.PrivateInput[struct {
		Secret string `json:"secret"`
	}]("collect_secret", "Collect one-shot secret")
	reg.RegisterTool(priv)
	agent := harnest.NewAgent(harnest.AgentConfig{Name: "secret_agent", Instruction: "Ask.", Tools: []*harnest.ToolDef{priv}})
	manifest, err := reg.BuildManifest(agent)
	// Require clean manifest lowering for PrivateInput tool.
	if err != nil {
		t.Fatalf("BuildManifest failed: %v", err)
	}
	spec := manifest.IR.Tools["collect_secret"]
	// Options must be emitted even when PrivateInput is the only flag alongside ClientTool.
	if spec.Options == nil || !spec.Options.PrivateInput || !spec.Options.ClientTool {
		t.Fatalf("expected options.privateInput=true and clientTool=true, got %+v", spec.Options)
	}
	raw, err := json.Marshal(spec)
	if err != nil || !strings.Contains(string(raw), `"privateInput":true`) {
		t.Fatalf("expected JSON privateInput:true, got %s (err=%v)", raw, err)
	}
}

// TestOutputPolicyEffectiveAgentMetadataMode checks legacy bool fallback and explicit mode overrides.
func TestOutputPolicyEffectiveAgentMetadataMode(t *testing.T) {
	cases := []struct {
		name   string
		policy harnest.OutputPolicy
		want   string
	}{
		{"default suppress", harnest.DefaultOutputPolicy(), harnest.AgentMetadataModeSuppress},
		{"legacy true normalized", harnest.OutputPolicy{AgentMetadata: true}, harnest.AgentMetadataModeNormalized},
		{"explicit suppress overrides legacy", harnest.OutputPolicy{AgentMetadata: true, AgentMetadataMode: harnest.AgentMetadataModeSuppress}, harnest.AgentMetadataModeSuppress},
		{"explicit raw trimmed", harnest.OutputPolicy{AgentMetadataMode: " RAW "}, harnest.AgentMetadataModeRaw},
		{"explicit normalized", harnest.OutputPolicy{AgentMetadataMode: harnest.AgentMetadataModeNormalized}, harnest.AgentMetadataModeNormalized},
	}
	for _, tc := range cases {
		// Verify each mode combination matches contract.OutputPolicy semantics.
		if got := tc.policy.EffectiveAgentMetadataMode(); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestDeferredModelAndIsCompiling checks compile-time placeholder emission, fail-closed Resolve, and runtime caching.
func TestDeferredModelAndIsCompiling(t *testing.T) {
	calls := 0
	dm := harnest.NewDeferredModel(harnest.ModelConfig{ID: "deferred", Provider: "openai", Model: "placeholder-m"}, func() (*harnest.Model, error) {
		calls++
		return harnest.NewModel(harnest.ModelConfig{ID: "deferred", Provider: "openai", Model: "live-m"}), nil
	})
	t.Setenv("HARNEST_COMPILING", "1")
	if !harnest.IsCompiling() {
		t.Fatalf("expected IsCompiling()=true when HARNEST_COMPILING=1")
	}
	// Resolve must fail closed during compile mode without calling the factory.
	if _, err := dm.Resolve(); err == nil || calls != 0 {
		t.Fatalf("expected fail-closed Resolve during compile, calls=%d err=%v", calls, err)
	}
	placeholder, err := dm.Model()
	if err != nil || placeholder.Config().Model != "placeholder-m" || calls != 0 {
		t.Fatalf("expected placeholder model without factory call, got %+v calls=%d err=%v", placeholder, calls, err)
	}
	t.Setenv("HARNEST_COMPILING", "0")
	assertDeferredRuntimeResolve(t, dm, &calls)
}

// assertDeferredRuntimeResolve checks runtime factory execution, caching, and nil guards on DeferredModel.
func assertDeferredRuntimeResolve(t *testing.T, dm *harnest.DeferredModel, calls *int) {
	t.Helper()
	if harnest.IsCompiling() {
		t.Fatalf("expected IsCompiling()=false when HARNEST_COMPILING=0")
	}
	first, err := dm.Model()
	second, err2 := dm.Resolve()
	if err != nil || err2 != nil || first != second || *calls != 1 || first.Config().Model != "live-m" {
		t.Fatalf("expected single cached runtime resolve, calls=%d err=%v err2=%v", *calls, err, err2)
	}
	var nilDM *harnest.DeferredModel
	if _, err := nilDM.Resolve(); err == nil {
		t.Fatalf("expected error on nil DeferredModel.Resolve")
	}
	if _, err := harnest.NewDeferredModel(harnest.ModelConfig{}, nil).Resolve(); err == nil {
		t.Fatalf("expected error on nil factory")
	}
	if _, err := harnest.NewDeferredModel(harnest.ModelConfig{}, func() (*harnest.Model, error) { return nil, nil }).Resolve(); err == nil {
		t.Fatalf("expected error on nil factory return")
	}
}

type learningSkillSource struct {
	outcomes []bool
	proposed bool
	lastName string
	lastWhy  string
}

// ListSkills satisfies harnest.SkillSource for learning callback tests.
func (s *learningSkillSource) ListSkills(context.Context, string, string, int) (harnest.SkillPage, error) {
	return harnest.SkillPage{}, nil
}

// LoadSkill satisfies harnest.SkillSource for learning callback tests.
func (s *learningSkillSource) LoadSkill(context.Context, string, string) (harnest.SkillDocument, error) {
	return harnest.SkillDocument{}, nil
}

// LoadSkillResource satisfies harnest.SkillSource for learning callback tests.
func (s *learningSkillSource) LoadSkillResource(context.Context, string, string, string) (harnest.SkillResource, error) {
	return harnest.SkillResource{}, nil
}

// SkillRecordOutcome records invocation success flags for skill learning assertions.
func (s *learningSkillSource) SkillRecordOutcome(_ context.Context, successful bool) error {
	s.outcomes = append(s.outcomes, successful)
	return nil
}

// SkillPropose captures proposal metadata and returns the configured acceptance flag.
func (s *learningSkillSource) SkillPropose(_ context.Context, name, reason string) (bool, error) {
	s.lastName = name
	s.lastWhy = reason
	return s.proposed, nil
}

// TestUnitRunnerSkillLearningCallbacks verifies local SkillLearning callback dispatch including proposed=false fidelity.
func TestUnitRunnerSkillLearningCallbacks(t *testing.T) {
	reg := harnest.ResetDefaultRegistry()
	learner := &learningSkillSource{proposed: false}
	reg.RegisterSkillSource("learn", learner)
	var gotProposed bool
	tool := harnest.Tool("skill_learn", "Exercise skill learning callbacks", func(ctx *unit.Ctx, _ struct{}) (any, error) {
		if err := ctx.Skills().RecordOutcome(true); err != nil {
			return nil, err
		}
		var err error
		gotProposed, err = ctx.Skills().Propose("triage", "repeated steps")
		return map[string]any{"proposed": gotProposed}, err
	})
	agent := harnest.NewAgent(harnest.AgentConfig{Name: "learn_agent", Instruction: "Learn.", Tools: []*harnest.ToolDef{tool}})
	srv, err := reg.StartServer(context.Background(), agent, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("StartServer failed: %v", err)
	}
	defer srv.Shutdown(context.Background())
	callBridgeTool(t, srv.Addr(), "skill_learn", "")
	// Confirm explicit proposed=false is preserved instead of defaulting to true.
	if len(learner.outcomes) != 1 || !learner.outcomes[0] || learner.lastName != "triage" || learner.lastWhy != "repeated steps" || gotProposed {
		t.Fatalf("unexpected skill learning result: outcomes=%v name=%q reason=%q proposed=%v", learner.outcomes, learner.lastName, learner.lastWhy, gotProposed)
	}
}
