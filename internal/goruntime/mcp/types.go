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

// rpcResponse models a JSON-RPC 2.0 response or server-initiated request envelope.
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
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

// MCPToolAnnotations captures MCP tool safety hints advertised by servers in tools/list.
type MCPToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// mcpTool describes a tool entry returned by MCP tools/list.
type mcpTool struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	InputSchema map[string]any      `json:"inputSchema,omitempty"`
	Annotations *MCPToolAnnotations `json:"annotations,omitempty"`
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

// resolveCombinedHeaders merges static MCP headers with env-resolved headersEnv (headersEnv takes precedence).
func resolveCombinedHeaders(staticHeaders, headersEnv map[string]string) (map[string]string, error) {
	// Skip allocation when neither static nor env-backed headers were declared.
	if len(staticHeaders) == 0 && len(headersEnv) == 0 {
		return nil, nil
	}
	combined := make(map[string]string, len(staticHeaders)+len(headersEnv))
	for rawName, rawVal := range staticHeaders {
		name := strings.TrimSpace(rawName)
		// Reject blank header names or CR/LF control bytes to prevent outbound HTTP header injection.
		if name == "" || strings.ContainsAny(name, "\r\n") || strings.ContainsAny(rawVal, "\r\n") {
			return nil, fmt.Errorf("invalid static MCP header %q", rawName)
		}
		combined[name] = rawVal
	}
	envResolved, err := resolveHeaders(headersEnv)
	// Propagate missing required credential env errors before dialing remote servers.
	if err != nil {
		return nil, err
	}
	for name, val := range envResolved {
		combined[name] = val
	}
	return combined, nil
}

// resolveHeaders resolves HTTP header values from bare env var names or ${VAR} templates in headersEnv.
func resolveHeaders(headersEnv map[string]string) (map[string]string, error) {
	// Skip allocation when no env-backed headers were declared.
	if len(headersEnv) == 0 {
		return nil, nil
	}
	resolved := make(map[string]string, len(headersEnv))
	for headerName, rawSpec := range headersEnv {
		val, err := expandHeaderEnv(headerName, rawSpec)
		if err != nil {
			return nil, err
		}
		resolved[headerName] = val
	}
	return resolved, nil
}

// expandHeaderEnv expands ${VAR} placeholders (failing on unset vars) or resolves a bare env var name.
func expandHeaderEnv(headerName, rawSpec string) (string, error) {
	// Expand ${VAR} template syntax when present so prefixes like "Bearer ${TOKEN}" work safely.
	if strings.Contains(rawSpec, "${") {
		var missing string
		expanded := os.Expand(rawSpec, func(key string) string {
			val, ok := os.LookupEnv(key)
			if (!ok || strings.TrimSpace(val) == "") && missing == "" {
				missing = key
			}
			return val
		})
		if missing != "" {
			return "", fmt.Errorf("missing required MCP header env %q for header %q", missing, headerName)
		}
		return strings.TrimSpace(expanded), nil
	}
	// Preserve bare env var name support (e.g. KNOWLEDGE_MCP_TOKEN).
	val := strings.TrimSpace(os.Getenv(rawSpec))
	// Fail loudly if a declared credential env var is missing so auth issues are caught upfront.
	if val == "" {
		return "", fmt.Errorf("missing required MCP header env %q for header %q", rawSpec, headerName)
	}
	return val, nil
}

// filterTools applies allowTools, denyTools, and optional name prefixing to discovered MCP tools.
func filterTools(tools []mcpTool, allow, deny []string, prefix string) ([]contract.ToolSchema, map[string]string, map[string]MCPToolAnnotations) {
	allowSet := toNameSet(allow)
	denySet := toNameSet(deny)
	out := make([]contract.ToolSchema, 0, len(tools))
	remoteNames := make(map[string]string, len(tools))
	annotations := make(map[string]MCPToolAnnotations, len(tools))
	trimmedPrefix := strings.TrimRight(strings.TrimSpace(prefix), "_")
	for _, t := range tools {
		// Skip tools excluded by allowlist or explicit denylist (checked against server's remote name).
		if !isToolPermitted(t.Name, allowSet, denySet) {
			continue
		}
		exposed := t.Name
		// Prefix exposed tool names when configured to avoid cross-server collisions.
		if trimmedPrefix != "" {
			exposed = trimmedPrefix + "_" + t.Name
		}
		remoteNames[exposed] = t.Name
		if t.Annotations != nil {
			annotations[exposed] = *t.Annotations
		}
		out = append(out, contract.ToolSchema{
			Name:        exposed,
			Description: t.Description,
			InputSchema: t.InputSchema,
		})
	}
	return out, remoteNames, annotations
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
