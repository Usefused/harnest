// File wave12c_test.go verifies chained hook merging, HookCount, before_mcp headers, policyAssetStore forwarding, toolRunnable, EvaluateDecision, SkillPropose ordering, defaultLearningSubject, strict skill fallback, and extension capability enum validation.
package goruntime

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/decisions"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/skills"
)

// w12cHookFunc adapts a function to contract.HookExecutor for runtime tests.
type w12cHookFunc func(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error)

// RunPhase delegates directly to the wrapped hook function.
func (f w12cHookFunc) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	return f(ctx, req)
}

// TestChainedHookExecutorMergeAndHookCount verifies AgentPrincipal/RewrittenMessages merge and HookCount across hook executors.
func TestChainedHookExecutorMergeAndHookCount(t *testing.T) {
	h1 := w12cHookFunc(func(context.Context, contract.HookRequest) (contract.HookResponse, error) {
		return contract.HookResponse{
			AgentPrincipal: &contract.AgentRuntimePrincipal{Subject: "u1", Permissions: []string{"read"}},
		}, nil
	})
	h2 := w12cHookFunc(func(context.Context, contract.HookRequest) (contract.HookResponse, error) {
		return contract.HookResponse{
			AgentPrincipal:    &contract.AgentRuntimePrincipal{Permissions: []string{"write"}},
			RewrittenMessages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}},
		}, nil
	})
	chained := chainHookExecutors(h1, h2)
	resp, err := chained.RunPhase(context.Background(), contract.HookRequest{Phase: contract.PhaseBeforeModel})
	if err != nil {
		t.Fatalf("RunPhase: %v", err)
	}
	if resp.AgentPrincipal == nil || resp.AgentPrincipal.Subject != "u1" || len(resp.AgentPrincipal.Permissions) != 2 {
		t.Fatalf("expected merged AgentPrincipal with read+write, got %+v", resp.AgentPrincipal)
	}
	if len(resp.RewrittenMessages) != 1 || resp.RewrittenMessages[0].Content[0].Text != "hi" {
		t.Fatalf("expected merged RewrittenMessages, got %+v", resp.RewrittenMessages)
	}
	assertHookPhaseCounts(t, chained, h1, h2)
}

// assertHookPhaseCounts confirms chainedHookExecutor and compositeHookExecutor implement HookPhaseCounter accurately.
func assertHookPhaseCounts(t *testing.T, chained, h1, h2 contract.HookExecutor) {
	t.Helper()
	counter, ok := chained.(contract.HookPhaseCounter)
	if !ok || counter.HookCount(contract.PhaseBeforeModel) != 2 {
		t.Fatalf("expected HookCount=2, got ok=%v count=%v", ok, counter.HookCount(contract.PhaseBeforeModel))
	}
	comp := &compositeHookExecutor{phases: map[string][]contract.HookExecutor{contract.PhaseBeforeModel: {h1, h2}}}
	if comp.HookCount(contract.PhaseBeforeModel) != 2 || comp.HookCount(contract.PhaseAfterModel) != 0 {
		t.Fatalf("unexpected compositeHookExecutor HookCount")
	}
}

// TestBeforeMCPHeadersForwarded verifies runBeforeMCPHook injects resp.Headers into the call context via attachMCPHeaders.
func TestBeforeMCPHeadersForwarded(t *testing.T) {
	prev := attachMCPHeaders
	defer func() { attachMCPHeaders = prev }()
	var gotHeaders map[string]string
	attachMCPHeaders = func(ctx context.Context, hdrs map[string]string) context.Context {
		gotHeaders = hdrs
		return ctx
	}
	hooks := w12cHookFunc(func(context.Context, contract.HookRequest) (contract.HookResponse, error) {
		return contract.HookResponse{Headers: map[string]string{"X-Test": "ok"}}, nil
	})
	_, _, blockedRes, blocked := runBeforeMCPHook(context.Background(), hooks, "srv", "tool", contract.ToolCallRequest{})
	if blocked || blockedRes.IsErr || gotHeaders["X-Test"] != "ok" {
		t.Fatalf("expected X-Test=ok forwarded, got blocked=%v hdrs=%+v", blocked, gotHeaders)
	}
}

// TestPolicyAssetStoreForwardsMetadataAndLeases verifies Stat, URL, BindLease, MarkTransient, ReleaseLease, and HasLeases forwarding.
func TestPolicyAssetStoreForwardsMetadataAndLeases(t *testing.T) {
	root := t.TempDir()
	mem := assets.NewMemoryAssetStore(assets.Config{})
	perms, err := security.NewPermissionPolicy(&agentir.PermissionsSpec{FilesystemReadWrite: []string{root}})
	if err != nil {
		t.Fatalf("NewPermissionPolicy: %v", err)
	}
	wrapped := &policyAssetStore{inner: mem, perms: perms, root: root}
	ctx := context.Background()
	if _, err := wrapped.Put(ctx, contract.AssetPutRequest{ID: "a1", SessionID: "s1", Data: []byte("abc")}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	stat, err := wrapped.Stat(ctx, "a1")
	if err != nil || stat == nil || stat.Data != nil {
		t.Fatalf("expected metadata-only Stat, got %+v err=%v", stat, err)
	}
	u, err := wrapped.URL(ctx, "a1")
	if err != nil || u == "" {
		t.Fatalf("expected asset URL, got %q err=%v", u, err)
	}
	assertPolicyAssetLeaseLifecycle(t, ctx, wrapped, "a1")
}

// assertPolicyAssetLeaseLifecycle checks MarkTransient, BindLease, HasLeases, ReleaseLease, and transient deletion.
func assertPolicyAssetLeaseLifecycle(t *testing.T, ctx context.Context, wrapped *policyAssetStore, assetID string) {
	t.Helper()
	if err := wrapped.MarkTransient(assetID); err != nil {
		t.Fatalf("MarkTransient: %v", err)
	}
	if err := wrapped.BindLease(ctx, assetID, "l1"); err != nil || !wrapped.HasLeases(assetID) {
		t.Fatalf("expected active lease l1, err=%v has=%v", err, wrapped.HasLeases(assetID))
	}
	if err := wrapped.ReleaseLease(ctx, "l1"); err != nil || wrapped.HasLeases(assetID) {
		t.Fatalf("expected lease released, err=%v has=%v", err, wrapped.HasLeases(assetID))
	}
	if got, _ := wrapped.Get(ctx, assetID); got != nil {
		t.Fatalf("expected transient asset deleted after release, got %+v", got)
	}
}

// w12cResumableTool emits a UI event, returns a non-string route, and supports Suspend/Resume.
type w12cResumableTool struct{}

// Execute emits an event and returns a suspension on input "pause", or a non-string route otherwise.
func (w12cResumableTool) Execute(ctx context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	_ = emitUIToContextSink(ctx, map[string]any{"type": "progress", "pct": 50})
	if req.Input["mode"] == "pause" {
		return contract.ToolCallResult{Suspend: &contract.SuspendInfo{Reason: "mid_call", ContinuationID: "k1"}}, nil
	}
	return contract.ToolCallResult{Output: map[string]any{"route": 7}}, nil
}

// Resume returns a completed ToolCallResult carrying a non-string route.
func (w12cResumableTool) Resume(_ context.Context, _ contract.ToolCallRequest, approved bool, _ string, _ map[string]any) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: map[string]any{"approved": approved, "route": 9}}, nil
}

// TestToolRunnableStreamingNonStringRouteAndResume verifies emit streaming, non-string routes, and Suspend/Resume.
func TestToolRunnableStreamingNonStringRouteAndResume(t *testing.T) {
	tr := &toolRunnable{name: "step", exec: w12cResumableTool{}}
	var events []contract.StreamEvent
	emit := func(ev contract.StreamEvent) { events = append(events, ev) }
	res, err := tr.Run(context.Background(), contract.RunRequest{RunID: "r1", Input: map[string]any{"mode": "go"}}, emit)
	if err != nil || res.StateDelta["route"] != 7 || len(events) != 1 || events[0].Type != "progress" {
		t.Fatalf("unexpected Run result: res=%+v events=%+v err=%v", res, events, err)
	}
	assertToolRunnableResume(t, tr, emit)
}

// assertToolRunnableResume verifies mid-call Suspend and Resume propagation through toolRunnable.
func assertToolRunnableResume(t *testing.T, tr *toolRunnable, emit contract.EmitFunc) {
	t.Helper()
	sus, err := tr.Run(context.Background(), contract.RunRequest{RunID: "r2", Input: map[string]any{"mode": "pause"}}, emit)
	if err != nil || sus.Status != contract.StatusSuspended || sus.Suspend == nil {
		t.Fatalf("expected suspended RunResult, got %+v err=%v", sus, err)
	}
	done, err := tr.Resume(context.Background(), contract.ResumeRequest{RunID: "r2", ContinuationID: "k1", Payload: map[string]any{"approved": true}}, emit)
	if err != nil || done.Status != contract.StatusDone || done.StateDelta["route"] != 9 {
		t.Fatalf("unexpected Resume result: %+v err=%v", done, err)
	}
}

// TestEvaluateDecisionCallbackAndGating verifies wiredCallbacks.EvaluateDecision emits decision_result only when allowed.
func TestEvaluateDecisionCallbackAndGating(t *testing.T) {
	truth := true
	fix := decisions.NewFixtureDecisionProvider()
	fix.RegisterName("allow_it", contract.DecisionResult{Kind: contract.DecisionKindPredicate, Predicate: &truth})
	dec := decisions.NewDecisions(fix, nil)
	_ = dec.Register("allow_it", contract.DecisionRequest{Kind: contract.DecisionKindPredicate, Prompt: "ok?"})
	rt := &Runtime{Decisions: dec, DecisionProvider: fix, outputPolicy: &contract.OutputPolicy{DecisionResults: true}}
	cb := &wiredCallbacks{rt: &rt}
	var seen []map[string]any
	ctx := WithUIEventSink(context.Background(), func(_ context.Context, ev map[string]any) error {
		seen = append(seen, ev)
		return nil
	})
	out, err := cb.EvaluateDecision(ctx, contract.DecisionEvalRequest{Kind: "predicate", Name: "allow_it", Input: "x"})
	if err != nil || out.Decision != true || len(seen) != 1 || seen[0]["type"] != "decision_result" {
		t.Fatalf("unexpected EvaluateDecision result: out=%+v seen=%+v err=%v", out, seen, err)
	}
	rt.outputPolicy.DecisionResults = false
	seen = nil
	if _, err := cb.EvaluateDecision(ctx, contract.DecisionEvalRequest{Kind: "predicate", Name: "allow_it", Input: "x"}); err != nil || len(seen) != 0 {
		t.Fatalf("expected decision_result suppressed when policy disabled, seen=%+v err=%v", seen, err)
	}
}

// TestSkillProposeSubjectFallbackAndExtensionEnum verifies ProposeDraft-first, defaultLearningSubject, fallback error, and unknown extension capability rejection.
func TestSkillProposeSubjectFallbackAndExtensionEnum(t *testing.T) {
	doc := minimalRuntimeTestDoc()
	doc.Runtime.Learning = &agentir.LearningRuntimeSpec{SkillsEnabled: true, Scope: skills.ScopeAgent, MinSuccessfulRuns: 5}
	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer func() { _ = rt.Close() }()
	cb := rt.Callbacks.(*wiredCallbacks)
	ok, err := cb.SkillPropose(context.Background(), "fast-draft", "works before 5 runs")
	if err != nil || !ok {
		t.Fatalf("expected ProposeDraft to succeed with MinSuccessfulRuns=5, got ok=%v err=%v", ok, err)
	}
	if rt.defaultLearningSubject() != "" {
		t.Fatalf("expected empty subject for ScopeAgent")
	}
	rt.Document.Runtime.Learning.Scope = skills.ScopeUser
	if subj := rt.defaultLearningSubject(); subj == "" {
		t.Fatalf("expected non-empty subject for ScopeUser")
	}
	fallbackErr := "error"
	sel := rt.agentSkillSelector(agentir.AgentSpec{SkillSelection: &agentir.SkillSelectionSpec{Mode: "decision", Fallback: &fallbackErr}})
	if _, err := sel.Select(context.Background(), "help", []skills.Summary{{Name: "s1"}}, &agentir.SkillSelectionSpec{Mode: "decision", Fallback: &fallbackErr}); err == nil {
		t.Fatalf("expected strict fallback:error failure without provider/ranker")
	}
	extDoc := newExtensionTestDoc(map[string]agentir.ExtensionSpec{
		"bad": {Name: "bad", Path: filepath.Join("extensions", "bad"), Capabilities: []string{"bogus:cap"}},
	})
	if _, err := Build(context.Background(), extDoc, t.TempDir(), BuildOptions{}); err == nil || !strings.Contains(err.Error(), "unknown capability") {
		t.Fatalf("expected unknown capability rejection, got %v", err)
	}
}
