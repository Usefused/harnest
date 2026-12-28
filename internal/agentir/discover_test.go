// Package agentir tests zero-YAML file-based folder auto-discovery and subagent composition.
package agentir

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestLoadDeclarativeBundleAutoDiscoversStandardFolders verifies instructions, skills, MCP, tools, subagents, and extensions load without agent.yaml.
func TestLoadDeclarativeBundleAutoDiscoversStandardFolders(t *testing.T) {
	dir := t.TempDir()
	writeDiscoveryFixture(t, dir)

	doc, err := LoadDeclarativeBundle(dir, "")
	// Confirm complete zero-YAML folder bundle discovers and validates cleanly.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	root := doc.Agents["my-agent"]
	assertDiscoveredInstructionsAndSkills(t, doc, root)
	assertDiscoveredMCPAndTools(t, doc, root)
	assertDiscoveredSubagents(t, doc, root)
	// Presence of tools/issue_refund.py automatically flips Python runtime requirement on with host packaging.
	if !doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "host" {
		t.Fatalf("expected python required with host packaging, got %+v", doc.Runtime.Python)
	}
}

// writeDiscoveryFixture populates a zero-YAML bundle tree with folder/file subagents, Go extension, ignored files, and symlink escape.
func writeDiscoveryFixture(t *testing.T, dir string) {
	t.Helper()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: my-agent\n")
	writeFixtureFile(t, dir, "instructions.md", "Root instructions from file.")
	writeFixtureFile(t, dir, "skills/policy/SKILL.md", "---\nname: policy\ndescription: File description\n---\nPolicy body.\n")
	writeFixtureFile(t, dir, "skills/policy/references/tiers.md", "Gold tier")
	writeFixtureFile(t, dir, "skills/_draft/SKILL.md", "---\nname: draft\ndescription: Ignored\n---\n")
	writeFixtureFile(t, dir, "agent-plugins/acme/skills/guide/SKILL.md", "---\nname: acme-guide\ndescription: Plugin skill\n---\nGuide.\n")
	writeFixtureFile(t, dir, "mcp/billing.yaml", "transport: streamable_http\nurl: https://mcp.example.com/billing\n")
	writeFixtureFile(t, dir, "mcp/_example.yaml", "transport: streamable_http\nurl: https://ignored.example.com\n")
	writeFixtureFile(t, dir, "agent-plugins/acme/mcp.json", `{"mcpServers":{"crm":{"transport":"streamable_http","url":"https://mcp.example.com/crm"}}}`)
	writeFixtureFile(t, dir, "tools/http_lookup.yaml", "description: Ignored YAML tool\nruntime:\n  kind: http\n  url: https://api.example.com/lookup\n")
	writeFixtureFile(t, dir, "tools/issue_refund.py", "def issue_refund(order_id: str, cents: int) -> dict:\n    \"\"\"Issue an order refund.\"\"\"\n    return {'order_id': order_id, 'cents': cents}\n")
	writeFixtureFile(t, dir, "tools/_example.py", "def ignored() -> str:\n    return 'nope'\n")
	writeFixtureFile(t, dir, "subagents/billing/instructions.md", "Billing specialist.")
	writeFixtureFile(t, dir, "subagents/billing/skills/invoice/SKILL.md", "---\nname: invoice\ndescription: Invoice rules\n---\nBody.\n")
	writeFixtureFile(t, dir, "subagents/billing/tools/compute_tax.py", "def compute_tax(amount: float) -> float:\n    \"\"\"Compute tax.\"\"\"\n    return amount * 0.1\n")
	writeFixtureFile(t, dir, "subagents/reviewer.go", "package subagents\n\nvar Reviewer = struct{}{}\n")
	writeFixtureFile(t, dir, "subagents/legacy_only/agent.yaml", "name: legacy_only\n")
	writeFixtureFile(t, dir, "models/Order.schema.json", `{"type":"object","properties":{"id":{"type":"string"}}}`)
	writeFixtureFile(t, dir, "models/Legacy.yaml", "type: object\nproperties:\n  id:\n    type: string\n")
	writeFixtureFile(t, dir, "sandbox/default.yaml", "provider: docker\ntimeoutSeconds: 30\n")
	writeFixtureFile(t, dir, "lifecycle/audit.yaml", "runtime:\n  kind: native_go\n  symbol: audit_hook\n")
	writeFixtureFile(t, dir, "lifecycle/audit_py.py", "from harnest.sdk import hook\n\n@hook\ndef audit_py(ctx, data):\n    \"\"\"Audit hook.\"\"\"\n    return {}\n")
	writeFixtureFile(t, dir, "tasks/reconcile.yaml", "runtime:\n  kind: native_go\n  symbol: reconcile_job\nqueue: billing\n")
	writeFixtureFile(t, dir, "tasks/reconcile_py.py", "from harnest.sdk import task\n\n@task\ndef reconcile_py(ctx, data):\n    \"\"\"Reconcile job.\"\"\"\n    return {}\n")
	writeFixtureFile(t, dir, "cron/nightly.yaml", "schedule: '0 3 * * *'\ntask: reconcile\n")
	writeFixtureFile(t, dir, "cron/nightly_py.py", "from harnest.sdk import cron\n\n@cron(schedule='0 3 * * *')\ndef nightly_py(ctx):\n    \"\"\"Nightly job.\"\"\"\n    return {}\n")
	writeFixtureFile(t, dir, "extensions/payments/extension.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: payments\n  version: 1.0.0\nruntime:\n  language: go\n  entrypoint: extension.go\ncapabilities:\n  - lifecycle.tool\n")
	writeFixtureFile(t, dir, "extensions/payments/extension.go", "package payments\n")
	writeFixtureFile(t, dir, "agent-plugins/acme/plugin.json", `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"acme","version":"1.0.0"}`)

	// Create a symlink escaping dir to verify containment skips outside skills safely.
	outside := t.TempDir()
	writeFixtureFile(t, outside, "SKILL.md", "---\nname: escaped\ndescription: Must not load\n---\n")
	_ = os.MkdirAll(filepath.Join(dir, "skills"), 0o755)
	_ = os.Symlink(outside, filepath.Join(dir, "skills", "escaped"))
}

// assertDiscoveredInstructionsAndSkills verifies instructions.md, skill resources, plugins, and escape filtering.
func assertDiscoveredInstructionsAndSkills(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	// Confirm root instructions.md attached automatically.
	if root.Instruction == nil || root.Instruction.File == nil || *root.Instruction.File != "instructions.md" {
		t.Fatalf("expected auto-attached instructions.md, got %+v", root.Instruction)
	}
	// Confirm skill description parsed from SKILL.md frontmatter.
	if doc.Skills["policy"].Description != "File description" {
		t.Fatalf("expected frontmatter skill description, got %+v", doc.Skills["policy"])
	}
	// Confirm underscore-prefixed skill directories are ignored.
	if _, ok := doc.Skills["draft"]; ok {
		t.Fatalf("underscore-prefixed skill should be ignored")
	}
	// Confirm symlink-escaping skill directories are ignored.
	if _, ok := doc.Skills["escaped"]; ok {
		t.Fatalf("symlink-escaping skill must be ignored")
	}
	// Confirm both local and Agent Plugin skills attached to root.
	if !slices.Contains(root.Skills, "acme-guide") || !slices.Contains(root.Skills, "policy") {
		t.Fatalf("expected plugin and local skills attached to root, got %v", root.Skills)
	}
}

// assertDiscoveredMCPAndTools verifies MCP servers, Python tools, YAML tool exclusion, and folder resources.
func assertDiscoveredMCPAndTools(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	// Confirm underscore MCP file was ignored.
	if _, ok := doc.MCPServers["_example"]; ok {
		t.Fatalf("underscore MCP file should be ignored")
	}
	// Confirm mcp/*.yaml and agent-plugins/*/mcp.json servers attached to root.
	if !slices.Contains(root.MCP, "billing") || !slices.Contains(root.MCP, "crm") {
		t.Fatalf("expected billing and crm MCP servers attached, got %v", root.MCP)
	}
	// Confirm Python tool attached and YAML tool file was ignored.
	if !slices.Contains(root.Tools, "issue_refund") {
		t.Fatalf("expected issue_refund attached, got %v", root.Tools)
	}
	if _, ok := doc.Tools["http_lookup"]; ok {
		t.Fatalf("YAML tool file must be ignored, got %+v", doc.Tools)
	}
	// Confirm underscore Python tool was ignored.
	if _, ok := doc.Tools["ignored"]; ok {
		t.Fatalf("underscore Python tool file should be ignored")
	}
	assertDiscoveredFolderEntities(t, doc, root)
}

// assertDiscoveredFolderEntities checks JSON Schema dataModels, Python units, Go extensions, and YAML exclusion.
func assertDiscoveredFolderEntities(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	// Confirm JSON Schema data model loaded from models/.
	if _, ok := doc.DataModels["Order"]; !ok {
		t.Fatalf("expected Order dataModel discovered, got %+v", doc.DataModels)
	}
	// Confirm Python lifecycle hook, task, and cron loaded.
	if _, ok := doc.Hooks["audit_py"]; !ok {
		t.Fatalf("expected lifecycle/audit_py discovered, got %+v", doc.Hooks)
	}
	if _, ok := doc.Tasks["reconcile_py"]; !ok || doc.Crons["nightly_py"].Schedule == "" {
		t.Fatalf("expected tasks/reconcile_py and cron/nightly_py discovered, got %+v %+v", doc.Tasks, doc.Crons)
	}
	// Confirm Go extension loaded with Language="go".
	if ext, ok := doc.Extensions["payments"]; !ok || ext.Language != "go" {
		t.Fatalf("expected Go extension payments discovered, got %+v", doc.Extensions)
	}
	assertYAMLUnitsIgnored(t, doc, root)
}

// assertYAMLUnitsIgnored confirms YAML files in models/, sandbox/, lifecycle/, tasks/, and cron/ are ignored.
func assertYAMLUnitsIgnored(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	// Confirm models/*.yaml was ignored.
	if _, ok := doc.DataModels["Legacy"]; ok {
		t.Fatalf("YAML model file must be ignored, got %+v", doc.DataModels)
	}
	// Confirm sandbox/*.yaml was ignored.
	if _, ok := doc.Sandboxes["default"]; ok || slices.Contains(root.Sandboxes, "default") {
		t.Fatalf("YAML sandbox file must be ignored, got %+v / %v", doc.Sandboxes, root.Sandboxes)
	}
	// Confirm lifecycle/*.yaml was ignored.
	if _, ok := doc.Hooks["audit"]; ok {
		t.Fatalf("YAML lifecycle file must be ignored, got %+v", doc.Hooks)
	}
	// Confirm tasks/*.yaml and cron/*.yaml were ignored.
	if _, ok := doc.Tasks["reconcile"]; ok || doc.Crons["nightly"].Schedule != "" {
		t.Fatalf("YAML task and cron files must be ignored, got %+v %+v", doc.Tasks, doc.Crons)
	}
}

// assertDiscoveredSubagents verifies folder subagents/<name>/instructions.md, flat subagents/<name>.go, and agent.yaml exclusion.
func assertDiscoveredSubagents(t *testing.T, doc *Document, root AgentSpec) {
	t.Helper()
	// Confirm subagents/billing/instructions.md and subagents/reviewer.go attached to root.
	if !slices.Contains(root.Subagents, "billing") || !slices.Contains(root.Subagents, "reviewer") {
		t.Fatalf("expected billing and reviewer subagents attached to root, got %v", root.Subagents)
	}
	// Confirm retired subagents/legacy_only/agent.yaml without instructions.md or agent.go was ignored.
	if _, ok := doc.Agents["legacy_only"]; ok || slices.Contains(root.Subagents, "legacy_only") {
		t.Fatalf("expected retired subagents/*/agent.yaml to be ignored, got %+v", doc.Agents)
	}
	sub := doc.Agents["billing"]
	// Confirm subagent inherited parent model and rebased its instructions.md path.
	if sub.Model != root.Model || sub.Instruction == nil || derefString(sub.Instruction.File) != "subagents/billing/instructions.md" {
		t.Fatalf("unexpected billing subagent spec: %+v", sub)
	}
	tax := doc.Tools["compute_tax"]
	// Confirm child Python tool module path was rebased to subagents.billing.tools.compute_tax.
	if tax.Runtime.Module == nil || *tax.Runtime.Module != "subagents.billing.tools.compute_tax" {
		t.Fatalf("expected rebased subagent python tool module, got %+v", tax.Runtime)
	}
}

// writeFixtureFile creates parent directories and writes UTF-8 content inside test temp dirs.
func writeFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	// Fail test setup immediately if directory creation fails.
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	// Fail test setup immediately if file write fails.
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestLoadDeclarativeBundleZeroPythonWhenPureGo verifies pure Go + MCP + skill + Go extension bundles stay python.required=false.
func TestLoadDeclarativeBundleZeroPythonWhenPureGo(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: pure-go\n")
	writeFixtureFile(t, dir, "instructions.md", "Pure Go.")
	writeFixtureFile(t, dir, "skills/guide/SKILL.md", "---\nname: guide\ndescription: Guide\n---\nBody\n")
	writeFixtureFile(t, dir, "tools/status.go", "package tools\n")
	writeFixtureFile(t, dir, "mcp/remote.yaml", "transport: streamable_http\nurl: https://mcp.example.com/api\n")
	writeFixtureFile(t, dir, "subagents/specialist.go", "package subagents\n")
	writeFixtureFile(t, dir, "extensions/audit_go/extension.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: audit_go\n  version: 0.1.0\nruntime:\n  entrypoint: extension:Extension\ncapabilities:\n  - lifecycle.agent\n")
	writeFixtureFile(t, dir, "extensions/audit_go/extension.go", "package audit_go\n")

	doc, err := LoadDeclarativeBundle(dir, "")
	// Confirm pure Go bundle loads cleanly.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	// Confirm runtime.python.required remains false with packaging=none.
	if doc.Runtime.Python.Required || doc.Runtime.Python.Packaging != "none" {
		t.Fatalf("expected zero-Python runtime metadata, got %+v", doc.Runtime.Python)
	}
}

// TestDiscoverRejectsBadPluginAndPythonStemMismatch verifies strict plugin manifests and Python stem==symbol errors.
func TestDiscoverRejectsBadPluginAndPythonStemMismatch(t *testing.T) {
	badPluginDir := t.TempDir()
	writeFixtureFile(t, badPluginDir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: bad-plugin\n")
	writeFixtureFile(t, badPluginDir, "instructions.md", "Hi.\n")
	writeFixtureFile(t, badPluginDir, "agent-plugins/acme/plugin.json", `{"$schema":"https://example.invalid/wrong","name":"acme"}`)
	// Confirm invalid Agent Plugins 1.0 $schema is rejected.
	if _, err := LoadDeclarativeBundle(badPluginDir, ""); err == nil {
		t.Fatal("expected invalid plugin.json schema error")
	}

	mismatchDir := t.TempDir()
	writeFixtureFile(t, mismatchDir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: mismatch\n")
	writeFixtureFile(t, mismatchDir, "instructions.md", "Hi.\n")
	writeFixtureFile(t, mismatchDir, "tools/wrong_stem.py", "def actual_name(x: str) -> str:\n    return x\n")
	// Confirm Python unit stem != exported symbol mismatch is rejected.
	if _, err := LoadDeclarativeBundle(mismatchDir, ""); err == nil {
		t.Fatal("expected Python unit filename-stem mismatch error")
	}
}
