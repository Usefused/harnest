// Package remotea2a tests A2A JSON-RPC message/send execution, headersEnv, output extraction, and suspend/resume.
package remotea2a

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestRemoteA2ARunAndSuspendResume verifies header expansion, text/data/state_delta extraction, and input-required resume.
func TestRemoteA2ARunAndSuspendResume(t *testing.T) {
	t.Setenv("A2A_TOK", "sec-7")
	srv := newMockA2AServer(t)
	defer srv.Close()

	timeout := 5
	client, err := NewClient(agentir.RemoteAgentSpec{
		Name:           "weather",
		URL:            srv.URL,
		HeadersEnv:     map[string]string{"Authorization": "Bearer ${A2A_TOK}"},
		TimeoutSeconds: &timeout,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	assertA2ASuspendAndResume(t, client)
}

// newMockA2AServer returns an httptest server returning input-required then completed A2A responses.
func newMockA2AServer(t *testing.T) *httptest.Server {
	t.Helper()
	callCount := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if r.Header.Get("Authorization") != "Bearer sec-7" {
			t.Errorf("missing resolved Authorization header: %q", r.Header.Get("Authorization"))
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["method"] != "message/send" {
			t.Errorf("expected message/send, got %v", req["method"])
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(mockA2AResponseBody(req["id"], callCount == 1))
	}))
}

// mockA2AResponseBody constructs a canned A2A JSON-RPC result for suspend or completion turns.
func mockA2AResponseBody(id any, suspend bool) map[string]any {
	if suspend {
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"id":          "task_9",
				"status":      map[string]any{"state": "input-required", "message": map[string]any{"parts": []map[string]any{{"text": "need zip"}}}},
				"state_delta": map[string]any{"asked": true},
			},
		}
	}
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result": map[string]any{
			"status":      map[string]any{"state": "completed"},
			"artifacts":   []map[string]any{{"parts": []map[string]any{{"text": "sunny"}, {"data": map[string]any{"temp": 72}}}}},
			"state_delta": map[string]any{"done": true},
		},
	}
}

// assertA2ASuspendAndResume verifies Run suspends on input-required and Resume finishes with output and state_delta.
func assertA2ASuspendAndResume(t *testing.T, client *Client) {
	t.Helper()
	r1, err := client.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "forecast"}, nil)
	if err != nil || r1.Status != contract.StatusSuspended || r1.Suspend.ContinuationID != "task_9" {
		t.Fatalf("expected input-required suspend, got %+v err=%v", r1, err)
	}
	if r1.Suspend.Message != "need zip" {
		t.Fatalf("unexpected suspend message: %q", r1.Suspend.Message)
	}
	r2, err := client.Resume(context.Background(), contract.ResumeRequest{
		RunID:          "r2",
		SessionID:      "s1",
		ContinuationID: "task_9",
		Payload:        map[string]any{"zip": "94107"},
	}, nil)
	if err != nil || r2.Status != contract.StatusDone || r2.Text != "sunny" || r2.StateDelta["done"] != true {
		t.Fatalf("expected completed resume result, got %+v err=%v", r2, err)
	}
}
