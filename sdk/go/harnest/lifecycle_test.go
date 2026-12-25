// Unit tests covering all lifecycle hook phases, ordering, fluent BeforeModel helpers, session policy mutations, and DropEvent.
package harnest_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
)

// TestAuthenticateAndAgentHooks verifies OnAuthenticate, BeforeAgent, AfterAgent, OnEvent (with DropEvent), and OnAgentError.
func TestAuthenticateAndAgentHooks(t *testing.T) {
	reg := harnest.NewRegistry()
	var callOrder []string

	reg.OnAuthenticate(func(_ context.Context, req harnest.AuthRequest) (*harnest.AuthPrincipal, error) {
		callOrder = append(callOrder, "auth_late")
		return &harnest.AuthPrincipal{
			UserID:      "user_42",
			Claims:      map[string]any{"role": "admin", "header": req.Header("authorization")},
			Credentials: map[string]string{"ephemeral_token": "tok_xyz"},
		}, nil
	}, harnest.WithOrder(10))

	reg.OnAuthenticate(func(_ context.Context, _ harnest.AuthRequest) (*harnest.AuthPrincipal, error) {
		callOrder = append(callOrder, "auth_early")
		return &harnest.AuthPrincipal{UserID: "provisional"}, nil
	}, harnest.WithOrder(-5))

	resp := reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseAuthenticate,
		Headers: map[string]string{"Authorization": "Bearer raw_jwt"},
	})
	// Verify WithOrder ran -5 before 10 and retained final authenticated principal + ephemeral credentials.
	if !reflect.DeepEqual(callOrder, []string{"auth_early", "auth_late"}) {
		t.Fatalf("unexpected auth hook order: %v", callOrder)
	}
	// Verify final authenticated principal and ephemeral credentials come from the higher-order hook.
	if resp.Principal == nil || resp.Principal.UserID != "user_42" || resp.Principal.Credentials["ephemeral_token"] != "tok_xyz" {
		t.Fatalf("unexpected authenticated principal: %#v", resp.Principal)
	}

	verifyAgentLifecyclePhases(t, reg)
}

// verifyAgentLifecyclePhases tests BeforeAgent, AfterAgent, OnEvent (pass and DropEvent), and OnAgentError.
func verifyAgentLifecyclePhases(t *testing.T, reg *harnest.Registry) {
	t.Helper()
	var observedErr string

	reg.BeforeAgent(func(_ context.Context, ac *harnest.AgentContext) error {
		ac.StateDelta["started"] = true
		return nil
	})
	reg.AfterAgent(func(_ context.Context, ac *harnest.AgentContext) error {
		ac.StateDelta["completed"] = true
		return nil
	})
	reg.OnEvent(func(_ context.Context, _ *harnest.AgentContext, ev harnest.AgentEvent) error {
		// Suppress internal debug events using the DropEvent sentinel.
		if ev.Type == "debug.internal" {
			return harnest.DropEvent
		}
		return nil
	})
	reg.OnAgentError(func(_ context.Context, _ *harnest.AgentContext, err error) error {
		observedErr = err.Error()
		return nil
	})

	beforeResp := reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseBeforeInvoke})
	// Verify StateDelta propagation from BeforeAgent.
	if beforeResp.StateDelta["started"] != true {
		t.Fatalf("expected BeforeAgent state_delta, got %#v", beforeResp)
	}
	afterResp := reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseAfterInvoke})
	// Verify StateDelta propagation from AfterAgent.
	if afterResp.StateDelta["completed"] != true {
		t.Fatalf("expected AfterAgent state_delta, got %#v", afterResp)
	}
	dropResp := reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseOnEvent,
		Payload: map[string]any{"type": "debug.internal"},
	})
	// Returning DropEvent must set drop_event=true without setting an error string.
	if !dropResp.DropEvent || dropResp.Error != "" {
		t.Fatalf("expected DropEvent=true without error, got %#v", dropResp)
	}
	keepResp := reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseOnEvent,
		Payload: map[string]any{"type": "text.delta"},
	})
	// Non-matching events must pass through without DropEvent.
	if keepResp.DropEvent {
		t.Fatalf("expected text.delta event not to be dropped")
	}
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseOnError,
		Payload: map[string]any{"message": "boom"},
	})
	// Verify OnAgentError received the reported failure message.
	if observedErr != "boom" {
		t.Fatalf("OnAgentError saw %q, want %q", observedErr, "boom")
	}
}

// TestModelHooksAndFluentImmutability verifies BeforeModel fluent modifiers, immutability, AfterModel, and OnModelError.
func TestModelHooksAndFluentImmutability(t *testing.T) {
	reg := harnest.NewRegistry()
	var afterCalls int
	var modelErrText string

	reg.BeforeModel(func(_ context.Context, mc harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
		original := req
		next := req.
			WithModel("gpt-4.1-mini").
			AllowTools("search", "refund", "cancel").
			AppendDirective("Always cite policy IDs.")
		// Verify original ModelCallRequest remained completely unchanged after fluent transformations.
		if original.Model != "gpt-4o" || len(original.SystemDirectives) != 0 {
			t.Fatalf("ModelCallRequest mutated in place: %#v", original)
		}
		// Verify verified claims and user ID are exposed on ModelContext.
		if mc.UserID() != "u_1" || mc.Claims()["tier"] != "enterprise" {
			t.Fatalf("unexpected ModelContext claims: %#v", mc.Claims())
		}
		return next, nil
	}, harnest.WithOrder(1))

	reg.BeforeModel(func(_ context.Context, _ harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
		return req.HideTools("refund").ShortCircuit("Blocked by compliance."), nil
	}, harnest.WithOrder(2))

	reg.AfterModel(func(_ context.Context, _ harnest.ModelContext, res harnest.ModelCallResponse) error {
		afterCalls = res.ToolCalls
		return nil
	})
	reg.OnModelError(func(_ context.Context, _ harnest.ModelContext, err error) error {
		modelErrText = err.Error()
		return nil
	})

	verifyModelHookResponses(t, reg, &afterCalls, &modelErrText)
}

// verifyModelHookResponses asserts merged HookResponse fields for before_model, after_model, and on_model_error.
func verifyModelHookResponses(t *testing.T, reg *harnest.Registry, afterCalls *int, modelErrText *string) {
	t.Helper()
	resp := reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:     harnest.PhaseBeforeModel,
		Principal: harnest.AuthPrincipal{UserID: "u_1", Claims: map[string]any{"tier": "enterprise"}},
		Payload: map[string]any{
			"step":  1,
			"model": "gpt-4o",
			"tools": []string{"search", "refund", "delete_account"},
		},
	})
	// Check model override, tool filtering (AllowTools followed by HideTools), directive, and short-circuit text.
	if resp.ModelOverride != "gpt-4.1-mini" {
		t.Fatalf("ModelOverride = %q, want gpt-4.1-mini", resp.ModelOverride)
	}
	// Check AllowTools intersected with HideTools left only [search].
	if !reflect.DeepEqual(resp.AllowedTools, []string{"search"}) {
		t.Fatalf("AllowedTools = %v, want [search]", resp.AllowedTools)
	}
	// Check HideTools recorded [refund].
	if !reflect.DeepEqual(resp.HideTools, []string{"refund"}) {
		t.Fatalf("HideTools = %v, want [refund]", resp.HideTools)
	}
	// Check AppendDirective populated SystemDirectives.
	if !reflect.DeepEqual(resp.SystemDirectives, []string{"Always cite policy IDs."}) {
		t.Fatalf("SystemDirectives = %v", resp.SystemDirectives)
	}
	// Check ShortCircuit populated ShortCircuitText.
	if resp.ShortCircuitText == nil || *resp.ShortCircuitText != "Blocked by compliance." {
		t.Fatalf("ShortCircuitText = %#v", resp.ShortCircuitText)
	}

	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseAfterModel,
		Payload: map[string]any{"tool_calls": 2},
	})
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseOnModelError,
		Payload: map[string]any{"error": "rate limit"},
	})
	// Confirm AfterModel and OnModelError observers fired with expected payload data.
	if *afterCalls != 2 || *modelErrText != "rate limit" {
		t.Fatalf("afterCalls=%d modelErrText=%q", *afterCalls, *modelErrText)
	}
}

// TestToolMCPHTTPAndSessionFeedbackEvalHooks verifies the remaining 17 lifecycle hook phases end-to-end.
func TestToolMCPHTTPAndSessionFeedbackEvalHooks(t *testing.T) {
	reg := harnest.NewRegistry()
	seen := map[string]bool{}

	registerToolAndMCPHooks(reg, seen)
	registerHTTPAndSessionHooks(reg, seen)
	registerFeedbackAndEvalHooks(reg, seen)

	verifyToolAndMCPHookExecution(t, reg, seen)
	verifyHTTPAndSessionHookExecution(t, reg, seen)
	verifyFeedbackAndEvalHookExecution(t, reg, seen)
}

// registerToolAndMCPHooks wires BeforeTool, AfterTool, OnToolError, BeforeMCP, AfterMCP, and OnMCPError.
func registerToolAndMCPHooks(reg *harnest.Registry, seen map[string]bool) {
	reg.BeforeTool(func(_ context.Context, tc *harnest.ToolHookContext) error {
		seen[harnest.PhaseBeforeTool] = true
		tc.Input["sanitized"] = true
		return nil
	})
	reg.AfterTool(func(_ context.Context, tc *harnest.ToolHookContext) error {
		seen[harnest.PhaseAfterTool] = tc.ToolName == "search"
		return nil
	})
	reg.OnToolError(func(_ context.Context, _ *harnest.ToolHookContext, err error) error {
		seen[harnest.PhaseOnToolError] = err != nil
		return nil
	})
	reg.BeforeMCP(func(_ context.Context, mc *harnest.MCPHookContext) error {
		seen[harnest.PhaseBeforeMCP] = true
		mc.Headers["X-MCP-Tenant"] = "acme"
		return nil
	})
	reg.AfterMCP(func(_ context.Context, _ *harnest.MCPHookContext) error {
		seen[harnest.PhaseAfterMCP] = true
		return nil
	})
	reg.OnMCPError(func(_ context.Context, _ *harnest.MCPHookContext, err error) error {
		seen[harnest.PhaseOnMCPError] = err != nil
		return nil
	})
}

// registerHTTPAndSessionHooks wires HTTPScope, BeforeHTTP, AfterHTTP, OnHTTPError, HTTPAgentPrincipal, and session hooks.
func registerHTTPAndSessionHooks(reg *harnest.Registry, seen map[string]bool) {
	reg.HTTPScope(func(_ context.Context, _ *harnest.HTTPHookContext) error {
		seen[harnest.PhaseHTTPScope] = true
		return nil
	})
	reg.BeforeHTTP(func(_ context.Context, hc *harnest.HTTPHookContext) error {
		seen[harnest.PhaseBeforeHTTP] = true
		hc.ResponseHeaders["X-Request-Checked"] = "1"
		return nil
	})
	reg.AfterHTTP(func(_ context.Context, _ *harnest.HTTPHookContext) error {
		seen[harnest.PhaseAfterHTTP] = true
		return nil
	})
	reg.OnHTTPError(func(_ context.Context, _ *harnest.HTTPHookContext, err error) error {
		seen[harnest.PhaseOnHTTPError] = err != nil
		return nil
	})
	reg.HTTPAgentPrincipal(func(_ context.Context, _ *harnest.HTTPHookContext) (*harnest.AuthPrincipal, error) {
		seen[harnest.PhaseHTTPAgentPrincipal] = true
		return &harnest.AuthPrincipal{
			UserID: "svc_agent",
			Claims: map[string]any{"permissions": []string{"tickets:read"}},
		}, nil
	})
	reg.BeforeCreateSession(func(_ context.Context, req *harnest.SessionCreateHookRequest) error {
		seen[harnest.PhaseBeforeCreateSession] = true
		req.ServerState["tenant"] = "acme"
		req.StateDelta["welcomed"] = true
		req.SetHidden(true)
		req.SetTTLSeconds(1800)
		return nil
	})
	reg.BeforeListSessions(func(_ context.Context, q *harnest.SessionListHookQuery) error {
		seen[harnest.PhaseBeforeListSessions] = true
		q.SetIncludeHidden(true)
		return nil
	})
	reg.OnSessionCreated(func(_ context.Context, _ *harnest.SessionCreateHookRequest) error {
		seen[harnest.PhaseSessionCreated] = true
		return nil
	})
}

// registerFeedbackAndEvalHooks wires BeforeFeedback, AfterFeedback, OnFeedbackError, and OnlineEval.
func registerFeedbackAndEvalHooks(reg *harnest.Registry, seen map[string]bool) {
	reg.BeforeFeedback(func(_ context.Context, fc *harnest.FeedbackHookContext) error {
		seen[harnest.PhaseFeedbackBefore] = true
		fc.Comment = "redacted"
		return nil
	})
	reg.AfterFeedback(func(_ context.Context, _ *harnest.FeedbackHookContext) error {
		seen[harnest.PhaseFeedbackAfter] = true
		return nil
	})
	reg.OnFeedbackError(func(_ context.Context, _ *harnest.FeedbackHookContext, err error) error {
		seen[harnest.PhaseFeedbackOnError] = err != nil
		return nil
	})
	reg.OnlineEval(func(_ context.Context, _ harnest.OnlineEvalContext) (map[string]any, error) {
		seen[harnest.PhaseOnlineEval] = true
		return map[string]any{"groundedness": 0.95, "conciseness": 1.0}, nil
	})
}

// verifyToolAndMCPHookExecution runs tool and MCP phases and asserts response mutations.
func verifyToolAndMCPHookExecution(t *testing.T, reg *harnest.Registry, seen map[string]bool) {
	t.Helper()
	bt := reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseBeforeTool,
		Payload: map[string]any{"tool": "search", "input": map[string]any{"q": "fused"}},
	})
	inMap, _ := bt.Payload["input"].(map[string]any)
	// Confirm BeforeTool mutated tool input payload.
	if inMap["sanitized"] != true {
		t.Fatalf("expected sanitized tool input, got %#v", bt.Payload)
	}
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseAfterTool,
		Payload: map[string]any{"tool": "search"},
	})
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseOnToolError,
		Payload: map[string]any{"error": "timeout"},
	})
	bm := reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseBeforeMCP})
	// Confirm BeforeMCP outbound header injection.
	if bm.Headers["X-MCP-Tenant"] != "acme" {
		t.Fatalf("expected MCP header injection, got %#v", bm.Headers)
	}
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseAfterMCP})
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseOnMCPError})
	for _, p := range []string{harnest.PhaseBeforeTool, harnest.PhaseAfterTool, harnest.PhaseOnToolError, harnest.PhaseBeforeMCP, harnest.PhaseAfterMCP, harnest.PhaseOnMCPError} {
		// Confirm each tool and MCP hook phase executed.
		if !seen[p] {
			t.Fatalf("expected phase %q to run", p)
		}
	}
}

// verifyHTTPAndSessionHookExecution runs HTTP and session phases and asserts policy mutations.
func verifyHTTPAndSessionHookExecution(t *testing.T, reg *harnest.Registry, seen map[string]bool) {
	t.Helper()
	verifyHTTPHookPhases(t, reg, seen)
	verifySessionHookPhases(t, reg, seen)
}

// verifyHTTPHookPhases runs HTTPScope, BeforeHTTP, AfterHTTP, OnHTTPError, and HTTPAgentPrincipal.
func verifyHTTPHookPhases(t *testing.T, reg *harnest.Registry, seen map[string]bool) {
	t.Helper()
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseHTTPScope})
	bh := reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseBeforeHTTP})
	// Verify BeforeHTTP response header mutation.
	if bh.Headers["X-Request-Checked"] != "1" {
		t.Fatalf("expected BeforeHTTP header, got %#v", bh.Headers)
	}
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseAfterHTTP})
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseOnHTTPError})
	ap := reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseHTTPAgentPrincipal})
	// Verify HTTPAgentPrincipal populated Principal.UserID.
	if ap.Principal == nil || ap.Principal.UserID != "svc_agent" {
		t.Fatalf("unexpected HTTPAgentPrincipal response: %#v", ap.Principal)
	}
	for _, p := range []string{harnest.PhaseHTTPScope, harnest.PhaseBeforeHTTP, harnest.PhaseAfterHTTP, harnest.PhaseOnHTTPError, harnest.PhaseHTTPAgentPrincipal} {
		// Confirm each HTTP hook phase executed.
		if !seen[p] {
			t.Fatalf("expected HTTP phase %q to run", p)
		}
	}
	verifyBeforeHTTPRewriteAndFinish(t)
}

// verifyBeforeHTTPRewriteAndFinish exercises HTTPHookContext.Header, SetHeader, RewriteRequest, and Finish.
func verifyBeforeHTTPRewriteAndFinish(t *testing.T) {
	t.Helper()
	reg := harnest.NewRegistry()
	reg.BeforeHTTP(func(_ context.Context, hc *harnest.HTTPHookContext) error {
		// Short-circuit ping probes with an immediate 200 JSON payload.
		if hc.Header("x-probe") == "1" {
			hc.SetHeader("X-Short", "true")
			hc.Finish(200, map[string]any{"pong": true})
			return nil
		}
		hc.RewriteRequest("post", "/v2/agent")
		return nil
	})
	rw := reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:  harnest.PhaseBeforeHTTP,
		Method: "GET",
		Path:   "/v1/agent",
	})
	// Confirm RewriteRequest recorded normalized method and path in Payload.
	if rw.Payload["rewritten_method"] != "POST" || rw.Payload["rewritten_path"] != "/v2/agent" {
		t.Fatalf("expected rewritten method/path, got %#v", rw.Payload)
	}
	fin := reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseBeforeHTTP,
		Method:  "GET",
		Path:    "/ping",
		Headers: map[string]string{"X-Probe": "1"},
	})
	// Confirm Finish populated StatusCode, Headers, FinishResult, and http_finished marker.
	if fin.StatusCode != 200 || fin.Headers["X-Short"] != "true" || fin.FinishResult == nil || fin.Payload["http_finished"] != true {
		t.Fatalf("unexpected BeforeHTTP Finish response: %#v", fin)
	}
}

// verifySessionHookPhases runs BeforeCreateSession, BeforeListSessions, and OnSessionCreated.
func verifySessionHookPhases(t *testing.T, reg *harnest.Registry, seen map[string]bool) {
	t.Helper()
	cs := reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseBeforeCreateSession})
	assertSessionCreatePolicy(t, cs)

	ls := reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseBeforeListSessions})
	// Verify IncludeHidden mutation from BeforeListSessions.
	if ls.IncludeHidden == nil || !*ls.IncludeHidden {
		t.Fatalf("expected IncludeHidden=true, got %#v", ls.IncludeHidden)
	}
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseSessionCreated})
	for _, p := range []string{harnest.PhaseBeforeCreateSession, harnest.PhaseBeforeListSessions, harnest.PhaseSessionCreated} {
		// Confirm each session hook phase executed.
		if !seen[p] {
			t.Fatalf("expected session phase %q to run", p)
		}
	}
}

// assertSessionCreatePolicy checks ServerState, StateDelta, Hidden, and TTLSeconds on a BeforeCreateSession HookResponse.
func assertSessionCreatePolicy(t *testing.T, cs harnest.HookResponse) {
	t.Helper()
	// Verify ServerState and StateDelta mutations from BeforeCreateSession.
	if cs.ServerState["tenant"] != "acme" || cs.StateDelta["welcomed"] != true {
		t.Fatalf("unexpected session create state: %#v", cs)
	}
	// Verify Hidden and TTLSeconds mutations from BeforeCreateSession.
	if cs.Hidden == nil || !*cs.Hidden || cs.TTLSeconds == nil || *cs.TTLSeconds != 1800 {
		t.Fatalf("unexpected session hidden/ttl: hidden=%v ttl=%v", cs.Hidden, cs.TTLSeconds)
	}
}

// verifyFeedbackAndEvalHookExecution runs feedback and online_eval phases and asserts score aggregation.
func verifyFeedbackAndEvalHookExecution(t *testing.T, reg *harnest.Registry, seen map[string]bool) {
	t.Helper()
	bf := reg.RunHookPhase(context.Background(), harnest.HookRequest{
		Phase:   harnest.PhaseFeedbackBefore,
		Payload: map[string]any{"comment": "raw user text"},
	})
	// Confirm BeforeFeedback comment redaction propagated to Payload.
	if bf.Payload["comment"] != "redacted" {
		t.Fatalf("expected redacted feedback comment, got %#v", bf.Payload)
	}
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseFeedbackAfter})
	_ = reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseFeedbackOnError})
	ev := reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseOnlineEval})
	// Confirm OnlineEval scores map populated HookResponse.Scores.
	if ev.Scores["groundedness"] != 0.95 || ev.Scores["conciseness"] != 1.0 {
		t.Fatalf("unexpected online eval scores: %#v", ev.Scores)
	}
	for _, p := range []string{harnest.PhaseFeedbackBefore, harnest.PhaseFeedbackAfter, harnest.PhaseFeedbackOnError, harnest.PhaseOnlineEval} {
		// Confirm each feedback and online_eval phase executed.
		if !seen[p] {
			t.Fatalf("expected phase %q to run", p)
		}
	}
}

// TestLaterListenersBuildOnEarlierRewrites proves a redaction survives later listeners in the same phase.
func TestLaterListenersBuildOnEarlierRewrites(t *testing.T) {
	reg := harnest.NewRegistry()
	reg.AfterAgent(func(_ context.Context, ac *harnest.AgentContext) error {
		ac.FinishResult = strings.ReplaceAll(ac.Payload["text"].(string), "4111", "[card]")
		return nil
	})
	reg.AfterAgent(func(_ context.Context, ac *harnest.AgentContext) error {
		ac.RewriteOutput(ac.Payload["text"].(string) + " Thanks!")
		return nil
	})
	// An observer in between must neither see the original nor undo the rewrite.
	var observed any
	reg.AfterAgent(func(_ context.Context, ac *harnest.AgentContext) error { observed = ac.Payload["text"]; return nil })
	resp := reg.RunHookPhase(context.Background(), harnest.HookRequest{Phase: harnest.PhaseAfterInvoke, Payload: map[string]any{"text": "Card 4111."}})
	const want = "Card [card]. Thanks!"
	if resp.RewrittenOutput != want || resp.FinishResult != nil || observed != want {
		t.Fatalf("rewrites did not chain: output=%v finish=%v observed=%v", resp.RewrittenOutput, resp.FinishResult, observed)
	}
}
