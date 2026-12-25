// Package goruntime verifies Wave 7B runtime security, policy wiring, Postgres dispatch, protected prefixes, skill callbacks, and asset leases.
package goruntime

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/skills"
)

// fakeAuthMCPClient implements mcpClient and mcpAuthorizer for authorization and onDeny unit/E2E tests.
type fakeAuthMCPClient struct {
	allowedPerm   string
	defaultOnDeny string
	called        bool
	lastPrincipal contract.AgentRuntimePrincipal
}

// Close satisfies io.Closer for fakeAuthMCPClient.
func (f *fakeAuthMCPClient) Close() error { return nil }

// Tools returns a single synthetic MCP tool schema.
func (f *fakeAuthMCPClient) Tools() []contract.ToolSchema {
	return []contract.ToolSchema{{Name: "secret_op"}}
}

// CallTool records invocation and returns a static success output.
func (f *fakeAuthMCPClient) CallTool(_ context.Context, name string, _ map[string]any) (contract.ToolCallResult, error) {
	f.called = true
	return contract.ToolCallResult{Output: "called:" + name}, nil
}

// ApprovalForTool returns nil because these tests focus on principal authorization and denial formatting.
func (f *fakeAuthMCPClient) ApprovalForTool(string) *agentir.ApprovalSpec { return nil }

// AuthorizeTool records principal and requires f.allowedPerm.
func (f *fakeAuthMCPClient) AuthorizeTool(toolName string, principal contract.AgentRuntimePrincipal) error {
	f.lastPrincipal = principal
	// Require configured permission when set.
	if f.allowedPerm != "" && !principal.HasPermission(f.allowedPerm) {
		return fmt.Errorf("mcp tool %q requires permission %q", toolName, f.allowedPerm)
	}
	return nil
}

// ResolveApprovalDenial applies f.defaultOnDeny for runtime-wide fallback checks.
func (f *fakeAuthMCPClient) ResolveApprovalDenial(toolName, reason string) (contract.ToolCallResult, error) {
	return applyApprovalOnDeny(f.defaultOnDeny, toolName, reason)
}

// TestCheckMCPToolAuthorizationUsesContractPrincipal proves HTTP-derived contract principals always reach MCP auth.
func TestCheckMCPToolAuthorizationUsesContractPrincipal(t *testing.T) {
	client := &fakeAuthMCPClient{allowedPerm: "mcp:write", defaultOnDeny: "error"}
	// Contract principal without required permission must be denied even without goruntime.WithAgentPrincipal.
	deniedCtx := contract.WithAgentPrincipal(context.Background(), &contract.AgentRuntimePrincipal{
		Subject:     "http-user",
		Permissions: []string{"mcp:read"},
	})
	res, denied, err := checkMCPToolAuthorization(deniedCtx, client, "secret_op")
	if !denied || err == nil || !res.IsErr || client.lastPrincipal.Subject != "http-user" {
		t.Fatalf("expected contract principal denial, got res=%+v denied=%v err=%v subj=%q", res, denied, err, client.lastPrincipal.Subject)
	}
	// Contract principal takes precedence over goruntime-local principal when both exist on ctx.
	bothCtx := WithAgentPrincipal(deniedCtx, contract.AgentRuntimePrincipal{
		Subject:     "local-admin",
		Permissions: []string{"mcp:write"},
	})
	if _, denied, err := checkMCPToolAuthorization(bothCtx, client, "secret_op"); !denied || err == nil {
		t.Fatalf("expected contract principal to take precedence and deny, got denied=%v err=%v", denied, err)
	}
	// Fallback to goruntime.WithAgentPrincipal still works when no contract principal is present.
	fallbackCtx := WithAgentPrincipal(context.Background(), contract.AgentRuntimePrincipal{
		Subject:     "fallback-admin",
		Permissions: []string{"mcp:write"},
	})
	if _, denied, err := checkMCPToolAuthorization(fallbackCtx, client, "secret_op"); denied || err != nil || client.lastPrincipal.Subject != "fallback-admin" {
		t.Fatalf("expected fallback principal allow, got denied=%v err=%v subj=%q", denied, err, client.lastPrincipal.Subject)
	}
}

// TestMCPToolExecutorPerToolOnDenyOverride proves mcpToolExecutor.onDeny overrides client default policy and falls back when empty.
func TestMCPToolExecutorPerToolOnDenyOverride(t *testing.T) {
	deniedCtx := contract.WithAgentPrincipal(context.Background(), &contract.AgentRuntimePrincipal{
		Subject:     "reader",
		Permissions: []string{"mcp:read"},
	})
	client := &fakeAuthMCPClient{allowedPerm: "mcp:admin", defaultOnDeny: "error"}

	// Per-tool onDeny="message" returns a non-error textual denial without invoking CallTool.
	msgExec := &mcpToolExecutor{serverID: "srv", client: client, toolName: "secret_op", onDeny: "message"}
	res, err := msgExec.Execute(deniedCtx, contract.ToolCallRequest{Name: "secret_op"})
	if err != nil || res.IsErr || !strings.Contains(fmt.Sprint(res.Output), "mcp:admin") || client.called {
		t.Fatalf("expected message override without CallTool, got res=%+v err=%v called=%v", res, err, client.called)
	}
	// Per-tool onDeny="skip" prefixes skipped output and remains non-error.
	skipExec := &mcpToolExecutor{serverID: "srv", client: client, toolName: "secret_op", onDeny: "skip"}
	skipRes, skipErr := skipExec.Execute(deniedCtx, contract.ToolCallRequest{Name: "secret_op"})
	if skipErr != nil || skipRes.IsErr || !strings.HasPrefix(fmt.Sprint(skipRes.Output), "skipped: ") {
		t.Fatalf("expected skip override, got res=%+v err=%v", skipRes, skipErr)
	}
	// Empty per-tool onDeny falls back to client's runtime-wide ApprovalOnDeny ("error").
	fallbackExec := &mcpToolExecutor{serverID: "srv", client: client, toolName: "secret_op"}
	fbRes, fbErr := fallbackExec.Execute(deniedCtx, contract.ToolCallRequest{Name: "secret_op"})
	if fbErr == nil || !fbRes.IsErr {
		t.Fatalf("expected fallback error policy, got res=%+v err=%v", fbRes, fbErr)
	}
}

// stubSkillRanker implements skills.LLMRanker for agentSkillSelector tests.
type stubSkillRanker struct{}

// RankSkills returns empty scores for selector wiring checks.
func (stubSkillRanker) RankSkills(context.Context, string, []skills.Summary, string) (map[string]float64, error) {
	return map[string]float64{}, nil
}

// TestIRPolicyFieldsWired verifies AgentMetadataMode, TokenPolicy compaction/dry-run flags, and SkillSelectionSpec overrides.
func TestIRPolicyFieldsWired(t *testing.T) {
	assertOutputAndTokenPolicyWired(t)
	assertSkillSelectionSpecWired(t)
}

// assertOutputAndTokenPolicyWired verifies AgentMetadataMode and TokenPolicy compaction/dry-run fields copy cleanly.
func assertOutputAndTokenPolicyWired(t *testing.T) {
	t.Helper()
	mode := " Raw "
	globalOut := &contract.OutputPolicy{ToolActivity: true, AgentMetadataMode: contract.AgentMetadataModeSuppress}
	resolvedOut := resolveOutputPolicy(globalOut, &agentir.OutputPolicySpec{AgentMetadataMode: &mode})
	if resolvedOut.AgentMetadataMode != contract.AgentMetadataModeRaw || globalOut.AgentMetadataMode != contract.AgentMetadataModeSuppress {
		t.Fatalf("unexpected AgentMetadataMode resolution: resolved=%q global=%q", resolvedOut.AgentMetadataMode, globalOut.AgentMetadataMode)
	}
	keep, maxChars := 5, 4096
	tp := convertTokenPolicy(&agentir.TokenPolicySpec{KeepRecentTurns: &keep, MaxToolResultChars: &maxChars, DryRun: true})
	if tp == nil || tp.KeepRecentTurns != 5 || tp.MaxToolResultChars != 4096 || !tp.DryRun {
		t.Fatalf("unexpected converted TokenPolicy: %+v", tp)
	}
}

// assertSkillSelectionSpecWired verifies agentSkillSelector applies IR instructions, timeout, fallback, and maxCandidates.
func assertSkillSelectionSpecWired(t *testing.T) {
	t.Helper()
	instr, fallback, timeoutSec, maxCand := "Use domain skills first.", "keyword", 22, 12
	rt := &Runtime{
		SkillRanker:  stubSkillRanker{},
		skillSelOpts: resolveSkillSelectionOptions(BuildOptions{SkillSelectionFallbackToKeyword: false}),
	}
	sel := rt.agentSkillSelector(agentir.AgentSpec{
		SkillSelection: &agentir.SkillSelectionSpec{
			Mode:           "decision",
			Instructions:   &instr,
			TimeoutSeconds: &timeoutSec,
			Fallback:       &fallback,
			MaxCandidates:  &maxCand,
		},
	})
	ds, ok := sel.(skills.DecisionSkillSelector)
	if !ok {
		t.Fatalf("expected DecisionSkillSelector, got %T", sel)
	}
	if ds.Instructions != instr || ds.Timeout != 22*time.Second || !ds.FallbackToKeyword || ds.MaxCandidates != 12 {
		t.Fatalf("unexpected DecisionSkillSelector fields: %+v", ds)
	}
}

// TestWiredCallbacksProtectedPrefixesAndSkillLearning checks custom ProtectedStatePrefixes blocking and skill learning callbacks.
func TestWiredCallbacksProtectedPrefixesAndSkillLearning(t *testing.T) {
	doc := minimalRuntimeTestDoc()
	doc.Runtime.Server.ProtectedStatePrefixes = []string{"auth_", "internal."}
	doc.Runtime.Learning = &agentir.LearningRuntimeSpec{
		SkillsEnabled: true,
		Scope:         skills.ScopeAgent,
	}
	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatalf("Build runtime: %v", err)
	}
	defer func() { _ = rt.Close() }()

	cb := rt.Callbacks.(*wiredCallbacks)
	ctx := context.Background()
	verifyProtectedPrefixBlocking(t, ctx, cb)
	verifySkillLearningCallbacks(t, ctx, rt, cb)
}

// verifyProtectedPrefixBlocking asserts StateSet, StateUpdate (atomic), and StateDelete reject _harnest* and configured prefixes.
func verifyProtectedPrefixBlocking(t *testing.T, ctx context.Context, cb *wiredCallbacks) {
	t.Helper()
	if err := cb.StateSet(ctx, "s1", "ok", "value"); err != nil {
		t.Fatalf("expected ordinary key write to succeed: %v", err)
	}
	for _, forbidden := range []string{"_harnest_meta", "auth_token", "internal.flag"} {
		if err := cb.StateSet(ctx, "s1", forbidden, "x"); err == nil {
			t.Fatalf("expected StateSet to reject protected key %q", forbidden)
		}
		if err := cb.StateDelete(ctx, "s1", forbidden); err == nil {
			t.Fatalf("expected StateDelete to reject protected key %q", forbidden)
		}
	}
	// Mixed batch must fail without applying "safe_key".
	if err := cb.StateUpdate(ctx, "s1", map[string]any{"safe_key": 1, "auth_role": "admin"}); err == nil {
		t.Fatalf("expected StateUpdate to reject protected prefix batch")
	}
	rt, _ := cb.runtime()
	rec, err := rt.Store.GetSession(ctx, "s1")
	if err != nil || rec == nil {
		t.Fatalf("GetSession s1: rec=%v err=%v", rec, err)
	}
	if _, leaked := rec.State["safe_key"]; leaked {
		t.Fatalf("expected rejected StateUpdate batch to leave no partial mutation, got %+v", rec.State)
	}
}

// verifySkillLearningCallbacks checks SkillRecordOutcome and SkillPropose on wiredCallbacks.
func verifySkillLearningCallbacks(t *testing.T, ctx context.Context, rt *Runtime, cb *wiredCallbacks) {
	t.Helper()
	if err := cb.SkillRecordOutcome(ctx, true); err != nil {
		t.Fatalf("SkillRecordOutcome returned unexpected error: %v", err)
	}
	proposed, err := cb.SkillPropose(ctx, "triage", "repeated incident workflow")
	if err != nil || !proposed {
		t.Fatalf("expected SkillPropose=(true,nil), got proposed=%v err=%v", proposed, err)
	}
	assertSkillProposalPersisted(t, ctx, rt, "triage", "repeated incident workflow")
}

// assertSkillProposalPersisted confirms proposals are visible in both LearningStore and SkillReview.
func assertSkillProposalPersisted(t *testing.T, ctx context.Context, rt *Runtime, name, desc string) {
	t.Helper()
	items := rt.SkillLearning.List("")
	if len(items) != 1 || items[0].Name != name || items[0].Description != desc {
		t.Fatalf("unexpected learned skill proposals: %+v", items)
	}
	// Also confirm the proposal was persisted into SkillReview so Playground routes surface it.
	cands, err := rt.SkillReviewList(ctx, "")
	if err != nil || len(cands) != 1 || cands[0].Name != name || cands[0].Instructions != desc {
		t.Fatalf("expected SkillReview draft candidate %q, got cands=%+v err=%v", name, cands, err)
	}
}

// TestPersistentAssetSurvivalAndTransientDeletion proves end-to-end lease runs keep persistent assets while deleting transient assets.
func TestPersistentAssetSurvivalAndTransientDeletion(t *testing.T) {
	for _, kind := range []string{"memory", "filesystem"} {
		t.Run(kind, func(t *testing.T) {
			doc := minimalRuntimeTestDoc()
			root := t.TempDir()
			if kind == "filesystem" {
				doc.Runtime.Storage.Assets = &agentir.StorageBackendSpec{Kind: "filesystem", Path: &root}
			}
			rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{})
			if err != nil {
				t.Fatalf("Build runtime (%s): %v", kind, err)
			}
			defer func() { _ = rt.Close() }()
			assertAssetLeaseSurvival(t, rt)
		})
	}
}

// assertAssetLeaseSurvival runs a turn referencing both persistent and transient uploaded assets and checks post-release state.
func assertAssetLeaseSurvival(t *testing.T, rt *Runtime) {
	t.Helper()
	ctx := context.Background()
	permID, tmpID := putPersistentAndTransientAssets(t, ctx, rt)
	seenLeased := false
	wrapped := wrapWithAssetLeases(rt, stubRunnableFunc(func(context.Context, contract.RunRequest) (contract.RunResult, error) {
		seenLeased = rt.AssetHasLeases(permID) && rt.AssetHasLeases(tmpID)
		return contract.RunResult{Status: contract.StatusDone}, nil
	}))
	_, err := wrapped.Run(ctx, contract.RunRequest{
		RunID: "run-assets-1",
		Input: map[string]any{"asset_ids": []string{permID, tmpID}},
	}, nil)
	if err != nil || !seenLeased {
		t.Fatalf("expected both assets leased during Run, seenLeased=%v err=%v", seenLeased, err)
	}
	assertPostReleaseAssets(t, ctx, rt, permID, tmpID)
}

// putPersistentAndTransientAssets stores one persistent and one transient asset for lease survival testing.
func putPersistentAndTransientAssets(t *testing.T, ctx context.Context, rt *Runtime) (string, string) {
	t.Helper()
	perm, err := rt.Assets.Put(ctx, contract.AssetPutRequest{ID: "perm-doc", MimeType: "text/plain", Data: []byte("keep-me"), Transient: false})
	if err != nil {
		t.Fatalf("Put persistent asset: %v", err)
	}
	tmp, err := rt.Assets.Put(ctx, contract.AssetPutRequest{ID: "tmp-doc", MimeType: "text/plain", Data: []byte("drop-me"), Transient: true})
	if err != nil {
		t.Fatalf("Put transient asset: %v", err)
	}
	return perm.ID, tmp.ID
}

// assertPostReleaseAssets verifies persistent asset stays readable while transient asset is deleted after lease release.
func assertPostReleaseAssets(t *testing.T, ctx context.Context, rt *Runtime, permID, tmpID string) {
	t.Helper()
	// Persistent uploaded session asset must survive ReleaseAssetLease and remain readable via Get.
	gotPerm, err := rt.Assets.Get(ctx, permID)
	if err != nil || gotPerm == nil || string(gotPerm.Data) != "keep-me" || rt.AssetHasLeases(permID) {
		t.Fatalf("expected persistent asset retained after release, got %+v err=%v leased=%v", gotPerm, err, rt.AssetHasLeases(permID))
	}
	// Transient asset must be deleted once its final turn lease is released.
	gotTmp, err := rt.Assets.Get(ctx, tmpID)
	if gotTmp != nil {
		t.Fatalf("expected transient asset deleted after release, got %+v err=%v", gotTmp, err)
	}
}

// TestIRTokenPolicyNewFieldsWired verifies the extended IR tokenPolicy fields lower into contract.TokenPolicy.
func TestIRTokenPolicyNewFieldsWired(t *testing.T) {
	maxCalls, ctxWin, reserve := 7, 8192, 1024
	param := "max_completion_tokens"
	enabled, observe, enforce := true, false, true
	tp := convertTokenPolicy(&agentir.TokenPolicySpec{
		MaxModelCalls:        &maxCalls,
		ContextWindow:        &ctxWin,
		ReserveOutputTokens:  &reserve,
		OutputTokenParameter: &param,
		Enabled:              &enabled,
		Observe:              &observe,
		Enforce:              &enforce,
	})
	if tp == nil || tp.MaxModelCalls != 7 || tp.ContextWindow != 8192 || tp.ReserveOutputTokens != 1024 ||
		tp.OutputTokenParameter != "max_completion_tokens" ||
		tp.Enabled == nil || !*tp.Enabled || tp.Observe == nil || *tp.Observe || tp.Enforce == nil || !*tp.Enforce {
		t.Fatalf("unexpected converted TokenPolicy: %+v", tp)
	}
	// Optional boolean controls must be cloned so runtime policies never alias the IR snapshot.
	enabled = false
	if tp.Enabled == nil || !*tp.Enabled {
		t.Fatalf("expected cloned Enabled pointer, got %+v", tp.Enabled)
	}
}

// minimalRuntimeTestDoc builds a minimal valid agent-ir document for Wave 7B runtime closure tests.
func minimalRuntimeTestDoc() *agentir.Document {
	return &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "wave7b-test"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models: map[string]agentir.ModelSpec{
			"default": {Provider: "openai", Model: "gpt-4o-mini", APIStyle: "chat_completions"},
		},
		Agents: map[string]agentir.AgentSpec{
			"main": {Name: "main", Model: "default"},
		},
		Runtime: agentir.RuntimeSpec{
			Python: agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}
}
