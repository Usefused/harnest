// Package mcp implements a native Go MCP JSON-RPC 2.0 client across streamable HTTP, SSE, and stdio transports.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestStreamableHTTPAndFiltering verifies streamable_http JSON/SSE responses, headersEnv, and allow/deny filtering.
func TestStreamableHTTPAndFiltering(t *testing.T) {
	t.Setenv("MCP_TOKEN", "bearer-123")
	srv := newMockStreamableMCPServer(t, "bearer-123")
	defer srv.Close()

	url := srv.URL
	client, err := Connect(context.Background(), "kb", agentir.MCPServerSpec{
		Transport:  TransportStreamableHTTP,
		URL:        &url,
		HeadersEnv: map[string]string{"Authorization": "MCP_TOKEN"},
		AllowTools: []string{"search", "secret"},
		DenyTools:  []string{"secret"},
	}, srv.Client())
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer client.Close()

	tools := client.Tools()
	if len(tools) != 1 || tools[0].Name != "search" {
		t.Fatalf("unexpected filtered tools: %+v", tools)
	}
	res, err := client.CallTool(context.Background(), "search", map[string]any{"q": "outage"})
	if err != nil || res.IsErr || res.Output != "hit:outage" {
		t.Fatalf("unexpected CallTool result: %+v err=%v", res, err)
	}
}

// newMockStreamableMCPServer creates an httptest server speaking MCP initialize, tools/list, and SSE tools/call.
func newMockStreamableMCPServer(t *testing.T, expectedAuth string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != expectedAuth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		dispatchMockStreamableRPC(w, req.ID, req.Method, req.Params)
	}))
}

// dispatchMockStreamableRPC serves MCP JSON-RPC methods for mock streamable HTTP tests.
func dispatchMockStreamableRPC(w http.ResponseWriter, id any, method string, params map[string]any) {
	switch method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "sess-1")
		writeRPCJSON(w, id, map[string]any{"protocolVersion": "2024-11-05"})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		writeRPCJSON(w, id, map[string]any{
			"tools": []map[string]any{
				{"name": "search", "description": "Search KB"},
				{"name": "secret", "description": "Restricted"},
				{"name": "other", "description": "Other"},
			},
		})
	case "tools/call":
		args, _ := params["arguments"].(map[string]any)
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("hit:%v", args["q"])}},
			},
		})
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
	}
}

// writeRPCJSON writes a single JSON-RPC 2.0 success response.
func writeRPCJSON(w http.ResponseWriter, id any, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

// TestSSETransport verifies MCP legacy HTTP+SSE endpoint discovery and message delivery.
func TestSSETransport(t *testing.T) {
	msgCh := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sse" {
			serveMockSSEStream(w, r, msgCh)
			return
		}
		handleMockSSEPost(w, r, msgCh)
	}))
	defer srv.Close()

	sseURL := srv.URL + "/sse"
	client, err := Connect(context.Background(), "legacy", agentir.MCPServerSpec{
		Transport: TransportSSE,
		URL:       &sseURL,
	}, srv.Client())
	if err != nil {
		t.Fatalf("SSE Connect failed: %v", err)
	}
	defer client.Close()

	res, err := client.CallTool(context.Background(), "ping", nil)
	if err != nil || res.Output != "pong" {
		t.Fatalf("SSE CallTool failed: %+v err=%v", res, err)
	}
}

// serveMockSSEStream sends the endpoint event and relays queued JSON-RPC SSE responses.
func serveMockSSEStream(w http.ResponseWriter, r *http.Request, msgCh <-chan string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	_, _ = fmt.Fprint(w, "event: endpoint\ndata: /messages\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-msgCh:
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

// handleMockSSEPost receives POST JSON-RPC calls and pushes responses onto msgCh.
func handleMockSSEPost(w http.ResponseWriter, r *http.Request, msgCh chan<- string) {
	var req struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	w.WriteHeader(http.StatusAccepted)
	if req.ID == nil {
		return
	}
	res := buildMockMethodResult(req.Method)
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
	msgCh <- string(raw)
}

// buildMockMethodResult produces canned MCP responses for initialize, tools/list, and tools/call.
func buildMockMethodResult(method string) any {
	switch method {
	case "initialize":
		return map[string]any{"protocolVersion": "2024-11-05"}
	case "tools/list":
		return map[string]any{"tools": []map[string]any{{"name": "ping"}}}
	default:
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "pong"}}}
	}
}

// TestStdioTransport verifies spawning a stdio MCP subprocess and calling tools over NDJSON.
func TestStdioTransport(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	client, err := Connect(context.Background(), "local", agentir.MCPServerSpec{
		Transport: TransportStdio,
		Command:   []string{exe, "-test.run=TestHelperStdioMCPProcess"},
		Env:       map[string]string{"GO_WANT_MCP_HELPER": "1"},
	}, nil)
	if err != nil {
		t.Fatalf("Stdio Connect failed: %v", err)
	}
	defer client.Close()

	res, err := client.CallTool(context.Background(), "ping", nil)
	if err != nil || res.Output != "pong" {
		t.Fatalf("Stdio CallTool failed: %+v err=%v", res, err)
	}
}

// TestHelperStdioMCPProcess acts as a child stdio MCP server when GO_WANT_MCP_HELPER=1.
func TestHelperStdioMCPProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_HELPER") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal([]byte(line), &req)
		if req.ID == nil {
			continue
		}
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  buildMockMethodResult(req.Method),
		})
		fmt.Println(string(raw))
	}
	os.Exit(0)
}

// TestResolveHeadersTemplateAndCursorLoop verifies ${VAR} expansion, unset failure, and repeated cursor termination.
func TestResolveHeadersTemplateAndCursorLoop(t *testing.T) {
	t.Setenv("TEST_MCP_BEARER", "tok_xyz")
	resolved, err := resolveHeaders(map[string]string{"Authorization": "Bearer ${TEST_MCP_BEARER}"})
	if err != nil || resolved["Authorization"] != "Bearer tok_xyz" {
		t.Fatalf("unexpected resolved header: %v err=%v", resolved, err)
	}
	if _, err := resolveHeaders(map[string]string{"Authorization": "Bearer ${UNSET_MCP_TOK_999}"}); err == nil {
		t.Fatalf("expected error for unset env var inside ${VAR} template")
	}
	// Repeated cursor on tools/list must terminate with error instead of looping forever.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "tools/list" {
			writeRPCJSON(w, req.ID, map[string]any{"tools": []map[string]any{}, "nextCursor": "same"})
			return
		}
		if req.Method == "initialize" {
			writeRPCJSON(w, req.ID, map[string]any{"protocolVersion": "2024-11-05"})
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	url := srv.URL
	if _, err := Connect(context.Background(), "loop", agentir.MCPServerSpec{Transport: TransportStreamableHTTP, URL: &url}, srv.Client()); err == nil {
		t.Fatalf("expected repeated cursor error on tools/list")
	}
}

// TestSSEDisconnectFailsWaiters verifies pending Call waiters unblock immediately when the SSE stream drops.
func TestSSEDisconnectFailsWaiters(t *testing.T) {
	dropCh := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "event: endpoint\ndata: /msg\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			<-dropCh
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	tr, err := dialSSETransport(context.Background(), srv.URL+"/sse", nil, srv.Client())
	if err != nil {
		t.Fatalf("dialSSETransport: %v", err)
	}
	defer tr.Close()
	errCh := make(chan error, 1)
	go func() {
		_, callErr := tr.Call(context.Background(), "ping", nil)
		errCh <- callErr
	}()
	close(dropCh)
	if callErr := <-errCh; callErr == nil {
		t.Fatalf("expected pending SSE Call to fail on disconnect")
	}
}
