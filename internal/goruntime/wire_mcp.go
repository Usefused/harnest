//go:build !harnest_slim || harnest_MCP

// Package goruntime links the MCP client, OpenAPI adapter, capability tools, and subscriptions when MCP is enabled.
package goruntime

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/mcp"
)

// init isolates concrete MCP transports, capability tools, and subscriptions from core runtime consumers.
func init() {
	attachMCPHeaders = mcp.WithRequestHeaders
	connectMCP = func(ctx context.Context, id string, spec agentir.MCPServerSpec, hc *http.Client) (mcpClient, error) {
		return connectMCPOrOpenAPI(ctx, id, spec, hc, mcpConnectOptions{})
	}
	connectMCPWithOptions = connectMCPOrOpenAPI
	readMCPResource = func(ctx context.Context, client mcpClient, uri string) (any, error) {
		mc, ok := client.(*mcp.Client)
		if !ok || mc == nil {
			return nil, nil
		}
		return mc.ReadResource(ctx, uri)
	}
	mcpCapabilityTools = func(client mcpClient) []contract.ToolSchema {
		mc, ok := client.(*mcp.Client)
		if !ok || mc == nil {
			return nil
		}
		return mc.CapabilityTools()
	}
	callMCPCapabilityTool = func(ctx context.Context, client mcpClient, name string, args map[string]any) (contract.ToolCallResult, bool, error) {
		mc, ok := client.(*mcp.Client)
		if !ok || mc == nil {
			return contract.ToolCallResult{}, false, nil
		}
		return mc.CallCapabilityTool(ctx, name, args)
	}
	startMCPSubscription = startClientSubscription
}

// connectMCPOrOpenAPI dispatches OpenAPI specs to mcp.FromOpenAPI and all other transports to mcp.ConnectWithOptions.
func connectMCPOrOpenAPI(ctx context.Context, id string, spec agentir.MCPServerSpec, hc *http.Client, opts mcpConnectOptions) (mcpClient, error) {
	// Route declarative OpenAPI tool catalogs through mcp.FromOpenAPI instead of JSON-RPC MCP transports.
	if strings.EqualFold(strings.TrimSpace(spec.Transport), "openapi") {
		return connectOpenAPIMCP(id, spec, hc, opts)
	}
	return mcp.ConnectWithOptions(ctx, id, spec, hc, mcp.ClientOptions{
		URLChecker:     opts.URLChecker,
		ApprovalOnDeny: opts.ApprovalOnDeny,
	})
}

// connectOpenAPIMCP loads an OpenAPI 3.0/3.1 spec and adapts it to the mcpClient and mcpAuthorizer contracts.
func connectOpenAPIMCP(id string, spec agentir.MCPServerSpec, hc *http.Client, opts mcpConnectOptions) (mcpClient, error) {
	if spec.OpenAPISpec == nil || strings.TrimSpace(*spec.OpenAPISpec) == "" {
		return nil, fmt.Errorf("openapi mcp %q requires openApiSpec", id)
	}
	raw, err := loadOpenAPISpecBytes(opts.BaseDir, *spec.OpenAPISpec)
	if err != nil {
		return nil, fmt.Errorf("load openapi spec for %q: %w", id, err)
	}
	var timeout time.Duration
	if spec.TimeoutSeconds != nil && *spec.TimeoutSeconds > 0 {
		timeout = time.Duration(*spec.TimeoutSeconds) * time.Second
	}
	client, err := mcp.FromOpenAPI(raw, mcp.OpenAPIClientOptions{
		BaseURL:          derefStr(spec.URL),
		HeadersEnv:       spec.HeadersEnv,
		OperationIDs:     spec.AllowTools,
		DenyOperationIDs: spec.DenyTools,
		Prefix:           derefStr(spec.Prefix),
		HTTPClient:       hc,
		URLChecker:       opts.URLChecker,
		Timeout:          timeout,
	})
	if err != nil {
		return nil, err
	}
	return newOpenAPIMCPAdapter(client, spec, opts.ApprovalOnDeny), nil
}

// loadOpenAPISpecBytes accepts inline JSON/YAML content or reads a contained file relative to baseDir.
func loadOpenAPISpecBytes(baseDir, rawSpec string) ([]byte, error) {
	trimmed := strings.TrimSpace(rawSpec)
	// Treat JSON objects or multiline YAML specs as inline documents without touching disk.
	if strings.HasPrefix(trimmed, "{") || strings.Contains(trimmed, "\n") {
		return []byte(trimmed), nil
	}
	if filepath.IsAbs(trimmed) {
		return os.ReadFile(trimmed)
	}
	// Confine relative OpenAPI spec paths inside baseDir to prevent directory traversal.
	target, err := resolveContainedFile(baseDir, trimmed)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(target)
}

// openAPIMCPAdapter adapts mcp.OpenAPIClient to mcpClient, authorization, and ApprovalOnDeny semantics.
type openAPIMCPAdapter struct {
	client          *mcp.OpenAPIClient
	approval        *agentir.ApprovalSpec
	approvalOnDeny  string
	permission      string
	toolPermissions map[string]string
}

// newOpenAPIMCPAdapter wraps client with IR approval and permission policies.
func newOpenAPIMCPAdapter(client *mcp.OpenAPIClient, spec agentir.MCPServerSpec, onDeny string) *openAPIMCPAdapter {
	normDeny := strings.ToLower(strings.TrimSpace(onDeny))
	if normDeny == "" {
		normDeny = mcp.ApprovalOnDenyError
	}
	var toolPerms map[string]string
	if len(spec.ToolPermissions) > 0 {
		toolPerms = make(map[string]string, len(spec.ToolPermissions))
		for k, v := range spec.ToolPermissions {
			toolPerms[k] = strings.TrimSpace(v)
		}
	}
	return &openAPIMCPAdapter{
		client:          client,
		approval:        spec.Approval,
		approvalOnDeny:  normDeny,
		permission:      strings.TrimSpace(derefStr(spec.Permission)),
		toolPermissions: toolPerms,
	}
}

// Close satisfies io.Closer for stateless OpenAPI HTTP clients.
func (a *openAPIMCPAdapter) Close() error { return nil }

// Tools returns the generated OpenAPI tool schemas.
func (a *openAPIMCPAdapter) Tools() []contract.ToolSchema { return a.client.Tools() }

// CallTool dispatches the generated HTTP operation for name.
func (a *openAPIMCPAdapter) CallTool(ctx context.Context, name string, args map[string]any) (contract.ToolCallResult, error) {
	return a.client.CallTool(ctx, name, args)
}

// ApprovalForTool returns the server approval specification when it applies to name.
func (a *openAPIMCPAdapter) ApprovalForTool(name string) *agentir.ApprovalSpec {
	if a.approval == nil {
		return nil
	}
	if len(a.approval.Tools) == 0 {
		return a.approval
	}
	for _, t := range a.approval.Tools {
		if t == name {
			return a.approval
		}
	}
	return nil
}

// AuthorizeTool verifies principal holds the declared permission for name, failing closed when active without one.
func (a *openAPIMCPAdapter) AuthorizeTool(name string, principal contract.AgentRuntimePrincipal) error {
	perm := a.permission
	if specific := a.toolPermissions[name]; specific != "" {
		perm = specific
	}
	// Fail closed when an active AgentRuntimePrincipal enforces permissions on an unannotated tool.
	if perm == "" {
		if strings.TrimSpace(principal.Subject) != "" || len(principal.Permissions) > 0 {
			return fmt.Errorf("openapi tool %q has no declared permission for active agent principal", name)
		}
		return nil
	}
	if !principal.HasPermission(perm) {
		return fmt.Errorf("openapi tool %q requires permission %q", name, perm)
	}
	return nil
}

// FilterAuthorizedTools returns only OpenAPI tools principal is authorized to call.
func (a *openAPIMCPAdapter) FilterAuthorizedTools(principal contract.AgentRuntimePrincipal) []contract.ToolSchema {
	var allowed []contract.ToolSchema
	for _, tool := range a.Tools() {
		if a.AuthorizeTool(tool.Name, principal) == nil {
			allowed = append(allowed, tool)
		}
	}
	return allowed
}

// ResolveApprovalDenial applies the configured ApprovalOnDeny policy for rejected OpenAPI calls.
func (a *openAPIMCPAdapter) ResolveApprovalDenial(toolName, reason string) (contract.ToolCallResult, error) {
	msg := strings.TrimSpace(reason)
	if msg == "" {
		msg = fmt.Sprintf("approval denied for openapi tool %q", toolName)
	}
	switch a.approvalOnDeny {
	case mcp.ApprovalOnDenyMessage:
		return contract.ToolCallResult{Output: msg, IsErr: false}, nil
	case mcp.ApprovalOnDenySkip:
		return contract.ToolCallResult{Output: "skipped: " + msg, IsErr: false}, nil
	default:
		return contract.ToolCallResult{IsErr: true, Error: msg}, fmt.Errorf("%s", msg)
	}
}

// subscriptionCloser adapts mcp.MCPSubscription.Stop into io.Closer for Runtime.Close teardown.
type subscriptionCloser struct {
	sub *mcp.MCPSubscription
}

// Close stops the underlying background MCP resource subscription loop.
func (s subscriptionCloser) Close() error {
	if s.sub != nil {
		s.sub.Stop()
	}
	return nil
}

// defaultMCPSubscriptionHandler adapts MCPResourceEvent callbacks into structured telemetry/event dispatch.
var defaultMCPSubscriptionHandler func(ev mcp.MCPResourceEvent)

// startClientSubscription initializes and starts a background MCPSubscription for URIs on concrete *mcp.Client handles.
func startClientSubscription(ctx context.Context, client mcpClient, uris []string) (io.Closer, error) {
	mc, ok := client.(*mcp.Client)
	if !ok || mc == nil || len(uris) == 0 {
		return nil, nil
	}
	handler := func(_ context.Context, ev mcp.MCPResourceEvent) {
		// Delegate to any registered runtime subscription event sink while guaranteeing a non-nil handler.
		if defaultMCPSubscriptionHandler != nil {
			defaultMCPSubscriptionHandler(ev)
		}
	}
	sub := mcp.NewMCPSubscription(mc, mcp.SubscriptionConfig{
		URIs:        append([]string(nil), uris...),
		ReadOnStart: true,
	}, handler)
	if err := sub.Start(ctx); err != nil {
		return nil, err
	}
	return subscriptionCloser{sub: sub}, nil
}
