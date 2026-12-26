// Package schemas validates embedded Fused Harnest JSON Schema definitions and extension capabilities.
package schemas

import (
	"encoding/json"
	"os"
	"testing"
)

// TestExtensionCapabilitiesComeFromTheSchema verifies KnownExtensionCapability reflects extension.schema.json.
func TestExtensionCapabilitiesComeFromTheSchema(t *testing.T) {
	for _, name := range []string{"lifecycle.tool", "framework.extension", "storage.memory", "sandbox.provider"} {
		if !KnownExtensionCapability(name) {
			t.Fatalf("%s should be a known extension capability", name)
		}
	}
	for _, name := range []string{"", "native.adk", "lifecycle.unknown"} {
		if KnownExtensionCapability(name) {
			t.Fatalf("%q should not be a known extension capability", name)
		}
	}
}

// TestIRAndAppDescribeSchemasAllowEmittedFields confirms extended tool, model, agent, and capability fields exist in both schemas.
func TestIRAndAppDescribeSchemasAllowEmittedFields(t *testing.T) {
	for _, file := range []string{"agent-ir.schema.json", "app-describe.schema.json"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal %s: %v", file, err)
		}
		assertSchemaProps(t, file, doc, "$defs.toolSpec.properties.options.properties",
			[]string{"privateInput", "privateInputResponse", "permission", "approvalTimeoutSeconds", "clientToolTimeoutSeconds"})
		assertSchemaProps(t, file, doc, "$defs.modelSpec.properties",
			[]string{"thinkingEnabled", "thinkingBudget", "promptCache", "providerPackage", "azureDeployment", "azureApiVersion", "bedrockRegion", "vertexProject", "vertexLocation", "credentialsFile"})
		assertSchemaProps(t, file, doc, "$defs.agentSpec.properties",
			[]string{"tokenPolicy", "outputPolicy"})
		assertSchemaProps(t, file, doc, "$defs.tokenPolicySpec.properties",
			[]string{"maxInputTokens", "maxOutputTokens", "maxTotalTokens", "maxModelCalls", "contextWindow", "reserveOutputTokens", "outputTokenParameter", "onExceed", "keepRecentTurns", "maxToolResultChars", "dryRun", "enabled", "observe", "enforce"})
		assertSchemaProps(t, file, doc, "properties",
			[]string{"dataModels", "remoteAgents", "hooks"})
		// App-describe additionally carries capabilities.modelProviders, phaseCounts, and full outputPolicy.
		if file == "app-describe.schema.json" {
			assertSchemaProps(t, file, doc, "$defs.capabilitiesSpec.properties", []string{"modelProviders", "phaseCounts"})
			assertSchemaProps(t, file, doc, "$defs.outputPolicySpec.properties", []string{"thinking", "toolActivity", "subagentMessages", "decisionResults", "agentMetadataMode"})
		}
	}
}

// assertSchemaProps walks a dot-separated JSON object path and asserts every required key exists.
func assertSchemaProps(t *testing.T, file string, root map[string]any, path string, keys []string) {
	t.Helper()
	cur := root
	for _, seg := range splitDotPath(path) {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			t.Fatalf("%s missing object at %s (segment %q)", file, path, seg)
		}
		cur = next
	}
	for _, k := range keys {
		if _, ok := cur[k]; !ok {
			t.Fatalf("%s missing key %q at %s", file, k, path)
		}
	}
}

// splitDotPath splits a dotted schema path without importing strings.
func splitDotPath(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}
