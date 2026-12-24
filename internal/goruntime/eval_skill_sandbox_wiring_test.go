// Package goruntime verifies end-to-end Wave 3C runtime wiring for eval gating, extended callbacks, policies, sandboxes, and selectors.
package goruntime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/decisions"
	"harnest.dev/harnest/internal/goruntime/sandbox"
	"harnest.dev/harnest/internal/goruntime/skills"
)

// TestUnconfiguredOnlineEvalsReturns404 verifies WIRE022: unconfigured runtimes leave Evals nil and serve 404 on HEAD/GET /evaluations/online.
func TestUnconfiguredOnlineEvalsReturns404(t *testing.T) {
	t.Setenv("HARNEST_EVAL_ONLINE", "")
	t.Setenv("HARNEST_EVAL_CAPTURE", "")
	doc := newExtensionTestDoc(nil)
	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()
	if rt.Evals != nil {
		t.Fatalf("expected nil Evals when online evals are unconfigured")
	}
	ts := httptest.NewServer(rt.Handler)
	defer ts.Close()
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		req, _ := http.NewRequest(method, ts.URL+"/evaluations/online", nil)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s /evaluations/online failed: %v", method, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for %s /evaluations/online when unconfigured, got %d", method, resp.StatusCode)
		}
	}
}

// TestExtendedCallbacksEmitUIMemoryStateAndCredentials verifies EmitUI cap, MemorySearch/Store, StateSet/Delete, ServerState, Credential redaction, and Asset leases.
func TestExtendedCallbacksEmitUIMemoryStateAndCredentials(t *testing.T) {
	doc := newExtensionTestDoc(nil)
	rt, err := BuildFull(context.Background(), doc, t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatalf("BuildFull failed: %v", err)
	}
	defer rt.Close()
	cb := rt.Callbacks.(*wiredCallbacks)

	assertEmitUIAndMemoryCallbacks(t, cb, rt.Runtime)
	assertStateAndServerStateCallbacks(t, cb)
	assertCredentialRedactionAndAssetLeases(t, cb, rt.Runtime)
}

// assertEmitUIAndMemoryCallbacks tests active UI sink delivery, 64 KiB cap enforcement, and MemoryStore/MemorySearch.
func assertEmitUIAndMemoryCallbacks(t *testing.T, cb *wiredCallbacks, rt *Runtime) {
	t.Helper()
	var emitted []map[string]any
	uiCtx := WithUIEventSink(context.Background(), func(_ context.Context, ev map[string]any) error {
		emitted = append(emitted, ev)
		return nil
	})
	if err := cb.EmitUI(uiCtx, map[string]any{"type": "card", "text": "ok"}); err != nil || len(emitted) != 1 {
		t.Fatalf("EmitUI failed: count=%d err=%v", len(emitted), err)
	}
	oversized := map[string]any{"blob": strings.Repeat("x", contract.MaxUIEventBytes+16)}
	if err := cb.EmitUI(uiCtx, oversized); err == nil {
		t.Fatalf("expected EmitUI to reject payloads exceeding 64 KiB")
	}
	if err := cb.MemoryStore(context.Background(), "tenant-a", "pref/theme", "dark"); err != nil {
		t.Fatalf("MemoryStore failed: %v", err)
	}
	hits, err := cb.MemorySearch(context.Background(), "tenant-a", "pref/", 10)
	if err != nil || hits["pref/theme"] != "dark" {
		t.Fatalf("MemorySearch failed: hits=%+v err=%v", hits, err)
	}
	if rt.LongTermMemory == nil {
		t.Fatalf("expected LongTermMemory FullMemoryStore to be initialized")
	}
}

// assertStateAndServerStateCallbacks tests public state mutation, _harnest protection, and server-private state isolation.
func assertStateAndServerStateCallbacks(t *testing.T, cb *wiredCallbacks) {
	t.Helper()
	ctx := context.Background()
	if err := cb.StateSet(ctx, "s1", "mode", "fast"); err != nil {
		t.Fatalf("StateSet failed: %v", err)
	}
	if err := cb.StateSet(ctx, "s1", "_harnest_internal", "forged"); err == nil {
		t.Fatalf("expected StateSet to reject reserved _harnest keys")
	}
	if err := cb.StateUpdate(ctx, "s1", map[string]any{"lang": "go"}); err != nil {
		t.Fatalf("StateUpdate failed: %v", err)
	}
	if err := cb.StateDelete(ctx, "s1", "mode"); err != nil {
		t.Fatalf("StateDelete failed: %v", err)
	}
	st, err := cb.GetState(ctx, "s1")
	if err != nil || st["lang"] != "go" || st["mode"] != nil {
		t.Fatalf("unexpected public state: %+v err=%v", st, err)
	}
	assertServerStateRoundTrip(t, cb, "s1")
}

// assertServerStateRoundTrip checks ServerStateSet, ServerStateGet, ServerStateSnapshot, and ServerStateDelete.
func assertServerStateRoundTrip(t *testing.T, cb *wiredCallbacks, sessionID string) {
	t.Helper()
	ctx := context.Background()
	if err := cb.ServerStateSet(ctx, sessionID, "token_id", "srv-99"); err != nil {
		t.Fatalf("ServerStateSet failed: %v", err)
	}
	val, found, err := cb.ServerStateGet(ctx, sessionID, "token_id")
	if err != nil || !found || val != "srv-99" {
		t.Fatalf("ServerStateGet failed: val=%v found=%v err=%v", val, found, err)
	}
	snap, err := cb.ServerStateSnapshot(ctx, sessionID)
	if err != nil || snap["token_id"] != "srv-99" {
		t.Fatalf("ServerStateSnapshot failed: snap=%+v err=%v", snap, err)
	}
	if err := cb.ServerStateDelete(ctx, sessionID, "token_id"); err != nil {
		t.Fatalf("ServerStateDelete failed: %v", err)
	}
}

// assertCredentialRedactionAndAssetLeases verifies Credential redaction and transient media lease tracking.
func assertCredentialRedactionAndAssetLeases(t *testing.T, cb *wiredCallbacks, rt *Runtime) {
	t.Helper()
	cred := contract.NewCredential("super-secret-token")
	if cred.String() != contract.RedactedCredentialValue || strings.Contains(cred.GoString(), "super-secret-token") {
		t.Fatalf("expected Credential formatting to redact raw value, got %q", cred.String())
	}
	if cred.Reveal() != "super-secret-token" {
		t.Fatalf("expected Credential.Reveal to return raw secret")
	}
	assertAssetStatLeaseAndDelete(t, cb, rt)
}

// assertAssetStatLeaseAndDelete checks PutAsset, AssetStat, transient leases, and AssetDelete.
func assertAssetStatLeaseAndDelete(t *testing.T, cb *wiredCallbacks, rt *Runtime) {
	t.Helper()
	ctx := context.Background()
	if _, err := cb.PutAsset(ctx, contract.AssetPutRequest{ID: "img1", MimeType: "text/plain", Data: []byte("abc")}); err != nil {
		t.Fatalf("PutAsset failed: %v", err)
	}
	stat, err := cb.AssetStat(ctx, "img1")
	if err != nil || stat == nil || stat.ID != "img1" || len(stat.Data) != 0 {
		t.Fatalf("AssetStat failed: stat=%+v err=%v", stat, err)
	}
	assertAssetLeaseRoundTrip(t, rt, "img1", "lease-1")
	if err := cb.AssetDelete(ctx, "img1"); err != nil {
		t.Fatalf("AssetDelete failed: %v", err)
	}
}

// assertAssetLeaseRoundTrip verifies BindAssetLease, AssetHasLeases, and ReleaseAssetLease transitions.
func assertAssetLeaseRoundTrip(t *testing.T, rt *Runtime, assetID, leaseID string) {
	t.Helper()
	ctx := context.Background()
	if err := rt.BindAssetLease(ctx, assetID, leaseID); err != nil || !rt.AssetHasLeases(assetID) {
		t.Fatalf("BindAssetLease failed: err=%v has=%v", err, rt.AssetHasLeases(assetID))
	}
	if err := rt.ReleaseAssetLease(ctx, leaseID); err != nil || rt.AssetHasLeases(assetID) {
		t.Fatalf("ReleaseAssetLease failed: err=%v has=%v", err, rt.AssetHasLeases(assetID))
	}
}

// TestPermissionPolicySandboxGrantsAndDecisionSkillSelector verifies outbound URL denial, non-inheriting sandbox grants, and real DecisionSkillSelector wiring.
func TestPermissionPolicySandboxGrantsAndDecisionSkillSelector(t *testing.T) {
	tmp := t.TempDir()
	allowedDir := writePolicyTestFixtures(t, tmp)
	pyImg := "python:3.12"
	blockedURL := "https://blocked.invalid/tool"
	doc := newExtensionTestDoc(nil)
	doc.Tools = map[string]agentir.ToolSpec{
		"ext_http": {Name: "ext_http", Runtime: agentir.ToolRuntimeSpec{Kind: "http", URL: &blockedURL}},
	}
	doc.Sandboxes = map[string]agentir.SandboxSpec{"py": {Image: &pyImg}}
	doc.Agents["child"] = agentir.AgentSpec{Name: "child", Model: "m"}
	parent := doc.Agents["main"]
	parent.Sandboxes = []string{"py"}
	parent.Subagents = []string{"child"}
	parent.SkillSelection = &agentir.SkillSelectionSpec{Mode: "decision", MaxSkills: intPtr(2)}
	doc.Agents["main"] = parent
	doc.Skills = map[string]agentir.SkillSpec{"s1": {Name: "s1", Path: "skills/s1"}}
	doc.Runtime.Permissions = &agentir.PermissionsSpec{
		NetworkOutbound:     []string{"api.allowed.example"},
		FilesystemReadOnly:  []string{allowedDir, filepath.Join(tmp, "skills")},
		FilesystemReadWrite: []string{allowedDir},
	}

	rt, err := BuildFull(context.Background(), doc, tmp, BuildOptions{
		DecisionProvider: decisions.NewFixtureDecisionProvider(),
		SandboxProviders: map[string]contract.SandboxExecutor{"py": stubSandboxExec{}},
	})
	if err != nil {
		t.Fatalf("BuildFull failed: %v", err)
	}
	defer rt.Close()
	assertPolicySandboxAndSelector(t, rt.Runtime, tmp)
}

// writePolicyTestFixtures creates the allowed directory and sample SKILL.md used by policy tests.
func writePolicyTestFixtures(t *testing.T, tmp string) string {
	t.Helper()
	allowedDir := filepath.Join(tmp, "allowed")
	if err := os.MkdirAll(allowedDir, 0o755); err != nil {
		t.Fatalf("mkdir allowed: %v", err)
	}
	skillDir := filepath.Join(tmp, "skills", "s1")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: s1\ndescription: demo\n---\n\nbody\n"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	return allowedDir
}

// assertPolicySandboxAndSelector verifies outbound denial, filesystem denial, non-inheriting sandbox grants, and DecisionSkillSelector wiring.
func assertPolicySandboxAndSelector(t *testing.T, rt *Runtime, tmp string) {
	t.Helper()
	if _, err := rt.Tools["ext_http"].Execute(context.Background(), contract.ToolCallRequest{Name: "ext_http"}); err == nil {
		t.Fatalf("expected PermissionPolicy to deny outbound HTTP tool call")
	}
	if err := rt.CheckRead(filepath.Join(tmp, "secret.txt")); err == nil {
		t.Fatalf("expected CheckRead to deny path outside allowed root")
	}
	cb := rt.Callbacks.(*wiredCallbacks)
	if _, err := cb.RunSandbox(WithAgentName(context.Background(), "main"), contract.SandboxRunRequest{Name: "py", Code: "print(1)"}); err != nil {
		t.Fatalf("expected parent agent main to be granted sandbox py, got %v", err)
	}
	if _, err := cb.RunSandbox(WithAgentName(context.Background(), "child"), contract.SandboxRunRequest{Name: "py", Code: "print(1)"}); !errors.Is(err, sandbox.ErrSandboxAccessDenied) {
		t.Fatalf("expected child agent to be denied non-inherited sandbox py, got %v", err)
	}
	ds, ok := rt.SkillSelector.(skills.DecisionSkillSelector)
	if !ok || ds.Provider == nil {
		t.Fatalf("expected DecisionSkillSelector with real DecisionProvider, got %T (%+v)", rt.SkillSelector, rt.SkillSelector)
	}
}

// stubSandboxExec returns a succeeded sandbox result for grant enforcement tests.
type stubSandboxExec struct{}

// Run returns a synthetic succeeded SandboxRunResult.
func (stubSandboxExec) Run(context.Context, contract.SandboxRunRequest) (contract.SandboxRunResult, error) {
	return contract.SandboxRunResult{Status: contract.SandboxStatusSucceeded, Stdout: "ok"}, nil
}

// stubToolExec returns a simple success result for skill-learning test tools.
type stubToolExec struct{}

// Execute returns a synthetic ok ToolCallResult.
func (stubToolExec) Execute(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: "ok"}, nil
}

// intPtr allocates an integer pointer for IR policy specs in tests.
func intPtr(v int) *int { return &v }
