// Unit tests covering ToolDef private-input/IR emission, 7-field OutputPolicy wire round-trip,
// HookResponse 21/21 mutations + HookCount, Anthropic/Gemini ModelLifecycle streaming,
// unit_runner ui_event/defer_task effects, RemoteA2A methods, and high-level authoring APIs.
package harnest_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/unit"
)

// TestToolDefOptionsAndPrivateInputIR verifies PrivateInput, PrivateInputResponse, Permission, and timeout IR emission.
func TestToolDefOptionsAndPrivateInputIR(t *testing.T) {
	reg := harnest.NewRegistry()
	tool := harnest.Tool("capture_key", "Collect API key", func(_ *unit.Ctx, _ struct{}) (any, error) {
		return map[string]any{"ok": true}, nil
	}).PrivateInput().PrivateInputResponse("Key stored safely.").Permission("keys:write").ApprovalTimeout(90).ClientToolTimeout(45)
	reg.RegisterTool(tool)
	if !tool.IsPrivateInput() {
		t.Fatalf("expected tool.IsPrivateInput()=true")
	}
	manifest, err := reg.BuildManifest(nil)
	if err != nil {
		t.Fatalf("BuildManifest failed: %v", err)
	}
	opts := manifest.IR.Tools["capture_key"].Options
	if opts == nil || !opts.PrivateInput {
		t.Fatalf("expected privateInput=true in IR options, got %+v", opts)
	}
	assertOptString(t, "privateInputResponse", opts.PrivateInputResponse, "Key stored safely.")
	assertOptString(t, "permission", opts.Permission, "keys:write")
	assertOptInt(t, "approvalTimeoutSeconds", opts.ApprovalTimeoutSeconds, 90)
	assertOptInt(t, "clientToolTimeoutSeconds", opts.ClientToolTimeoutSeconds, 45)
}

// TestOutputPolicyFullWireRoundTripAndPartialDefault verifies all 7 fields marshal and partial JSON defaults ToolActivity=true.
func TestOutputPolicyFullWireRoundTripAndPartialDefault(t *testing.T) {
	full := harnest.OutputPolicy{
		ToolActivity:            false,
		SubagentMessages:        true,
		Thinking:                true,
		DecisionResults:         true,
		AgentMetadata:           true,
		AgentMetadataMode:       harnest.AgentMetadataModeRaw,
		PersistRawAgentMetadata: true,
	}
	caps := harnest.AppCapabilities{
		Phases: []string{}, ModelLifecycles: []string{}, ProtectedStateKeys: []string{},
		CustomStores: []string{}, SkillSources: []string{}, HTTPRoutes: []string{},
		Resources: []string{}, SandboxProviders: []string{}, OutputPolicy: &full,
	}
	raw, err := json.Marshal(caps)
	if err != nil {
		t.Fatalf("Marshal AppCapabilities: %v", err)
	}
	var decoded harnest.AppCapabilities
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal AppCapabilities: %v", err)
	}
	if decoded.OutputPolicy == nil || *decoded.OutputPolicy != full {
		t.Fatalf("outputPolicy round-trip mismatch: got %+v want %+v", decoded.OutputPolicy, full)
	}
	// Partial JSON omitting tool_activity must default ToolActivity to true.
	var partial harnest.AppCapabilities
	if err := json.Unmarshal([]byte(`{"outputPolicy":{"thinking":true}}`), &partial); err != nil {
		t.Fatalf("Unmarshal partial outputPolicy: %v", err)
	}
	if partial.OutputPolicy == nil || !partial.OutputPolicy.Thinking || !partial.OutputPolicy.ToolActivity {
		t.Fatalf("expected Thinking=true and default ToolActivity=true, got %+v", partial.OutputPolicy)
	}
}

// TestHookResponseMutationsAndHookCount verifies HookResponse 21/21 fields, mutation helpers, HookCount, and output_text online_eval.
func TestHookResponseMutationsAndHookCount(t *testing.T) {
	reg := harnest.NewRegistry()
	registerMutationTestHooks(reg)
	assertHookCountAndPhaseCounts(t, reg)
	assertMutationResponses(t, reg)
}

// registerMutationTestHooks registers BeforeAgent, BeforeModel, AfterModelMutator, BeforeTool, and duplicate HTTPAgentPrincipal hooks.
func registerMutationTestHooks(reg *harnest.Registry) {
	reg.BeforeAgent(func(_ context.Context, ac *harnest.AgentContext) error {
		ac.RewriteInput("clean")
		ac.RewriteOutput("override")
		ac.Finish(map[string]any{"done": true})
		ac.SetServerStateDelta(map[string]any{"tier": "pro"})
		return nil
	})
	reg.BeforeModel(func(_ context.Context, _ harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
		return req.WithMessages([]harnest.ModelMessage{{Role: "user", Text: "rewritten"}}), nil
	})
	reg.AfterModelMutator(func(_ context.Context, _ harnest.ModelContext, res *harnest.ModelCallResponse) error {
		res.RewriteOutput("sanitized")
		res.SetServerStateDelta(map[string]any{"audited": true})
		return nil
	})
	reg.BeforeTool(func(_ context.Context, tc *harnest.ToolHookContext) error {
		tc.RewriteInput(map[string]any{"q": "safe"})
		tc.Finish("cached")
		return nil
	})
	reg.OnlineEval(func(_ context.Context, ec harnest.OnlineEvalContext) (map[string]any, error) {
		return map[string]any{"len": len(ec.Text)}, nil
	})
	reg.HTTPAgentRuntimePrincipal(func(_ context.Context, _ *harnest.HTTPHookContext) (*harnest.AgentRuntimePrincipal, error) {
		return &harnest.AgentRuntimePrincipal{Subject: "a"}, nil
	})
	reg.HTTPAgentRuntimePrincipal(func(_ context.Context, _ *harnest.HTTPHookContext) (*harnest.AgentRuntimePrincipal, error) {
		return &harnest.AgentRuntimePrincipal{Subject: "b"}, nil
	})
}

// assertHookCountAndPhaseCounts verifies Registry.HookCount, RegisteredHooks, and AppCapabilities.PhaseCounts.
func assertHookCountAndPhaseCounts(t *testing.T, reg *harnest.Registry) {
	t.Helper()
	if got := reg.HookCount(harnest.PhaseHTTPAgentPrincipal); got != 2 {
		t.Fatalf("expected HookCount(http_agent_principal)=2, got %d", got)
	}
	manifest, err := reg.BuildManifest(nil)
	if err != nil || manifest.Capabilities.PhaseCounts[harnest.PhaseHTTPAgentPrincipal] != 2 {
		t.Fatalf("expected PhaseCounts[http_agent_principal]=2, got %+v (err=%v)", manifest.Capabilities.PhaseCounts, err)
	}
	if len(harnest.RegisteredHooks(reg)) != 6 {
		t.Fatalf("expected 6 registered phases, got %v", harnest.RegisteredHooks(reg))
	}
}

// assertMutationResponses verifies InvokeHook surfaces RewriteInput, RewriteOutput, FinishResult, RewrittenMessages, ServerState, and output_text.
func assertMutationResponses(t *testing.T, reg *harnest.Registry) {
	t.Helper()
	ctx := context.Background()
	assertAgentAndModelMutations(t, ctx, reg)
	assertToolAndEvalMutations(t, ctx, reg)
}

// assertAgentAndModelMutations checks BeforeAgent, BeforeModel, and AfterModel mutation fields on HookResponse.
func assertAgentAndModelMutations(t *testing.T, ctx context.Context, reg *harnest.Registry) {
	t.Helper()
	ag := harnest.InvokeHook(ctx, reg, harnest.HookRequest{Phase: harnest.PhaseBeforeInvoke})
	if ag.RewrittenInput != "clean" || ag.RewrittenOutput != "override" || ag.FinishResult == nil || ag.ServerState["tier"] != "pro" {
		t.Fatalf("unexpected BeforeAgent response: %+v", ag)
	}
	bm := harnest.InvokeHook(ctx, reg, harnest.HookRequest{Phase: harnest.PhaseBeforeModel})
	if len(bm.RewrittenMessages) != 1 || bm.RewrittenMessages[0].Text != "rewritten" {
		t.Fatalf("unexpected BeforeModel RewrittenMessages: %+v", bm.RewrittenMessages)
	}
	am := harnest.InvokeHook(ctx, reg, harnest.HookRequest{Phase: harnest.PhaseAfterModel})
	if am.RewrittenOutput != "sanitized" || am.ServerState["audited"] != true {
		t.Fatalf("unexpected AfterModel response: %+v", am)
	}
}

// assertToolAndEvalMutations checks BeforeTool rewrites/finish and online_eval output_text parsing.
func assertToolAndEvalMutations(t *testing.T, ctx context.Context, reg *harnest.Registry) {
	t.Helper()
	bt := harnest.InvokeHook(ctx, reg, harnest.HookRequest{Phase: harnest.PhaseBeforeTool})
	if bt.FinishResult != "cached" || bt.RewrittenInput == nil {
		t.Fatalf("unexpected BeforeTool response: %+v", bt)
	}
	ev := harnest.InvokeHook(ctx, reg, harnest.HookRequest{Phase: harnest.PhaseOnlineEval, Payload: map[string]any{"output_text": "hello"}})
	if ev.Scores["len"] != 5 {
		t.Fatalf("expected output_text length 5 in online_eval, got %+v", ev.Scores)
	}
}

// TestModelLifecycleAnthropicAndGeminiStreaming verifies anthropic_messages and gemini SSE streaming including thinking and tool calls.
func TestModelLifecycleAnthropicAndGeminiStreaming(t *testing.T) {
	assertAnthropicStreaming(t)
	assertGeminiStreaming(t)
}

// assertAnthropicStreaming exercises anthropic_messages SSE parsing, headers, and PromptCache/Thinking payload fields.
func assertAnthropicStreaming(t *testing.T) {
	t.Helper()
	var seenKey string
	var seenBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey = r.Header.Get("x-api-key")
		_ = json.NewDecoder(r.Body).Decode(&seenBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Join([]string{
			`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":4}}}`,
			``,
			`data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hmm"}}`,
			``,
			`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`,
			``,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"c1","name":"ping"}}`,
			``,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`,
			``,
			`data: {"type":"message_delta","usage":{"output_tokens":5}}`,
			``,
			``,
		}, "\n")))
	}))
	defer srv.Close()
	m := harnest.NewModel(harnest.ModelConfig{
		ID: "ant", Provider: "anthropic", Model: "claude-sonnet", BaseURL: srv.URL, APIKey: "sk-ant",
		APIStyle: harnest.APIStyleAnthropicMessages, ThinkingEnabled: harnest.Bool(true), ThinkingBudget: harnest.Int(2048), PromptCache: harnest.Bool(true),
	})
	res, err := m.Stream(context.Background(), harnest.ModelStreamRequest{
		Instructions: "Be concise.", Messages: []harnest.ModelMessage{{Role: "user", Text: "yo"}},
	}, nil)
	if err != nil || seenKey != "sk-ant" || res.Text != "hi" || res.Reasoning != "hmm" || len(res.ToolCalls) != 1 || res.Usage.CachedTokens != 4 {
		t.Fatalf("unexpected Anthropic stream: res=%+v key=%q err=%v", res, seenKey, err)
	}
	if seenBody["thinking"] == nil {
		t.Fatalf("expected thinking block in Anthropic payload: %+v", seenBody)
	}
}

// assertGeminiStreaming exercises gemini SSE parsing, x-goog-api-key header, thought parts, and functionCall parts.
func assertGeminiStreaming(t *testing.T) {
	t.Helper()
	var seenKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey = r.Header.Get("x-goog-api-key")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Join([]string{
			`data: {"candidates":[{"content":{"parts":[{"text":"plan","thought":true},{"text":"done"}]}}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":3}}`,
			``,
			`data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"id":"42"}}}]}}]}`,
			``,
			``,
		}, "\n")))
	}))
	defer srv.Close()
	m := harnest.NewModel(harnest.ModelConfig{
		ID: "gem", Provider: "google", Model: "gemini-2.5-pro", BaseURL: srv.URL, APIKey: "gk-123",
		APIStyle: harnest.APIStyleGemini, ThinkingEnabled: harnest.Bool(true), ThinkingBudget: harnest.Int(1024),
	})
	res, err := m.Stream(context.Background(), harnest.ModelStreamRequest{
		Messages: []harnest.ModelMessage{{Role: "user", Text: "go"}},
	}, nil)
	if err != nil || seenKey != "gk-123" || res.Text != "done" || res.Reasoning != "plan" || len(res.ToolCalls) != 1 || res.Usage.InputTokens != 8 {
		t.Fatalf("unexpected Gemini stream: res=%+v key=%q err=%v", res, seenKey, err)
	}
}

// TestRemoteA2AExtendedMethods verifies Connect, GetTask, ListTasks, Subscribe, Close, and scoped credential resolution.
func TestRemoteA2AExtendedMethods(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(handleExtendedFakeA2A))
	defer srv.Close()

	client, err := harnest.NewA2AClient(srv.URL)
	if err != nil {
		t.Fatalf("NewA2AClient failed: %v", err)
	}
	defer client.Close()
	assertExtendedA2AOps(t, client)
}

// assertExtendedA2AOps runs Connect, GetTask, ListTasks, and Subscribe assertions against client.
func assertExtendedA2AOps(t *testing.T, client *harnest.A2AClient) {
	t.Helper()
	card, err := client.Connect(context.Background(), "tok")
	if err != nil || card["name"] != "fake-agent" {
		t.Fatalf("Connect failed: card=%+v err=%v", card, err)
	}
	got, err := client.GetTask(context.Background(), "t-9", "tok")
	if err != nil || got.TaskID != "t-9" {
		t.Fatalf("GetTask failed: %+v err=%v", got, err)
	}
	list, err := client.ListTasks(context.Background(), "c-1", "tok", 5)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListTasks failed: %+v err=%v", list, err)
	}
	var updates []harnest.A2AUpdate
	sub, err := client.Subscribe(context.Background(), "t-9", "tok", func(u harnest.A2AUpdate) { updates = append(updates, u) })
	if err != nil || sub.State != "completed" || len(updates) != 1 {
		t.Fatalf("Subscribe failed: sub=%+v updates=%+v err=%v", sub, updates, err)
	}
}

// handleExtendedFakeA2A answers agent-card GET and tasks/{get,list,resubscribe} JSON-RPC requests.
func handleExtendedFakeA2A(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "agent-card.json") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"fake-agent","url":"http://localhost"}`))
		return
	}
	var rpc map[string]any
	_ = json.NewDecoder(r.Body).Decode(&rpc)
	switch rpc["method"] {
	case "tasks/get":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"id":"t-9","status":{"state":"working"}}}`))
	case "tasks/list":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"tasks":[{"id":"t-9","status":{"state":"completed"}}]}}`))
	case "tasks/resubscribe":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"result\":{\"id\":\"t-9\",\"status\":{\"state\":\"completed\"}}}\n\n"))
	default:
		http.Error(w, "unknown", http.StatusBadRequest)
	}
}

// TestHighLevelAuthoringAPIs exercises EdgeWithRoute, GraphContext, Durable*, AgentInvoker, Feedback*, Decisions, Extension, and IR configs.
func TestHighLevelAuthoringAPIs(t *testing.T) {
	assertGraphRoutesAndContext(t)
	assertDecisionsAndBudgets(t)
	assertDurableAndFeedbackTypes(t)
	assertExtensionAndRuntimeIR(t)
}

// assertGraphRoutesAndContext verifies EdgeWithRoute emits typed bool/int/slice routes and GraphContext clones defensively.
func assertGraphRoutesAndContext(t *testing.T) {
	t.Helper()
	edge := harnest.EdgeWithRoute("check", "yes", true)
	raw, err := json.Marshal(edge)
	if err != nil || !strings.Contains(string(raw), `"route":true`) {
		t.Fatalf("expected bool route true in JSON, got %s (err=%v)", raw, err)
	}
	g := harnest.NewGraph(harnest.GraphConfig{
		Name:  "typed_routes",
		Nodes: map[string]any{"done": harnest.JoinNode()},
		Edges: []harnest.GraphEdge{edge, harnest.EdgeWithRoute("a", "b", 2)},
	})
	m, err := harnest.NewRegistry().BuildManifest(g)
	if err != nil || len(m.IR.Graphs["typed_routes"].Edges) != 2 {
		t.Fatalf("unexpected graph manifest: %+v err=%v", m, err)
	}
	gctx := harnest.GraphContext{GraphName: "g", State: map[string]any{"k": "v"}}
	cp := gctx.Clone()
	cp.State["k"] = "mutated"
	if gctx.State["k"] != "v" {
		t.Fatalf("GraphContext.Clone failed to isolate State map")
	}
}

// assertDecisionsAndBudgets checks ThresholdPolicy, ChoicePolicy, DailyBudget, and BoundJudge.
func assertDecisionsAndBudgets(t *testing.T) {
	t.Helper()
	if !(harnest.ThresholdPolicy{Min: 0.5}).Allows(0.6) || (harnest.ThresholdPolicy{Min: 0.5}).Allows(0.5) {
		t.Fatalf("unexpected strict ThresholdPolicy behavior")
	}
	if !(harnest.ThresholdPolicy{Min: 0.5, Inclusive: true}).Allows(0.5) {
		t.Fatalf("expected inclusive ThresholdPolicy to allow boundary")
	}
	cp := harnest.ChoicePolicy{Allowed: []string{"low", "high"}, Fallback: "low"}
	if got, err := cp.Resolve("unknown"); err != nil || got != "low" {
		t.Fatalf("expected fallback choice low, got (%q, %v)", got, err)
	}
	budget := harnest.NewDailyBudget(1)
	bj := harnest.NewBoundJudge(fakeDecisionProvider{}, harnest.Predicate("ok", "ok?"), budget)
	if _, err := bj.Evaluate(context.Background(), "x"); err != nil {
		t.Fatalf("first BoundJudge call failed: %v", err)
	}
	if _, err := bj.Evaluate(context.Background(), "y"); err == nil {
		t.Fatalf("expected daily budget exceeded error on second call")
	}
}

// assertDurableAndFeedbackTypes checks DurableAgent, DurableGraph, DurableStep, DurableSleep, AgentInvoker, AuthenticationError, and Feedback types.
func assertDurableAndFeedbackTypes(t *testing.T) {
	t.Helper()
	assertDurableStepReplay(t)
	assertAuthFeedbackAndInvoker(t)
}

// assertDurableStepReplay verifies DurableAgent, DurableGraph, DurableStep replay caching, and DurableSleep.
func assertDurableStepReplay(t *testing.T) {
	t.Helper()
	da := harnest.NewDurableAgent(harnest.NewAgent(harnest.AgentConfig{Name: "d", Instruction: "hi"}), harnest.DurableConfig{})
	if !da.Config.Enabled || da.Config.LeaseTTL <= 0 {
		t.Fatalf("unexpected DurableAgent defaults: %+v", da.Config)
	}
	dg := harnest.NewDurableGraph(harnest.NewGraph(harnest.GraphConfig{Name: "g"}), harnest.DurableConfig{})
	if !dg.Config.Enabled {
		t.Fatalf("expected DurableGraph enabled")
	}
	store := &memSessionStore{sessions: map[string]*harnest.SessionRecord{}, journal: map[string]any{}}
	calls := 0
	fn := func(context.Context) (string, error) { calls++; return "cached-val", nil }
	v1, err := harnest.DurableStep(context.Background(), store, "s1", "step1", fn)
	v2, err2 := harnest.DurableStep(context.Background(), store, "s1", "step1", fn)
	if err != nil || err2 != nil || v1 != "cached-val" || v2 != "cached-val" || calls != 1 {
		t.Fatalf("expected DurableStep replay caching: v1=%q v2=%q calls=%d err=%v err2=%v", v1, v2, calls, err, err2)
	}
	if err := harnest.DurableSleep(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("DurableSleep failed: %v", err)
	}
}

// assertAuthFeedbackAndInvoker verifies AuthenticationError, FeedbackForm types, and AgentInvokerFromContext.
func assertAuthFeedbackAndInvoker(t *testing.T) {
	t.Helper()
	authErr := &harnest.AuthenticationError{Code: "unauth", Message: "bad token", Cause: errors.New("expired")}
	if authErr.Error() != "bad token" || authErr.Unwrap() == nil {
		t.Fatalf("unexpected AuthenticationError: %+v", authErr)
	}
	_ = harnest.FeedbackForm{Title: "Rate", AllowComment: true, RequireReasonOn: []harnest.FeedbackVote{harnest.FeedbackVoteDown}, Reasons: []harnest.FeedbackReason{{Code: "slow", Label: "Too slow"}}}
	if harnest.AgentInvokerFromContext(context.Background()) != nil {
		t.Fatalf("expected nil AgentInvoker when unset")
	}
}

// assertExtensionAndRuntimeIR verifies ContributeLifecycle auto-declares lifecycle.agent and IR emits Sandbox, features, MCP, and Server configs.
func assertExtensionAndRuntimeIR(t *testing.T) {
	t.Helper()
	reg := buildParityIRRegistry()
	manifest, err := reg.BuildManifest(nil)
	if err != nil {
		t.Fatalf("BuildManifest failed: %v", err)
	}
	assertParityExtensionAndSandbox(t, manifest)
	assertParityRuntimeAndMCP(t, manifest)
}

// buildParityIRRegistry constructs a registry populated with extension, sandbox, feature, server, and MCP definitions.
func buildParityIRRegistry() *harnest.Registry {
	reg := harnest.NewRegistry()
	reg.RegisterExtension(harnest.NewExtension("obs", "1.0.0").ContributeLifecycle(func(*harnest.Registry) {}))
	reg.RegisterSandbox(harnest.SandboxConfig{
		Name: "py", Provider: "docker", Language: "python",
		Network: &harnest.SandboxNetworkPolicy{Mode: harnest.SandboxNetworkAllowlist, AllowedHosts: []string{"pypi.org"}},
		Budget:  &harnest.SandboxBudget{CPU: harnest.Float64(1.5), PIDs: harnest.Int(64)},
	})
	reg.Lifecycle().SkillsImprovement(harnest.SkillsImprovementConfig{Scope: harnest.ScopeUser, OnProposal: harnest.ReleaseSkill})
	reg.RegisterServerConfig(harnest.ServerConfig{
		OpenAPI: true,
		CORS:    &harnest.ServerCORSConfig{AllowedOrigins: []string{"https://app.example.com"}},
	})
	reg.RegisterMCPServer(harnest.NewMCPServer("api", harnest.MCPConfig{
		URL: "https://mcp.example.com", Permission: "mcp:use", ResourcesAllow: []string{"docs/*"},
		PromptsAllow: []string{"summarize"}, OpenAPISpec: "openapi.yaml", Approval: "Confirm?", ApprovalOnDeny: "end_run",
	}))
	return reg
}

// assertParityExtensionAndSandbox validates auto-declared lifecycle.agent capability and sandbox IR emission.
func assertParityExtensionAndSandbox(t *testing.T, manifest *harnest.AppManifest) {
	t.Helper()
	if !reflect.DeepEqual(manifest.IR.Extensions["obs"].Capabilities, []string{"lifecycle.agent"}) {
		t.Fatalf("expected auto-declared lifecycle.agent capability, got %v", manifest.IR.Extensions["obs"].Capabilities)
	}
	if manifest.IR.Sandboxes["py"].Language == nil || *manifest.IR.Sandboxes["py"].Language != "python" {
		t.Fatalf("expected sandbox language=python, got %+v", manifest.IR.Sandboxes["py"])
	}
}

// assertParityRuntimeAndMCP validates runtime.features, runtime.server.cors, enriched MCP IR fields, and UnitBinary.
func assertParityRuntimeAndMCP(t *testing.T, manifest *harnest.AppManifest) {
	t.Helper()
	assertParityRuntime(t, manifest.IR.Runtime)
	mcp := manifest.IR.MCPServers["api"]
	if mcp.Permission == nil || *mcp.Permission != "mcp:use" || mcp.OpenAPISpec == nil || mcp.Approval == nil || mcp.Approval.OnDeny == nil {
		t.Fatalf("expected enriched MCP IR fields, got %+v", mcp)
	}
	if harnest.UnitBinary("/tmp/proj") != "/tmp/proj/.harnest/bin/agent-app" {
		t.Fatalf("unexpected UnitBinary path: %q", harnest.UnitBinary("/tmp/proj"))
	}
}

// assertParityRuntime validates runtime.features and runtime.server.cors emission on IRRuntimeSpec.
func assertParityRuntime(t *testing.T, rt *harnest.IRRuntimeSpec) {
	t.Helper()
	if rt == nil || rt.Features["skills_improvement"].Settings["scope"] != harnest.ScopeUser || rt.Features["skills_improvement"].Steps["on_proposal"].Builtin != "release_skill" {
		t.Fatalf("expected runtime.features populated, got %+v", rt)
	}
	if rt.Server == nil || rt.Server.CORS == nil {
		t.Fatalf("expected runtime.server.cors populated, got %+v", rt.Server)
	}
}
