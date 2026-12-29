// Package schemas_test checks SDK mirrors against the runtime and both public schemas.
package schemas_test

import (
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/internal/agentir"
)

// TestSDKParityFields catches new IR fields that have not reached the public Go SDK and generated clients.
func TestSDKParityFields(t *testing.T) {
	for _, file := range []string{"agent-ir.schema.json", "app-describe.schema.json"} {
		doc := readSchema(t, file)
		for path, types := range map[string][2]any{
			"runtimeSpec.feedbackConfig": {agentir.FeedbackSpec{}, harnest.AppFeedbackConfig{}},
			"agentSpec":                  {agentir.AgentSpec{}, harnest.IRAgentSpec{}},
			"agentSpec.loop":             {agentir.LoopSpec{}, harnest.IRLoopSpec{}},
			"agentSpec.loop.compaction":  {agentir.CompactionSpec{}, harnest.CompactionConfig{}},
			"modelSpec":                  {agentir.ModelSpec{}, harnest.IRModelSpec{}},
			"modelSpec.generation":       {agentir.GenerationSpec{}, harnest.IRGenerationSpec{}},
			"modelSpec.retry":            {agentir.RetrySpec{}, harnest.IRRetrySpec{}},
			"tokenPolicySpec":            {agentir.TokenPolicySpec{}, harnest.IRTokenPolicySpec{}},
			"skillSelectionSpec":         {agentir.SkillSelectionSpec{}, harnest.SkillSelector{}},
			"fullOutputPolicySpec":       {agentir.OutputPolicySpec{}, harnest.IROutputPolicySpec{}},
			"graphSpec":                  {agentir.GraphSpec{}, harnest.IRGraphSpec{}},
			"toolSpec":                   {agentir.ToolSpec{}, harnest.IRToolSpec{}},
			"taskSpec":                   {agentir.TaskSpec{}, harnest.IRTaskSpec{}},
			"cronSpec":                   {agentir.CronSpec{}, harnest.IRCronSpec{}},
			"hookUnitSpec":               {agentir.HookUnitSpec{}, harnest.IRHookUnitSpec{}},
			"toolSpec.options":           {agentir.ToolOptionsSpec{}, harnest.IRToolOptionsSpec{}},
			"mcpOAuthSpec":               {agentir.MCPOAuthSpec{}, harnest.IRMCPOAuthSpec{}},
		} {
			fields := schemaFields(doc, path)
			for _, v := range types {
				// All canonical property names must round trip in the SDK and runtime.
				if got := jsonFields(v); !slices.Equal(fields, got) {
					t.Errorf("%s %s %T has %v, schema has %v", file, path, v, got, fields)
				}
			}
		}
		binding := doc["runtimeSpec"].(map[string]any)["properties"].(map[string]any)["bindings"].(map[string]any)["additionalProperties"].(map[string]any)
		kinds := binding["properties"].(map[string]any)["kind"].(map[string]any)["enum"]
		raw, _ := json.Marshal(kinds)
		var declared []string
		// Enforce the complete runtime catalogue, including registrations without a built-in service.
		if json.Unmarshal(raw, &declared) != nil || !slices.Equal(declared, agentir.BindingKinds) {
			t.Fatalf("%s provider kinds drifted", file)
		}
	}
}

// TestSDKParityRuntimeFields covers runtime fields supplied by the app and the Go host.
func TestSDKParityRuntimeFields(t *testing.T) {
	schema := schemaFields(readSchema(t, "agent-ir.schema.json"), "runtimeSpec")
	// Rules come from config.yaml, whichever language the agent is written in.
	runtime := slices.DeleteFunc(jsonFields(agentir.RuntimeSpec{}), func(k string) bool { return k == "rules" })
	// Native Go phase callbacks are listed under capabilities and merged into runtime hooks.
	sdk := append(jsonFields(harnest.IRRuntimeSpec{}), jsonFields(harnest.AppRuntimeOptions{})...)
	sdk = append(sdk, "hooks")
	slices.Sort(sdk)
	if !slices.Equal(runtime, schema) || !slices.Equal(sdk, schema) {
		t.Fatalf("runtime fields: schema %v, host %v, SDK %v", schema, runtime, sdk)
	}
}

// readSchema loads the exact schema used to generate the language bindings.
func readSchema(t *testing.T, file string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(file)
	var doc map[string]any
	// Treat malformed schemas as contract failures.
	if err != nil || json.Unmarshal(raw, &doc) != nil {
		t.Fatalf("invalid %s: %v", file, err)
	}
	return doc["$defs"].(map[string]any)
}

// schemaFields follows nested properties and excludes legacy snake-case aliases.
func schemaFields(doc map[string]any, path string) []string {
	for _, key := range strings.Split(path, ".") {
		doc = doc[key].(map[string]any)["properties"].(map[string]any)
	}
	return slices.DeleteFunc(slices.Sorted(maps.Keys(doc)), func(k string) bool { return strings.Contains(k, "_") })
}

// jsonFields enumerates serialized Go fields independent of declaration order.
func jsonFields(v any) []string {
	typ := reflect.TypeOf(v)
	var keys []string
	for i := 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		// Exclude internal helpers that cannot cross the serialization boundary.
		if name != "" && name != "-" {
			keys = append(keys, name)
		}
	}
	slices.Sort(keys)
	return keys
}

// TestSDKParityCapabilities prevents a Go-only registration from bypassing the portable contract.
func TestSDKParityCapabilities(t *testing.T) {
	native := jsonFields(harnest.AppCapabilities{})
	// The worker and its host must agree before comparing the portable equivalents.
	if bridge := jsonFields(goappbridge.Capabilities{}); !slices.Equal(native, bridge) {
		t.Fatalf("worker capabilities %v, bridge %v", native, bridge)
	}
	runtime := jsonFields(agentir.RuntimeSpec{})
	aliases := map[string]string{
		"telemetryExporter": "spanExporter", "phases": "hooks", "phaseCounts": "hooks",
		"customStores": "customStore",
		"skillSources": "skillSource", "httpRoutes": "httpRoute", "resources": "resource", "sandboxProviders": "sandboxProvider",
	}
	for _, key := range native {
		target := key
		// Singular bindings correspond to the native Go registry's named collections.
		if alias, ok := aliases[key]; ok {
			target = alias
		}
		if !slices.Contains(agentir.BindingKinds, target) && !slices.Contains(runtime, target) {
			t.Errorf("native capability %q has no portable equivalent", key)
		}
	}
}
