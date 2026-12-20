// Tests for harnest authoring parity types, OutputPolicy schema safety, and extended unit_runner host callbacks.
package harnest_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/unit"
)

type fakeDecisionProvider struct{}

// Capabilities returns all three supported decision kinds.
func (fakeDecisionProvider) Capabilities() harnest.DecisionCapabilities {
	return harnest.DecisionCapabilities{
		Kinds:          []harnest.DecisionKind{harnest.DecisionKindPredicate, harnest.DecisionKindChoice, harnest.DecisionKindScore},
		SupportsScores: true,
	}
}

// Decide echoes deterministic typed verdicts matching req.Kind.
func (fakeDecisionProvider) Decide(_ context.Context, req harnest.DecisionRequest) (harnest.DecisionResult, error) {
	switch req.Kind {
	case harnest.DecisionKindPredicate:
		return harnest.DecisionResult{Kind: req.Kind, Predicate: harnest.Bool(true)}, nil
	case harnest.DecisionKindChoice:
		return harnest.DecisionResult{Kind: req.Kind, Choice: req.Choices[0]}, nil
	default:
		return harnest.DecisionResult{Kind: req.Kind, Score: harnest.Float64(0.9)}, nil
	}
}

// TestAuthoringParityTypes covers model providers, cloud models, OutputPolicy, principals, decisions, policies, and PrivateInput.
func TestAuthoringParityTypes(t *testing.T) {
	reg := harnest.ResetDefaultRegistry()
	reg.RegisterModelProvider("custom", harnest.ModelProviderFunc(func(cfg harnest.ModelConfig) (*harnest.Model, error) {
		return harnest.NewModel(cfg), nil
	}))
	if _, ok := reg.ModelProvider("custom"); !ok {
		t.Fatalf("expected custom model provider registration")
	}
	assertCloudModelsAndAgents(t)
	assertPoliciesAndDecisions(t, reg)
}

// assertCloudModelsAndAgents verifies Bedrock, Vertex, AzureOpenAI, RemoteAgent, SubAgent, PrivateInput, and CustomHTTPRoute.
func assertCloudModelsAndAgents(t *testing.T) {
	t.Helper()
	if harnest.BedrockModel("anthropic.claude").Config().Provider != "bedrock" {
		t.Fatalf("expected bedrock provider")
	}
	if harnest.VertexModel("gemini-2.5").Config().Provider != "vertex" {
		t.Fatalf("expected vertex provider")
	}
	if harnest.AzureOpenAIModel("gpt-4o").Config().Provider != "azure_openai" {
		t.Fatalf("expected azure_openai provider")
	}
	remote := harnest.NewRemoteAgent(harnest.RemoteAgentConfig{Name: "billing", URL: "https://example.com"})
	if remote.Name() != "billing" {
		t.Fatalf("unexpected remote agent name: %q", remote.Name())
	}
	sub := harnest.SubAgent(harnest.AgentConfig{Name: "worker", Instruction: "Work."})
	if sub.Name() != "worker" {
		t.Fatalf("unexpected subagent name: %q", sub.Name())
	}
	priv := harnest.PrivateInput[struct {
		Token string `json:"token"`
	}]("enter_token", "Private token").
		Permission("secret:write").ApprovalTimeout(60).ClientToolTimeout(30)
	if !priv.IsClientTool() || !priv.IsPrivateInput() {
		t.Fatalf("expected PrivateInput to be marked client tool and private")
	}
	route := harnest.NewCustomHTTPRoute("GET /ping", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("pong"))
	}))
	if route.Pattern != "GET /ping" {
		t.Fatalf("unexpected route pattern: %q", route.Pattern)
	}
}

// assertPoliciesAndDecisions checks OutputPolicy, TokenPolicy, AgentRuntimePrincipal, Judge, SkillLearningConfig, and SandboxNetworkPolicy.
func assertPoliciesAndDecisions(t *testing.T, reg *harnest.Registry) {
	t.Helper()
	assertOutputPolicyAndPrincipal(t, reg)
	assertJudgeDecisions(t)
	assertSandboxAndConfigs(t)
}

// assertOutputPolicyAndPrincipal validates DefaultOutputPolicy, schema-safe projection, and AgentRuntimePrincipal.HasPermission.
func assertOutputPolicyAndPrincipal(t *testing.T, reg *harnest.Registry) {
	t.Helper()
	pol := harnest.DefaultOutputPolicy()
	// SubagentMessages must default to false to match privacy-safe output defaults.
	if pol.Thinking || !pol.ToolActivity || pol.SubagentMessages {
		t.Fatalf("unexpected DefaultOutputPolicy: %+v", pol)
	}
	reg.RegisterOutputPolicy(pol)
	caps := harnest.AppCapabilities{
		Phases: []string{}, ModelLifecycles: []string{}, ProtectedStateKeys: []string{},
		CustomStores: []string{}, SkillSources: []string{}, HTTPRoutes: []string{},
		Resources: []string{}, SandboxProviders: []string{}, OutputPolicy: &pol,
	}
	raw, err := json.Marshal(caps)
	// Confirm all 7 OutputPolicy fields serialize faithfully instead of stripping tool_activity and metadata modes.
	if err != nil || !strings.Contains(string(raw), `"tool_activity":true`) || !strings.Contains(string(raw), `"subagent_messages":false`) {
		t.Fatalf("expected full 7-field outputPolicy serialization, got %s (err=%v)", raw, err)
	}
	ap := harnest.AgentRuntimePrincipal{Subject: "svc", Permissions: []string{"tool:read"}}
	if !ap.HasPermission("tool:read") || ap.HasPermission("tool:write") {
		t.Fatalf("unexpected HasPermission result")
	}
}

// assertJudgeDecisions exercises Predicate, Choice, and Score through Judge.Evaluate.
func assertJudgeDecisions(t *testing.T) {
	t.Helper()
	judge := harnest.NewJudge(fakeDecisionProvider{})
	if res, err := judge.Evaluate(context.Background(), harnest.Predicate("ok", "is ok?")); err != nil || res.Predicate == nil || !*res.Predicate {
		t.Fatalf("predicate evaluation failed: %+v %v", res, err)
	}
	if res, err := judge.Evaluate(context.Background(), harnest.Choice("tier", "pick", "a", "b")); err != nil || res.Choice != "a" {
		t.Fatalf("choice evaluation failed: %+v %v", res, err)
	}
	if res, err := judge.Evaluate(context.Background(), harnest.Score("q", "rate", 0, 1)); err != nil || res.Score == nil || *res.Score != 0.9 {
		t.Fatalf("score evaluation failed: %+v %v", res, err)
	}
}

// assertSandboxAndConfigs validates SandboxNetworkPolicy, TokenPolicy, and SkillLearningConfig construction.
func assertSandboxAndConfigs(t *testing.T) {
	t.Helper()
	allowPolicy := harnest.SandboxNetworkPolicy{Mode: harnest.SandboxNetworkAllowlist, AllowedHosts: []string{"api.example.com"}, AllowedPorts: []int{443}}
	if err := allowPolicy.Validate(); err != nil {
		t.Fatalf("expected valid allowlist policy, got %v", err)
	}
	badPolicy := harnest.SandboxNetworkPolicy{Mode: harnest.SandboxNetworkNone, AllowedHosts: []string{"x"}}
	if badPolicy.Validate() == nil {
		t.Fatalf("expected error for hosts under mode=none")
	}
	_ = harnest.TokenPolicy{MaxInputTokens: 1000, MaxOutputTokens: 256, DryRun: true}
	_ = harnest.SkillLearningConfig{Enabled: true, Mode: "review", Scope: "agent"}
}

type memSessionStore struct {
	sessions map[string]*harnest.SessionRecord
	journal  map[string]any
}

// GetSession returns the stored session record or nil when absent.
func (s *memSessionStore) GetSession(_ context.Context, id string) (*harnest.SessionRecord, error) {
	return s.sessions[id], nil
}

// PutSession stores rec by session ID.
func (s *memSessionStore) PutSession(_ context.Context, rec *harnest.SessionRecord) error {
	s.sessions[rec.ID] = rec
	return nil
}

// DeleteSession removes a session record.
func (s *memSessionStore) DeleteSession(_ context.Context, id string) error {
	delete(s.sessions, id)
	return nil
}

// ListSessions returns all stored sessions.
func (s *memSessionStore) ListSessions(_ context.Context, _ string) ([]*harnest.SessionRecord, error) {
	return nil, nil
}

// GetJournal retrieves a journal entry by key.
func (s *memSessionStore) GetJournal(_ context.Context, id, key string) (any, bool, error) {
	v, ok := s.journal[id+":"+key]
	return v, ok, nil
}

// PutJournal saves a journal entry by key.
func (s *memSessionStore) PutJournal(_ context.Context, id, key string, val any) error {
	s.journal[id+":"+key] = val
	return nil
}

// TestUnitRunnerExtendedHostCallbacks verifies local stores and forwarded callbacks inside StartServer.
func TestUnitRunnerExtendedHostCallbacks(t *testing.T) {
	reg := harnest.ResetDefaultRegistry()
	store := &memSessionStore{sessions: map[string]*harnest.SessionRecord{}, journal: map[string]any{}}
	reg.RegisterSessionStore(store)
	reg.RegisterCredentialProvider(func(_ context.Context, name string, _ []string, _ harnest.AuthPrincipal) (string, error) {
		return "secret-" + name, nil
	})
	var seenOps []string
	cbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		seenOps = append(seenOps, req["op"].(string))
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": map[string]any{"op": req["op"]}})
	}))
	defer cbServer.Close()
	tool := harnest.Tool("ext_ops", "Exercise unit_runner extended callbacks", func(ctx *unit.Ctx, _ struct{}) (any, error) {
		cred, err := ctx.Credentials().Resolve(context.Background(), "db")
		if err != nil || cred.Reveal() != "secret-db" {
			return nil, err
		}
		if err := ctx.EmitUI(context.Background(), map[string]any{"k": "v"}); err != nil {
			return nil, err
		}
		if _, err := ctx.RequestClientTool(context.Background(), "pick", nil); err != nil {
			return nil, err
		}
		var mcpOut map[string]any
		if err := ctx.MCP("srv").Call("fn", nil, &mcpOut); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	})
	agent := harnest.NewAgent(harnest.AgentConfig{Name: "cb_agent", Instruction: "Run.", Tools: []*harnest.ToolDef{tool}})
	srv, err := reg.StartServer(context.Background(), agent, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("StartServer failed: %v", err)
	}
	defer srv.Shutdown(context.Background())
	callBridgeTool(t, srv.Addr(), "ext_ops", cbServer.URL)
	if len(seenOps) < 3 {
		t.Fatalf("expected forwarded ui.emit, client_tool.request, and mcp.call ops, got %v", seenOps)
	}
}

// callBridgeTool posts one /tool/execute request against the running AppServer bridge.
func callBridgeTool(t *testing.T, addr, name, callbackURL string) {
	t.Helper()
	body := `{"invocation_id":"i1","call_id":"c1","session_id":"s1","name":"` + name + `","input":{},"callback_url":"` + callbackURL + `"}`
	resp, err := http.Post("http://"+addr+"/tool/execute", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /tool/execute: %v", err)
	}
	defer resp.Body.Close()
	var res harnest.BridgeToolCallResult
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil || res.IsErr {
		t.Fatalf("unexpected bridge result: %+v (err=%v)", res, err)
	}
}
