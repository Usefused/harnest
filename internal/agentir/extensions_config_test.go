// Package agentir tests additive IR config extensions, round-tripping, and plugin MCP handling.
package agentir

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestModelSpecTriStateThinkingAndProviders verifies tri-state thinking semantics and provider extension fields round-trip.
func TestModelSpecTriStateThinkingAndProviders(t *testing.T) {
	raw := []byte(`{
		"apiVersion": "harnest.dev/ir/v1",
		"metadata": {"name": "models-test"},
		"entrypoint": {"kind": "agent", "id": "a"},
		"models": {
			"unset": {"provider": "openai", "model": "gpt-4o", "apiStyle": "responses"},
			"legacyFalse": {"provider": "openai", "model": "gpt-4o", "apiStyle": "responses", "thinking": false},
			"explicitTrue": {
				"provider": "azure",
				"model": "gpt-4o",
				"apiStyle": "chat_completions",
				"thinking": false,
				"thinkingEnabled": true,
				"thinkingBudget": 1024,
				"providerPackage": "litellm",
				"azureDeployment": "prod-gpt4o",
				"azureApiVersion": "2024-10-21",
				"bedrockRegion": "us-east-1",
				"vertexProject": "proj-1",
				"vertexLocation": "us-central1"
			}
		},
		"agents": {"a": {"name": "a", "model": "explicitTrue"}},
		"runtime": {"python": {"required": false, "packaging": "none"}}
	}`)
	doc, err := Decode(raw)
	// Confirm additive provider and thinking fields decode strictly under DisallowUnknownFields.
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}
	assertModelThinkingStates(t, doc.Models)
	assertModelProviderFields(t, doc.Models["explicitTrue"])
}

// assertModelThinkingStates checks unset, explicit false, and explicit ThinkingEnabled precedence.
func assertModelThinkingStates(t *testing.T, models map[string]ModelSpec) {
	t.Helper()
	// Confirm omitted thinking stays nil rather than collapsing to false.
	if got := models["unset"].EffectiveThinking(); got != nil {
		t.Fatalf("expected nil thinking for unset model, got %v", *got)
	}
	// Confirm explicit legacy false stays distinguishable from unset.
	if got := models["legacyFalse"].EffectiveThinking(); got == nil || *got {
		t.Fatalf("expected explicit false thinking, got %v", got)
	}
	// Confirm ThinkingEnabled overrides legacy Thinking when both are present.
	if got := models["explicitTrue"].EffectiveThinking(); got == nil || !*got {
		t.Fatalf("expected ThinkingEnabled=true override, got %v", got)
	}
}

// assertModelProviderFields verifies Azure, Bedrock, Vertex, and thinking budget fields survive JSON decoding.
func assertModelProviderFields(t *testing.T, m ModelSpec) {
	t.Helper()
	if m.ThinkingBudget == nil || *m.ThinkingBudget != 1024 {
		t.Fatalf("unexpected thinkingBudget: %v", m.ThinkingBudget)
	}
	if derefString(m.ProviderPackage) != "litellm" || derefString(m.AzureDeployment) != "prod-gpt4o" ||
		derefString(m.AzureAPIVersion) != "2024-10-21" || derefString(m.BedrockRegion) != "us-east-1" ||
		derefString(m.VertexProject) != "proj-1" || derefString(m.VertexLocation) != "us-central1" {
		t.Fatalf("provider extension fields did not round-trip: %+v", m)
	}
}

// TestSandboxNetworkPolicyStringAndStructured verifies both legacy string and structured network policy round-trips.
func TestSandboxNetworkPolicyStringAndStructured(t *testing.T) {
	// Legacy scalar string form in JSON and YAML.
	var scalar SandboxSpec
	scalarYAML := []byte("name: iso\nprovider: docker\nnetwork: none\n")
	if err := yaml.Unmarshal(scalarYAML, &scalar); err != nil {
		t.Fatalf("yaml.Unmarshal scalar network failed: %v", err)
	}
	// Confirm compact string policy exposes mode via EffectiveNetworkMode.
	if scalar.EffectiveNetworkMode() != "none" || !scalar.Network.scalar {
		t.Fatalf("expected scalar network mode none, got %+v", scalar.Network)
	}
	outJSON, err := json.Marshal(scalar.Network)
	if err != nil || string(outJSON) != `"none"` {
		t.Fatalf("expected compact JSON string \"none\", got %q (err=%v)", outJSON, err)
	}
	assertStructuredSandboxNetwork(t)
}

// assertStructuredSandboxNetwork checks structured network policy YAML/JSON round-tripping and port validation.
func assertStructuredSandboxNetwork(t *testing.T) {
	t.Helper()
	var structured SandboxSpec
	structuredYAML := []byte("name: net\nprovider: docker\nnetwork:\n  mode: allowlist\n  allowedHosts: [api.example.com]\n  allowedPorts: [443]\n  blockPrivateNetworks: true\n")
	if err := yaml.Unmarshal(structuredYAML, &structured); err != nil {
		t.Fatalf("yaml.Unmarshal structured network failed: %v", err)
	}
	net := structured.Network
	if net == nil || net.Mode != "allowlist" || !slices.Equal(net.AllowedHosts, []string{"api.example.com"}) ||
		!slices.Equal(net.AllowedPorts, []int{443}) || net.BlockPrivateNetworks == nil || !*net.BlockPrivateNetworks {
		t.Fatalf("unexpected structured sandbox network: %+v", net)
	}
	// Confirm invalid port numbers fail deep sandbox validation.
	net.AllowedPorts = []int{70000}
	if err := validateSandboxNetwork("net", net); err == nil {
		t.Fatal("expected out-of-range port validation error")
	}
}

// TestLearningSkillsParsedFromConfigYAML verifies spec.learning.skills structured and boolean config.yaml forms.
func TestLearningSkillsParsedFromConfigYAML(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "config.yaml", `apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: learner
spec:
  learning:
    skills:
      mode: review
      minPatternCount: 3
      evalPassThreshold: 0.85
      maxVersions: 5
      maxStepsPerRun: 25
      scope: team
`)
	writeFixtureFile(t, dir, "instructions.md", "Learn carefully.\n")
	doc, err := LoadDeclarativeBundle(dir, "")
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	assertStructuredLearningSpec(t, doc.Runtime.Learning)
	assertLearningBooleanAndInvalid(t)
}

// assertStructuredLearningSpec checks all parsed spec.learning.skills fields on LearningRuntimeSpec.
func assertStructuredLearningSpec(t *testing.T, l *LearningRuntimeSpec) {
	t.Helper()
	if l == nil || !l.SkillsEnabled || l.Mode != "review" || l.Scope != "team" {
		t.Fatalf("unexpected learning metadata: %+v", l)
	}
	assertIntPtr(t, "minPatternCount", l.MinPatternCount, 3)
	assertIntPtr(t, "maxVersions", l.MaxVersions, 5)
	assertIntPtr(t, "maxStepsPerRun", l.MaxStepsPerRun, 25)
	if l.EvalPassThreshold == nil || *l.EvalPassThreshold != 0.85 {
		t.Fatalf("unexpected evalPassThreshold: %v", l.EvalPassThreshold)
	}
}

// assertLearningBooleanAndInvalid verifies boolean shortcuts and invalid mode/threshold rejection.
func assertLearningBooleanAndInvalid(t *testing.T) {
	t.Helper()
	off := parseLearningSkillsConfig(false)
	// Confirm false shortcut disables learning with explicit off mode.
	if off == nil || off.SkillsEnabled || off.Mode != "off" {
		t.Fatalf("unexpected learning false shortcut: %+v", off)
	}
	if err := validateLearningRuntime(&LearningRuntimeSpec{Mode: "invalid"}); err == nil {
		t.Fatal("expected unsupported learning mode error")
	}
	badThreshold := 1.5
	if err := validateLearningRuntime(&LearningRuntimeSpec{EvalPassThreshold: &badThreshold}); err == nil {
		t.Fatal("expected out-of-range evalPassThreshold error")
	}
}

// TestPluginMCPStreamableHTTPAndSkipInvalid verifies Agent Plugins 1.0 transport mapping and resilient skipping.
func TestPluginMCPStreamableHTTPAndSkipInvalid(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: mcp-agent\n")
	writeFixtureFile(t, dir, "instructions.md", "MCP test.\n")
	writeFixtureFile(t, dir, "agent-plugins/good/plugin.json", `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"good"}`)
	writeFixtureFile(t, dir, "agent-plugins/good/mcp.json", `{"mcpServers":{"docs":{"type":"streamable-http","url":"https://mcp.example.com/docs","permission":"docs:read","resourcesAllow":["res://*"],"promptsAllow":["summarize"],"openApiSpec":"openapi.yaml"}}}`)
	writeFixtureFile(t, dir, "agent-plugins/badjson/mcp.json", `{not-json`)
	writeFixtureFile(t, dir, "agent-plugins/badentry/mcp.json", `{"mcpServers":{"broken":{"type":"streamable-http"}}}`)

	doc, err := LoadDeclarativeBundle(dir, "")
	// Confirm malformed/invalid plugin mcp.json files warn and skip without aborting bundle load.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle should skip invalid plugin mcp.json, got: %v", err)
	}
	docs, ok := doc.MCPServers["docs"]
	if !ok || docs.Transport != "streamable_http" || derefString(docs.Permission) != "docs:read" ||
		derefString(docs.OpenAPISpec) != "openapi.yaml" || !slices.Equal(docs.ResourcesAllow, []string{"res://*"}) ||
		!slices.Equal(docs.PromptsAllow, []string{"summarize"}) {
		t.Fatalf("unexpected mapped plugin MCP spec: %+v (exists=%v)", docs, ok)
	}
	// Confirm broken entry without URL was skipped cleanly.
	if _, exists := doc.MCPServers["broken"]; exists {
		t.Fatalf("expected invalid plugin MCP entry to be skipped")
	}
}

// TestExtendedPoliciesToolOptionsRemoteAndServer verifies ToolOptions, RemoteAgent, ServerRuntime, TokenPolicy, and OutputPolicy round-trips.
func TestExtendedPoliciesToolOptionsRemoteAndServer(t *testing.T) {
	raw := []byte(`{
		"apiVersion": "harnest.dev/ir/v1",
		"metadata": {"name": "policies-test"},
		"entrypoint": {"kind": "agent", "id": "a"},
		"models": {"m": {"provider": "openai", "model": "gpt-4o", "apiStyle": "responses"}},
		"agents": {
			"a": {
				"name": "a",
				"model": "m",
				"tokenPolicy": {"maxInputTokens": 4000, "maxOutputTokens": 1000, "maxTotalTokens": 5000, "onExceed": "truncate"},
				"outputPolicy": {
					"toolActivity": true,
					"subagentMessages": false,
					"thinking": false,
					"decisionResults": true,
					"agentMetadata": true,
					"persistRawAgentMetadata": false
				}
			}
		},
		"tools": {
			"t": {
				"name": "t",
				"runtime": {"kind": "native_go", "symbol": "run"},
				"options": {"permission": "tool:exec", "privateInput": true, "approvalTimeoutSeconds": 30, "clientToolTimeoutSeconds": 60}
			}
		},
		"remoteAgents": {
			"peer": {
				"name": "peer",
				"url": "https://peer.example.com",
				"allowInsecure": false,
				"allowedHosts": ["peer.example.com"],
				"securityScheme": "bearer"
			}
		},
		"runtime": {
			"server": {
				"host": "127.0.0.1",
				"port": 8080,
				"allowRemote": false,
				"maxConcurrentRequests": 64,
				"agentPrincipal": "required",
				"tls": {"certFile": "cert.pem", "keyFile": "key.pem"}
			},
			"python": {"required": false, "packaging": "none"}
		}
	}`)
	doc, err := Decode(raw)
	// Confirm all additive IR policy sections decode and validate cleanly.
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}
	assertAgentPolicies(t, doc.Agents["a"])
	assertToolRemoteAndServer(t, doc)
}

// assertAgentPolicies checks TokenPolicy and all six OutputPolicy fields.
func assertAgentPolicies(t *testing.T, a AgentSpec) {
	t.Helper()
	if a.TokenPolicy == nil {
		t.Fatalf("expected non-nil tokenPolicy")
	}
	assertIntPtr(t, "maxTotalTokens", a.TokenPolicy.MaxTotalTokens, 5000)
	if derefString(a.TokenPolicy.OnExceed) != "truncate" {
		t.Fatalf("unexpected tokenPolicy.onExceed: %v", a.TokenPolicy.OnExceed)
	}
	if a.OutputPolicy == nil {
		t.Fatalf("expected non-nil outputPolicy")
	}
	op := a.OutputPolicy
	assertBoolPtr(t, "toolActivity", op.ToolActivity, true)
	assertBoolPtr(t, "subagentMessages", op.SubagentMessages, false)
	assertBoolPtr(t, "thinking", op.Thinking, false)
	assertBoolPtr(t, "decisionResults", op.DecisionResults, true)
	assertBoolPtr(t, "agentMetadata", op.AgentMetadata, true)
	assertBoolPtr(t, "persistRawAgentMetadata", op.PersistRawAgentMetadata, false)
}

// assertToolRemoteAndServer verifies extended ToolOptionsSpec, RemoteAgentSpec, and ServerRuntimeSpec fields.
func assertToolRemoteAndServer(t *testing.T, doc *Document) {
	t.Helper()
	assertExtendedToolOptions(t, doc.Tools["t"].Options)
	peer := doc.RemoteAgents["peer"]
	if !slices.Equal(peer.AllowedHosts, []string{"peer.example.com"}) || derefString(peer.SecurityScheme) != "bearer" {
		t.Fatalf("unexpected remote agent: %+v", peer)
	}
	assertExtendedServerRuntime(t, doc.Runtime.Server)
}

// assertExtendedToolOptions checks permission, privateInput, and extended timeout fields on ToolOptionsSpec.
func assertExtendedToolOptions(t *testing.T, opts *ToolOptionsSpec) {
	t.Helper()
	if opts == nil || derefString(opts.Permission) != "tool:exec" || !opts.PrivateInput {
		t.Fatalf("unexpected tool options: %+v", opts)
	}
	assertIntPtr(t, "approvalTimeoutSeconds", opts.ApprovalTimeoutSeconds, 30)
	assertIntPtr(t, "clientToolTimeoutSeconds", opts.ClientToolTimeoutSeconds, 60)
}

// assertExtendedServerRuntime verifies extended ServerRuntimeSpec fields and invalid value rejection.
func assertExtendedServerRuntime(t *testing.T, srv ServerRuntimeSpec) {
	t.Helper()
	if derefString(srv.Host) != "127.0.0.1" || derefString(srv.AgentPrincipal) != "required" {
		t.Fatalf("unexpected server host/principal: %+v", srv)
	}
	assertIntPtr(t, "port", srv.Port, 8080)
	assertIntPtr(t, "maxConcurrentRequests", srv.MaxConcurrentRequests, 64)
	if srv.TLS == nil || srv.TLS.CertFile != "cert.pem" {
		t.Fatalf("unexpected server TLS spec: %+v", srv.TLS)
	}
	// Confirm invalid agentPrincipal and port are rejected by validateServerRuntime.
	badPrincipal := "invalid"
	if err := validateServerRuntime(&ServerRuntimeSpec{AgentPrincipal: &badPrincipal}); err == nil {
		t.Fatal("expected unsupported agentPrincipal error")
	}
	badPort := 70000
	if err := validateServerRuntime(&ServerRuntimeSpec{Port: &badPort}); err == nil {
		t.Fatal("expected out-of-range server port error")
	}
}

// assertBoolPtr fails when a nullable bool pointer is nil or differs from want.
func assertBoolPtr(t *testing.T, name string, got *bool, want bool) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("unexpected %s: got %v, want %v", name, got, want)
	}
}

// assertIntPtr fails when a nullable int pointer is nil or differs from want.
func assertIntPtr(t *testing.T, name string, got *int, want int) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("unexpected %s: got %v, want %v", name, got, want)
	}
}

// TestAgentCardStructuralValidation verifies valid cards load cleanly and malformed cards fail at load time.
func TestAgentCardStructuralValidation(t *testing.T) {
	validDir := t.TempDir()
	writeFixtureFile(t, validDir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: card-ok\n")
	writeFixtureFile(t, validDir, "instructions.md", "Answer questions.\n")
	writeFixtureFile(t, validDir, "agent-card.yaml", strings.Join([]string{
		"name: card-ok",
		"description: Valid A2A card.",
		"version: 1.0.0",
		"supportedInterfaces:",
		"  - url: https://agent.example.com/a2a",
		"    protocolBinding: HTTP+JSON",
		"    protocolVersion: \"1.0\"",
		"capabilities:",
		"  streaming: true",
		"defaultInputModes: [text/plain]",
		"defaultOutputModes: [text/plain]",
	}, "\n")+"\n")
	if _, err := LoadDeclarativeBundle(validDir, ""); err != nil {
		t.Fatalf("expected valid agent-card.yaml accepted, got %v", err)
	}
	assertInvalidAgentCardsRejected(t)
}

// assertInvalidAgentCardsRejected checks that missing/malformed agent-card.yaml fields fail LoadDeclarativeBundle.
func assertInvalidAgentCardsRejected(t *testing.T) {
	t.Helper()
	badCards := map[string]string{
		"empty":         "{}\n",
		"no-desc":       "name: only-name\n",
		"bad-version":   "name: a\ndescription: b\nversion: 123\n",
		"bad-url":       "name: a\ndescription: b\nurl: not-a-url\n",
		"bad-iface":     "name: a\ndescription: b\nsupportedInterfaces:\n  - url: https://a.example.com\n",
		"bad-caps":      "name: a\ndescription: b\ncapabilities:\n  streaming: \"yes\"\n",
		"empty-in-mode": "name: a\ndescription: b\ndefaultInputModes: []\n",
		"bad-out-mode":  "name: a\ndescription: b\ndefaultOutputModes: [123]\n",
	}
	for label, body := range badCards {
		dir := t.TempDir()
		writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: card-bad\n")
		writeFixtureFile(t, dir, "instructions.md", "Answer.\n")
		writeFixtureFile(t, dir, "agent-card.yaml", body)
		if _, err := LoadDeclarativeBundle(dir, ""); err == nil {
			t.Fatalf("expected invalid agent-card.yaml case %q rejected", label)
		}
	}
}

// TestMCPYAMLOpenAPISpecDiscovery verifies openapi: alias discovery, conflict/traversal rejection, and transport inference.
func TestMCPYAMLOpenAPISpecDiscovery(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: oa-agent\n")
	writeFixtureFile(t, dir, "instructions.md", "Call API.\n")
	writeFixtureFile(t, dir, "mcp/petstore.yaml", "openapi: specs/petstore.yaml\n")

	doc, err := LoadDeclarativeBundle(dir, "")
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	spec, ok := doc.MCPServers["petstore"]
	if !ok || spec.Transport != "openapi" || derefString(spec.OpenAPISpec) != "specs/petstore.yaml" {
		t.Fatalf("unexpected discovered openapi MCP spec: %+v exists=%v", spec, ok)
	}
	// Reject traversal outside bundle root and conflicting openapi/openApiSpec values.
	badDir := t.TempDir()
	writeFixtureFile(t, badDir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: oa-bad\n")
	writeFixtureFile(t, badDir, "instructions.md", "Call API.\n")
	writeFixtureFile(t, badDir, "mcp/escape.yaml", "openapi: ../outside.yaml\n")
	if _, err := LoadDeclarativeBundle(badDir, ""); err == nil {
		t.Fatalf("expected traversal openapi path rejected")
	}
	conflictDir := t.TempDir()
	writeFixtureFile(t, conflictDir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: oa-conflict\n")
	writeFixtureFile(t, conflictDir, "instructions.md", "Call API.\n")
	writeFixtureFile(t, conflictDir, "mcp/both.yaml", "openapi: a.yaml\nopenApiSpec: b.yaml\n")
	if _, err := LoadDeclarativeBundle(conflictDir, ""); err == nil {
		t.Fatalf("expected conflicting openapi and openApiSpec rejected")
	}
}

// TestPluginStdioMCPVarSubstitution verifies ${PLUGIN_ROOT}, ${PLUGIN_DATA}, and HARNEST_PLUGIN_DATA_DIR expansion.
func TestPluginStdioMCPVarSubstitution(t *testing.T) {
	dataRoot := t.TempDir()
	t.Setenv("HARNEST_PLUGIN_DATA_DIR", dataRoot)

	dir := t.TempDir()
	writeFixtureFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: plug-agent\n")
	writeFixtureFile(t, dir, "instructions.md", "Use plugin.\n")
	writeFixtureFile(t, dir, "agent-plugins/tools/plugin.json", `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"tools"}`)
	writeFixtureFile(t, dir, "agent-plugins/tools/mcp.json", `{"mcpServers":{"local":{"type":"stdio","command":["python","${PLUGIN_ROOT}/srv.py","${PLUGIN_DATA}"],"cwd":"${PLUGIN_ROOT}","env":{"DATA_DIR":"${PLUGIN_DATA}","ROOT_DIR":"${PLUGIN_ROOT}","OVERRIDE":"${HARNEST_PLUGIN_DATA_DIR}"}}}}`)

	doc, err := LoadDeclarativeBundle(dir, "")
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	local, ok := doc.MCPServers["local"]
	if !ok {
		t.Fatalf("expected plugin stdio MCP server loaded")
	}
	resolvedPluginRoot, err := filepath.EvalSymlinks(filepath.Join(dir, "agent-plugins", "tools"))
	if err != nil {
		resolvedPluginRoot = filepath.Join(dir, "agent-plugins", "tools")
	}
	wantData := filepath.Join(dataRoot, "tools")
	if local.Command[1] != resolvedPluginRoot+"/srv.py" || local.Command[2] != wantData || derefString(local.Cwd) != resolvedPluginRoot {
		t.Fatalf("unexpected expanded stdio command/cwd: cmd=%v cwd=%q", local.Command, derefString(local.Cwd))
	}
	if local.Env["DATA_DIR"] != wantData || local.Env["ROOT_DIR"] != resolvedPluginRoot || local.Env["OVERRIDE"] != wantData {
		t.Fatalf("unexpected expanded stdio env: %+v", local.Env)
	}
}

// TestServerRuntimeProtectedStatePrefixes verifies ProtectedStatePrefixes round-trip and blank-entry rejection.
func TestServerRuntimeProtectedStatePrefixes(t *testing.T) {
	srv := ServerRuntimeSpec{ProtectedStatePrefixes: []string{"auth_", "internal_"}}
	raw, err := json.Marshal(srv)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded ServerRuntimeSpec
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !slices.Equal(decoded.ProtectedStatePrefixes, []string{"auth_", "internal_"}) {
		t.Fatalf("unexpected ProtectedStatePrefixes after round-trip: %+v", decoded.ProtectedStatePrefixes)
	}
	if err := validateServerRuntime(&ServerRuntimeSpec{ProtectedStatePrefixes: []string{"ok_", "  "}}); err == nil {
		t.Fatalf("expected blank protectedStatePrefixes entry rejected")
	}
}
