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
	doc.Runtime.Storage.Sessions = &agentir.StorageBackendSpec{Kind: "sqlite"}
	doc.Runtime.Server.Playground = true
	p = ForDocument(doc)
	for _, key := range []string{"PythonUnit", "SQLite", "Playground", "MCP", "Feedback", "OnlineEval"} {
		if !p[key] {
			t.Errorf("missing %s", key)
		}
	}
}

// TestInlineCronPlan covers compiled agents with tools but no tasks or cron declarations.
func TestInlineCronPlan(t *testing.T) {
	serve := "serve"
	for _, runtime := range []agentir.ToolRuntimeSpec{
		{Kind: "native_go"}, {Kind: "python_unit"}, {Kind: "process_unit", Entrypoint: &serve},
	} {
		doc := &agentir.Document{Tools: map[string]agentir.ToolSpec{"timer": {Runtime: runtime}}}
		// Persistent Unit workers can accept a live function from a custom tool.
		if !ForDocument(doc)["Work"] {
			t.Errorf("scheduler missing for %s", runtime.Kind)
		}
	}
	doc := &agentir.Document{Tools: map[string]agentir.ToolSpec{
		"single": {Runtime: agentir.ToolRuntimeSpec{Kind: "process_unit"}},
		"client": {Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}, Options: &agentir.ToolOptionsSpec{ClientTool: true}},
	}}
	// Stateless executors and browser tools cannot keep callback handles alive.
	if ForDocument(doc)["Work"] {
		t.Fatal("linked a scheduler without a persistent worker")
	}
}

// TestNativePlanAgentSkillSelection verifies agent-level SkillSelection enables the Skills capability without static doc.Skills entries.
func TestNativePlanAgentSkillSelection(t *testing.T) {
	doc := &agentir.Document{
		Agents: map[string]agentir.AgentSpec{"main": {Model: "one", SkillSelection: &agentir.SkillSelectionSpec{Mode: "decision"}}},
		Models: map[string]agentir.ModelSpec{"one": {APIStyle: "chat_completions"}},
	}
	p := ForDocument(doc)
	// Confirm agent-level SkillSelection enables the Skills capability even without static doc.Skills entries.
	if !p["Skills"] {
		t.Fatalf("expected Skills capability when an agent configures SkillSelection, got %v", p)
	}
}

// TestNativePlanMCPOAuthStorage verifies spec.storage.mcpOAuth enables SQLite in compiled executables when configured.
func TestNativePlanMCPOAuthStorage(t *testing.T) {
	doc := &agentir.Document{}
	doc.Runtime.Storage.MCPOAuth = &agentir.StorageBackendSpec{Kind: "sqlite"}
	// Ensure compiled agents link SQLite when only storage.mcpOAuth requests it.
	if !ForDocument(doc)["SQLite"] {
		t.Fatalf("expected SQLite enabled for storage.mcpOAuth kind=sqlite")
	}
}
