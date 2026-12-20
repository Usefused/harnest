// Package remotea2a tests AgentCardURL, SecurityScheme, A2A v1.0 securitySchemes, returnImmediately, and CancelTask on timeout.
package remotea2a

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
)

// TestConnectHonorsAgentCardURLAndV1SecuritySchemes verifies custom AgentCardURL, SecurityScheme pin, and v1.0 scheme shapes.
func TestConnectHonorsAgentCardURLAndV1SecuritySchemes(t *testing.T) {
	var customCardHit atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/custom/card.json" {
			customCardHit.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"securitySchemes": map[string]any{
					"v1Key": map[string]any{
						"apiKeySecurityScheme": map[string]any{"name": "X-API-Key", "location": "header"},
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()
	t.Setenv("TEST_A2A_KEY", "secret-123")
	cardURL := ts.URL + "/custom/card.json"
	scheme := "v1Key"
	client, err := NewClient(agentir.RemoteAgentSpec{
		Name:           "remote",
		URL:            ts.URL + "/rpc",
		AgentCardURL:   &cardURL,
		SecurityScheme: &scheme,
		HeadersEnv:     map[string]string{"X-API-Key": "TEST_A2A_KEY"},
	}, ts.Client())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.Connect(context.Background()); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !customCardHit.Load() {
		t.Fatalf("expected Connect to fetch custom AgentCardURL")
	}
}

// TestSendReturnImmediatelyAndCancelOnTimeout verifies configuration.returnImmediately and CancelTask issued on poll timeout.
func TestSendReturnImmediatelyAndCancelOnTimeout(t *testing.T) {
	var sawReturnImmediately atomic.Bool
	var sawCancel atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		method, _ := req["method"].(string)
		if method == "message/send" {
			params, _ := req["params"].(map[string]any)
			if cfg, ok := params["configuration"].(map[string]any); ok && cfg["returnImmediately"] == true {
				sawReturnImmediately.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": map[string]any{"id": "t_poll", "status": map[string]any{"state": "working"}}})
			return
		}
		if method == "tasks/cancel" {
			sawCancel.Store(true)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": map[string]any{"id": "t_poll", "status": map[string]any{"state": "working"}}})
	}))
	defer ts.Close()
	client, err := NewClientWithOptions(agentir.RemoteAgentSpec{Name: "r", URL: ts.URL}, ts.Client(), ClientOptions{PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewClientWithOptions: %v", err)
	}
	if _, err := client.Send(context.Background(), SendRequest{Input: "hi", ReturnImmediately: true}); err != nil {
		t.Fatalf("Send returnImmediately: %v", err)
	}
	if !sawReturnImmediately.Load() {
		t.Fatalf("expected configuration.returnImmediately sent")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cancel()
	_, _ = client.Send(ctx, SendRequest{Input: "wait", Wait: true, PollInterval: 10 * time.Millisecond})
	if !sawCancel.Load() {
		t.Fatalf("expected CancelTask issued when poll timed out")
	}
}
