// Regression tests verifying Pass 2 IR discovery and JSON marshaling invariants.
package agentir

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
)

// assertMCPAllowEmptyRoundTrip verifies explicit empty allowlists survive JSON round-trip as non-nil empty slices.
func assertMCPAllowEmptyRoundTrip(t *testing.T, url string) {
	t.Helper()
	denyAll := MCPServerSpec{
		Transport:      "streamable_http",
		URL:            &url,
		Resources:      true,
		ResourcesAllow: []string{},
		Prompts:        true,
		PromptsAllow:   []string{},
	}
	rawDeny, err := json.Marshal(denyAll)
	// Abort if marshaling an explicit empty allowlist fails unexpectedly.
	if err != nil {
		t.Fatalf("marshal denyAll: %v", err)
	}
	var decoded MCPServerSpec
	// Abort if unmarshaling the compiled MCP spec fails.
	if err := json.Unmarshal(rawDeny, &decoded); err != nil {
		t.Fatalf("unmarshal denyAll: %v", err)
	}
	// Non-nil empty slices must stay non-nil after JSON round-trip so runtime never fails open.
	if decoded.ResourcesAllow == nil || len(decoded.ResourcesAllow) != 0 {
		t.Fatalf("expected non-nil empty ResourcesAllow, got %#v (%s)", decoded.ResourcesAllow, rawDeny)
	}
	if decoded.PromptsAllow == nil || len(decoded.PromptsAllow) != 0 {
		t.Fatalf("expected non-nil empty PromptsAllow, got %#v (%s)", decoded.PromptsAllow, rawDeny)
	}
}

// assertMCPAllowNilOmitted verifies nil allowlist slices are omitted from serialized JSON rather than emitted as null.
func assertMCPAllowNilOmitted(t *testing.T, url string) {
	t.Helper()
	unrestricted := MCPServerSpec{
		Transport: "streamable_http",
		URL:       &url,
		Resources: true,
	}
	rawOpen, err := json.Marshal(unrestricted)
	if err != nil {
		t.Fatalf("marshal unrestricted: %v", err)
	}
	var openMap map[string]any
	if err := json.Unmarshal(rawOpen, &openMap); err != nil {
		t.Fatalf("unmarshal raw map: %v", err)
	}
	// Nil allowlists must be omitted rather than serialized as null so agent-ir.schema.json validates cleanly.
	if _, exists := openMap["resourcesAllow"]; exists {
		t.Fatalf("expected nil ResourcesAllow to be omitted, got %s", rawOpen)
	}
	if _, exists := openMap["promptsAllow"]; exists {
		t.Fatalf("expected nil PromptsAllow to be omitted, got %s", rawOpen)
	}
}

// TestMCPAllowEmptySliceSurvivesJSONRoundTrip verifies explicit empty allowlists serialize as [] while nil omits the key.
func TestMCPAllowEmptySliceSurvivesJSONRoundTrip(t *testing.T) {
	url := "https://mcp.example.com"
	assertMCPAllowEmptyRoundTrip(t, url)
	assertMCPAllowNilOmitted(t, url)
}

// TestDiscoverSkillResourcesRelativeAndNestedSubagents verifies skill-relative companion paths and multi-level folder subagents.
func TestDiscoverSkillResourcesRelativeAndNestedSubagents(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: root-agent\n")
	writeFixtureFile(t, dir, "instructions.md", "Root instructions.")
	writeFixtureFile(t, dir, "skills/policy/SKILL.md", "---\nname: policy\ndescription: Refund policy\n---\nBody.\n")
	writeFixtureFile(t, dir, "skills/policy/references/tiers.md", "Gold tier")
	writeFixtureFile(t, dir, "subagents/level1/instructions.md", "Level 1 specialist.")
	writeFixtureFile(t, dir, "subagents/level1/skills/l1/SKILL.md", "---\nname: l1\ndescription: L1 skill\n---\nL1 body.\n")
	writeFixtureFile(t, dir, "subagents/level1/skills/l1/references/guide.md", "Guide")
	writeFixtureFile(t, dir, "subagents/level1/subagents/level2/instructions.md", "Level 2 specialist.")

	doc, err := LoadDeclarativeBundle(dir, "")
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	// Root skill resources must be relative to the skill directory so runtime skill loaders do not double-prefix paths.
	if !slices.Equal(doc.Skills["policy"].Resources, []string{"references/tiers.md"}) {
		t.Fatalf("expected relative root skill resources, got %v", doc.Skills["policy"].Resources)
	}
	// Subagent skill resources must also stay relative to their own skill directory while spec.Path carries the subagent prefix.
	if !slices.Equal(doc.Skills["l1"].Resources, []string{"references/guide.md"}) {
		t.Fatalf("expected relative subagent skill resources, got %v", doc.Skills["l1"].Resources)
	}
	// Nested folder subagent level2 must be merged into doc.Agents with a root-rebased instruction file path.
	l2, ok := doc.Agents["level2"]
	if !ok {
		t.Fatalf("expected nested subagent level2 in doc.Agents, got %v", doc.Agents)
	}
	wantInstr := filepath.ToSlash("subagents/level1/subagents/level2/instructions.md")
	if l2.Instruction == nil || l2.Instruction.File == nil || *l2.Instruction.File != wantInstr {
		t.Fatalf("expected level2 instruction %q, got %+v", wantInstr, l2.Instruction)
	}
}

// TestPluginMCPStaticHeadersAndValidation verifies static headers decode from agent-plugins/*/mcp.json and reject CRLF injection.
func TestPluginMCPStaticHeadersAndValidation(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: header-agent\n")
	writeFixtureFile(t, dir, "instructions.md", "Root instructions.")
	writeFixtureFile(t, dir, "agent-plugins/warehouse/plugin.json", `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"warehouse","version":"1.0.0"}`)
	writeFixtureFile(t, dir, "agent-plugins/warehouse/mcp.json", `{
  "mcpServers": {
    "good": {
      "type": "streamable-http",
      "url": "https://warehouse.example.com/mcp",
      "headers": {
        "X-Tenant": "acme",
        "X-Client": "support-agent"
      }
    },
    "injected": {
      "type": "streamable-http",
      "url": "https://warehouse.example.com/mcp",
      "headers": {
        "X-Bad": "ok\r\nX-Evil: injected"
      }
    }
  }
}`)
	doc, err := LoadDeclarativeBundle(dir, "")
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	good, ok := doc.MCPServers["good"]
	if !ok || good.Headers["X-Tenant"] != "acme" || good.Headers["X-Client"] != "support-agent" {
		t.Fatalf("expected decoded static headers on good MCP server, got %+v", good.Headers)
	}
	// Invalid server containing CR/LF header injection must be skipped during plugin MCP registration.
	if _, exists := doc.MCPServers["injected"]; exists {
		t.Fatalf("expected CRLF-injected MCP server to be rejected, but it was loaded")
	}
}
