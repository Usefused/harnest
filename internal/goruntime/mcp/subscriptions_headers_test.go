// File wave12c_test.go verifies MCP subscriptions/listen fallback, SSE update notification dispatch, and before_mcp request header propagation.
package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeSubTransport simulates resources/subscribe method-not-found and captures subscriptions/listen fallback calls.
type fakeSubTransport struct {
	mu       sync.Mutex
	methods  []string
	onNotify func(method string, params json.RawMessage)
}

// Call records method and returns method-not-found for resources/subscribe.
func (f *fakeSubTransport) Call(_ context.Context, method string, _ any) (json.RawMessage, error) {
	f.mu.Lock()
	f.methods = append(f.methods, method)
	f.mu.Unlock()
	if method == "resources/subscribe" {
		return nil, &rpcError{Code: -32601, Message: "Method not found"}
	}
	if method == "resources/read" {
		return json.RawMessage(`{"contents":[{"uri":"doc://a","text":"v2"}]}`), nil
	}
	return json.RawMessage(`{}`), nil
}

// Notify is a no-op for the fake transport.
func (f *fakeSubTransport) Notify(context.Context, string, any) error { return nil }

// Close is a no-op for the fake transport.
func (f *fakeSubTransport) Close() error { return nil }

// SetNotificationHandler stores the server notification callback.
func (f *fakeSubTransport) SetNotificationHandler(fn func(method string, params json.RawMessage)) {
	f.mu.Lock()
	f.onNotify = fn
	f.mu.Unlock()
}

// TestSubscriptionFallbackAndUpdateEvent verifies subscriptions/listen fallback and notification dispatch emitting "update".
func TestSubscriptionFallbackAndUpdateEvent(t *testing.T) {
	tr := &fakeSubTransport{}
	client := &Client{name: "docs", transport: tr}
	evCh := make(chan MCPResourceEvent, 4)
	sub := NewMCPSubscription(client, SubscriptionConfig{URIs: []string{"doc://a"}}, func(_ context.Context, ev MCPResourceEvent) {
		evCh <- ev
	})
	if err := sub.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer sub.Stop()
	// Confirm resources/subscribe fell back to subscriptions/listen.
	tr.mu.Lock()
	seenMethods := append([]string(nil), tr.methods...)
	notify := tr.onNotify
	tr.mu.Unlock()
	if len(seenMethods) < 2 || seenMethods[0] != "resources/subscribe" || seenMethods[1] != "subscriptions/listen" {
		t.Fatalf("expected subscriptions/listen fallback, got %v", seenMethods)
	}
	notify("notifications/resources/updated", json.RawMessage(`{"uri":"doc://a"}`))
	select {
	case ev := <-evCh:
		if ev.Event != "update" || ev.URI != "doc://a" {
			t.Fatalf("expected event=update uri=doc://a, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for update event")
	}
}

// TestWithRequestHeadersPropagatesOnHTTP verifies per-call headers from WithRequestHeaders reach the upstream MCP HTTP endpoint.
func TestWithRequestHeadersPropagatesOnHTTP(t *testing.T) {
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-MCP-Trace")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	}))
	defer srv.Close()

	tr := newStreamableHTTPTransport(srv.URL, nil, srv.Client())
	ctx := WithRequestHeaders(context.Background(), map[string]string{"X-MCP-Trace": "trace-42"})
	if _, err := tr.Call(ctx, "tools/list", map[string]any{}); err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	if gotHeader != "trace-42" {
		t.Fatalf("expected X-MCP-Trace=trace-42, got %q", gotHeader)
	}
}
