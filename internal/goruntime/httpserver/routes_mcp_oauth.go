// Package httpserver exposes user-scoped MCP OAuth 2.1 status, PKCE start, callback, and disconnect routes.
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/security"
)

// MCPOAuthErrorKind maps domain MCP OAuth errors to HTTP status codes without coupling httpserver to mcp.
type MCPOAuthErrorKind int

const (
	// MCPOAuthErrUpstream indicates an upstream discovery, registration, or token exchange failure (HTTP 502).
	MCPOAuthErrUpstream MCPOAuthErrorKind = iota
	// MCPOAuthErrNotFound indicates the target MCP server is unknown or does not use OAuth (HTTP 404).
	MCPOAuthErrNotFound
	// MCPOAuthErrValidation indicates invalid callback state, redirect URI, or request fields (HTTP 400).
	MCPOAuthErrValidation
)

// MCPOAuthError carries a caller-safe, token-free OAuth failure across the goruntime/httpserver boundary.
type MCPOAuthError struct {
	Kind    MCPOAuthErrorKind
	Message string
}

// Error returns the sanitized OAuth error message.
func (e *MCPOAuthError) Error() string {
	// Guard against nil pointers or blank messages defensively.
	if e == nil || strings.TrimSpace(e.Message) == "" {
		return "MCP OAuth error"
	}
	return e.Message
}

// MCPOAuthStatus summarizes one user's token-free OAuth connection state for an MCP server.
type MCPOAuthStatus struct {
	Server    string     `json:"server"`
	Connected bool       `json:"connected"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	Scopes    []string   `json:"scopes,omitempty"`
	StartPath string     `json:"startPath"`
}

// MCPOAuthStartRequest carries parameters to begin an authenticated user's PKCE flow for one MCP server.
type MCPOAuthStartRequest struct {
	UserID             string
	ServerID           string
	DefaultRedirectURI string
	ReturnURL          string
	Scopes             []string
}

// MCPOAuthStartResult carries the authorization redirect URL, state, and expiry returned by /oauth/start.
type MCPOAuthStartResult struct {
	Server           string    `json:"server"`
	AuthorizationURL string    `json:"authorizationUrl"`
	State            string    `json:"state"`
	ExpiresAt        time.Time `json:"expiresAt"`
}

// MCPOAuthCallbackRequest carries query parameters received on GET /mcp/{server}/oauth/callback.
type MCPOAuthCallbackRequest struct {
	ServerID            string
	Code                string
	State               string
	ExpectedRedirectURI string
}

// MCPOAuthCallbackResult carries the token-free connection outcome and validated return URL after code exchange.
type MCPOAuthCallbackResult struct {
	Server    string     `json:"server"`
	Connected bool       `json:"connected"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	Scopes    []string   `json:"scopes,omitempty"`
	ReturnURL string     `json:"-"`
}

// MCPOAuthService decouples HTTP MCP OAuth route handlers from concrete internal/goruntime/mcp implementations.
type MCPOAuthService interface {
	HasServers() bool
	Status(ctx context.Context, userID, serverID string) ([]MCPOAuthStatus, error)
	StartFlow(ctx context.Context, req MCPOAuthStartRequest) (MCPOAuthStartResult, error)
	CompleteFlow(ctx context.Context, req MCPOAuthCallbackRequest) (MCPOAuthCallbackResult, error)
	AbortFlow(serverID, state string)
	Disconnect(ctx context.Context, userID, serverID string) error
}

// mcpOAuthEnabled reports whether at least one OAuth-enabled MCP server is wired onto this HTTP server.
func (s *Server) mcpOAuthEnabled() bool {
	return s.mcpOAuth != nil && s.mcpOAuth.HasServers()
}

// mountMCPOAuthRoutes registers user-scoped MCP OAuth 2.1 status, start, callback, and disconnect endpoints.
func (s *Server) mountMCPOAuthRoutes() {
	s.mux.HandleFunc("GET /mcp/oauth/status", s.handleMCPOAuthStatusAll)
	s.mux.HandleFunc("GET /mcp/{server}/oauth/status", s.handleMCPOAuthStatusOne)
	s.mux.HandleFunc("POST /mcp/{server}/oauth/start", s.handleMCPOAuthStart)
	s.mux.HandleFunc("GET /mcp/{server}/oauth/callback", s.handleMCPOAuthCallback)
	s.mux.HandleFunc("DELETE /mcp/{server}/oauth", s.handleMCPOAuthDisconnect)
	s.mux.HandleFunc("POST /mcp/{server}/oauth/disconnect", s.handleMCPOAuthDisconnect)
}

// handleMCPOAuthStatusAll serves GET /mcp/oauth/status for the authenticated caller across all OAuth MCP servers.
func (s *Server) handleMCPOAuthStatusAll(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.authenticateMCPOAuthUser(w, r)
	if !ok {
		return
	}
	serverFilter := strings.TrimSpace(r.URL.Query().Get("server"))
	statuses, err := s.mcpOAuth.Status(r.Context(), userID, serverFilter)
	if err != nil {
		writeMCPOAuthError(w, err)
		return
	}
	setOAuthNoStoreHeaders(w)
	writeJSON(w, http.StatusOK, map[string]any{"servers": statuses})
}

// handleMCPOAuthStatusOne serves GET /mcp/{server}/oauth/status for one named OAuth-enabled MCP server.
func (s *Server) handleMCPOAuthStatusOne(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.authenticateMCPOAuthUser(w, r)
	if !ok {
		return
	}
	serverID := strings.TrimSpace(r.PathValue("server"))
	statuses, err := s.mcpOAuth.Status(r.Context(), userID, serverID)
	if err != nil {
		writeMCPOAuthError(w, err)
		return
	}
	// Guard against unexpected empty slices when Status succeeded for a single server lookup.
	if len(statuses) == 0 {
		writeErrorJSON(w, http.StatusNotFound, fmt.Sprintf("OAuth is not enabled for MCP server %q", serverID))
		return
	}
	setOAuthNoStoreHeaders(w)
	writeJSON(w, http.StatusOK, statuses[0])
}

// handleMCPOAuthStart serves POST /mcp/{server}/oauth/start to initiate a PKCE S256 flow for the authenticated user.
func (s *Server) handleMCPOAuthStart(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.authenticateMCPOAuthUser(w, r)
	if !ok {
		return
	}
	serverID := strings.TrimSpace(r.PathValue("server"))
	returnURL, scopes, ok := s.parseMCPOAuthStartBody(w, r)
	if !ok {
		return
	}
	res, err := s.mcpOAuth.StartFlow(r.Context(), MCPOAuthStartRequest{
		UserID:             userID,
		ServerID:           serverID,
		DefaultRedirectURI: mcpOAuthCallbackURL(r, serverID),
		ReturnURL:          returnURL,
		Scopes:             scopes,
	})
	if err != nil {
		writeMCPOAuthError(w, err)
		return
	}
	setOAuthNoStoreHeaders(w)
	writeJSON(w, http.StatusOK, res)
}

// handleMCPOAuthCallback serves GET /mcp/{server}/oauth/callback after browser consent at the authorization server.
func (s *Server) handleMCPOAuthCallback(w http.ResponseWriter, r *http.Request) {
	serverID := strings.TrimSpace(r.PathValue("server"))
	query := r.URL.Query()
	setOAuthNoStoreHeaders(w)
	// Handle authorization server error redirects (e.g. access_denied) and clean up any bound pending state.
	if oauthErr := strings.TrimSpace(query.Get("error")); oauthErr != "" {
		s.mcpOAuth.AbortFlow(serverID, query.Get("state"))
		detail := formatCallbackProviderError(oauthErr, query.Get("error_description"))
		writeMCPOAuthCallbackFailure(w, r, http.StatusBadRequest, serverID, detail)
		return
	}
	res, err := s.mcpOAuth.CompleteFlow(r.Context(), MCPOAuthCallbackRequest{
		ServerID:            serverID,
		Code:                query.Get("code"),
		State:               query.Get("state"),
		ExpectedRedirectURI: mcpOAuthCallbackURL(r, serverID),
	})
	if err != nil {
		writeMCPOAuthCallbackFailure(w, r, mcpOAuthErrorStatus(err), serverID, err.Error())
		return
	}
	writeMCPOAuthCallbackSuccess(w, r, res)
}

// handleMCPOAuthDisconnect serves DELETE /mcp/{server}/oauth and POST /mcp/{server}/oauth/disconnect.
func (s *Server) handleMCPOAuthDisconnect(w http.ResponseWriter, r *http.Request) {
	userID, ok := s.authenticateMCPOAuthUser(w, r)
	if !ok {
		return
	}
	serverID := strings.TrimSpace(r.PathValue("server"))
	if err := s.mcpOAuth.Disconnect(r.Context(), userID, serverID); err != nil {
		writeMCPOAuthError(w, err)
		return
	}
	setOAuthNoStoreHeaders(w)
	writeJSON(w, http.StatusOK, map[string]any{
		"server":    serverID,
		"connected": false,
	})
}

// authenticateMCPOAuthUser enforces request authentication and requires a non-empty user ID for token isolation.
func (s *Server) authenticateMCPOAuthUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	principal, ok := s.authenticate(w, r)
	if !ok {
		return "", false
	}
	uid := strings.TrimSpace(principal.UserID)
	// Fall back to the canonical neutral ID only when the server has no authenticator configured.
	if uid == "" && s.auth == nil {
		return security.AnonymousUserID, true
	}
	// Reject authenticated sessions with empty user IDs so OAuth tokens can never be stored under a blank key.
	if uid == "" {
		writeErrorJSON(w, http.StatusUnauthorized, "Unauthorized")
		return "", false
	}
	return uid, true
}

// parseMCPOAuthStartBody parses an optional JSON body carrying returnUrl and scopes on POST /mcp/{server}/oauth/start.
func (s *Server) parseMCPOAuthStartBody(w http.ResponseWriter, r *http.Request) (string, []string, bool) {
	// Permit empty POST bodies without requiring a Content-Type header for ergonomic start triggers.
	if r.Body == nil || (r.ContentLength == 0 && strings.TrimSpace(r.Header.Get("Content-Type")) == "") {
		return "", nil, true
	}
	payload, ok := s.readJSONObject(w, r)
	if !ok {
		return "", nil, false
	}
	// Reject unknown fields strictly so typos in returnUrl or scopes fail fast.
	if !hasOnlyKeys(payload, "returnUrl", "scopes") {
		writeErrorJSON(w, http.StatusBadRequest, "Invalid MCP OAuth start request")
		return "", nil, false
	}
	returnURL, ok := parseValidatedReturnURL(w, r, payload["returnUrl"])
	if !ok {
		return "", nil, false
	}
	scopes, ok := parseOptionalOAuthScopes(w, payload["scopes"])
	return returnURL, scopes, ok
}

// parseValidatedReturnURL ensures an optional returnUrl is either a safe relative path or same-origin URL.
func parseValidatedReturnURL(w http.ResponseWriter, r *http.Request, raw any) (string, bool) {
	// Allow omitted or null returnUrl values.
	if raw == nil {
		return "", true
	}
	str, ok := raw.(string)
	// Reject non-string returnUrl fields with HTTP 400.
	if !ok {
		writeErrorJSON(w, http.StatusBadRequest, "returnUrl must be a string")
		return "", false
	}
	trimmed := strings.TrimSpace(str)
	if trimmed == "" {
		return "", true
	}
	// Block open redirects to arbitrary external origins, protocol-relative URLs, and javascript: URIs.
	if !isSafeOAuthReturnURL(r, trimmed) {
		writeErrorJSON(w, http.StatusBadRequest, "returnUrl must be a safe relative path or match the server origin")
		return "", false
	}
	return trimmed, true
}

// isSafeOAuthReturnURL allows relative paths (excluding // and backslashes) or exact same-origin HTTP(S) URLs.
func isSafeOAuthReturnURL(r *http.Request, candidate string) bool {
	// Reject backslashes or control characters that browsers normalize differently across origins.
	if strings.ContainsAny(candidate, "\\\r\n") {
		return false
	}
	// Accept clean relative paths rooted at '/' while rejecting protocol-relative '//host' targets.
	if strings.HasPrefix(candidate, "/") {
		return !strings.HasPrefix(candidate, "//")
	}
	parsed, err := url.Parse(candidate)
	// Require absolute HTTP(S) URLs to match the current request's exact scheme and host.
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Scheme, oauthRequestScheme(r)) && strings.EqualFold(parsed.Host, oauthRequestHost(r))
}

// parseOptionalOAuthScopes validates an optional string-array scopes field on POST /mcp/{server}/oauth/start.
func parseOptionalOAuthScopes(w http.ResponseWriter, raw any) ([]string, bool) {
	// Permit omitted or null scopes so declarative YAML/discovery defaults apply.
	if raw == nil {
		return nil, true
	}
	items, ok := raw.([]any)
	// Reject non-array scopes payloads with HTTP 400.
	if !ok {
		writeErrorJSON(w, http.StatusBadRequest, "scopes must be an array of strings")
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, isStr := item.(string)
		// Reject non-string or blank scope items before constructing authorization URLs.
		if !isStr || strings.TrimSpace(s) == "" {
			writeErrorJSON(w, http.StatusBadRequest, "scopes must contain non-empty strings")
			return nil, false
		}
		out = append(out, strings.TrimSpace(s))
	}
	return out, true
}

// writeMCPOAuthCallbackSuccess renders JSON, redirects to a validated returnUrl, or writes an HTML completion page.
func writeMCPOAuthCallbackSuccess(w http.ResponseWriter, r *http.Request, res MCPOAuthCallbackResult) {
	// Honor explicit Accept: application/json callers (API tests, headless clients) over HTML/redirect.
	if wantsJSONResponse(r) {
		writeJSON(w, http.StatusOK, res)
		return
	}
	// Redirect browser callers back to the validated returnUrl captured during /oauth/start.
	if res.ReturnURL != "" {
		http.Redirect(w, r, res.ReturnURL, http.StatusSeeOther)
		return
	}
	writeMCPOAuthHTML(w, http.StatusOK, res.Server, "Connected successfully. You can close this window and return to your application.", true)
}

// writeMCPOAuthCallbackFailure renders a JSON error or clean escaped HTML card when callback exchange fails.
func writeMCPOAuthCallbackFailure(w http.ResponseWriter, r *http.Request, status int, serverID, detail string) {
	// Emit JSON error envelope for API clients preferring application/json.
	if wantsJSONResponse(r) {
		writeJSON(w, status, map[string]any{
			"detail": detail,
			"server": serverID,
		})
		return
	}
	writeMCPOAuthHTML(w, status, serverID, detail, false)
}

// writeMCPOAuthHTML writes a minimal, HTML-escaped completion or error page for browser OAuth callbacks.
func writeMCPOAuthHTML(w http.ResponseWriter, status int, serverID, message string, ok bool) {
	title := fmt.Sprintf("Authorization failed for %s", serverID)
	accent := "#dc2626"
	// Switch to positive green styling when the authorization handshake completed.
	if ok {
		title = fmt.Sprintf("Connected to %s", serverID)
		accent = "#16a34a"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, fmt.Sprintf(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s</title></head>
<body style="margin:0;min-height:100vh;display:grid;place-items:center;background:#0f1115;color:#e6e8ec;font-family:system-ui,sans-serif">
<main style="width:min(28rem,calc(100vw - 2rem));border:1px solid #2a2e38;border-left:4px solid %s;border-radius:.9rem;background:#171a21;padding:1.5rem">
<h1 style="margin:0 0 .5rem;font-size:1.05rem;color:#fff">%s</h1>
<p style="margin:0;font-size:.9rem;color:#c6cad3">%s</p>
</main></body></html>`,
		html.EscapeString(title),
		accent,
		html.EscapeString(title),
		html.EscapeString(message),
	))
}

// wantsJSONResponse reports whether r's Accept header requests application/json ahead of text/html.
func wantsJSONResponse(r *http.Request) bool {
	accept := strings.ToLower(strings.TrimSpace(r.Header.Get("Accept")))
	jsonIdx := strings.Index(accept, "application/json")
	// Default to HTML/redirect when application/json is absent.
	if jsonIdx < 0 {
		return false
	}
	htmlIdx := strings.Index(accept, "text/html")
	return htmlIdx < 0 || jsonIdx < htmlIdx
}

// formatCallbackProviderError constructs a safe error string from OAuth error and optional error_description query params.
func formatCallbackProviderError(code, description string) string {
	// Include the provider's error_description when present for clearer user diagnostics.
	if desc := strings.TrimSpace(description); desc != "" {
		return fmt.Sprintf("OAuth authorization failed (%s): %s", code, desc)
	}
	return fmt.Sprintf("OAuth authorization failed: %s", code)
}

// writeMCPOAuthError maps MCPOAuthError kinds to 404, 400, or 502 JSON error responses with no-store headers.
func writeMCPOAuthError(w http.ResponseWriter, err error) {
	setOAuthNoStoreHeaders(w)
	writeErrorJSON(w, mcpOAuthErrorStatus(err), err.Error())
}

// mcpOAuthErrorStatus returns the canonical HTTP status code for err.
func mcpOAuthErrorStatus(err error) int {
	var oauthErr *MCPOAuthError
	// Honor structured MCPOAuthError classification when supplied by the OAuth service adapter.
	if errors.As(err, &oauthErr) && oauthErr != nil {
		switch oauthErr.Kind {
		case MCPOAuthErrNotFound:
			return http.StatusNotFound
		case MCPOAuthErrValidation:
			return http.StatusBadRequest
		default:
			return http.StatusBadGateway
		}
	}
	return http.StatusBadGateway
}

// mcpOAuthCallbackURL derives the default callback redirect URI for serverID from the incoming request origin.
func mcpOAuthCallbackURL(r *http.Request, serverID string) string {
	return fmt.Sprintf("%s://%s/mcp/%s/oauth/callback", oauthRequestScheme(r), oauthRequestHost(r), url.PathEscape(serverID))
}

// oauthRequestScheme derives http or https from the request URL or TLS state.
func oauthRequestScheme(r *http.Request) string {
	// Respect explicit URL scheme when set (for example on synthetic httptest requests).
	if r.URL != nil && r.URL.Scheme != "" {
		return strings.ToLower(r.URL.Scheme)
	}
	// Detect TLS listeners when net/http left r.URL.Scheme blank.
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// oauthRequestHost returns the served host[:port] authority from r.Host or r.URL.Host.
func oauthRequestHost(r *http.Request) string {
	// Prefer the HTTP Host header populated by net/http servers.
	if r.Host != "" {
		return r.Host
	}
	if r.URL != nil {
		return r.URL.Host
	}
	return ""
}

// setOAuthNoStoreHeaders prevents caching and MIME sniffing of OAuth status, start, and callback replies.
func setOAuthNoStoreHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}
