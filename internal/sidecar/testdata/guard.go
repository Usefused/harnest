// Package main implements the Go policy hook used by sidecar integration tests.
package main

import (
	"bufio"
	"encoding/json"
	"os"
)

// main describes the hook and answers each invocation over the unit protocol.
func main() {
	sc := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	// Handle both one-shot and persistent hook processes until the host closes stdin.
	for sc.Scan() {
		var req map[string]any
		// Invalid test input should stop the worker instead of returning an empty decision.
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			panic(err)
		}
		// Discovery requests have no invocation payload.
		if req["op"] == "describe" {
			_ = enc.Encode(map[string]any{
				"v":        1,
				"describe": map[string]any{"units": []any{map[string]any{"name": "pack_guard", "kind": "hook", "description": "Test guard"}}},
			})
			continue
		}
		input, _ := req["input"].(map[string]any)
		_ = enc.Encode(map[string]any{"v": 1, "id": req["id"], "done": hookResult(input)})
	}
}

// hookResult applies a distinct marker to each phase so tests can verify the policy round trip.
func hookResult(input map[string]any) map[string]any {
	// Model and tool phases use different response fields.
	switch input["phase"] {
	case "before_tool":
		// Simulate a guard supplying trusted tool arguments.
		return map[string]any{"payload": map[string]any{"modified_args": map[string]any{"id": "1", "injected": true}}}
	case "after_tool":
		// Replace the original tool output with a redaction marker.
		return map[string]any{"rewritten_output": "REDACTED_BY_PACK"}
	case "before_model":
		// Exercise model selection and tool visibility together.
		return map[string]any{"model_override": "gpt-4o-mini", "hide_tools": []string{"delete_db"}}
	case "after_model":
		// Preserve unrelated responses from the embedded loop.
		if payload, _ := input["payload"].(map[string]any); payload["text"] == "draft" {
			return map[string]any{"rewritten_output": "REWRITTEN_MODEL_TEXT"}
		}
	}
	// Other requests have no policy changes.
	return map[string]any{}
}
