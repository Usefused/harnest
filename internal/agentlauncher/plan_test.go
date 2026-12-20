// Package agentlauncher verifies capability selection across unit types, model protocols and storage slots.
package agentlauncher

import (
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestNativePlanUsesFinalIR covers workers outside tools, client-only tools and implicit Studio dependencies.
func TestNativePlanUsesFinalIR(t *testing.T) {
	python := agentir.ToolRuntimeSpec{Kind: "python_unit"}
	doc := &agentir.Document{
		Tools:  map[string]agentir.ToolSpec{"browser": {Runtime: python, Options: &agentir.ToolOptionsSpec{ClientTool: true}}},
		Agents: map[string]agentir.AgentSpec{"main": {Model: "one"}, "sub": {Model: "two"}},
		Models: map[string]agentir.ModelSpec{"one": {APIStyle: "gemini"}, "two": {APIStyle: "anthropic_messages"}, "unused": {APIStyle: "responses"}},
		Tasks:  map[string]agentir.TaskSpec{"task": {Runtime: agentir.ToolRuntimeSpec{Kind: "process_unit"}}},
		Hooks:  map[string]agentir.HookUnitSpec{"before": {Runtime: agentir.ToolRuntimeSpec{Kind: "wasm"}}},
	}
	p := ForDocument(doc)
	if p["PythonUnit"] || p["SQLite"] || p["MCP"] || p["ChatCompletions"] || p["Responses"] {
		t.Fatalf("unexpected optional features: %v", p)
	}
	for _, key := range []string{"Gemini", "Anthropic", "ProcessUnit", "WASM", "Work"} {
		if !p[key] {
			t.Errorf("missing %s", key)
		}
	}
	doc.Crons = map[string]agentir.CronSpec{"nightly": {Runtime: &python}}
	doc.Runtime.Storage.Custom = map[string]agentir.StorageBackendSpec{"index": {Kind: "sqlite"}}
	doc.Runtime.Storage.Sessions = &agentir.StorageBackendSpec{Kind: "postgres"}
	doc.Runtime.Server.Playground = true
	p = ForDocument(doc)
	for _, key := range []string{"PythonUnit", "SQLite", "Postgres", "Playground", "MCP", "Feedback", "OnlineEval"} {
		if !p[key] {
			t.Errorf("missing %s", key)
		}
	}
}
