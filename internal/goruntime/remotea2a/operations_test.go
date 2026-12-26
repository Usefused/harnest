// Package remotea2a tests cover HTTPS/URL security validation, Agent Card Connect checks,
// polling Send, Stream, GetTask, ListTasks, CancelTask, Subscribe, and HTTP+JSON binding.
package remotea2a

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
)

// TestURLSecurityPolicy checks HTTPS default, AllowInsecure, userinfo/fragment rejection, and AllowedHosts.
func TestURLSecurityPolicy(t *testing.T) {
	if _, err := NewClient(agentir.RemoteAgentSpec{Name: "r", URL: "http://remote.example/a2a"}, nil); err == nil {
		t.Fatalf("expected non-loopback http URL rejected")
	}
	if _, err := NewClientWithOptions(agentir.RemoteAgentSpec{Name: "r", URL: "http://remote.example/a2a"}, nil, ClientOptions{AllowInsecure: true}); err != nil {
		t.Fatalf("expected AllowInsecure to permit http: %v", err)
	}
	for _, bad := range []string{
		"https://user:pass@remote.example/a2a",
		"https://remote.example/a2a#frag",
		"ftp://remote.example/a2a",
	} {
		if _, err := NewClient(agentir.RemoteAgentSpec{Name: "r", URL: bad}, nil); err == nil {
			t.Fatalf("expected invalid URL %q rejected", bad)
		}
	}
	if _, err := NewClientWithOptions(agentir.RemoteAgentSpec{Name: "r", URL: "https://evil.example/a2a"}, nil, ClientOptions{AllowedHosts: []string{"good.example"}}); err == nil {
		t.Fatalf("expected disallowed host rejected")
	}
}

// newHTTPJSONMockServer starts an httptest server mocking A2A card discovery, HTTP+JSON task ops, and SSE.
func newHTTPJSONMockServer(t *testing.T) *httptest.Server {
	t.Helper()
	var gets int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleMockHTTPJSONRoute(w, r, srv.URL, &gets)
	}))
	return srv
}

// handleMockHTTPJSONRoute dispatches mock HTTP+JSON A2A routes for TestConnectAndHTTPJSONOperations.
func handleMockHTTPJSONRoute(w http.ResponseWriter, r *http.Request, baseURL string, gets *int) {
	switch r.URL.Path {
	case "/.well-known/agent-card.json":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"capabilities":    map[string]any{"streaming": true},
			"securitySchemes": map[string]any{"bearer": map[string]any{"type": "http", "scheme": "bearer"}},
			"supportedInterfaces": []map[string]any{
				{"protocolBinding": "HTTP+JSON", "url": baseURL},
			},
		})
	case "/a2a/message:send":
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "t1", "status": map[string]any{"state": "working"}})
	case "/a2a/tasks/t1":
		*gets++
		state := "working"
		if *gets >= 2 {
			state = "completed"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "t1", "status": map[string]any{"state": state}})
	case "/a2a/tasks":
		_ = json.NewEncoder(w).Encode(map[string]any{"tasks": []map[string]any{{"id": "t1"}}})
	case "/a2a/tasks/t1:cancel":
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "t1", "status": map[string]any{"state": "canceled"}})
	case "/a2a/message:stream", "/a2a/tasks/t1:subscribe":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"t1\",\"status\":{\"state\":\"completed\"}}\n\n")
	default:
		http.NotFound(w, r)
	}
}

// TestConnectAndHTTPJSONOperations verifies Agent Card validation, securitySchemes, polling Send, Stream, and task ops.
func TestConnectAndHTTPJSONOperations(t *testing.T) {
	srv := newHTTPJSONMockServer(t)
	defer srv.Close()

	// Missing credentials must fail closed when card declares securitySchemes.
	noAuth, _ := NewClientWithOptions(agentir.RemoteAgentSpec{Name: "r", URL: srv.URL}, srv.Client(), ClientOptions{Binding: "HTTP+JSON"})
	if _, err := noAuth.Connect(context.Background()); err == nil || !strings.Contains(err.Error(), "securitySchemes") {
		t.Fatalf("expected securitySchemes auth rejection, got %v", err)
	}
	t.Setenv("A2A_OP_TOK", "tok")
	client, err := NewClientWithOptions(agentir.RemoteAgentSpec{
		Name:       "r",
		URL:        srv.URL,
		HeadersEnv: map[string]string{"Authorization": "Bearer ${A2A_OP_TOK}"},
	}, srv.Client(), ClientOptions{Binding: "HTTP+JSON", PollInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewClientWithOptions: %v", err)
	}
	if _, err := client.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	verifyHTTPJSONTaskOps(t, client)
}

// verifyHTTPJSONTaskOps exercises polling Send, ListTasks, CancelTask, Stream, and Subscribe.
func verifyHTTPJSONTaskOps(t *testing.T, client *Client) {
	t.Helper()
	task, err := client.Send(context.Background(), SendRequest{TaskID: "t1", Input: "go", Wait: true})
	if err != nil || extractTaskState(task) != "completed" {
		t.Fatalf("expected polled completed task, got %+v err=%v", task, err)
	}
	if list, err := client.ListTasks(context.Background(), 10, ""); err != nil || len(list["tasks"].([]any)) != 1 {
		t.Fatalf("unexpected ListTasks: %+v err=%v", list, err)
	}
	if canceled, err := client.CancelTask(context.Background(), "t1"); err != nil || extractTaskState(canceled) != "canceled" {
		t.Fatalf("unexpected CancelTask: %+v err=%v", canceled, err)
	}
	verifyHTTPJSONStreams(t, client)
}

// verifyHTTPJSONStreams verifies Stream and Subscribe deliver SSE frames.
func verifyHTTPJSONStreams(t *testing.T, client *Client) {
	t.Helper()
	var streamed, subscribed int
	if err := client.Stream(context.Background(), SendRequest{Input: "s"}, func(map[string]any) { streamed++ }); err != nil || streamed != 1 {
		t.Fatalf("unexpected Stream: count=%d err=%v", streamed, err)
	}
	if err := client.Subscribe(context.Background(), "t1", func(map[string]any) { subscribed++ }); err != nil || subscribed != 1 {
		t.Fatalf("unexpected Subscribe: count=%d err=%v", subscribed, err)
	}
}
