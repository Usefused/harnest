// Package embedded_test exercises a builder-controlled schedule through the Go SDK and host.
package embedded_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
	"harnest.dev/harnest/embedded"
)

// TestEmbeddedControlledCron ensures a custom tool can schedule without offering the model broad access.
func TestEmbeddedControlledCron(t *testing.T) {
	reg := harnest.NewRegistry()
	// Declare a future-turn target with model management left off.
	if err := reg.BindFolderUnit("main", "cron", "reminder", "Reminder", harnest.NewAgentTurnCron()); err != nil {
		t.Fatal(err)
	}
	var id atomic.Value
	// The builder owns the prompt, schedule and limits, even if the model guesses other parameters.
	tool := harnest.Tool("set_reminder", "Set a single morning reminder.", func(ctx *harnest.Ctx, _ struct{}) (any, error) {
		job, err := ctx.CronCreate(ctx.Context, harnest.CronRequest{Name: "wake", Target: "reminder", Schedule: "0 9 * * *", Prompt: "Prepare the report", MaxRuns: 1})
		// Report host failures as actual test failures rather than trusting the model's final answer.
		if err != nil {
			t.Errorf("cron.create: %v", err)
			return nil, err
		}
		id.Store(job)
		return job, nil
	})
	gateway := cronGateway(t)
	model := harnest.NewModel(harnest.ModelConfig{ID: "default", Provider: "openai", Model: "test-model", BaseURL: gateway.URL + "/v1", APIStyle: harnest.APIStyleChatCompletions, AllowEmptyAPIKey: true})
	agent := harnest.NewAgent(harnest.AgentConfig{Name: "main", Instruction: "Set a reminder.", Model: model, Tools: []*harnest.ToolDef{tool}})
	rt, err := embedded.Start(context.Background(), agent, embedded.Options{Registry: reg, Name: "main"})
	// Require the declared target to pass real startup validation.
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	res, err := rt.Run(context.Background(), embedded.RunRequest{RunID: "interactive", SessionID: "one", UserID: "alice", Input: "Set my reminder."}, nil)
	// Require a real persisted scheduler ID from the reverse operation.
	if err != nil || res.OutputText != "done" || id.Load() == nil || id.Load() == "" {
		t.Fatalf("embedded scheduling: %+v %v id=%v", res, err, id.Load())
	}
}

// cronGateway checks the actual provider tool inventory and invokes the custom tool.
func cronGateway(t *testing.T) *httptest.Server {
	t.Helper()
	var calls atomic.Int32
	// Exercise the same HTTP response formats as ordinary chat completion tools.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream bool
			Tools  json.RawMessage
		}
		// Reject malformed requests before inspecting the model inventory.
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if strings.Contains(string(req.Tools), "manage_cron") || !strings.Contains(string(req.Tools), "set_reminder") {
			t.Errorf("unexpected inventory %s", req.Tools)
		}
		// The next model step receives the custom tool result.
		if calls.Add(1) == 1 {
			call := map[string]any{"index": 0, "id": "create", "type": "function", "function": map[string]any{"name": "set_reminder", "arguments": "{}"}}
			writeFakeChatCompletion(w, req.Stream, map[string]any{"role": "assistant", "tool_calls": []any{call}}, "tool_calls")
			return
		}
		writeFakeChatCompletion(w, req.Stream, map[string]any{"role": "assistant", "content": "done"}, "stop")
	}))
	t.Cleanup(srv.Close)
	return srv
}
