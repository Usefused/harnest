// Tests `harnest mcp` delegation for Python bundles and live Streamable HTTP execution for native Go bundles.
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// TestMCPDelegatesConfiguredAgentPolicy keeps CLI reads on the agent interpreter for Python frameworks.
func TestMCPDelegatesConfiguredAgentPolicy(t *testing.T) {
	target := filepath.Join(t.TempDir(), "mcp-agent")
	// Fail fast if baseline ADK scaffold creation breaks.
	if err := createScaffold(target, "mcp-agent"); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(t.TempDir(), "arguments.txt")
	t.Setenv("HARNEST_TEST_RECORD", record)
	python := writeExecutable(t, `#!/bin/sh
printf '%s\n' "$@" > "$HARNEST_TEST_RECORD"
`)
	_, _, err := executeForTest(t, defaultSystem(), "--python", python, "mcp", "prompt", "knowledge", "summarize", "--arg", "topic=a=b", "--project", target, "--json")
	// Verify Python CLI delegation completes without error.
	if err != nil {
		t.Fatal(err)
	}
	arguments := string(mustReadTestFile(t, record))
	resolved, err := filepath.EvalSymlinks(target)
	// Abort if temporary symlink resolution fails on macOS /var -> /private/var.
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "MCP delegated arguments", arguments, []string{"harnest.cli", "mcp\nprompt\nknowledge\nsummarize", "--arg\ntopic=a=b", "--project\n" + resolved, "--framework\nadk", "--json"})
}

// TestMCPDefaultsToCurrentAgentFolder pins the low-friction inspection workflow.
func TestMCPDefaultsToCurrentAgentFolder(t *testing.T) {
	root := newRootCommand(defaultSystem(), "test")
	command, _, err := root.Find([]string{"mcp", "inspect"})
	// Ensure `harnest mcp inspect` remains discoverable in the Cobra command tree.
	if err != nil {
		t.Fatal(err)
	}
	// Require `--project` to default to the caller's working directory.
	if command.Flags().Lookup("project").DefValue != "." {
		t.Fatal("MCP inspection must default to the current agent folder")
	}
	stdout, _, err := executeForTest(t, defaultSystem(), "mcp", "--help")
	// Confirm help text lists all core MCP inspection verbs.
	if err != nil || !strings.Contains(stdout, "inspect") || !strings.Contains(stdout, "prompt") {
		t.Fatalf("MCP help is incomplete: %s, %v", stdout, err)
	}
}

// TestNativeMCPInspectReadAndPromptEndToEnd verifies live Streamable HTTP MCP operations on a native Go project.
func TestNativeMCPInspectReadAndPromptEndToEnd(t *testing.T) {
	srv := newStreamableHTTPMCPTestServer(t, "Bearer secret-mcp-token")
	defer srv.Close()

	project := filepath.Join(t.TempDir(), "native-mcp-agent")
	runCLICommand(t, "init", project, "--framework", "harnest", "--minimal")
	t.Setenv("CATALOG_MCP_TOKEN", "secret-mcp-token")
	runCLICommand(
		t, "add", "mcp", "catalog",
		"--project", project,
		"--url", srv.URL,
		"--token-env", "CATALOG_MCP_TOKEN",
	)

	assertNativeMCPInspect(t, project)
	assertNativeMCPRead(t, project)
	assertNativeMCPPrompt(t, project)
	assertNativeMCPErrorHandling(t, project)
}

// assertNativeMCPInspect verifies `harnest mcp inspect` in default, --json, and --catalog modes.
func assertNativeMCPInspect(t *testing.T, project string) {
	t.Helper()
	stdout, _, err := executeForTest(t, defaultSystem(), "mcp", "inspect", "catalog", "--project", project, "--json")
	// Require compact JSON inspection to succeed against the live Streamable HTTP server.
	if err != nil {
		t.Fatalf("mcp inspect --json failed: %v", err)
	}
	// Compact --json mode must emit a single-line JSON document.
	if strings.Count(strings.TrimSpace(stdout), "\n") != 0 {
		t.Fatalf("expected compact single-line JSON with --json, got:\n%s", stdout)
	}
	var inspected nativeMCPInspection
	// Verify the returned JSON matches the nativeMCPInspection schema.
	if err := json.Unmarshal([]byte(stdout), &inspected); err != nil {
		t.Fatalf("unmarshal inspect JSON: %v\n%s", err, stdout)
	}
	assertInspectedMCPCatalogs(t, inspected)

	autoStdout, _, err := executeForTest(t, defaultSystem(), "mcp", "inspect", "--project", project, "--catalog", "tools")
	// Zero-arg `mcp inspect` on a single-server native project must auto-select that server.
	if err != nil || !strings.Contains(autoStdout, "lookup_sku") {
		t.Fatalf("zero-arg mcp inspect --catalog tools failed: err=%v out=%s", err, autoStdout)
	}
}

// assertInspectedMCPCatalogs checks discovered tools, resources, and prompts on a nativeMCPInspection result.
func assertInspectedMCPCatalogs(t *testing.T, inspected nativeMCPInspection) {
	t.Helper()
	// Check that the server name and filtered tools catalog match the test MCP server.
	if inspected.Server != "catalog" || len(inspected.Tools) != 1 || inspected.Tools[0].Name != "lookup_sku" {
		t.Fatalf("unexpected inspected tools: %+v", inspected)
	}
	// Confirm resources catalog contains the expected handbook URI.
	if len(inspected.Resources) != 1 || inspected.Resources[0].URI != "docs://handbook" {
		t.Fatalf("unexpected inspected resources: %+v", inspected.Resources)
	}
	// Confirm prompts catalog contains the expected summarize template.
	if len(inspected.Prompts) != 1 || inspected.Prompts[0].Name != "summarize" {
		t.Fatalf("unexpected inspected prompts: %+v", inspected.Prompts)
	}
}

// assertNativeMCPRead verifies `harnest mcp read` fetches resource contents over JSON-RPC resources/read.
func assertNativeMCPRead(t *testing.T, project string) {
	t.Helper()
	stdout, _, err := executeForTest(t, defaultSystem(), "mcp", "read", "catalog", "docs://handbook", "--project", project, "--json")
	// Require live resource read to succeed.
	if err != nil {
		t.Fatalf("mcp read failed: %v", err)
	}
	var payload struct {
		Contents []struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
		} `json:"contents"`
	}
	// Decode the read payload and verify content text fidelity.
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("decode mcp read JSON: %v\n%s", err, stdout)
	}
	// Assert the exact resource URI and body returned by the test MCP server.
	if len(payload.Contents) != 1 || payload.Contents[0].URI != "docs://handbook" || payload.Contents[0].Text != "# Fused Handbook" {
		t.Fatalf("unexpected mcp read contents: %+v", payload)
	}
}

// assertNativeMCPPrompt verifies `harnest mcp prompt` forwards key=value arguments and prints rendered messages.
func assertNativeMCPPrompt(t *testing.T, project string) {
	t.Helper()
	stdout, _, err := executeForTest(
		t, defaultSystem(),
		"mcp", "prompt", "--server", "catalog", "summarize",
		"--arg", "topic=orders=v2",
		"--project", project,
	)
	// Require prompt rendering via --server and --arg to succeed.
	if err != nil {
		t.Fatalf("mcp prompt failed: %v", err)
	}
	var payload struct {
		Description string `json:"description"`
		Messages    []struct {
			Role    string `json:"role"`
			Content struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	// Decode pretty-printed prompt output and verify embedded '=' was preserved in argument value.
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("decode mcp prompt JSON: %v\n%s", err, stdout)
	}
	// Confirm rendered prompt text contains the caller's exact argument value.
	if len(payload.Messages) != 1 || payload.Messages[0].Content.Text != "Summarize orders=v2 concisely." {
		t.Fatalf("unexpected mcp prompt payload: %+v", payload)
	}
}

// assertNativeMCPErrorHandling verifies clear errors on missing clients, invalid --arg pairs, and unpaired --cursor.
func assertNativeMCPErrorHandling(t *testing.T, project string) {
	t.Helper()
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"mcp", "inspect", "unknown", "--project", project}, "not found"},
		{[]string{"mcp", "prompt", "catalog", "summarize", "--arg", "badarg", "--project", project}, "key=value"},
		{[]string{"mcp", "inspect", "catalog", "--cursor", "abc", "--project", project}, "--cursor requires --catalog"},
	}
	for _, tc := range cases {
		_, _, err := executeForTest(t, defaultSystem(), tc.args...)
		// Every invalid invocation must fail with an actionable error message.
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("args %v: expected error containing %q, got %v", tc.args, tc.want, err)
		}
	}
}

// testJSONRPCRequest models an incoming JSON-RPC 2.0 envelope for the Streamable HTTP test server.
type testJSONRPCRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

// newStreamableHTTPMCPTestServer creates an in-process Streamable HTTP MCP server checking Authorization headers.
func newStreamableHTTPMCPTestServer(t *testing.T, expectedAuth string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Enforce configured bearer token header on every HTTP request.
		if expectedAuth != "" && r.Header.Get("Authorization") != expectedAuth {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req testJSONRPCRequest
		// Reject malformed JSON-RPC request bodies with 400 Bad Request.
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Acknowledge JSON-RPC notifications (no request ID) with 202 Accepted.
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "sess-test-1")
		result := dispatchStreamableMCPMethod(req.Method, req.Params)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
	}))
}

// dispatchStreamableMCPMethod returns deterministic MCP JSON-RPC results for initialize, tools, resources, and prompts.
func dispatchStreamableMCPMethod(method string, params map[string]any) map[string]any {
	// Route each standard MCP discovery and read method to a canned fixture payload.
	switch method {
	case "initialize":
		return map[string]any{
			"protocolVersion": "2024-11-05",
			"serverInfo":      map[string]any{"name": "fused-test-mcp", "version": "1.0.0"},
			"capabilities":    map[string]any{"tools": map[string]any{}, "resources": map[string]any{}, "prompts": map[string]any{}},
		}
	case "tools/list":
		return map[string]any{
			"tools": []map[string]any{
				{"name": "lookup_sku", "description": "Look up product SKU details", "inputSchema": map[string]any{"type": "object"}},
			},
		}
	case "resources/list":
		return map[string]any{
			"resources": []map[string]any{
				{"uri": "docs://handbook", "name": "Handbook", "mimeType": "text/markdown"},
			},
		}
	case "resources/read":
		return map[string]any{
			"contents": []map[string]any{
				{"uri": params["uri"], "mimeType": "text/markdown", "text": "# Fused Handbook"},
			},
		}
	case "prompts/list":
		return map[string]any{
			"prompts": []map[string]any{
				{"name": "summarize", "description": "Summarize a topic", "arguments": []map[string]any{{"name": "topic", "required": true}}},
			},
		}
	case "prompts/get":
		args, _ := params["arguments"].(map[string]any)
		topic, _ := args["topic"].(string)
		return map[string]any{
			"description": "Topic summary prompt",
			"messages": []map[string]any{
				{"role": "user", "content": map[string]any{"type": "text", "text": "Summarize " + topic + " concisely."}},
			},
		}
	default:
		return map[string]any{}
	}
}
