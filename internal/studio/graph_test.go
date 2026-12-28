// Tests workflow changes over Studio's API: conversion, steps, connections and what Studio refuses.
package studio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testPythonAgent = "from harnest.sdk import Agent\n\nroot_agent = Agent(name=\"alpha\")\n"

// newWorkflowStudio creates a Python project with two subagents.
func newWorkflowStudio(t *testing.T) (*Server, string) {
	t.Helper()
	srv, project := newTestStudio(t)
	if err := os.Remove(filepath.Join(project, "agent.go")); err != nil {
		t.Fatal(err)
	}
	writeTestProjectFile(t, project, "agent.py", testPythonAgent)
	writeTestProjectFile(t, project, "subagents/billing/instructions.md", "x\n")
	writeTestProjectFile(t, project, "subagents/order-help/instructions.md", "x\n")
	return srv, project
}

// currentGraph returns the workflow as the browser sees it.
func currentGraph(t *testing.T, srv *Server) map[string]any {
	t.Helper()
	return call(t, srv, "GET", "/api/project?project=alpha", nil, 200)["graph"].(map[string]any)
}

// changeGraph sends a change with the current revision.
func changeGraph(t *testing.T, srv *Server, method, path string, body map[string]any, status int) map[string]any {
	t.Helper()
	body["project"], body["revision"] = "alpha", currentGraph(t, srv)["revision"]
	return call(t, srv, method, "/api/"+path, body, status)
}

// TestWorkflowIsBuiltStepByStep converts an agent, adds steps, connects them and removes one.
func TestWorkflowIsBuiltStepByStep(t *testing.T) {
	srv, project := newWorkflowStudio(t)
	if graph := currentGraph(t, srv); graph["convertible"] != true || graph["available"] != false {
		t.Fatalf("a plain agent can become a workflow: %v", graph)
	}
	changeGraph(t, srv, "POST", "graph/convert", map[string]any{}, 200)
	if graph := currentGraph(t, srv); graph["available"] != true || len(graph["candidates"].([]any)) != 2 {
		t.Fatalf("unexpected workflow: %v", graph)
	}
	changeGraph(t, srv, "POST", "graph/steps", map[string]any{"kind": "agent", "name": "order-help", "after": "respond"}, 200)
	changeGraph(t, srv, "POST", "graph/steps", map[string]any{"kind": "join", "name": "wait", "after": "respond"}, 200)
	if text := readTestFile(t, project, "agent.py"); !strings.Contains(text, `.add_agent("order_help", "order-help")`) {
		t.Fatalf("unexpected source:\n%s", text)
	}
	edges := currentGraph(t, srv)["edges"].([]any)
	result := changeGraph(t, srv, "PUT", "graph", map[string]any{"edges": edges[:2]}, 200)
	if unreachable := result["unreachable"].([]any); len(unreachable) != 1 || unreachable[0] != "wait" {
		t.Fatalf("the user must learn that a step cannot run: %v", result)
	}
	changeGraph(t, srv, "POST", "graph/steps/remove", map[string]any{"name": "wait"}, 200)
	if graph := currentGraph(t, srv); len(graph["nodes"].([]any)) != 2 || len(graph["edges"].([]any)) != 2 {
		t.Fatalf("unexpected workflow: %v", graph)
	}
}

// TestWorkflowRefusesInvalidChanges keeps the file when a change cannot run or comes from an old view.
func TestWorkflowRefusesInvalidChanges(t *testing.T) {
	srv, project := newWorkflowStudio(t)
	changeGraph(t, srv, "POST", "graph/convert", map[string]any{}, 200)
	changeGraph(t, srv, "POST", "graph/steps", map[string]any{"kind": "agent", "name": "billing", "after": "respond"}, 200)
	before := readTestFile(t, project, "agent.py")
	start := map[string]any{"source": "START", "target": "respond"}
	for name, edge := range map[string]map[string]any{
		"cycle":       {"source": "respond", "target": "respond"},
		"duplicate":   start,
		"unknown":     {"source": "respond", "target": "missing"},
		"start route": {"source": "START", "target": "billing", "route": "x"},
	} {
		if problem := changeGraph(t, srv, "PUT", "graph", map[string]any{"edges": []any{start, edge}}, 422); strings.Contains(problem["detail"].(string), "graph \"") {
			t.Errorf("%s: %v", name, problem)
		}
	}
	for _, step := range []map[string]any{
		{"kind": "agent", "name": "billing", "after": "respond"}, {"kind": "agent", "name": "unknown", "after": "respond"},
		{"kind": "join", "name": "Bad Name", "after": "respond"}, {"kind": "join", "name": "wait", "after": "missing"}, {"kind": "unit", "name": "x", "after": "respond"},
	} {
		changeGraph(t, srv, "POST", "graph/steps", step, 422)
	}
	call(t, srv, "PUT", "/api/graph", map[string]any{"project": "alpha", "revision": "old", "edges": []any{}}, 409)
	if readTestFile(t, project, "agent.py") != before {
		t.Fatal("a refused change was saved")
	}
}

// TestConversionProtectsOtherFiles refuses when a schedule or Go code depends on the single agent.
func TestConversionProtectsOtherFiles(t *testing.T) {
	// Each language declares an agent-turn schedule target in its own way and place.
	for file, source := range map[string]string{
		"cron/ask.go":      "package cron\n\nimport \"github.com/usefused/harnest/sdk/go/harnest\"\n\nvar Ask = harnest.NewAgentTurnCron()\n",
		"lifecycle/ask.py": "from harnest.sdk import configure_app\n\nconfigure_app(crons={\"ask\": {\"dynamic\": True, \"agent_turn\": True}})\n",
		"lifecycle/ask.ts": "import { configureApp } from \"@harnest/sdk\";\n\nconfigureApp({ crons: { ask: { dynamic: true, agentTurn: true } } });\n",
	} {
		srv, project := newWorkflowStudio(t)
		writeTestProjectFile(t, project, file, source)
		changeGraph(t, srv, "POST", "graph/convert", map[string]any{}, 409)
	}
	srv, project := newTestStudio(t)
	writeTestProjectFile(t, project, "agent.go", "package agent\n\nimport \"github.com/usefused/harnest/sdk/go/harnest\"\n\nvar RootAgent = harnest.NewAgent(harnest.AgentConfig{Name: \"alpha\"})\n")
	writeTestProjectFile(t, project, "extra.go", "package agent\n\nvar other = RootAgent\n")
	changeGraph(t, srv, "POST", "graph/convert", map[string]any{}, 409)
}
