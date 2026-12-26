// Package governance tests pack manifest validation, non-relaxable composition, IR application, and runtime evaluation.
package governance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestComposedPatternsRoundTrip preserves every provider, model and tool constraint in compiled IR.
func TestComposedPatternsRoundTrip(t *testing.T) {
	var spec agentir.GovernanceRuntimeSpec
	for _, p := range [][3]string{{"open*", "gpt-*", "read_*"}, {"*ai", "*-4?", "*_csv"}, {"openai", "gpt-4o", "read_csv"}} {
		spec.Tools = mergeToolGovernance(spec.Tools, &agentir.ToolGovernanceSpec{Allow: []string{p[2]}})
		spec.Models = mergeModelGovernance(spec.Models, &agentir.ModelGovernanceSpec{AllowedProviders: []string{p[0]}, AllowedModels: []string{p[1]}})
	}
	raw, err := json.Marshal(spec)
	var restored agentir.GovernanceRuntimeSpec
	// Compile and load the composite instead of testing only its in-memory representation.
	if err != nil || json.Unmarshal(raw, &restored) != nil {
		t.Fatalf("invalid governance IR: %v", err)
	}
	e := NewEvaluator(&restored)
	// All three contributors permit exactly this combination.
	if e.CheckModel("openai", "gpt-4o", "").Decision != DecisionAllow || e.CheckTool("read_csv").Decision != DecisionAllow {
		t.Fatal("intersection lost a shared match")
	}
	for _, pair := range [][2]string{{"otherai", "gpt-4o"}, {"openai", "gpt-4x"}, {"openai", "gpt-5"}} {
		// Matching only a subset of contributing rules must remain insufficient.
		if e.CheckModel(pair[0], pair[1], "").Decision != DecisionDeny {
			t.Errorf("accepted %v", pair)
		}
	}
	// The flat tool list cannot override the remaining pattern groups.
	if e.CheckTool("read_pdf").Decision != DecisionDeny || e.CheckTool("write_csv").Decision != DecisionDeny {
		t.Fatal("composition widened tool access")
	}
}

// TestBridgeUsageLifetime prevents preflight or terminal hooks from retaining run counters.
func TestBridgeUsageLifetime(t *testing.T) {
	cap := 12
	e := NewEvaluator(&agentir.GovernanceRuntimeSpec{Models: &agentir.ModelGovernanceSpec{TokenPolicy: &agentir.TokenPolicySpec{MaxTotalTokens: &cap}}})
	hooks := e.AsHookExecutor()
	for _, phase := range []string{contract.PhaseAfterInvoke, contract.PhaseOnError} {
		e.CheckModel("openai", "gpt-4o", "r")
		// Checking permissions alone must never allocate a run counter.
		if len(e.usage) != 0 {
			t.Fatal("empty usage retained")
		}
		req := contract.HookRequest{Phase: contract.PhaseAfterModel, InvocationID: "r", Payload: map[string]any{"input_tokens": 6, "output_tokens": 2}}
		for i := range 2 {
			resp, err := hooks.RunPhase(context.Background(), req)
			// The strict cap is crossed on exactly the second response.
			if err != nil || (resp.Error != "") != (i == 1) {
				t.Fatalf("step %d unexpected usage decision: %s %v", i, resp.Error, err)
			}
		}
		_, err := hooks.RunPhase(context.Background(), contract.HookRequest{Phase: phase, InvocationID: "r"})
		// A reused run ID must never inherit usage from a completed or failed run.
		if err != nil || len(e.usage) != 0 {
			t.Errorf("usage survived %s: %v", phase, err)
		}
	}
}

// writeTestFile writes content to path creating parent directories as needed.
func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// boolPtr returns a pointer to b for compact test struct literals.
func boolPtr(b bool) *bool { return &b }

// intPtr returns a pointer to n for compact test struct literals.
func intPtr(n int) *int { return &n }

// strPtr returns a pointer to s for compact test struct literals.
func strPtr(s string) *string { return &s }

// TestLoadPackRejectsTraversalAndInvalidPhase verifies pack validation fails closed on escapes and bad phases.
func TestLoadPackRejectsTraversalAndInvalidPhase(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "pack.yaml"), `
apiVersion: harnest.dev/pack/v1
name: bad-pack
version: 1.0.0
governance:
  hooks:
    before_tool:
      - id: escape
        kind: python
        path: ../outside.py
`, 0o644)
	if _, err := LoadPack(dir); err == nil || !strings.Contains(err.Error(), "escapes pack root") {
		t.Fatalf("expected path escape error, got %v", err)
	}

	dir2 := t.TempDir()
	writeTestFile(t, filepath.Join(dir2, "pack.yaml"), `
apiVersion: harnest.dev/pack/v1
name: bad-phase
version: 1.0.0
governance:
  hooks:
    not_a_phase:
      - id: ok
        kind: process
        command: ["/bin/true"]
`, 0o644)
	if _, err := LoadPack(dir2); err == nil || !strings.Contains(err.Error(), "unsupported phase") {
		t.Fatalf("expected unsupported phase error, got %v", err)
	}
}

// TestComposeNonRelaxablePrecedence verifies stricter rules always win across composed packs.
func TestComposeNonRelaxablePrecedence(t *testing.T) {
	p1Dir := t.TempDir()
	writeTestFile(t, filepath.Join(p1Dir, "pack.yaml"), `
apiVersion: harnest.dev/pack/v1
name: corp
version: 1.0.0
governance:
  enforcement: strict
  auth:
    mode: bearer_env
    tokenEnv: CORP_TOKEN
  tools:
    allow: [read_*, query_*, delete_*]
    deny: [delete_*]
    requireApproval:
      - tools: [query_*]
        message: "Confirm query"
        onDeny: end_run
  models:
    allowedProviders: [openai, anthropic]
    allowedModels: [gpt-4o, claude-*]
    tokenPolicy:
      maxTotalTokens: 1000
      onExceed: warn
  output:
    thinking: false
    agentMetadataMode: normalized
  data:
    protectedStatePrefixes: ["corp:"]
    permissions:
      networkOutbound: ["api.corp.com", "shared.corp.com"]
`, 0o644)

	p2Dir := t.TempDir()
	writeTestFile(t, filepath.Join(p2Dir, "pack.yaml"), `
apiVersion: harnest.dev/pack/v1
name: team
version: 1.0.0
governance:
  enforcement: warn
  tools:
    allow: [read_*, query_*]
    deny: [shell_*]
  models:
    allowedProviders: [openai]
    tokenPolicy:
      maxTotalTokens: 500
      onExceed: error
  output:
    thinking: true
    agentMetadataMode: suppress
  data:
    protectedStatePrefixes: ["team:"]
    permissions:
      networkOutbound: ["api.corp.com"]
`, 0o644)

	packs, err := LoadPacks([]string{p1Dir, p2Dir})
	if err != nil {
		t.Fatalf("LoadPacks failed: %v", err)
	}
	composed, err := Compose(packs)
	if err != nil {
		t.Fatalf("Compose failed: %v", err)
	}
	assertComposedPolicy(t, composed)
}

// assertComposedPolicy verifies non-relaxable precedence outcomes across composed packs.
func assertComposedPolicy(t *testing.T, composed *ComposedPolicy) {
	t.Helper()
	if composed.Enforcement != "strict" {
		t.Fatalf("expected strict enforcement, got %q", composed.Enforcement)
	}
	if composed.Output.Thinking == nil || *composed.Output.Thinking {
		t.Fatalf("expected thinking=false floor to win, got %+v", composed.Output.Thinking)
	}
	if composed.Output.AgentMetadataMode == nil || *composed.Output.AgentMetadataMode != "suppress" {
		t.Fatalf("expected suppress metadata mode, got %+v", composed.Output.AgentMetadataMode)
	}
	assertComposedLimits(t, composed)
}

// assertComposedLimits verifies token, tool, and network intersection floors on a composed policy.
func assertComposedLimits(t *testing.T, composed *ComposedPolicy) {
	t.Helper()
	if *composed.Models.TokenPolicy.MaxTotalTokens != 500 || *composed.Models.TokenPolicy.OnExceed != "error" {
		t.Fatalf("expected min token cap 500 and error onExceed, got %+v", composed.Models.TokenPolicy)
	}
	if len(composed.Tools.Deny) != 2 || len(composed.Tools.Allow) != 2 {
		t.Fatalf("unexpected tool allow/deny composition: %+v", composed.Tools)
	}
	if len(composed.Data.Permissions.NetworkOutbound) != 1 || composed.Data.Permissions.NetworkOutbound[0] != "api.corp.com" {
		t.Fatalf("expected intersected outbound hosts, got %+v", composed.Data.Permissions.NetworkOutbound)
	}
}

// TestComposeRejectsConflictingAuth verifies incompatible non-anonymous auth modes fail fast.
func TestComposeRejectsConflictingAuth(t *testing.T) {
	p1 := &LoadedPack{Manifest: PackManifest{Name: "a", Version: "1", Governance: &GovernanceSpec{Auth: &agentir.AuthRuntimeSpec{Mode: "bearer_env"}}}}
	p2 := &LoadedPack{Manifest: PackManifest{Name: "b", Version: "1", Governance: &GovernanceSpec{Auth: &agentir.AuthRuntimeSpec{Mode: "jwt_jwks"}}}}
	if _, err := Compose([]*LoadedPack{p1, p2}); err == nil || !strings.Contains(err.Error(), "conflicting auth modes") {
		t.Fatalf("expected conflicting auth error, got %v", err)
	}
}

// TestApplyToDocumentAndStageHooks verifies declarative floors and Go/WASM/Python/process hook staging.
func TestApplyToDocumentAndStageHooks(t *testing.T) {
	packDir := t.TempDir()
	writeTestFile(t, filepath.Join(packDir, "hooks", "audit.py"), "def handle(payload, ctx):\n    return {}\n", 0o644)
	writeTestFile(t, filepath.Join(packDir, "hooks", "policy.wasm"), "\x00asm\x01\x00\x00\x00", 0o644)
	writeTestFile(t, filepath.Join(packDir, "hooks", "go_hook"), "#!/bin/sh\nexit 0\n", 0o755)
	writeTestFile(t, filepath.Join(packDir, "pack.yaml"), `
apiVersion: harnest.dev/pack/v1
name: acme
version: 2.0.0
governance:
  auth:
    mode: bearer_env
    tokenEnv: ACME_TOKEN
  models:
    allowedProviders: [openai]
    allowedModels: [gpt-4o*]
  output:
    thinking: false
  data:
    protectedStatePrefixes: ["acme:"]
  hooks:
    before_tool:
      - id: py_audit
        kind: python
        path: hooks/audit.py
        symbol: handle
      - id: wasm_check
        kind: wasm
        path: hooks/policy.wasm
      - id: go_guard
        kind: go
        path: hooks/go_hook
      - id: proc_check
        kind: process
        command: ["/bin/echo", "ok"]
`, 0o644)

	pack, err := LoadPack(packDir)
	if err != nil {
		t.Fatalf("LoadPack failed: %v", err)
	}
	policy, err := Compose([]*LoadedPack{pack})
	if err != nil {
		t.Fatalf("Compose failed: %v", err)
	}
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "demo"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"default": {Provider: "openai", Model: "gpt-4o-mini", APIStyle: "responses"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "default", OutputPolicy: &agentir.OutputPolicySpec{Thinking: boolPtr(true)}}},
		Runtime:    agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}
	stageDir := t.TempDir()
	if err := ApplyToDocument(context.Background(), doc, policy, stageDir); err != nil {
		t.Fatalf("ApplyToDocument failed: %v", err)
	}
	if err := doc.ValidateDeep(); err != nil {
		t.Fatalf("ValidateDeep failed after applying pack: %v", err)
	}
	assertStagedPackDoc(t, doc)

	// Reject forbidden models cleanly at compile time.
	badDoc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "bad"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"default": {Provider: "anthropic", Model: "claude-sonnet", APIStyle: "anthropic_messages"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "default"}},
		Runtime:    agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}
	if err := ApplyToDocument(context.Background(), badDoc, policy, stageDir); err == nil || !strings.Contains(err.Error(), "not allowed by pack governance") {
		t.Fatalf("expected forbidden model error, got %v", err)
	}
}

// assertStagedPackDoc checks auth, output, Python packaging, hook counts, and summary metadata on a governed doc.
func assertStagedPackDoc(t *testing.T, doc *agentir.Document) {
	t.Helper()
	if doc.Runtime.Auth == nil || doc.Runtime.Auth.Mode != "bearer_env" {
		t.Fatalf("expected bearer_env auth floor, got %+v", doc.Runtime.Auth)
	}
	if doc.Agents["main"].OutputPolicy == nil || *doc.Agents["main"].OutputPolicy.Thinking {
		t.Fatalf("expected thinking=false enforced on agent, got %+v", doc.Agents["main"].OutputPolicy)
	}
	assertStagedPackHooks(t, doc)
}

// assertStagedPackHooks checks Python host enablement, hook unit count, and governance summary metadata.
func assertStagedPackHooks(t *testing.T, doc *agentir.Document) {
	t.Helper()
	if !doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "host" {
		t.Fatalf("expected python host mode enabled for python pack hook, got %+v", doc.Runtime.Python)
	}
	if len(doc.Hooks) != 4 || len(doc.Runtime.Governance.Hooks[contract.PhaseBeforeTool]) != 4 {
		t.Fatalf("expected 4 staged pack hooks, got hooks=%d bindings=%d", len(doc.Hooks), len(doc.Runtime.Governance.Hooks[contract.PhaseBeforeTool]))
	}
	sum := Summarize(doc, CoverageFull)
	if sum == nil || sum.HookCount != 4 || len(sum.HookKinds) != 3 {
		t.Fatalf("unexpected governance summary: %+v", sum)
	}
}

// TestEvaluatorRulesAndCoverage verifies tool/model/token decisions and strict vs warn coverage checks.
func TestEvaluatorRulesAndCoverage(t *testing.T) {
	ev := NewEvaluator(&agentir.GovernanceRuntimeSpec{
		Enforcement: "strict",
		Tools: &agentir.ToolGovernanceSpec{
			Allow: []string{"read_*", "pay_*"},
			Deny:  []string{"read_secret*"},
			RequireApproval: []agentir.GovernanceApprovalRule{
				{Tools: []string{"pay_*"}, Message: "Approve payment", OnDeny: "end_run"},
			},
		},
		Models: &agentir.ModelGovernanceSpec{
			AllowedProviders: []string{"openai"},
			AllowedModels:    []string{"gpt-4o*"},
			TokenPolicy:      &agentir.TokenPolicySpec{MaxTotalTokens: intPtr(100), OnExceed: strPtr("error")},
		},
	})
	assertToolDecisions(t, ev)
	assertModelAndCoverageDecisions(t, ev)
}

// assertToolDecisions checks allow, deny-overrides-allow, approval, and allowlist enforcement.
func assertToolDecisions(t *testing.T, ev *Evaluator) {
	t.Helper()
	if d := ev.CheckTool("read_doc"); d.Decision != DecisionAllow {
		t.Fatalf("expected read_doc allow, got %+v", d)
	}
	if d := ev.CheckTool("read_secret_key"); d.Decision != DecisionDeny {
		t.Fatalf("expected deny to override allow, got %+v", d)
	}
	if d := ev.CheckTool("pay_invoice"); d.Decision != DecisionRequireApproval || d.OnDeny != "end_run" {
		t.Fatalf("expected require_approval with end_run, got %+v", d)
	}
	if d := ev.CheckTool("exec_shell"); d.Decision != DecisionDeny {
		t.Fatalf("expected unlisted tool denied by allowlist, got %+v", d)
	}
}

// assertModelAndCoverageDecisions checks model allowlist, token budget, and strict/complete coverage checks.
func assertModelAndCoverageDecisions(t *testing.T, ev *Evaluator) {
	t.Helper()
	if d := ev.CheckModel("openai", "gpt-4o-mini", "r1"); d.Decision != DecisionAllow {
		t.Fatalf("expected allowed model, got %+v", d)
	}
	if d := ev.RecordModelUsage("r1", 60, 50); d.Decision != DecisionDeny {
		t.Fatalf("expected token budget deny, got %+v", d)
	}
	if rep := ev.CheckCoverage([]string{contract.PhaseBeforeTool}); rep.Err == nil || rep.Level != CoverageOuterOnly {
		t.Fatalf("expected strict coverage error, got %+v", rep)
	}
	if rep := ev.CheckCoverage(RequiredBridgeHooks); rep.Err != nil || rep.Level != CoverageBridgeIntercepted {
		t.Fatalf("expected bridge_intercepted coverage, got %+v", rep)
	}
}

// TestDenyRulesMixedYAMLAndComposePrecedence verifies tools.deny accepts string globs and object rules with end_run precedence.
func TestDenyRulesMixedYAMLAndComposePrecedence(t *testing.T) {
	p1Dir := t.TempDir()
	writeTestFile(t, filepath.Join(p1Dir, "pack.yaml"), `
apiVersion: harnest.dev/pack/v1
name: base-deny
version: 1.0.0
governance:
  enforcement: strict
  tools:
    deny:
      - drop_table
      - tools: [wipe_ledger]
        message: "Ledger wipe hard-stopped"
        onDeny: end_run
`, 0o644)

	p2Dir := t.TempDir()
	writeTestFile(t, filepath.Join(p2Dir, "pack.yaml"), `
apiVersion: harnest.dev/pack/v1
name: soft-deny
version: 1.0.0
governance:
  enforcement: warn
  tools:
    deny:
      - tool: wipe_ledger
        message: "Softer team denial"
        onDeny: tell_model
`, 0o644)

	packs, err := LoadPacks([]string{p1Dir, p2Dir})
	if err != nil {
		t.Fatalf("LoadPacks failed: %v", err)
	}
	composed, err := Compose(packs)
	if err != nil {
		t.Fatalf("Compose failed: %v", err)
	}
	ev := NewEvaluator(&agentir.GovernanceRuntimeSpec{Enforcement: composed.Enforcement, Tools: composed.Tools})
	// Confirm plain string deny entries still default to tell_model.
	if d := ev.CheckTool("drop_table"); d.Decision != DecisionDeny || d.OnDeny != "tell_model" {
		t.Fatalf("expected drop_table deny tell_model, got %+v", d)
	}
	// Confirm end_run from any composed pack beats tell_model and keeps the end_run message.
	if d := ev.CheckTool("wipe_ledger"); d.Decision != DecisionDeny || d.OnDeny != "end_run" || d.Reason != "Ledger wipe hard-stopped" {
		t.Fatalf("expected wipe_ledger deny end_run with custom message, got %+v", d)
	}
}

// TestLoadPackSkillsPackagesAndCodeMarkers verifies inert validation of skills, packages, pack.py, and pack.go markers.
func TestLoadPackSkillsPackagesAndCodeMarkers(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "skills", "acme-guide", "SKILL.md"), "---\nname: acme-guide\n---\n", 0o644)
	writeTestFile(t, filepath.Join(dir, "wheels", "acme_guard-1.0.0-py3-none-any.whl"), "whl", 0o644)
	writeTestFile(t, filepath.Join(dir, "pack.py"), "# inert\n", 0o644)
	writeTestFile(t, filepath.Join(dir, "pack.go"), "package main\n", 0o644)
	writeTestFile(t, filepath.Join(dir, "pack.yaml"), `
apiVersion: harnest.dev/pack/v1
name: acme-ext
version: 1.0.0
description: Acme extension pack
skills:
  - skills/acme-guide
packages:
  - pydantic>=2.0
  - wheels/acme_guard-1.0.0-py3-none-any.whl
`, 0o644)
	loaded, err := LoadPack(dir)
	if err != nil {
		t.Fatalf("LoadPack failed: %v", err)
	}
	if !loaded.HasPackPy || !loaded.HasPackGo || len(loaded.Manifest.Skills) != 1 || len(loaded.Manifest.Packages) != 2 {
		t.Fatalf("unexpected loaded pack metadata: %+v", loaded)
	}
	assertInvalidPackAssetsRejected(t)
}

// assertInvalidPackAssetsRejected ensures direct URL packages and skills missing SKILL.md fail validation.
func assertInvalidPackAssetsRejected(t *testing.T) {
	t.Helper()
	badURL := t.TempDir()
	writeTestFile(t, filepath.Join(badURL, "pack.yaml"), `
apiVersion: harnest.dev/pack/v1
name: bad-pkg
version: 1.0.0
packages:
  - "foo @ https://example.com/foo.whl"
`, 0o644)
	if _, err := LoadPack(badURL); err == nil || !strings.Contains(err.Error(), "direct URLs") {
		t.Fatalf("expected direct URL rejection, got %v", err)
	}
	badSkill := t.TempDir()
	if err := os.MkdirAll(filepath.Join(badSkill, "skills", "empty-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(badSkill, "pack.yaml"), `
apiVersion: harnest.dev/pack/v1
name: bad-skill
version: 1.0.0
skills:
  - skills/empty-skill
`, 0o644)
	if _, err := LoadPack(badSkill); err == nil || !strings.Contains(err.Error(), "SKILL.md") {
		t.Fatalf("expected missing SKILL.md error, got %v", err)
	}
}
