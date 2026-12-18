// Package mcp implements a native Go MCP JSON-RPC 2.0 client across streamable HTTP, SSE, and stdio transports.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// Transport names supported by IR MCPServerSpec.
const (
	TransportStreamableHTTP = "streamable_http"
	TransportSSE            = "sse"
	TransportStdio          = "stdio"
)

// rpcRequest models a JSON-RPC 2.0 request or notification envelope.
type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// rpcResponse models a JSON-RPC 2.0 response envelope.
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// rpcError captures a JSON-RPC 2.0 protocol or tool execution error object.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// Error formats a JSON-RPC error for Go callers.
func (e *rpcError) Error() string {
	return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message)
}

// mcpTool describes a tool entry returned by MCP tools/list.
type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

// toolsListResult models the paginated response from MCP tools/list.
type toolsListResult struct {
	Tools      []mcpTool `json:"tools"`
	NextCursor string    `json:"nextCursor,omitempty"`
}

// toolsCallResult models the response from MCP tools/call.
type toolsCallResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError,omitempty"`
}

// mcpContent models a single content item returned in an MCP tool result.
type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	Data any    `json:"data,omitempty"`
}

// rpcTransport abstracts JSON-RPC 2.0 request/notification delivery over HTTP, SSE, or stdio.
type rpcTransport interface {
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
	Notify(ctx context.Context, method string, params any) error
	Close() error
}

// resolveHeaders resolves HTTP header values from environment variable names declared in headersEnv.
func resolveHeaders(headersEnv map[string]string) (map[string]string, error) {
	// Skip allocation when no env-backed headers were declared.
	if len(headersEnv) == 0 {
		return nil, nil
	}
	resolved := make(map[string]string, len(headersEnv))
	for headerName, envName := range headersEnv {
		val := strings.TrimSpace(os.Getenv(envName))
		// Fail loudly if a declared credential env var is missing so auth issues are caught upfront.
		if val == "" {
			return nil, fmt.Errorf("missing required MCP header env %q for header %q", envName, headerName)
		}
		resolved[headerName] = val
	}
	return resolved, nil
}

// filterTools applies allowTools and denyTools policies to discovered MCP tools.
func filterTools(tools []mcpTool, allow, deny []string) []contract.ToolSchema {
	allowSet := toNameSet(allow)
	denySet := toNameSet(deny)
	out := make([]contract.ToolSchema, 0, len(tools))
	for _, t := range tools {
		// Skip tools excluded by allowlist or explicit denylist.
		if !isToolPermitted(t.Name, allowSet, denySet) {
			continue
		}
		out = append(out, contract.ToolSchema{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
		})
	}
	return out
}

// isToolPermitted checks allowlist inclusion (when non-empty) and denylist exclusion.
func isToolPermitted(name string, allowSet, denySet map[string]struct{}) bool {
	// Deny rules always win even if a tool also appears in allowTools.
	if _, denied := denySet[name]; denied {
		return false
	}
	// When allowTools is non-empty, only explicitly listed tools are exposed.
	if len(allowSet) > 0 {
		_, allowed := allowSet[name]
		return allowed
	}
	return true
}

// toNameSet builds a lookup set from a string slice.
func toNameSet(names []string) map[string]struct{} {
	// Return nil map when slice is empty so callers can test len(set) > 0 cheaply.
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		set[n] = struct{}{}
	}
	return set
}

// validateServerSpec checks transport-specific required fields before dialing an MCP server.
func validateServerSpec(spec agentir.MCPServerSpec) error {
	switch spec.Transport {
	case TransportStreamableHTTP, TransportSSE:
		// HTTP-based transports require a non-empty server URL.
		if spec.URL == nil || strings.TrimSpace(*spec.URL) == "" {
			return fmt.Errorf("mcp transport %q requires url", spec.Transport)
		}
	case TransportStdio:
		// Stdio transport requires a command argv slice to spawn.
		if len(spec.Command) == 0 {
			return fmt.Errorf("mcp transport %q requires command", spec.Transport)
		}
	default:
		return fmt.Errorf("unsupported mcp transport %q", spec.Transport)
	}
	return nil
}
