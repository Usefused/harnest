// Tests static MCP headers merging, headersEnv precedence, CRLF rejection, and outbound HTTP header transmission.
package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestResolveCombinedHeadersPrecedenceAndValidation verifies headersEnv overrides static headers and CR/LF is rejected.
func TestResolveCombinedHeadersPrecedenceAndValidation(t *testing.T) {
	t.Setenv("TEST_MCP_OVERRIDE", "env-token")
	merged, err := resolveCombinedHeaders(
		map[string]string{"X-Tenant": "acme", "Authorization": "static-placeholder"},
		map[string]string{"Authorization": "Bearer ${TEST_MCP_OVERRIDE}"},
	)
	if err != nil {
		t.Fatalf("resolveCombinedHeaders failed: %v", err)
	}
	// Static non-conflicting headers must be preserved while headersEnv overrides overlapping keys.
	if merged["X-Tenant"] != "acme" || merged["Authorization"] != "Bearer env-token" {
		t.Fatalf("unexpected merged headers: %+v", merged)
	}
	// CR/LF control bytes in static headers must fail closed to prevent header injection.
	if _, err := resolveCombinedHeaders(map[string]string{"X-Bad": "a\r\nb"}, nil); err == nil {
		t.Fatalf("expected CR/LF static header value to be rejected")
	}
}

// TestConnectSendsStaticAndEnvHeaders verifies outbound streamable_http MCP requests transmit static headers alongside headersEnv.
func TestConnectSendsStaticAndEnvHeaders(t *testing.T) {
	t.Setenv("TEST_MCP_SECRET", "s3cr3t")
	var mu sync.Mutex
	var gotTenant, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotTenant = r.Header.Get("X-Tenant")
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()
		var rpcReq struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		w.Header().Set("Content-Type", "application/json")
		// Answer MCP initialize and tools/list handshakes with minimal valid JSON-RPC frames.
		switch rpcReq.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpcReq.ID, "result": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}}})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpcReq.ID, "result": map[string]any{"tools": []any{}}})
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer srv.Close()

	endpoint := srv.URL
	client, err := Connect(context.Background(), "warehouse", agentir.MCPServerSpec{
		Transport:  "streamable_http",
		URL:        &endpoint,
		Headers:    map[string]string{"X-Tenant": "acme-eu"},
		HeadersEnv: map[string]string{"Authorization": "Bearer ${TEST_MCP_SECRET}"},
	}, srv.Client())
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer client.Close()
	mu.Lock()
	defer mu.Unlock()
	if gotTenant != "acme-eu" || gotAuth != "Bearer s3cr3t" {
		t.Fatalf("expected X-Tenant=acme-eu and Authorization=Bearer s3cr3t, got %q / %q", gotTenant, gotAuth)
	}
}
