// Package mcp integrates OAuth 2.1 lazy startup, per-user Bearer token injection, session isolation, and 401 refresh onto Client.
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

// connectOAuthClient creates an OAuth-enabled MCP Client, degrading cleanly to OAuth-pending when startup receives 401.
func connectOAuthClient(
	ctx context.Context,
	name string,
	spec agentir.MCPServerSpec,
	headers map[string]string,
	hc *http.Client,
	opts ClientOptions,
) (*Client, error) {
	mgr := opts.OAuthManager
	// Create a default in-memory OAuthManager when callers dial an OAuth server directly without runtime wiring.
	if mgr == nil {
		mgr = NewOAuthManager(OAuthManagerConfig{HTTPClient: hc, URLChecker: opts.URLChecker})
	}
	// Ensure the server specification is registered on mgr before recording challenges or starting flows.
	if !mgr.HasServer(name) {
		mgr.RegisterServer(name, spec)
	}
	client := newClientFromSpec(name, nil, spec, opts)
	client.baseHeaders = cloneStringMap(headers)
	client.httpClient = hc
	// Attempt initial unauthenticated discovery; degrade cleanly to pending on 401 Unauthorized.
	if err := client.probeInitialOAuthStartup(ctx, mgr); err != nil {
		_ = client.Close()
		return nil, err
	}
	client.oauth = mgr
	return client, nil
}

// probeInitialOAuthStartup attempts an unauthenticated connect/tools-list and records any 401 WWW-Authenticate challenge.
func (c *Client) probeInitialOAuthStartup(ctx context.Context, mgr *OAuthManager) error {
	tr, err := openTransport(ctx, c.spec, c.baseHeaders, c.httpClient)
	// Keep OAuth SSE servers in pending state rather than crashing startup when GET /sse returns 401.
	if err != nil {
		if IsUnauthorizedError(err) {
			mgr.RecordChallenge(c.name, ExtractWWWAuthenticate(err))
			c.markOAuthPending()
			return nil
		}
		return err
	}
	c.transport = tr
	// Run unauthenticated bootstrap while c.oauth is still nil so public tool listing succeeds if allowed by the server.
	if err := c.bootstrap(ctx, c.spec.AllowTools, c.spec.DenyTools); err != nil {
		if IsUnauthorizedError(err) {
			mgr.RecordChallenge(c.name, ExtractWWWAuthenticate(err))
			c.markOAuthPending()
			// Close unauthenticated SSE stream so authenticated per-user streams dial cleanly later.
			if c.spec.Transport == TransportSSE {
				_ = tr.Close()
				c.transport = nil
			}
			return nil
		}
		return err
	}
	// Release unauthenticated SSE startup probe stream so per-user calls always use user-authenticated SSE sessions.
	if c.spec.Transport == TransportSSE {
		_ = tr.Close()
		c.transport = nil
	}
	return nil
}

// markOAuthPending flags the client as awaiting its first authenticated user to complete tools/list discovery.
func (c *Client) markOAuthPending() {
	c.mu.Lock()
	c.oauthPending = true
	c.mu.Unlock()
}

// IsOAuthEnabled reports whether this Client requires per-user OAuth 2.1 tokens on outbound MCP calls.
func (c *Client) IsOAuthEnabled() bool {
	return c != nil && c.oauth != nil
}

// IsOAuthPending reports whether initial tool discovery was deferred awaiting user OAuth authorization.
func (c *Client) IsOAuthPending() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	pending := c.oauthPending
	c.mu.RUnlock()
	return pending
}

// DiscoverToolsForUser runs authenticated initialize and tools/list using userID's OAuth token and populates the tool catalog.
func (c *Client) DiscoverToolsForUser(ctx context.Context, userID string) error {
	// Skip cleanly for non-OAuth or nil clients.
	if c == nil || c.oauth == nil {
		return nil
	}
	userCtx := WithOAuthUser(ctx, userID)
	// Initialize userID's MCP session first so strict stateful servers accept subsequent tools/list calls.
	if err := c.ensureUserInitialized(userCtx, userID); err != nil {
		return err
	}
	discovered, err := c.listAllTools(userCtx)
	if err != nil {
		return fmt.Errorf("mcp %q tools/list: %w", c.name, err)
	}
	// Enforce allowTools and approval.Tools validation identically to eager startup discovery.
	if err := validateConfiguredToolNames(discovered, c.spec.AllowTools, c.Approval, c.prefix); err != nil {
		return fmt.Errorf("mcp %q policy validation: %w", c.name, err)
	}
	tools, remoteNames, annotations := filterTools(discovered, c.spec.AllowTools, c.spec.DenyTools, c.prefix)
	c.setDiscoveredTools(tools, remoteNames, annotations)
	return nil
}

// CloseUserSession tears down cached MCP session IDs and SSE streams belonging to userID on disconnect or auth rotation.
func (c *Client) CloseUserSession(userID string) {
	uid := strings.TrimSpace(userID)
	// Skip blank user identifiers or nil clients defensively.
	if c == nil || uid == "" {
		return
	}
	// Clear per-user Mcp-Session-Id on shared streamable HTTP transports.
	if st, ok := c.transport.(*streamableHTTPTransport); ok && st != nil {
		st.clearUserSession(uid)
	}
	c.mu.Lock()
	delete(c.userInitialized, uid)
	tr := c.userTransports[uid]
	delete(c.userTransports, uid)
	c.mu.Unlock()
	// Close any open per-user SSE stream outside the lock.
	if tr != nil {
		_ = tr.Close()
	}
}

// closeAllUserTransports closes and clears all cached per-user SSE transports during Client.Close.
func (c *Client) closeAllUserTransports() error {
	c.mu.Lock()
	transports := c.userTransports
	c.userTransports = make(map[string]rpcTransport)
	c.userInitialized = make(map[string]bool)
	c.mu.Unlock()
	var firstErr error
	for _, tr := range transports {
		if tr == nil {
			continue
		}
		if err := tr.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// callOAuthRPC attaches userID's fresh Bearer token, initializes their MCP session if needed, and retries once on 401 refresh.
func (c *Client) callOAuthRPC(ctx context.Context, method string, params any) (json.RawMessage, error) {
	userID := resolveOAuthUserID(ctx)
	// Fail closed with authorization-required when no authenticated user identity is bound to ctx.
	if userID == "" {
		return nil, newOAuthRequiredError(c.name, "unauthenticated_user")
	}
	// Initialize userID's MCP session automatically before their first non-initialize RPC call.
	if method != "initialize" {
		if err := c.ensureUserInitialized(ctx, userID); err != nil {
			return nil, err
		}
	}
	return c.callOAuthRPCWithRetry(ctx, userID, method, params)
}

// callOAuthRPCWithRetry executes one OAuth-authenticated RPC and refreshes once if the server responds with HTTP 401.
func (c *Client) callOAuthRPCWithRetry(ctx context.Context, userID, method string, params any) (json.RawMessage, error) {
	token, err := c.oauth.GetValidToken(ctx, userID, c.name)
	if err != nil {
		return nil, err
	}
	raw, err := c.executeUserRPC(ctx, userID, token, method, params)
	// Return immediately on success or any non-401 error (RPC error, timeout, 5xx).
	if err == nil || !IsUnauthorizedError(err) {
		return raw, err
	}
	// Record updated WWW-Authenticate hints and reset stale per-user MCP session before refreshing.
	c.oauth.RecordChallenge(c.name, ExtractWWWAuthenticate(err))
	c.CloseUserSession(userID)
	freshToken, refreshErr := c.oauth.ForceRefresh(ctx, userID, c.name, token)
	// Surface actionable OAuthRequiredError when refresh is unavailable or rejected.
	if refreshErr != nil {
		return nil, refreshErr
	}
	return c.retryAfterRefresh(ctx, userID, freshToken, method, params)
}

// retryAfterRefresh re-initializes the user session when needed and retries the failed RPC once with freshToken.
func (c *Client) retryAfterRefresh(ctx context.Context, userID, freshToken, method string, params any) (json.RawMessage, error) {
	// Re-run MCP initialize before retrying a non-initialize RPC on a reset session.
	if method != "initialize" {
		if err := c.initializeUserWithToken(ctx, userID, freshToken); err != nil {
			if IsUnauthorizedError(err) {
				return nil, newOAuthRequiredError(c.name, "unauthorized")
			}
			return nil, err
		}
	}
	raw, err := c.executeUserRPC(ctx, userID, freshToken, method, params)
	// Convert persistent post-refresh 401 responses into a clean authorization-required error.
	if IsUnauthorizedError(err) {
		return nil, newOAuthRequiredError(c.name, "unauthorized")
	}
	return raw, err
}

// ensureUserInitialized runs MCP initialize + notifications/initialized once per userID on an OAuth MCP client.
func (c *Client) ensureUserInitialized(ctx context.Context, userID string) error {
	// Drop any closed per-user SSE stream first so reconnect re-runs MCP initialize cleanly.
	c.evictClosedUserSSE(userID)
	c.mu.RLock()
	done := c.userInitialized[userID]
	c.mu.RUnlock()
	// Fast path: skip handshake once this user's session has already initialized.
	if done {
		return nil
	}
	token, err := c.oauth.GetValidToken(ctx, userID, c.name)
	if err != nil {
		return err
	}
	err = c.initializeUserWithToken(ctx, userID, token)
	// Retry initialize once after ForceRefresh if the cached token was revoked server-side.
	if IsUnauthorizedError(err) {
		c.oauth.RecordChallenge(c.name, ExtractWWWAuthenticate(err))
		c.CloseUserSession(userID)
		freshToken, refreshErr := c.oauth.ForceRefresh(ctx, userID, c.name, token)
		if refreshErr != nil {
			return refreshErr
		}
		err = c.initializeUserWithToken(ctx, userID, freshToken)
		if IsUnauthorizedError(err) {
			return newOAuthRequiredError(c.name, "unauthorized")
		}
	}
	return err
}

// initializeUserWithToken sends initialize and best-effort notifications/initialized for userID using token.
func (c *Client) initializeUserWithToken(ctx context.Context, userID, token string) error {
	initParams := map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "harnest",
			"version": "1.0.0",
		},
	}
	if _, err := c.executeUserRPC(ctx, userID, token, "initialize", initParams); err != nil {
		return err
	}
	// Send best-effort notifications/initialized per MCP lifecycle spec.
	if tr, err := c.transportForUser(ctx, userID, token); err == nil && tr != nil {
		authCtx := withUserBearerContext(ctx, userID, token)
		_ = tr.Notify(authCtx, "notifications/initialized", map[string]any{})
	}
	c.mu.Lock()
	c.userInitialized[userID] = true
	c.mu.Unlock()
	return nil
}

// executeUserRPC attaches userID's Bearer header via WithRequestHeaders and invokes the resolved transport.
func (c *Client) executeUserRPC(ctx context.Context, userID, token, method string, params any) (json.RawMessage, error) {
	tr, err := c.transportForUser(ctx, userID, token)
	if err != nil {
		return nil, err
	}
	authCtx := withUserBearerContext(ctx, userID, token)
	return c.callTransportRPC(authCtx, tr, method, params)
}

// transportForUser returns the shared streamable HTTP transport or a per-user authenticated SSE transport.
func (c *Client) transportForUser(ctx context.Context, userID, token string) (rpcTransport, error) {
	// Streamable HTTP isolates per-user sessions via WithOAuthUser and per-call Authorization headers.
	if c.spec.Transport != TransportSSE {
		return c.transport, nil
	}
	// Evict any upstream-closed SSE stream before reusing a cached per-user transport handle.
	c.evictClosedUserSSE(userID)
	c.mu.RLock()
	existing := c.userTransports[userID]
	c.mu.RUnlock()
	if existing != nil {
		return existing, nil
	}
	authCtx := withUserBearerContext(ctx, userID, token)
	tr, err := dialSSETransport(authCtx, *c.spec.URL, c.baseHeaders, c.httpClient, durationSeconds(c.spec.SSEReadTimeoutSeconds))
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	// Avoid leaking a duplicate SSE stream if two concurrent requests raced to dial for the same user.
	if prior := c.userTransports[userID]; prior != nil {
		c.mu.Unlock()
		_ = tr.Close()
		return prior, nil
	}
	c.userTransports[userID] = tr
	c.mu.Unlock()
	return tr, nil
}

// evictClosedUserSSE removes a terminated per-user SSE stream and resets its initialize flag so the next RPC redials.
func (c *Client) evictClosedUserSSE(userID string) {
	// Only SSE transports maintain persistent per-user HTTP streams.
	if c.spec.Transport != TransportSSE {
		return
	}
	c.mu.RLock()
	existing := c.userTransports[userID]
	c.mu.RUnlock()
	// Tear down and clear the stale session when the server closed the underlying SSE stream.
	if sse, ok := existing.(*sseTransport); ok && sse.isClosed() {
		c.CloseUserSession(userID)
	}
}

// withUserBearerContext binds both the OAuth user identity and Authorization: Bearer header onto ctx.
func withUserBearerContext(ctx context.Context, userID, token string) context.Context {
	ctx = WithOAuthUser(ctx, userID)
	return WithRequestHeaders(ctx, map[string]string{"Authorization": "Bearer " + token})
}

// resolveOAuthUserID reads the explicit OAuth user from ctx or falls back to contract.RunUserFromContext.
func resolveOAuthUserID(ctx context.Context) string {
	// Prefer explicit WithOAuthUser bindings used during callback discovery and direct client calls.
	if uid := oauthUserFromContext(ctx); uid != "" {
		return uid
	}
	return strings.TrimSpace(contract.RunUserFromContext(ctx))
}
