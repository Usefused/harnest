// Package agentir tests declarative agent.yaml file-based folder auto-discovery and precedence.
package agentir

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestLoadAgentYAMLAutoDiscoversStandardFolders verifies instructions, skills, MCP, tools, and subagents load with minimal agent.yaml.
func TestLoadAgentYAMLAutoDiscoversStandardFolders(t *testing.T) {
	dir := t.TempDir()
	writeDiscoveryFixture(t, dir)

	doc, err := LoadAgentYAML(filepath.Join(dir, "agent.yaml"))
	if err != nil {
		t.Fatalf("LoadAgentYAML failed: %v", err)
	}
	root := doc.Agents["my-agent"]
	assertDiscoveredInstructionsAndSkills(t, doc, root)
	assertDiscoveredMCPAndTools(t, doc, root)
	assertDiscoveredSubagent(t, doc, root)
	// Presence of tools/refund.py automatically flips Python runtime requirement on with host packaging.
	if !doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "host" {
		t.Fatalf("expected python required with host packaging, got %+v", doc.Runtime.Python)
	}
}

// writeDiscoveryFixture populates a complete file-based agent tree with explicit overrides, ignored files, and symlink escape.
func writeDiscoveryFixture(t *testing.T, dir string) {
	t.Helper()
	writeFixtureFile(t, dir, "agent.yaml", "name: my-agent\nmodel: openai/gpt-4o-mini\nskills:\n  policy:\n    name: policy\n    description: Explicit override\n    path: skills/policy/SKILL.md\n")
	writeFixtureFile(t, dir, "instructions.md", "Root instructions from file.")
	writeFixtureFile(t, dir, "skills/policy/SKILL.md", "---\nname: policy\ndescription: File description\n---\nPolicy body.\n")
	writeFixtureFile(t, dir, "skills/policy/references/tiers.md", "Gold tier")
	writeFixtureFile(t, dir, "skills/_draft/SKILL.md", "---\nname: draft\ndescription: Ignored\n---\n")
	writeFixtureFile(t, dir, "agent-plugins/acme/skills/guide/SKILL.md", "---\nname: acme-guide\ndescription: Plugin skill\n---\nGuide.\n")
	writeFixtureFile(t, dir, "mcp/billing.yaml", "transport: streamable_http\nurl: https://mcp.example.com/billing\n")
	writeFixtureFile(t, dir, "mcp/_example.yaml", "transport: streamable_http\nurl: https://ignored.example.com\n")
	writeFixtureFile(t, dir, "agent-plugins/acme/mcp.json", `{"mcpServers":{"crm":{"transport":"streamable_http","url":"https://mcp.example.com/crm"}}}`)
	writeFixtureFile(t, dir, "tools/calc.wasm", "\x00asm\x01\x00\x00\x00")
	writeFixtureFile(t, dir, "tools/calc.yaml", "description: Calculator WASM\n")
	writeFixtureFile(t, dir, "tools/http_lookup.yaml", "description: HTTP lookup\nruntime:\n  kind: http\n  url: https://api.example.com/lookup\n")
	writeFixtureFile(t, dir, "tools/refund.py", "def issue_refund(order_id: str, cents: int) -> dict:\n    \"\"\"Issue an order refund.\"\"\"\n    return {'order_id': order_id, 'cents': cents}\n")
	writeFixtureFile(t, dir, "tools/_example.py", "def ignored() -> str:\n    return 'nope'\n")
	writeFixtureFile(t, dir, "subagents/billing/agent.yaml", "name: billing\n")
	writeFixtureFile(t, dir, "subagents/billing/instructions.md", "Billing specialist.")
	writeFixtureFile(t, dir, "subagents/billing/skills/invoice/SKILL.md", "---\nname: invoice\ndescription: Invoice rules\n---\nBody.\n")
	writeFixtureFile(t, dir, "subagents/billing/tools/tax.py", "def compute_tax(amount: float) -> float:\n    \"\"\"Compute tax.\"\"\"\n    return amount * 0.1\n")

	// Create a symlink escaping dir to verify containment skips outside skills safely.
	outside := t.TempDir()
	writeFixtureFile(t, outside, "SKILL.md", "---\nname: escaped\ndescription: Must not load\n---\n")
	_ = os.MkdirAll(filepath.Join(dir, "skills"), 0755)
	_ = os.Symlink(outside, filepath.Join(dir, "skills", "escaped"))
}

// assertDiscoveredInstructionsAndSkills verifies instructions.md, skill precedence, resources, plugins, and escape filtering.
func assertDiscoveredInstructionsAndSkills(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	if root.Instruction == nil || root.Instruction.File == nil || *root.Instruction.File != "instructions.md" {
		t.Fatalf("expected auto-attached instructions.md, got %+v", root.Instruction)
	}
	if doc.Skills["policy"].Description != "Explicit override" {
		t.Fatalf("expected explicit skill override to win, got %+v", doc.Skills["policy"])
	}
	if _, ok := doc.Skills["draft"]; ok {
		t.Fatalf("underscore-prefixed skill should be ignored")
	}
	if _, ok := doc.Skills["escaped"]; ok {
		t.Fatalf("symlink-escaping skill must be ignored")
	}
	if !slices.Contains(root.Skills, "acme-guide") || !slices.Contains(root.Skills, "policy") {
		t.Fatalf("expected plugin and local skills attached to root, got %v", root.Skills)
	}
}

// assertDiscoveredMCPAndTools verifies MCP servers and WASM/YAML/Python tool discovery and metadata merging.
func assertDiscoveredMCPAndTools(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	assertDiscoveredMCP(t, doc, root)
	assertDiscoveredTools(t, doc, root)
}

// assertDiscoveredMCP checks mcp/*.yaml and plugin mcp.json discovery while ignoring underscore examples.
func assertDiscoveredMCP(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	if _, ok := doc.MCPServers["_example"]; ok {
		t.Fatalf("underscore MCP file should be ignored")
	}
	if !slices.Contains(root.MCP, "billing") || !slices.Contains(root.MCP, "crm") {
		t.Fatalf("expected billing and crm MCP servers attached, got %v", root.MCP)
	}
}

// assertDiscoveredTools checks WASM sibling metadata, YAML HTTP tools, and Python unit auto-binding.
func assertDiscoveredTools(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	assertDiscoveredWasmTool(t, doc)
	assertDiscoveredPyAndYAMLTools(t, doc, root)
}

// assertDiscoveredWasmTool checks that calc.wasm merged sibling calc.yaml metadata.
func assertDiscoveredWasmTool(t *testing.T, doc *Document) {
	t.Helper()
	calc, ok := doc.Tools["calc"]
	if !ok || calc.Runtime.Kind != "wasm" || calc.Description == nil || *calc.Description != "Calculator WASM" {
		t.Fatalf("expected calc WASM tool with sibling metadata, got %+v", calc)
	}
}

// assertDiscoveredPyAndYAMLTools verifies HTTP YAML and Python unit tools bind cleanly while ignoring underscore files.
func assertDiscoveredPyAndYAMLTools(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	if !slices.Contains(root.Tools, "http_lookup") || !slices.Contains(root.Tools, "issue_refund") {
		t.Fatalf("expected http_lookup and issue_refund attached, got %v", root.Tools)
	}
	if _, ok := doc.Tools["ignored"]; ok {
		t.Fatalf("underscore Python tool file should be ignored")
	}
	refund := doc.Tools["issue_refund"]
	if refund.Runtime.Kind != "python_unit" || refund.Runtime.Module == nil || *refund.Runtime.Module != "tools.refund" {
		t.Fatalf("unexpected python_unit binding: %+v", refund)
	}
}

// assertDiscoveredSubagent verifies child agent model inheritance and path rebasing.
func assertDiscoveredSubagent(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	if !slices.Contains(root.Subagents, "billing") {
		t.Fatalf("expected billing subagent attached to root, got %v", root.Subagents)
	}
	sub := doc.Agents["billing"]
	if sub.Model != root.Model {
		t.Fatalf("expected subagent to inherit parent model %q, got %q", root.Model, sub.Model)
	}
	if sub.Instruction == nil || sub.Instruction.File == nil || *sub.Instruction.File != "subagents/billing/instructions.md" {
		t.Fatalf("expected rebased subagent instruction path, got %+v", sub.Instruction)
	}
	tax := doc.Tools["compute_tax"]
	if tax.Runtime.Module == nil || *tax.Runtime.Module != "subagents.billing.tools.tax" {
		t.Fatalf("expected rebased subagent python tool module, got %+v", tax.Runtime)
	}
}

// writeFixtureFile creates parent directories and writes UTF-8 content inside test temp dirs.
func writeFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// TestLoadAgentYAMLZeroPythonWhenNoPyTools verifies pure WASM + MCP + skill bundles stay python.required=false.
func TestLoadAgentYAMLZeroPythonWhenNoPyTools(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "agent.yaml", "name: pure-go\nmodel: openai/gpt-4o-mini\n")
	writeFixtureFile(t, dir, "instructions.md", "Pure Go.")
	writeFixtureFile(t, dir, "skills/guide/SKILL.md", "---\nname: guide\ndescription: Guide\n---\nBody\n")
	writeFixtureFile(t, dir, "tools/echo.wasm", "\x00asm\x01\x00\x00\x00")
	writeFixtureFile(t, dir, "mcp/remote.yaml", "transport: streamable_http\nurl: https://mcp.example.com/api\n")

	doc, err := LoadAgentYAML(filepath.Join(dir, "agent.yaml"))
	if err != nil {
		t.Fatalf("LoadAgentYAML failed: %v", err)
	}
	if doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "none" {
		t.Fatalf("expected zero-Python runtime metadata, got %+v", doc.Runtime.Python)
	}
}
