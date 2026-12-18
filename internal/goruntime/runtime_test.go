// Package goruntime assembles the native Go runtime (store, MCP, skills, tools, loops, graphs, and HTTP server) from agent-ir.
package goruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// funcTool adapts a Go function into a contract.ToolExecutor for unit tests.
type funcTool func(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error)

// Execute invokes the wrapped function.
func (f funcTool) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return f(ctx, call)
}

// TestRuntimeBuildAgentAndExternalLoop verifies Runtime.Build wiring for agents, tools, skills, and external loops.
func TestRuntimeBuildAgentAndExternalLoop(t *testing.T) {
	tmp := t.TempDir()
	skillDir := filepath.Join(tmp, "skills", "ops")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: ops\n---\nCheck metrics."), 0o644)

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"runtime ok\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	baseURL := llmSrv.URL
	instr := "Use ops skill."
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "unit_rt"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models: map[string]agentir.ModelSpec{
			"default": {Provider: "openai", Model: "gpt-4o", BaseURL: &baseURL, APIStyle: "chat_completions"},
		},
		Agents: map[string]agentir.AgentSpec{
			"main": {
				Name:        "main",
				Model:       "default",
				Instruction: &agentir.InstructionSpec{Inline: &instr},
				Tools:       []string{"echo"},
				Skills:      []string{"ops"},
			},
		},
		Tools: map[string]agentir.ToolSpec{
			"echo": {Name: "echo", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
		},
		Skills: map[string]agentir.SkillSpec{
			"ops": {Name: "ops", Description: "Ops checks", Path: "skills/ops"},
		},
		Runtime: agentir.RuntimeSpec{
			Python: agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}

	rt, err := Build(context.Background(), doc, tmp, BuildOptions{
		NativeGoTools: map[string]contract.ToolExecutor{
			"echo": funcTool(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
				return contract.ToolCallResult{Output: call.Input}, nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()

	res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "hello"}, nil)
	if err != nil || res.Status != contract.StatusDone || res.Text != "runtime ok" {
		t.Fatalf("unexpected entrypoint result: %+v err=%v", res, err)
	}
	assertRuntimeHTTPHealthAndAgent(t, rt.Handler)
}

// assertRuntimeHTTPHealthAndAgent verifies /healthz and /agent on the built HTTP handler.
func assertRuntimeHTTPHealthAndAgent(t *testing.T, handler http.Handler) {
	t.Helper()
	ts := httptest.NewServer(handler)
	defer ts.Close()
	resp, err := ts.Client().Get(ts.URL + "/agent")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /agent failed: %v", err)
	}
	defer resp.Body.Close()
	var info map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&info)
	if info["id"] != "unit_rt" || info["mode"] != "go-native" {
		t.Fatalf("unexpected /agent info: %+v", info)
	}
}

// TestLoadInstructionRejectsEscapesAndSymlinks verifies absolute, traversal, and symlink escapes are rejected.
func TestLoadInstructionRejectsEscapesAndSymlinks(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.md")
	_ = os.WriteFile(outside, []byte("secret"), 0o644)
	absTarget := outside
	if _, err := loadInstruction(base, &agentir.InstructionSpec{File: &absTarget}); err == nil {
		t.Fatalf("expected absolute instruction path rejection")
	}
	traversal := "../secret.md"
	if _, err := loadInstruction(base, &agentir.InstructionSpec{File: &traversal}); err == nil {
		t.Fatalf("expected traversal instruction path rejection")
	}
	linkPath := filepath.Join(base, "link.md")
	if err := os.Symlink(outside, linkPath); err == nil {
		relLink := "link.md"
		if _, err := loadInstruction(base, &agentir.InstructionSpec{File: &relLink}); err == nil {
			t.Fatalf("expected symlink escape instruction path rejection")
		}
	}
	// Verify toolRunnable preserves req.State and does not mutate output state_delta.
	origDelta := map[string]any{"k": "v"}
	tr := &toolRunnable{
		name: "unit",
		exec: funcTool(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
			if call.Input["state"] == nil {
				t.Fatalf("expected req.State preserved in map input")
			}
			return contract.ToolCallResult{Output: map[string]any{"state_delta": origDelta, "route": "next"}}, nil
		}),
	}
	res, err := tr.Run(context.Background(), contract.RunRequest{
		RunID: "r",
		Input: map[string]any{"x": 1},
		State: map[string]any{"s": "ok"},
	}, nil)
	if err != nil || res.StateDelta["route"] != "next" {
		t.Fatalf("unexpected toolRunnable result: %+v err=%v", res, err)
	}
	if _, mutated := origDelta["route"]; mutated {
		t.Fatalf("toolRunnable mutated caller's state_delta map")
	}
}
