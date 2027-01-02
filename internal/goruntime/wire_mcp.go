//go:build !harnest_slim || harnest_MCP

// Package goruntime links the MCP client, OpenAPI adapter, capability tools, and subscriptions when MCP is enabled.
package goruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/httpserver"
	"harnest.dev/harnest/internal/goruntime/mcp"
)

// init isolates concrete MCP transports, OAuth 2.1 manager, capability tools, and subscriptions from core runtime consumers.
func init() {
	attachMCPHeaders = mcp.WithRequestHeaders
	connectMCP = func(ctx context.Context, id string, spec agentir.MCPServerSpec, hc *http.Client) (mcpClient, error) {
		return connectMCPOrOpenAPI(ctx, id, spec, hc, mcpConnectOptions{})
	}
	connectMCPWithOptions = connectMCPOrOpenAPI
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
	initMCPOAuthHooks()
}

// initMCPOAuthHooks registers slim-safe OAuth 2.1 factory, discovery, and error-formatting hooks for goruntime.
func initMCPOAuthHooks() {
	newMCPOAuthRuntime = func(
		tokenStore contract.MCPOAuthTokenStore,
		hc *http.Client,
		urlChecker func(string) error,
		getClient func(string) mcpClient,
	) (httpserver.MCPOAuthService, any) {
		mgr := mcp.NewOAuthManager(mcp.OAuthManagerConfig{
			TokenStore: tokenStore,
			HTTPClient: hc,
			URLChecker: urlChecker,
			OnDisconnect: func(userID, serverID string) {
				// Tear down per-user SSE streams and cached MCP session IDs when a user disconnects.
				if mc, ok := getClient(serverID).(*mcp.Client); ok && mc != nil {
					mc.CloseUserSession(userID)
				}
			},
		})
		return &mcpOAuthHTTPAdapter{mgr: mgr, getClient: getClient}, mgr
	}
	openMCPOAuthStore = mcp.OpenOAuthTokenStore
	newSessionMCPOAuthStore = func(s contract.SessionStore) (contract.MCPOAuthTokenStore, error) {
		return mcp.NewSessionBackedOAuthStore(s)
	}
	registerMCPOAuthServer = func(rawMgr any, serverID string, spec agentir.MCPServerSpec) {
		if mgr, ok := rawMgr.(*mcp.OAuthManager); ok && mgr != nil {
			mgr.RegisterServer(serverID, spec)
		}
	}
	mcpClientIsOAuthPending = func(client mcpClient) bool {
		mc, ok := client.(*mcp.Client)
		return ok && mc != nil && mc.IsOAuthPending()
	}
	mcpDiscoverUserTools = func(ctx context.Context, client mcpClient, userID string) error {
		mc, ok := client.(*mcp.Client)
		if !ok || mc == nil {
			return nil
		}
		return mc.DiscoverToolsForUser(ctx, userID)
	}
	formatMCPOAuthRequired = formatMCPOAuthRequiredResult
}

// formatMCPOAuthRequiredResult converts an *mcp.OAuthRequiredError into a structured, secret-free ToolCallResult.
func formatMCPOAuthRequiredResult(err error) (contract.ToolCallResult, bool) {
	authErr, ok := mcp.IsOAuthRequired(err)
	// Leave non-OAuth errors untouched so standard MCP error handling applies.
	if !ok {
		return contract.ToolCallResult{}, false
	}
	return contract.ToolCallResult{
		IsErr: true,
		Error: authErr.Error(),
		Output: map[string]any{
			"code":       "oauth_authorization_required",
			"server":     authErr.ServerID,
			"startPath":  authErr.StartPath,
			"statusPath": authErr.StatusPath,
			"reason":     authErr.Reason,
			"message":    authErr.Error(),
		},
	}, true
}

// mcpOAuthHTTPAdapter bridges *mcp.OAuthManager to httpserver.MCPOAuthService and triggers lazy tool discovery on callback.
type mcpOAuthHTTPAdapter struct {
	mgr       *mcp.OAuthManager
	getClient func(string) mcpClient
}

// HasServers reports whether any OAuth-enabled MCP server is registered on the manager.
func (a *mcpOAuthHTTPAdapter) HasServers() bool {
	return a != nil && a.mgr != nil && a.mgr.HasServers()
}

// Status returns secret-free connection status entries for userID.
func (a *mcpOAuthHTTPAdapter) Status(ctx context.Context, userID, serverID string) ([]httpserver.MCPOAuthStatus, error) {
	items, err := a.mgr.Status(ctx, userID, serverID)
	if err != nil {
		return nil, mapMCPOAuthError(err)
	}
	out := make([]httpserver.MCPOAuthStatus, 0, len(items))
	for _, item := range items {
		out = append(out, httpserver.MCPOAuthStatus{
			Server:    item.Server,
			Connected: item.Connected,
			ExpiresAt: item.ExpiresAt,
			Scopes:    item.Scopes,
			StartPath: item.StartPath,
		})
	}
	return out, nil
}

// StartFlow begins a PKCE S256 authorization flow for the authenticated user and target MCP server.
func (a *mcpOAuthHTTPAdapter) StartFlow(ctx context.Context, req httpserver.MCPOAuthStartRequest) (httpserver.MCPOAuthStartResult, error) {
	res, err := a.mgr.StartFlow(ctx, mcp.OAuthStartRequest{
		UserID:             req.UserID,
		ServerID:           req.ServerID,
		DefaultRedirectURI: req.DefaultRedirectURI,
		ReturnURL:          req.ReturnURL,
		Scopes:             req.Scopes,
	})
	if err != nil {
		return httpserver.MCPOAuthStartResult{}, mapMCPOAuthError(err)
	}
	return httpserver.MCPOAuthStartResult{
		Server:           res.Server,
		AuthorizationURL: res.AuthorizationURL,
		State:            res.State,
		ExpiresAt:        res.ExpiresAt,
	}, nil
}

// CompleteFlow exchanges the authorization code, stores tokens, and triggers lazy tool discovery when pending.
func (a *mcpOAuthHTTPAdapter) CompleteFlow(ctx context.Context, req httpserver.MCPOAuthCallbackRequest) (httpserver.MCPOAuthCallbackResult, error) {
	res, err := a.mgr.CompleteFlow(ctx, mcp.OAuthCallbackRequest{
		ServerID:            req.ServerID,
		Code:                req.Code,
		State:               req.State,
		ExpectedRedirectURI: req.ExpectedRedirectURI,
	})
	if err != nil {
		return httpserver.MCPOAuthCallbackResult{}, mapMCPOAuthError(err)
	}
	// Populate the server's MCP tool catalog immediately on first user connection so subsequent turns see its tools.
	if a.getClient != nil {
		if mc, ok := a.getClient(res.Server).(*mcp.Client); ok && mc != nil && mc.IsOAuthPending() {
			_ = mc.DiscoverToolsForUser(ctx, res.UserID)
		}
	}
	return httpserver.MCPOAuthCallbackResult{
		Server:    res.Server,
		Connected: res.Connected,
		ExpiresAt: res.ExpiresAt,
		Scopes:    res.Scopes,
		ReturnURL: res.ReturnURL,
	}, nil
}

// AbortFlow removes a pending PKCE state when the authorization server redirected with an error.
func (a *mcpOAuthHTTPAdapter) AbortFlow(serverID, state string) {
	a.mgr.AbortFlow(serverID, state)
}

// Disconnect clears the user's OAuth tokens and tears down any user-scoped MCP transport session.
func (a *mcpOAuthHTTPAdapter) Disconnect(ctx context.Context, userID, serverID string) error {
	return mapMCPOAuthError(a.mgr.Disconnect(ctx, userID, serverID))
}

// mapMCPOAuthError translates typed mcp OAuth domain errors into httpserver.MCPOAuthError kinds.
func mapMCPOAuthError(err error) error {
	// Pass nil errors through unchanged.
	if err == nil {
		return nil
	}
	var notFound *mcp.OAuthNotFoundError
	if errors.As(err, &notFound) {
		return &httpserver.MCPOAuthError{Kind: httpserver.MCPOAuthErrNotFound, Message: notFound.Error()}
	}
	var validation *mcp.OAuthValidationError
	if errors.As(err, &validation) {
		return &httpserver.MCPOAuthError{Kind: httpserver.MCPOAuthErrValidation, Message: validation.Error()}
	}
	var upstream *mcp.OAuthUpstreamError
	if errors.As(err, &upstream) {
		return &httpserver.MCPOAuthError{Kind: httpserver.MCPOAuthErrUpstream, Message: upstream.Error()}
	}
	return &httpserver.MCPOAuthError{Kind: httpserver.MCPOAuthErrUpstream, Message: err.Error()}
}

// connectMCPOrOpenAPI dispatches OpenAPI specs to mcp.FromOpenAPI and all other transports to mcp.ConnectWithOptions.
func connectMCPOrOpenAPI(ctx context.Context, id string, spec agentir.MCPServerSpec, hc *http.Client, opts mcpConnectOptions) (mcpClient, error) {
	// Route declarative OpenAPI tool catalogs through mcp.FromOpenAPI instead of JSON-RPC MCP transports.
	if strings.EqualFold(strings.TrimSpace(spec.Transport), "openapi") {
		return connectOpenAPIMCP(id, spec, hc, opts)
	}
	oauthMgr, _ := opts.OAuthManager.(*mcp.OAuthManager)
	return mcp.ConnectWithOptions(ctx, id, spec, hc, mcp.ClientOptions{
		URLChecker:     opts.URLChecker,
		ApprovalOnDeny: opts.ApprovalOnDeny,
		OAuthManager:   oauthMgr,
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
		Headers:          spec.Headers,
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
	prefix          string
	approval        *agentir.ApprovalSpec
	approvalOnDeny  string
	permission      string
	toolPermissions map[string]string
}

// newOpenAPIMCPAdapter wraps client with IR approval and permission policies.
func newOpenAPIMCPAdapter(client *mcp.OpenAPIClient, spec agentir.MCPServerSpec, onDeny string) *openAPIMCPAdapter {
	// Prefer per-server spec.Approval.OnDeny before falling back to runtime options or default error policy.
	normDeny := ""
	if spec.Approval != nil && spec.Approval.OnDeny != nil {
		normDeny = strings.ToLower(strings.TrimSpace(*spec.Approval.OnDeny))
	}
	if normDeny == "" {
		normDeny = strings.ToLower(strings.TrimSpace(onDeny))
	}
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
		prefix:          strings.TrimSpace(derefStr(spec.Prefix)),
		approval:        spec.Approval,
		approvalOnDeny:  normDeny,
		permission:      strings.TrimSpace(derefStr(spec.Permission)),
		toolPermissions: toolPerms,
	}
}

// openAPIToolMatches reports whether candidate matches target directly or after stripping the configured prefix.
func (a *openAPIMCPAdapter) openAPIToolMatches(candidate, target string) bool {
	if candidate == target {
		return true
	}
	// Allow approval/permission configs to name either prefixed or unprefixed operationIds.
	if a.prefix != "" {
		prefixed := a.prefix + "_" + candidate
		if prefixed == target {
			return true
		}
		if strings.TrimPrefix(target, a.prefix+"_") == candidate {
			return true
		}
	}
	return false
}

// Close satisfies io.Closer for stateless OpenAPI HTTP clients.
func (a *openAPIMCPAdapter) Close() error { return nil }

// Tools returns the generated OpenAPI tool schemas.
func (a *openAPIMCPAdapter) Tools() []contract.ToolSchema { return a.client.Tools() }

// CallTool dispatches the generated HTTP operation for name, accepting either prefixed or unprefixed operationIds.
func (a *openAPIMCPAdapter) CallTool(ctx context.Context, name string, args map[string]any) (contract.ToolCallResult, error) {
	res, err := a.client.CallTool(ctx, name, args)
	// Retry with the configured prefix when callers supply an unprefixed operationId.
	if err != nil && a.prefix != "" && !strings.HasPrefix(name, a.prefix+"_") {
		if prefixedRes, prefixedErr := a.client.CallTool(ctx, a.prefix+"_"+name, args); prefixedErr == nil {
			return prefixedRes, nil
		}
	}
	return res, err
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
		if a.openAPIToolMatches(t, name) {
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
	} else if a.prefix != "" {
		// Fall back to unprefixed operationId key in toolPermissions when prefix is configured.
		unprefixed := strings.TrimPrefix(name, a.prefix+"_")
		if specific := a.toolPermissions[unprefixed]; specific != "" {
			perm = specific
		}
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
