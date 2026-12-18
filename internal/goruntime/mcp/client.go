// Package mcp implements a native Go MCP JSON-RPC 2.0 client across streamable HTTP, SSE, and stdio transports.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// Client manages an initialized connection to one MCP server and its filtered tool catalog.
type Client struct {
	name      string
	transport rpcTransport
	tools     []contract.ToolSchema
}

// Connect dials an MCP server declared by spec, completes initialize handshake, and discovers tools.
func Connect(ctx context.Context, name string, spec agentir.MCPServerSpec, hc *http.Client) (*Client, error) {
	// Validate required transport configuration before opening sockets or spawning processes.
	if err := validateServerSpec(spec); err != nil {
		return nil, err
	}
	headers, err := resolveHeaders(spec.HeadersEnv)
	// Abort early if required credential environment variables are absent.
	if err != nil {
		return nil, err
	}
	tr, err := openTransport(ctx, spec, headers, hc)
	if err != nil {
		return nil, err
	}
	client := &Client{name: name, transport: tr}
	// Run MCP initialize and tool discovery; close transport if startup fails.
	if err := client.bootstrap(ctx, spec.AllowTools, spec.DenyTools); err != nil {
		_ = tr.Close()
		return nil, err
	}
	return client, nil
}

// openTransport instantiates the concrete MCP transport implementation for spec.Transport.
func openTransport(ctx context.Context, spec agentir.MCPServerSpec, headers map[string]string, hc *http.Client) (rpcTransport, error) {
	switch spec.Transport {
	case TransportStreamableHTTP:
		return newStreamableHTTPTransport(*spec.URL, headers, hc), nil
	case TransportSSE:
		return dialSSETransport(ctx, *spec.URL, headers, hc)
	case TransportStdio:
		return startStdioTransport(spec.Command, spec.Env)
	default:
		return nil, fmt.Errorf("unsupported mcp transport %q", spec.Transport)
	}
}

// bootstrap runs the MCP initialize handshake, sends notifications/initialized, and fetches filtered tools.
func (c *Client) bootstrap(ctx context.Context, allow, deny []string) error {
	initParams := map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "harnest",
			"version": "1.0.0",
		},
	}
	if _, err := c.transport.Call(ctx, "initialize", initParams); err != nil {
		return fmt.Errorf("mcp %q initialize: %w", c.name, err)
	}
	// Best-effort initialized notification per MCP lifecycle specification.
	_ = c.transport.Notify(ctx, "notifications/initialized", map[string]any{})
	discovered, err := c.listAllTools(ctx)
	if err != nil {
		return fmt.Errorf("mcp %q tools/list: %w", c.name, err)
	}
	c.tools = filterTools(discovered, allow, deny)
	return nil
}

const maxToolsListPages = 100

// listAllTools iterates paginated tools/list calls until nextCursor is exhausted, guarding against cursor loops.
func (c *Client) listAllTools(ctx context.Context) ([]mcpTool, error) {
	var all []mcpTool
	cursor := ""
	seen := make(map[string]bool)
	for pageNum := 0; pageNum < maxToolsListPages; pageNum++ {
		params := map[string]any{}
		// Include pagination cursor only on subsequent pages.
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.transport.Call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var page toolsListResult
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("decode tools/list: %w", err)
		}
		all = append(all, page.Tools...)
		// Stop paging when server signals no further cursor.
		if page.NextCursor == "" {
			return all, nil
		}
		// Abort if the server repeats a cursor to prevent infinite pagination loops.
		if seen[page.NextCursor] {
			return nil, fmt.Errorf("mcp tools/list repeated cursor %q", page.NextCursor)
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
	return nil, fmt.Errorf("mcp tools/list exceeded max pages (%d)", maxToolsListPages)
}

// Tools returns a copy of the discovered and policy-filtered tool schemas.
func (c *Client) Tools() []contract.ToolSchema {
	// Return nil safely on nil receivers.
	if c == nil {
		return nil
	}
	out := make([]contract.ToolSchema, len(c.tools))
	copy(out, c.tools)
	return out
}

// CallTool invokes a named tool via MCP tools/call and maps the response to contract.ToolCallResult.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (contract.ToolCallResult, error) {
	// Reject nil clients defensively.
	if c == nil || c.transport == nil {
		return contract.ToolCallResult{}, fmt.Errorf("mcp client %q is closed", c.name)
	}
	// Ensure arguments marshal as an object rather than JSON null.
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.transport.Call(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	var res toolsCallResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return contract.ToolCallResult{}, fmt.Errorf("decode tools/call result: %w", err)
	}
	return mapToolCallResult(res), nil
}

// Close releases underlying transport sockets or child processes.
func (c *Client) Close() error {
	// Guard against nil clients during cleanup deferrals.
	if c == nil || c.transport == nil {
		return nil
	}
	return c.transport.Close()
}

// mapToolCallResult converts MCP content items and isError flag into a canonical ToolCallResult.
func mapToolCallResult(res toolsCallResult) contract.ToolCallResult {
	output := extractContentValue(res.Content)
	// Surface MCP tool-level errors via IsErr and Error message so the turn loop can handle doom-loop checks.
	if res.IsError {
		errMsg := fmt.Sprint(output)
		if errMsg == "" {
			errMsg = "mcp tool returned error"
		}
		return contract.ToolCallResult{
			Output: output,
			IsErr:  true,
			Error:  errMsg,
		}
	}
	return contract.ToolCallResult{Output: output}
}

// extractContentValue simplifies single-text MCP responses into strings and preserves rich payloads.
func extractContentValue(items []mcpContent) any {
	// Return empty string when tool produced no content blocks.
	if len(items) == 0 {
		return ""
	}
	// Collapse single text content block into a plain string for model ergonomics.
	if len(items) == 1 && items[0].Type == "text" {
		return items[0].Text
	}
	var texts []string
	allText := true
	for _, item := range items {
		if item.Type != "text" {
			allText = false
			break
		}
		texts = append(texts, item.Text)
	}
	// Join pure-text multi-block responses cleanly.
	if allText {
		return strings.Join(texts, "\n")
	}
	return items
}
