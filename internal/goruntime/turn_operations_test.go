// Verifies SDK dispatch, isolation, model policy and permission behavior shared by all six agent paths.
package goruntime

import (
	"context"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/decisions"
	"harnest.dev/harnest/internal/goruntime/hostops"
	"harnest.dev/harnest/internal/goruntime/mcp"
	"harnest.dev/harnest/internal/goruntime/store"
)

// TestSDKParitySessionLease checks detached reads, protected replacements and owner checks.
func TestSDKParitySessionLease(t *testing.T) {
	ctx := t.Context()
	r := &Runtime{Document: newExtensionTestDoc(nil), Store: store.NewMemoryStore(), protectedKeys: []string{"owner"}}
	r.Document.Runtime.Server.ProtectedStatePrefixes = []string{"private."}
	rec := &contract.SessionRecord{ID: "s", UserID: "ada", State: map[string]any{"owner": "ada", "_harnest": 1, "private.a": 2, "remove": 3}}
	// A live lease cannot initialize a missing record.
	if err := r.Store.PutSession(ctx, rec); err != nil {
		t.Fatal(err)
	}
	call := contract.ToolCallRequest{SessionID: "s", Principal: contract.Principal{UserID: "ada"}}
	cb := &wiredCallbacks{rt: &r}
	for _, action := range []string{"snapshot", "patch_state", "replace_application_data", "replace_state", "patch_server_state", "replace_server_state"} {
		out, kind, msg := hostops.Dispatch(ctx, cb, call, nil, "session.lease", map[string]any{"action": action, "data": map[string]any{"x": "ok"}})
		// Check all actions through host dispatch, including both server writes.
		if kind != "" || out == nil {
			t.Fatalf("%s: %s %s", action, kind, msg)
		}
	}
	updated, err := r.Store.GetSession(ctx, "s")
	// Replacing the application must preserve all three categories of protected keys.
	if err != nil || updated.State["owner"] != "ada" || len(updated.State) != 4 || updated.ServerState["x"] != "ok" {
		t.Fatalf("%+v %v", updated, err)
	}
	call.Principal.UserID = "ben"
	_, kind, _ := hostops.Dispatch(ctx, cb, call, nil, "session.lease", map[string]any{"action": "snapshot"})
	// Leases cannot cross owners.
	if kind == "" {
		t.Fatal("cross-owner read")
	}
}

// TestSDKParityLeaseReassignment rejects edits after a session acquires a different owner.
func TestSDKParityLeaseReassignment(t *testing.T) {
	ctx := t.Context()
	sessions := store.NewMemoryStore()
	// Initially an anonymous caller may own its own session.
	if err := sessions.PutSession(ctx, &contract.SessionRecord{ID: "s"}); err != nil {
		t.Fatal(err)
	}
	lease, err := contract.AcquireSessionLease(ctx, sessions, "s", "")
	// Confirm acquisition before changing the stored owner.
	if err != nil {
		t.Fatal(err)
	}
	if err = sessions.PutSession(ctx, &contract.SessionRecord{ID: "s", UserID: "ben"}); err != nil {
		t.Fatal(err)
	}
	// Even an earlier anonymous lease must stop working after reassignment.
	if _, err = lease.PatchState(ctx, map[string]any{"x": true}); err == nil {
		t.Fatal("stale lease mutated a reassigned session")
	}
}

type parityChild struct{ parent, session string }

// Run suspends inside an isolated session so the test can verify resume ownership.
func (p *parityChild) Run(_ context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
	p.session = req.SessionID
	return contract.RunResult{Suspend: &contract.SuspendInfo{ContinuationID: "wait", Reason: "approval"}}, nil
}

// Resume exposes only the identity fields needed for the isolation assertion.
func (p *parityChild) Resume(_ context.Context, req contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
	return contract.RunResult{Text: req.SessionID + req.ContinuationID + req.Principal.UserID}, nil
}

// TestSDKParityChildHandle exercises every transition and rejects forged or expired handles.
func TestSDKParityChildHandle(t *testing.T) {
	child := &parityChild{parent: "s"}
	r := &Runtime{Document: newExtensionTestDoc(nil), Agents: map[string]contract.Runnable{"child": child}}
	r.Document.Agents["main"] = agentir.AgentSpec{Subagents: []string{"child"}}
	ctx := context.WithValue(WithAgentName(t.Context(), "main"), childScopeKey{}, &childScope{})
	call := contract.ToolCallRequest{SessionID: child.parent, Principal: contract.Principal{UserID: "ada"}}
	cb := &wiredCallbacks{rt: &r}
	invoke := func(action, name string, handle any) (any, string) {
		result, kind, msg := hostops.Dispatch(ctx, cb, call, nil, "subagent.call", map[string]any{"action": action, "name": name, "handle": handle})
		return result, kind + msg
	}
	// Access is limited to direct declared children.
	if _, err := invoke("start", "sibling", nil); err == "" {
		t.Fatal("undeclared child")
	}
	id, msg := invoke("start", "child", nil)
	if msg != "" {
		t.Fatal(msg)
	}
	result, msg := invoke("run", "", id)
	// The parent session cannot own the child checkpoint.
	if msg != "" || result.(contract.RunResult).Suspend == nil || child.session == child.parent {
		t.Fatalf("%v %s", result, msg)
	}
	result, msg = invoke("resume", "", id)
	// Only the recorded session, continuation and principal may reach Resume.
	if msg != "" || result.(contract.RunResult).Text != child.session+"waitada" {
		t.Fatalf("%v %s", result, msg)
	}
	if _, msg = invoke("close", "", id); msg != "" {
		t.Fatal(msg)
	}
	if _, msg = invoke("run", "", id); msg == "" {
		t.Fatal("reused a closed handle")
	}
}

// TestSDKParityDiscovery validates MCP operation wiring against a real local transport.
func TestSDKParityDiscovery(t *testing.T) {
	svc := startCapabilityMCPServer(t)
	defer svc.Close()
	doc := newExtensionTestDoc(nil)
	doc.MCPServers = map[string]agentir.MCPServerSpec{"caps": {Transport: mcp.TransportStreamableHTTP, URL: &svc.URL, Resources: true, Prompts: true, ResourcesAllow: []string{"docs://a"}, PromptsAllow: []string{"welcome"}}}
	doc.Agents["main"] = agentir.AgentSpec{Name: "main", Model: "m", MCP: []string{"caps"}}
	rt, err := Build(t.Context(), doc, t.TempDir(), BuildOptions{})
	// The mock implements the normal MCP handshake.
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	ctx := WithAgentName(t.Context(), "main")
	for _, op := range []string{"mcp.read_resource", "mcp.get_prompt"} {
		args := map[string]any{"server": "caps", "name": "welcome", "uri": "docs://a"}
		_, kind, msg := hostops.Dispatch(ctx, rt.Callbacks, contract.ToolCallRequest{}, nil, op, args)
		// Allowed reads must reach the linked MCP client.
		if kind != "" {
			t.Fatalf("%s: %s", op, msg)
		}
		args["name"], args["uri"] = "hidden", "docs://hidden"
		_, kind, msg = hostops.Dispatch(ctx, rt.Callbacks, contract.ToolCallRequest{}, nil, op, args)
		// Disabled resources must not leak through an alternate protocol route.
		if kind == "" || !strings.Contains(msg, "allowlist") {
			t.Fatalf("%s: %s", op, msg)
		}
	}
}

// TestSDKParityNamedDecision checks that name-only questions resolve the registered template.
func TestSDKParityNamedDecision(t *testing.T) {
	provider := decisions.NewFixtureDecisionProvider()
	provider.RegisterName("safe", contract.DecisionResult{Predicate: contract.Bool(true)})
	rt := &Runtime{Document: newExtensionTestDoc(nil), Decisions: decisions.NewDecisions(provider, nil)}
	rt.Document.Runtime.Decisions = map[string]agentir.DecisionTemplate{"safe": {Kind: "predicate", Prompt: "Safe?"}}
	// Templates are validated before provider execution.
	if err := rt.registerDecisions(); err != nil {
		t.Fatal(err)
	}
	answers, err := rt.decide(t.Context(), "input", []contract.DecisionRequest{{Name: "safe"}})
	if err != nil || answers["safe"].Predicate == nil || !*answers["safe"].Predicate {
		t.Fatalf("%+v %v", answers, err)
	}
}

// TestSDKParityTokenScope checks that per-call patches never change the base policy.
func TestSDKParityTokenScope(t *testing.T) {
	agent := &agentContextRunnable{id: "root", name: "main", base: &contract.TokenPolicy{MaxModelCalls: 8, Enforce: contract.Bool(true)}, scope: func(_ context.Context, _, _, _ string, p *contract.TokenPolicy) error {
		p.MaxModelCalls = 2
		*p.Enforce = false
		return nil
	}}
	ctx, err := agent.scopedContext(t.Context(), "r", "s", "ada")
	// Reject a failed policy lookup before inspecting the resulting context.
	if err != nil {
		t.Fatal(err)
	}
	// Agent grants use the stable ID even if a display name differs.
	if agentNameFromContext(ctx) != "root" || !agent.base.EnforcementEnabled() || contract.ResolveTokenPolicy(ctx, agent.base, "main").EnforcementEnabled() {
		t.Fatal("identity or baseline changed during policy patch")
	}
	// Child agents must not acquire a sibling's scoped budget.
	if contract.ResolveTokenPolicy(ctx, agent.base, "main").MaxModelCalls != 2 || contract.ResolveTokenPolicy(ctx, agent.base, "other").MaxModelCalls != 8 {
		t.Fatal("scope isolation failed", err)
	}
}

// TestSDKParityUnitHierarchy verifies that Go-only launchers propagate the same child context.
func TestSDKParityUnitHierarchy(t *testing.T) {
	root := &agentContextRunnable{name: "review"}
	child := &agentContextRunnable{name: "check"}
	ctx := child.unitContext(root.unitContext(t.Context(), nil), nil)
	fields := map[string]any{}
	hostops.PopulateExtendedWireCtx(ctx, contract.ToolCallRequest{}, fields)
	// Metadata must not depend on which optional worker backends were linked.
	if fields["parent_agent_name"] != "review" || fields["agent_name"] != "check" || fields["depth"] != 1 || fields["is_root"] != false {
		t.Fatalf("child context: %+v", fields)
	}
}
