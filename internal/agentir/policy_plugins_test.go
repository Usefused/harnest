// Package agentir tests extended policy specs and Agent Plugins 1.0 data dir and stdio command/args expansion.
package agentir

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestWave7A1PolicySpecRoundTripAndValidation verifies new OutputPolicy, TokenPolicy, and SkillSelection fields.
func TestWave7A1PolicySpecRoundTripAndValidation(t *testing.T) {
	mode := "normalized"
	keep := 4
	maxChars := 2048
	instr := "Prefer domain skills."
	timeout := 15
	fallback := "none"
	maxCand := 8
	agent := AgentSpec{
		Name:           "policy-agent",
		Model:          "m",
		OutputPolicy:   &OutputPolicySpec{AgentMetadataMode: &mode},
		TokenPolicy:    &TokenPolicySpec{KeepRecentTurns: &keep, MaxToolResultChars: &maxChars, DryRun: true},
		SkillSelection: &SkillSelectionSpec{Mode: "decision", Instructions: &instr, TimeoutSeconds: &timeout, Fallback: &fallback, MaxCandidates: &maxCand},
	}
	raw, err := json.Marshal(agent)
	if err != nil {
		t.Fatalf("marshal AgentSpec: %v", err)
	}
	var decoded AgentSpec
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal AgentSpec: %v", err)
	}
	assertDecodedWave7A1Policies(t, decoded)
	assertWave7A1PolicyValidationRejects(t)
}

// assertDecodedWave7A1Policies verifies all newly added policy fields survive JSON round-trip.
func assertDecodedWave7A1Policies(t *testing.T, a AgentSpec) {
	t.Helper()
	if derefString(a.OutputPolicy.AgentMetadataMode) != "normalized" {
		t.Fatalf("unexpected agentMetadataMode: %v", a.OutputPolicy.AgentMetadataMode)
	}
	assertDecodedTokenPolicy(t, a.TokenPolicy)
	assertDecodedSkillSelection(t, a.SkillSelection)
}

// assertDecodedTokenPolicy verifies KeepRecentTurns, MaxToolResultChars, and DryRun survived round-trip.
func assertDecodedTokenPolicy(t *testing.T, tp *TokenPolicySpec) {
	t.Helper()
	if !tp.DryRun || tp.KeepRecentTurns == nil || *tp.KeepRecentTurns != 4 || tp.MaxToolResultChars == nil || *tp.MaxToolResultChars != 2048 {
		t.Fatalf("unexpected tokenPolicy: %+v", tp)
	}
}

// assertDecodedSkillSelection verifies Instructions, Fallback, TimeoutSeconds, and MaxCandidates survived round-trip.
func assertDecodedSkillSelection(t *testing.T, ss *SkillSelectionSpec) {
	t.Helper()
	if derefString(ss.Instructions) != "Prefer domain skills." || derefString(ss.Fallback) != "none" || ss.TimeoutSeconds == nil || *ss.TimeoutSeconds != 15 || ss.MaxCandidates == nil || *ss.MaxCandidates != 8 {
		t.Fatalf("unexpected skillSelection: %+v", ss)
	}
}

// assertWave7A1PolicyValidationRejects ensures invalid metadata mode and non-positive integer bounds fail validation.
func assertWave7A1PolicyValidationRejects(t *testing.T) {
	t.Helper()
	badMode := "verbose"
	if err := validateOutputPolicy("a1", &OutputPolicySpec{AgentMetadataMode: &badMode}); err == nil {
		t.Fatalf("expected invalid agentMetadataMode rejected")
	}
	zero := 0
	if err := validateTokenPolicy("a1", &TokenPolicySpec{KeepRecentTurns: &zero}); err == nil {
		t.Fatalf("expected zero keepRecentTurns rejected")
	}
	if err := validateTokenPolicy("a1", &TokenPolicySpec{MaxToolResultChars: &zero}); err == nil {
		t.Fatalf("expected zero maxToolResultChars rejected")
	}
	if err := validateSkillSelection("a1", &SkillSelectionSpec{TimeoutSeconds: &zero}); err == nil {
		t.Fatalf("expected zero timeoutSeconds rejected")
	}
	if err := validateSkillSelection("a1", &SkillSelectionSpec{MaxCandidates: &zero}); err == nil {
		t.Fatalf("expected zero maxCandidates rejected")
	}
}

// TestPluginDefaultDataDirAndCommandArgsExpansion verifies ~/.local/share/harnest/agent-plugins/<name>, MkdirAll, string command+args, and ./ resolution.
func TestPluginDefaultDataDirAndCommandArgsExpansion(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("HARNEST_PLUGIN_DATA_DIR", "")

	dir := t.TempDir()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: plug-default\n")
	writeFixtureFile(t, dir, "instructions.md", "Use plugin.\n")
	writeFixtureFile(t, dir, "agent-plugins/myplug/plugin.json", `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"myplug"}`)
	writeFixtureFile(t, dir, "agent-plugins/myplug/mcp.json", `{"mcpServers":{"srv":{"type":"stdio","command":"./bin/run","args":["./server.py","--data","${PLUGIN_DATA}"],"cwd":"./sub","env":{"DATA":"${PLUGIN_DATA}"}}}}`)

	doc, err := LoadDeclarativeBundle(dir, "")
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	srv, ok := doc.MCPServers["srv"]
	if !ok {
		t.Fatalf("expected plugin MCP server srv loaded")
	}
	resolvedRoot, err := filepath.EvalSymlinks(filepath.Join(dir, "agent-plugins", "myplug"))
	if err != nil {
		resolvedRoot = filepath.Join(dir, "agent-plugins", "myplug")
	}
	wantData := filepath.Join(fakeHome, ".local", "share", "harnest", "agent-plugins", "myplug")
	assertExpandedPluginServer(t, srv, resolvedRoot, wantData)
}

// assertExpandedPluginServer checks created default plugin data dir, command+args expansion, cwd, and env.
func assertExpandedPluginServer(t *testing.T, srv MCPServerSpec, resolvedRoot, wantData string) {
	t.Helper()
	// Verify default data directory was created automatically.
	if info, err := os.Stat(wantData); err != nil || !info.IsDir() {
		t.Fatalf("expected default plugin data dir %q created, err=%v", wantData, err)
	}
	if len(srv.Command) != 4 || srv.Command[0] != filepath.Join(resolvedRoot, "bin/run") || srv.Command[1] != filepath.Join(resolvedRoot, "server.py") || srv.Command[3] != wantData {
		t.Fatalf("unexpected expanded command+args: %+v", srv.Command)
	}
	if derefString(srv.Cwd) != filepath.Join(resolvedRoot, "sub") || srv.Env["DATA"] != wantData {
		t.Fatalf("unexpected cwd/env: cwd=%q env=%+v", derefString(srv.Cwd), srv.Env)
	}
}
