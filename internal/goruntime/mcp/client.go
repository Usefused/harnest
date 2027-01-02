// Package mcp implements a native Go MCP JSON-RPC 2.0 client across streamable HTTP, SSE, and stdio transports.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// ApprovalOnDeny policy constants control how denied MCP tool approvals are surfaced.
const (
	ApprovalOnDenyError   = "error"
	ApprovalOnDenyMessage = "message"
	ApprovalOnDenySkip    = "skip"
)

// PermissionClassifier derives a required permission name from tool name and MCPToolAnnotations.
type PermissionClassifier func(name string, annotations MCPToolAnnotations) string

// ClientOptions carries optional runtime security callbacks, OAuth manager, and approval denial behavior for ConnectWithOptions.
type ClientOptions struct {
	PermissionClassifier PermissionClassifier
	URLChecker           func(rawURL string) error
	ApprovalOnDeny       string
	OAuthManager         *OAuthManager
}

// Client manages an initialized connection to one MCP server and its filtered tool catalog.
type Client struct {
	name                 string
	transport            rpcTransport
	mu                   sync.RWMutex
	tools                []contract.ToolSchema
	prefix               string
	remoteNames          map[string]string
	annotations          map[string]MCPToolAnnotations
	timeout              time.Duration
	maxContentBytes      int64
	Approval             *agentir.ApprovalSpec
	ApprovalOnDeny       string
	Permission           string
	ToolPermissions      map[string]string
	PermissionClassifier PermissionClassifier
	URLChecker           func(rawURL string) error
	resourcesEnabled     bool
	resourcesAllow       []string
	promptsEnabled       bool
	promptsAllow         []string
	oauth                *OAuthManager
	oauthPending         bool
	spec                 agentir.MCPServerSpec
	baseHeaders          map[string]string
	httpClient           *http.Client
	userInitialized      map[string]bool
	userTransports       map[string]rpcTransport
}

// Connect dials an MCP server declared by spec, completes initialize handshake, and discovers tools.
func Connect(ctx context.Context, name string, spec agentir.MCPServerSpec, hc *http.Client) (*Client, error) {
	return ConnectWithOptions(ctx, name, spec, hc, ClientOptions{})
}

// ConnectWithOptions dials an MCP server with optional URLChecker, PermissionClassifier, and ApprovalOnDeny settings.
func ConnectWithOptions(ctx context.Context, name string, spec agentir.MCPServerSpec, hc *http.Client, opts ClientOptions) (*Client, error) {
	// Validate required transport configuration before opening sockets or spawning processes.
	if err := validateServerSpec(spec); err != nil {
		return nil, err
	}
	// Enforce outbound URL policy before connecting HTTP or SSE transports.
	if opts.URLChecker != nil && spec.URL != nil && strings.TrimSpace(*spec.URL) != "" {
		if err := opts.URLChecker(strings.TrimSpace(*spec.URL)); err != nil {
			return nil, fmt.Errorf("mcp %q url denied: %w", name, err)
		}
	}
	headers, err := resolveCombinedHeaders(spec.Headers, spec.HeadersEnv)
	// Abort early if static headers are invalid or required credential environment variables are absent.
	if err != nil {
		return nil, err
	}
	// Delegate OAuth-enabled remote MCP servers to lazy startup so 401 never crashes agent boot.
	if spec.OAuth.IsEnabled() {
		return connectOAuthClient(ctx, name, spec, headers, hc, opts)
	}
	tr, err := openTransport(ctx, spec, headers, hc)
	if err != nil {
		return nil, err
	}
	client := newClientFromSpec(name, tr, spec, opts)
	// Run MCP initialize and tool discovery; close transport if startup fails.
	if err := client.bootstrap(ctx, spec.AllowTools, spec.DenyTools); err != nil {
		_ = tr.Close()
		return nil, err
	}
	return client, nil
}

// newClientFromSpec populates a Client struct from IR policy and runtime options.
func newClientFromSpec(name string, tr rpcTransport, spec agentir.MCPServerSpec, opts ClientOptions) *Client {
	onDeny := strings.ToLower(strings.TrimSpace(opts.ApprovalOnDeny))
	// Prefer per-server approval.onDeny from IR over runtime-wide default when declared.
	if spec.Approval != nil && spec.Approval.OnDeny != nil && strings.TrimSpace(*spec.Approval.OnDeny) != "" {
		onDeny = strings.ToLower(strings.TrimSpace(*spec.Approval.OnDeny))
	}
	if onDeny == "" {
		onDeny = ApprovalOnDenyError
	}
	return &Client{
		name:                 name,
		transport:            tr,
		prefix:               derefTrimmed(spec.Prefix),
		timeout:              durationSeconds(spec.TimeoutSeconds),
		maxContentBytes:      derefInt64(spec.MaxContentBytes),
		Approval:             spec.Approval,
		ApprovalOnDeny:       onDeny,
		Permission:           derefTrimmed(spec.Permission),
		ToolPermissions:      cloneStringMap(spec.ToolPermissions),
		PermissionClassifier: opts.PermissionClassifier,
		URLChecker:           opts.URLChecker,
		resourcesEnabled:     spec.Resources,
		resourcesAllow:       cloneStringSlice(spec.ResourcesAllow),
		promptsEnabled:       spec.Prompts,
		promptsAllow:         cloneStringSlice(spec.PromptsAllow),
		spec:                 spec,
		userInitialized:      make(map[string]bool),
		userTransports:       make(map[string]rpcTransport),
	}
}

// cloneStringSlice copies src while preserving the distinction between nil (unrestricted) and non-nil empty (deny all).
func cloneStringSlice(src []string) []string {
	// Keep nil unrestricted so callers do not confuse omitted allowlists with explicit empty deny-all lists.
	if src == nil {
		return nil
	}
	out := make([]string, len(src))
	copy(out, src)
	return out
}

// openTransport instantiates the concrete MCP transport implementation for spec.Transport.
func openTransport(ctx context.Context, spec agentir.MCPServerSpec, headers map[string]string, hc *http.Client) (rpcTransport, error) {
	switch spec.Transport {
	case TransportStreamableHTTP:
		return newStreamableHTTPTransport(*spec.URL, headers, hc), nil
	case TransportSSE:
		return dialSSETransport(ctx, *spec.URL, headers, hc, durationSeconds(spec.SSEReadTimeoutSeconds))
	case TransportStdio:
		return startStdioTransport(spec.Command, derefTrimmed(spec.Cwd), spec.Env)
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
	if _, err := c.callRPC(ctx, "initialize", initParams); err != nil {
		return fmt.Errorf("mcp %q initialize: %w", c.name, err)
	}
	// Best-effort initialized notification per MCP lifecycle specification.
	_ = c.transport.Notify(ctx, "notifications/initialized", map[string]any{})
	discovered, err := c.listAllTools(ctx)
	if err != nil {
		return fmt.Errorf("mcp %q tools/list: %w", c.name, err)
	}
	// Fail closed at connect time when allowTools or approval.Tools names do not exist on the server.
	if err := validateConfiguredToolNames(discovered, allow, c.Approval, c.prefix); err != nil {
		return fmt.Errorf("mcp %q policy validation: %w", c.name, err)
	}
	tools, remoteNames, annotations := filterTools(discovered, allow, deny, c.prefix)
	c.setDiscoveredTools(tools, remoteNames, annotations)
	return nil
}

// setDiscoveredTools atomically replaces the discovered tool catalog and marks OAuth discovery complete.
func (c *Client) setDiscoveredTools(tools []contract.ToolSchema, remoteNames map[string]string, annotations map[string]MCPToolAnnotations) {
	c.mu.Lock()
	c.tools = tools
	c.remoteNames = remoteNames
	c.annotations = annotations
	c.oauthPending = false
	c.mu.Unlock()
}

// validateConfiguredToolNames rejects typos in allowTools and approval.Tools at connect time.
func validateConfiguredToolNames(discovered []mcpTool, allow []string, approval *agentir.ApprovalSpec, prefix string) error {
	known := buildKnownToolNames(discovered, prefix)
	for _, name := range allow {
		if _, ok := known[name]; !ok {
			return fmt.Errorf("allowTools entry %q not found on server", name)
		}
	}
	if approval != nil {
		for _, name := range approval.Tools {
			if _, ok := known[name]; !ok {
				return fmt.Errorf("approval.tools entry %q not found on server", name)
			}
		}
	}
	return nil
}

// buildKnownToolNames indexes both remote and prefixed tool names advertised by tools/list.
func buildKnownToolNames(discovered []mcpTool, prefix string) map[string]struct{} {
	known := make(map[string]struct{}, len(discovered)*2)
	trimmed := strings.TrimRight(strings.TrimSpace(prefix), "_")
	for _, t := range discovered {
		known[t.Name] = struct{}{}
		if trimmed != "" {
			known[trimmed+"_"+t.Name] = struct{}{}
		}
	}
	return known
}

// callRPC wraps transport.Call with per-user OAuth injection, TimeoutSeconds, and MaxContentBytes checks.
func (c *Client) callRPC(ctx context.Context, method string, params any) (json.RawMessage, error) {
	// Reject nil clients defensively before inspecting transport or OAuth state.
	if c == nil {
		return nil, fmt.Errorf("mcp client is closed")
	}
	// Route OAuth-enabled MCP clients through per-user Bearer token lookup, session init, and 401 refresh.
	if c.oauth != nil {
		return c.callOAuthRPC(ctx, method, params)
	}
	return c.callTransportRPC(ctx, c.transport, method, params)
}

// callTransportRPC executes one JSON-RPC call on tr with configured timeout and response size guardrails.
func (c *Client) callTransportRPC(ctx context.Context, tr rpcTransport, method string, params any) (json.RawMessage, error) {
	if tr == nil {
		return nil, fmt.Errorf("mcp client %q is closed", c.name)
	}
	callCtx, cancel := withOptionalTimeout(ctx, c.timeout)
	defer cancel()
	raw, err := tr.Call(callCtx, method, params)
	if err != nil {
		return nil, err
	}
	// Reject oversized responses when MaxContentBytes is configured.
	if c.maxContentBytes > 0 && int64(len(raw)) > c.maxContentBytes {
		return nil, fmt.Errorf("mcp %q %s response (%d bytes) exceeds maxContentBytes (%d)", c.name, method, len(raw), c.maxContentBytes)
	}
	return raw, nil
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
		raw, err := c.callRPC(ctx, "tools/list", params)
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
	c.mu.RLock()
	out := make([]contract.ToolSchema, len(c.tools))
	copy(out, c.tools)
	c.mu.RUnlock()
	return out
}

// CallTool invokes a named (possibly prefixed) tool via MCP tools/call and maps the response to contract.ToolCallResult.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (contract.ToolCallResult, error) {
	// Reject nil clients or closed non-OAuth transports defensively.
	if c == nil || (c.transport == nil && c.oauth == nil) {
		return contract.ToolCallResult{}, fmt.Errorf("mcp client %q is closed", c.name)
	}
	// Ensure arguments marshal as an object rather than JSON null.
	if args == nil {
		args = map[string]any{}
	}
	remoteName := c.resolveRemoteToolName(name)
	raw, err := c.callRPC(ctx, "tools/call", map[string]any{
		"name":      remoteName,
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

// ApprovalForTool returns the server ApprovalSpec when approval applies to the given tool name.
func (c *Client) ApprovalForTool(name string) *agentir.ApprovalSpec {
	if c == nil || c.Approval == nil {
		return nil
	}
	remote := c.resolveRemoteToolName(name)
	if c.Approval.RequiresApprovalForTool(name) || c.Approval.RequiresApprovalForTool(remote) {
		return c.Approval
	}
	return nil
}

// PermissionForTool returns the required permission for name checking dynamic classifier, per-tool map, and client default.
func (c *Client) PermissionForTool(name string) string {
	if c == nil {
		return ""
	}
	// Prefer dynamic callable classifier when supplied so annotations can drive fine-grained permissions.
	if c.PermissionClassifier != nil {
		ann := c.AnnotationsForTool(name)
		if perm := strings.TrimSpace(c.PermissionClassifier(name, ann)); perm != "" {
			return perm
		}
	}
	return c.StaticPermissionForTool(name)
}

// StaticPermissionForTool returns the declared per-tool or server-wide permission without invoking PermissionClassifier.
func (c *Client) StaticPermissionForTool(name string) string {
	// Guard nil clients so binding code can query static permissions safely.
	if c == nil {
		return ""
	}
	// Check exact exposed tool name before translating back to the remote name.
	if perm, ok := c.ToolPermissions[name]; ok && strings.TrimSpace(perm) != "" {
		return strings.TrimSpace(perm)
	}
	remote := c.resolveRemoteToolName(name)
	// Support unprefixed remote tool keys in ToolPermissions maps.
	if perm, ok := c.ToolPermissions[remote]; ok && strings.TrimSpace(perm) != "" {
		return strings.TrimSpace(perm)
	}
	return c.Permission
}

// ApprovalOnDenyForTool returns the effective approval denial policy for name, honoring per-server overrides.
func (c *Client) ApprovalOnDenyForTool(_ string) string {
	// Return empty on nil clients so callers fall back to runtime defaults.
	if c == nil {
		return ""
	}
	// Honor explicit IR ApprovalSpec.OnDeny even when Client was constructed directly without ClientOptions.
	if c.Approval != nil && c.Approval.OnDeny != nil && strings.TrimSpace(*c.Approval.OnDeny) != "" {
		return strings.ToLower(strings.TrimSpace(*c.Approval.OnDeny))
	}
	return c.ApprovalOnDeny
}

// AnnotationsForTool returns the MCPToolAnnotations advertised for name, if any.
func (c *Client) AnnotationsForTool(name string) MCPToolAnnotations {
	if c == nil {
		return MCPToolAnnotations{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.annotations) == 0 {
		return MCPToolAnnotations{}
	}
	if ann, ok := c.annotations[name]; ok {
		return ann
	}
	return c.annotations[c.resolveRemoteToolNameLocked(name)]
}

// AuthorizeTool verifies that principal holds the required permission for name, failing closed when active without a permission.
func (c *Client) AuthorizeTool(name string, principal contract.AgentRuntimePrincipal) error {
	perm := c.PermissionForTool(name)
	// When no permission is declared, fail closed if an active AgentRuntimePrincipal enforces permissions.
	if perm == "" {
		if strings.TrimSpace(principal.Subject) != "" || len(principal.Permissions) > 0 {
			return fmt.Errorf("mcp tool %q has no declared permission for active agent principal", name)
		}
		return nil
	}
	if !principal.HasPermission(perm) {
		return fmt.Errorf("mcp tool %q requires permission %q", name, perm)
	}
	return nil
}

// FilterAuthorizedTools returns only tools that principal is authorized to invoke.
func (c *Client) FilterAuthorizedTools(principal contract.AgentRuntimePrincipal) []contract.ToolSchema {
	var allowed []contract.ToolSchema
	for _, tool := range c.Tools() {
		if err := c.AuthorizeTool(tool.Name, principal); err == nil {
			allowed = append(allowed, tool)
		}
	}
	return allowed
}

// ResolveApprovalDenial applies the configured ApprovalOnDeny policy when a human rejects an MCP tool call.
func (c *Client) ResolveApprovalDenial(toolName, reason string) (contract.ToolCallResult, error) {
	msg := strings.TrimSpace(reason)
	if msg == "" {
		msg = fmt.Sprintf("approval denied for mcp tool %q", toolName)
	}
	switch c.ApprovalOnDeny {
	case ApprovalOnDenyMessage:
		return contract.ToolCallResult{Output: msg, IsErr: false}, nil
	case ApprovalOnDenySkip:
		return contract.ToolCallResult{Output: "skipped: " + msg, IsErr: false}, nil
	default:
		return contract.ToolCallResult{IsErr: true, Error: msg}, fmt.Errorf("%s", msg)
	}
}

// resolveRemoteToolName translates a prefixed tool name back to the server's unprefixed name.
func (c *Client) resolveRemoteToolName(name string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.resolveRemoteToolNameLocked(name)
}

// resolveRemoteToolNameLocked resolves remote tool names while c.mu is already held.
func (c *Client) resolveRemoteToolNameLocked(name string) string {
	if remote, ok := c.remoteNames[name]; ok {
		return remote
	}
	trimmed := strings.TrimRight(c.prefix, "_")
	if trimmed != "" && strings.HasPrefix(name, trimmed+"_") {
		return strings.TrimPrefix(name, trimmed+"_")
	}
	return name
}

// withOptionalTimeout derives a child context deadline when timeout > 0.
func withOptionalTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}

// durationSeconds converts a nullable seconds pointer to a time.Duration.
func durationSeconds(sec *int) time.Duration {
	if sec != nil && *sec > 0 {
		return time.Duration(*sec) * time.Second
	}
	return 0
}

// derefTrimmed dereferences and trims an optional string pointer.
func derefTrimmed(v *string) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(*v)
}

// derefInt64 dereferences an optional int64 pointer, defaulting to 0.
func derefInt64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

// cloneStringMap copies a string map defensively so callers cannot mutate client policy state.
func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// Close releases underlying transport sockets, per-user OAuth SSE streams, or child processes.
func (c *Client) Close() error {
	// Guard against nil clients during cleanup deferrals.
	if c == nil {
		return nil
	}
	firstErr := c.closeAllUserTransports()
	if c.transport == nil {
		return firstErr
	}
	if err := c.transport.Close(); err != nil && firstErr == nil {
		return err
	}
	return firstErr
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
