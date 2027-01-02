// HTTP route handlers, local-origin guards, request validation, and wire-compatible error formatting.
package connectors

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

// addRequest models the JSON body for POST /_harnest/connectors/add.
type addRequest struct {
	Name           string   `json:"name"`
	Version        string   `json:"version"`
	TokenName      *string  `json:"tokenName"`
	TokenNameSnake *string  `json:"token_name"`
	AllowTools     []string `json:"allowTools"`
}

// effectiveTokenName resolves tokenName / token_name with the v0.5.1 "studio" default.
func (r addRequest) effectiveTokenName() string {
	return resolveOptionalTokenName(r.TokenName, r.TokenNameSnake)
}

// validate enforces v0.5.1 field length bounds and non-empty AllowTools entries on addRequest.
func (r addRequest) validate() error {
	// Server names must be 1..63 characters in v0.5.1 _AddRequest.
	if err := validateRuneBounds("name", r.Name, 1, 63); err != nil {
		return err
	}
	// Version identifiers must be 1..64 characters in v0.5.1 _AddRequest.
	if err := validateRuneBounds("version", r.Version, 1, 64); err != nil {
		return err
	}
	// Explicit token labels must also satisfy 1..64 characters.
	if err := validateRuneBounds("tokenName", r.effectiveTokenName(), 1, 64); err != nil {
		return err
	}
	for _, tool := range r.AllowTools {
		// Reject blank tool filter names so the persisted MCPServerSpec always passes IR validation.
		if strings.TrimSpace(tool) == "" {
			return fmt.Errorf("allowTools cannot contain empty entries")
		}
	}
	return nil
}

// createServiceRef models one workspace service selection inside POST /_harnest/connectors/create.
type createServiceRef struct {
	Slug           string   `json:"slug"`
	Version        string   `json:"version"`
	SelectAll      *bool    `json:"selectAll"`
	SelectAllSnake *bool    `json:"select_all"`
	Operations     []string `json:"operations"`
}

// isSelectAll resolves selectAll / select_all, defaulting to true when omitted as in v0.5.1.
func (r createServiceRef) isSelectAll() bool {
	// Prefer camelCase selectAll when explicitly provided by the Studio UI.
	if r.SelectAll != nil {
		return *r.SelectAll
	}
	// Honor snake_case select_all for populate_by_name compatibility.
	if r.SelectAllSnake != nil {
		return *r.SelectAllSnake
	}
	return true
}

// validate enforces v0.5.1 slug and version bounds on one createServiceRef.
func (r createServiceRef) validate() error {
	// Service slugs must be 1..128 characters in v0.5.1 _CreateServiceRef.
	if err := validateRuneBounds("slug", r.Slug, 1, 128); err != nil {
		return err
	}
	return validateRuneBounds("version", r.Version, 1, 64)
}

// createRequest models the JSON body for POST /_harnest/connectors/create.
type createRequest struct {
	Name           string             `json:"name"`
	Description    string             `json:"description"`
	Services       []createServiceRef `json:"services"`
	TokenName      *string            `json:"tokenName"`
	TokenNameSnake *string            `json:"token_name"`
}

// effectiveTokenName resolves tokenName / token_name with the v0.5.1 "studio" default.
func (r createRequest) effectiveTokenName() string {
	return resolveOptionalTokenName(r.TokenName, r.TokenNameSnake)
}

// validate enforces v0.5.1 field bounds and non-empty service selections on createRequest.
func (r createRequest) validate() error {
	// Server names must be 1..63 characters in v0.5.1 _CreateRequest.
	if err := validateRuneBounds("name", r.Name, 1, 63); err != nil {
		return err
	}
	// Descriptions are optional (0..512 characters) and fall back to name at deploy time.
	if err := validateRuneBounds("description", r.Description, 0, 512); err != nil {
		return err
	}
	// Deploying an MCP server requires at least one bound workspace service.
	if len(r.Services) == 0 {
		return fmt.Errorf("services must contain at least 1 item")
	}
	// Validate each selected workspace service entry individually.
	if err := validateServiceRefs(r.Services); err != nil {
		return err
	}
	return validateRuneBounds("tokenName", r.effectiveTokenName(), 1, 64)
}

// validateServiceRefs checks every service reference in a createRequest.
func validateServiceRefs(services []createServiceRef) error {
	for _, svc := range services {
		// Fail fast on the first invalid service slug or version.
		if err := svc.validate(); err != nil {
			return err
		}
	}
	return nil
}

// tokenRequest models the JSON body for POST /_harnest/connectors/token.
type tokenRequest struct {
	Name           string  `json:"name"`
	TokenName      *string `json:"tokenName"`
	TokenNameSnake *string `json:"token_name"`
}

// effectiveTokenName resolves tokenName / token_name with the v0.5.1 "studio" default.
func (r tokenRequest) effectiveTokenName() string {
	return resolveOptionalTokenName(r.TokenName, r.TokenNameSnake)
}

// validate enforces v0.5.1 field bounds on tokenRequest.
func (r tokenRequest) validate() error {
	// Server names must be 1..63 characters in v0.5.1 _TokenRequest.
	if err := validateRuneBounds("name", r.Name, 1, 63); err != nil {
		return err
	}
	return validateRuneBounds("tokenName", r.effectiveTokenName(), 1, 64)
}

// resolveOptionalTokenName picks camelCase, then snake_case, and defaults to "studio" when omitted.
func resolveOptionalTokenName(camel, snake *string) string {
	// Preserve an explicitly supplied camelCase value (including "" so min_length validation catches it).
	if camel != nil {
		return *camel
	}
	// Fall back to snake_case when provided by non-browser callers.
	if snake != nil {
		return *snake
	}
	return "studio"
}

// validateRuneBounds verifies value has rune count within [minLen, maxLen].
func validateRuneBounds(field, value string, minLen, maxLen int) error {
	count := utf8.RuneCountInString(value)
	// Enforce minimum length (e.g. non-empty required identifiers).
	if count < minLen {
		return fmt.Errorf("%s must be at least %d characters", field, minLen)
	}
	// Enforce maximum length to match v0.5.1 Pydantic Field bounds.
	if count > maxLen {
		return fmt.Errorf("%s must be at most %d characters", field, maxLen)
	}
	return nil
}

// handleStatus serves GET /_harnest/connectors with availability and session connection flags.
func (s *service) handleStatus(w http.ResponseWriter, r *http.Request) {
	// Block remote callers, DNS rebinding, and cross-origin browser reads.
	if !requireLocal(w, r, false) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": s.available(),
		"connected": s.available() && s.connected(readSessionCookie(r)),
	})
}

// handleOAuthStart serves POST /_harnest/connectors/oauth/start and sets the HttpOnly session cookie.
func (s *service) handleOAuthStart(w http.ResponseWriter, r *http.Request) {
	// Require local caller access and a configured Engine URL before starting login.
	if !s.requireConfigured(w, r) {
		return
	}
	sid, err := tokenURLSafe(24)
	// Fail closed if random session cookie generation fails.
	if err != nil {
		s.writeTranslatedError(w, err)
		return
	}
	consentURL, err := s.authorizeURL(r.Context(), s.redirectURI(r), sid)
	// Translate dynamic client registration or flow-cap errors into HTTP 502/400.
	if err != nil {
		s.writeTranslatedError(w, err)
		return
	}
	setSessionCookie(w, sid)
	writeJSON(w, http.StatusOK, map[string]any{"url": consentURL})
}

// handleOAuthCallback serves GET /_harnest/connectors/oauth/callback after user consent on the Engine.
func (s *service) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	// Top-level consent redirect is cross-site by design, so allow cross-site while still requiring loopback.
	if !requireLocal(w, r, true) {
		return
	}
	// Render a styled failure card rather than raw JSON when connectors are unconfigured.
	if !s.available() {
		writeHTML(w, http.StatusOK, oauthPage("Fused connectors are not configured", false))
		return
	}
	code, state, ok := readCallbackParams(w, r)
	// Stop when the callback reported an upstream error or omitted code/state parameters.
	if !ok {
		return
	}
	sid, err := resolveOrCreateSessionID(r)
	// Render an HTML failure card if session identifier minting fails.
	if err != nil {
		writeHTML(w, http.StatusOK, oauthPage(err.Error(), false))
		return
	}
	// Exchange the authorization code and bind tokens to sid; show HTML card on forged/expired state.
	if err := s.completeAuthorization(r.Context(), code, state, s.redirectURI(r), sid); err != nil {
		writeHTML(w, http.StatusOK, oauthPage(err.Error(), false))
		return
	}
	setSessionCookie(w, sid)
	setNoStoreHeaders(w)
	http.Redirect(w, r, mcpViewURL, http.StatusSeeOther)
}

// readCallbackParams validates OAuth query parameters on /oauth/callback and writes HTML failure cards on errors.
func readCallbackParams(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	query := r.URL.Query()
	// Surface authorization-server rejections (e.g. access_denied) directly on the HTML card.
	if oauthErr := query.Get("error"); oauthErr != "" {
		writeHTML(w, http.StatusOK, oauthPage("Fused authorization failed: "+oauthErr, false))
		return "", "", false
	}
	code := query.Get("code")
	state := query.Get("state")
	// Both code and state are mandatory to complete authorization-code + PKCE exchange.
	if code == "" || state == "" {
		writeHTML(w, http.StatusOK, oauthPage("Missing OAuth code or state", false))
		return "", "", false
	}
	return code, state, true
}

// resolveOrCreateSessionID reuses the browser's existing session cookie or generates a fresh one.
func resolveOrCreateSessionID(r *http.Request) (string, error) {
	// Keep the session cookie minted during /oauth/start when present.
	if existing := readSessionCookie(r); existing != "" {
		return existing, nil
	}
	return tokenURLSafe(24)
}

// handleOAuthDisconnect serves POST /_harnest/connectors/oauth/disconnect to clear the bound session.
func (s *service) handleOAuthDisconnect(w http.ResponseWriter, r *http.Request) {
	// Enforce local-only and same-origin protections before mutating session state.
	if !requireLocal(w, r, false) {
		return
	}
	s.disconnect(readSessionCookie(r))
	writeJSON(w, http.StatusOK, map[string]any{"connected": false})
}

// handleServers serves GET /_harnest/connectors/servers with limit/offset pagination.
func (s *service) handleServers(w http.ResponseWriter, r *http.Request) {
	sid, ok := s.requireSession(w, r)
	// Stop when local, configured, or connected checks rejected the request.
	if !ok {
		return
	}
	limit, offset, ok := parsePagination(w, r)
	// Stop if limit or offset query parameters are non-integers.
	if !ok {
		return
	}
	res, err := s.servers(r.Context(), sid, limit, offset)
	// Translate upstream Admin/Auth failures into HTTP 502.
	if err != nil {
		s.writeTranslatedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleVersions serves GET /_harnest/connectors/servers/{name}/versions for one server family.
func (s *service) handleVersions(w http.ResponseWriter, r *http.Request) {
	sid, ok := s.requireSession(w, r)
	// Stop when local, configured, or connected checks rejected the request.
	if !ok {
		return
	}
	limit, offset, ok := parsePagination(w, r)
	// Stop if limit or offset query parameters are non-integers.
	if !ok {
		return
	}
	res, err := s.versions(r.Context(), r.PathValue("name"), sid, limit, offset)
	// Translate upstream Admin/Auth failures into HTTP 502.
	if err != nil {
		s.writeTranslatedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleAdd serves POST /_harnest/connectors/add, persisting a secret-free MCPServerSpec via ProjectWriter.
func (s *service) handleAdd(w http.ResponseWriter, r *http.Request) {
	// Reject non-loopback, DNS-rebound, and cross-origin requests first.
	if !requireLocal(w, r, false) {
		return
	}
	// Require an editable workspace and a non-nil ProjectWriter before minting tokens or saving specs.
	if !s.cfg.Editable || s.cfg.Writer == nil {
		writeError(w, http.StatusForbidden, editingUnavailable)
		return
	}
	sid, ok := s.requireSession(w, r)
	// Stop when connectors are unconfigured (404) or the workspace is disconnected (409).
	if !ok {
		return
	}
	var req addRequest
	// Validate strict JSON payload before calling the Fused Engine.
	if !decodeAndValidateJSON(w, r, &req, func() error { return req.validate() }) {
		return
	}
	result, err := s.addExisting(r.Context(), sid, req.Name, req.Version, req.effectiveTokenName())
	// Translate missing/inactive versions or upstream Admin failures into HTTP 502.
	if err != nil {
		s.writeTranslatedError(w, err)
		return
	}
	spec := buildMCPServerSpec(result, req.AllowTools)
	// Persist the env-referenced MCP spec to the served project without writing any literal token.
	if _, err := s.cfg.Writer.AddMCP(r.Context(), result.Name, spec); err != nil {
		writeProjectWriterError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleServices serves GET /_harnest/connectors/services for new MCP server authoring.
func (s *service) handleServices(w http.ResponseWriter, r *http.Request) {
	sid, ok := s.requireSession(w, r)
	// Stop when local, configured, or connected checks rejected the request.
	if !ok {
		return
	}
	res, err := s.services(r.Context(), sid)
	// Translate upstream Admin/Auth failures into HTTP 502.
	if err != nil {
		s.writeTranslatedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleOperations serves GET /_harnest/connectors/services/{service_id}/operations.
func (s *service) handleOperations(w http.ResponseWriter, r *http.Request) {
	sid, ok := s.requireSession(w, r)
	// Stop when local, configured, or connected checks rejected the request.
	if !ok {
		return
	}
	serviceID := firstNonEmpty(r.PathValue("service_id"), r.PathValue("serviceId"))
	version := r.URL.Query().Get("version")
	res, err := s.operations(r.Context(), sid, serviceID, version)
	// Translate Registry proxy failures into HTTP 502.
	if err != nil {
		s.writeTranslatedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleCreate serves POST /_harnest/connectors/create to deploy a new Engine-hosted MCP server.
func (s *service) handleCreate(w http.ResponseWriter, r *http.Request) {
	sid, ok := s.requireSession(w, r)
	// Stop when local, configured, or connected checks rejected the request.
	if !ok {
		return
	}
	var req createRequest
	// Reject malformed JSON or empty service selections with HTTP 422 before hitting the Engine.
	if !decodeAndValidateJSON(w, r, &req, func() error { return req.validate() }) {
		return
	}
	result, err := s.create(r.Context(), sid, req)
	// Translate Engine deployment or token errors into HTTP 502/400.
	if err != nil {
		s.writeTranslatedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleToken serves POST /_harnest/connectors/token to mint an execution token for an existing server.
func (s *service) handleToken(w http.ResponseWriter, r *http.Request) {
	sid, ok := s.requireSession(w, r)
	// Stop when local, configured, or connected checks rejected the request.
	if !ok {
		return
	}
	var req tokenRequest
	// Reject invalid server or token label fields with HTTP 422.
	if !decodeAndValidateJSON(w, r, &req, func() error { return req.validate() }) {
		return
	}
	res, err := s.token(r.Context(), sid, req.Name, req.effectiveTokenName())
	// Translate upstream Admin/Auth failures into HTTP 502.
	if err != nil {
		s.writeTranslatedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// requireConfigured enforces local access and returns 404 when HARNEST_FUSED_ENGINE_URL is unset.
func (s *service) requireConfigured(w http.ResponseWriter, r *http.Request) bool {
	// Reject remote or cross-origin callers first with 403.
	if !requireLocal(w, r, false) {
		return false
	}
	// Report 404 when Fused connectors have not been configured on this server process.
	if !s.available() {
		writeError(w, http.StatusNotFound, "Fused connectors are not configured")
		return false
	}
	return true
}

// requireSession enforces local access, Engine configuration, and an active OAuth session cookie.
func (s *service) requireSession(w http.ResponseWriter, r *http.Request) (string, bool) {
	// Run local and feature-availability checks before inspecting cookies.
	if !s.requireConfigured(w, r) {
		return "", false
	}
	sid := readSessionCookie(r)
	// Prompt the Studio to authenticate with 409 Conflict when no live session is bound.
	if sid == "" || !s.connected(sid) {
		writeError(w, http.StatusConflict, "Connect your Fused workspace first")
		return "", false
	}
	return sid, true
}

// requireLocal rejects non-loopback clients, DNS-rebinding Host headers, and cross-origin/cross-site requests.
func requireLocal(w http.ResponseWriter, r *http.Request, allowCrossSite bool) bool {
	clientHost := extractHost(r.RemoteAddr)
	targetHost := extractHost(requestNetloc(r))
	// Both the TCP peer and the HTTP Host must resolve to local loopback identities.
	if !isLocalHost(clientHost) || !isLocalHost(targetHost) {
		writeError(w, http.StatusForbidden, "Connector discovery is local development only")
		return false
	}
	// The OAuth callback is a top-level redirect from the Engine, protected by state + PKCE instead.
	if allowCrossSite {
		return true
	}
	return verifySameOriginHeaders(w, r)
}

// verifySameOriginHeaders blocks cross-origin Origin headers and Sec-Fetch-Site: cross-site requests.
func verifySameOriginHeaders(w http.ResponseWriter, r *http.Request) bool {
	// When the browser sends an Origin header, it must match the served scheme://host:port exactly.
	if len(r.Header.Values("Origin")) > 0 {
		expected := fmt.Sprintf("%s://%s", requestScheme(r), requestNetloc(r))
		// Reject mismatched or null Origin headers to block cross-origin CSRF.
		if r.Header.Get("Origin") != expected {
			writeError(w, http.StatusForbidden, "Cross-origin connector access is forbidden")
			return false
		}
	}
	// Reject modern browser cross-site fetch requests even when Origin is omitted.
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		writeError(w, http.StatusForbidden, "Cross-site connector access is forbidden")
		return false
	}
	return true
}

// extractHost normalizes a host or host:port string into a lowercase bare host without IPv6 brackets.
func extractHost(addr string) string {
	trimmed := strings.TrimSpace(addr)
	// Empty addresses never satisfy loopback verification.
	if trimmed == "" {
		return ""
	}
	// Split standard host:port and [ipv6]:port endpoints first.
	if host, _, err := net.SplitHostPort(trimmed); err == nil {
		return strings.ToLower(host)
	}
	// Strip brackets from bare IPv6 Host headers such as "[::1]".
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		return strings.ToLower(trimmed[1 : len(trimmed)-1])
	}
	return strings.ToLower(trimmed)
}

// isLocalHost reports whether host is one of the v0.5.1 loopback identities.
func isLocalHost(host string) bool {
	// Match v0.5.1 {"localhost", "127.0.0.1", "::1"} plus dual-stack IPv4-mapped loopback.
	switch host {
	case "localhost", "127.0.0.1", "::1", "::ffff:127.0.0.1":
		return true
	default:
		return false
	}
}

// requestScheme determines whether r arrived over http or https.
func requestScheme(r *http.Request) string {
	// Honor an explicit URL scheme when populated (e.g. in httptest requests).
	if r.URL != nil && r.URL.Scheme != "" {
		return strings.ToLower(r.URL.Scheme)
	}
	// Detect TLS-terminated local listeners when URL.Scheme is empty on server requests.
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// requestNetloc returns the served host[:port] authority from r.Host or r.URL.Host.
func requestNetloc(r *http.Request) string {
	// Standard net/http servers populate r.Host from the HTTP Host header.
	if r.Host != "" {
		return r.Host
	}
	// Fall back to r.URL.Host for synthetic requests constructed without r.Host.
	if r.URL != nil {
		return r.URL.Host
	}
	return ""
}

// readSessionCookie returns the opaque _harnest_fused_session cookie value or "".
func readSessionCookie(r *http.Request) string {
	cookie, err := r.Cookie(sessionCookie)
	// Treat missing cookies as an unauthenticated browser session.
	if err != nil {
		return ""
	}
	return cookie.Value
}

// setSessionCookie writes the HttpOnly, SameSite=Lax session cookie scoped to root path "/".
func setSessionCookie(w http.ResponseWriter, sessionID string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sessionID,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// parsePagination reads optional limit (default 20) and offset (default 0) integer query parameters.
func parsePagination(w http.ResponseWriter, r *http.Request) (int, int, bool) {
	query := r.URL.Query()
	limit, err := parseOptionalInt(query.Get("limit"), 20)
	// Match FastAPI 422 validation errors when limit is not a valid integer.
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid limit parameter")
		return 0, 0, false
	}
	offset, err := parseOptionalInt(query.Get("offset"), 0)
	// Match FastAPI 422 validation errors when offset is not a valid integer.
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid offset parameter")
		return 0, 0, false
	}
	return limit, offset, true
}

// parseOptionalInt parses raw as base-10 int or returns fallback when raw is empty.
func parseOptionalInt(raw string, fallback int) (int, error) {
	// Apply the route default when the query parameter was omitted.
	if raw == "" {
		return fallback, nil
	}
	return strconv.Atoi(raw)
}

// decodeAndValidateJSON reads a bounded JSON body with unknown-field rejection and runs validate.
func decodeAndValidateJSON(w http.ResponseWriter, r *http.Request, dst any, validate func() error) bool {
	// Guard against nil request bodies on malformed POST calls.
	if r.Body == nil {
		writeError(w, http.StatusUnprocessableEntity, "request body is required")
		return false
	}
	limited := http.MaxBytesReader(w, r.Body, maxBodyBytes)
	raw, err := io.ReadAll(limited)
	// Distinguish 413 oversized payloads from general read errors.
	if err != nil {
		writeBodyReadError(w, err)
		return false
	}
	// Reject blank bodies or trailing/unknown JSON tokens with 422 matching Pydantic extra="forbid".
	if err := unmarshalStrictJSON(raw, dst); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return false
	}
	// Enforce model-level field constraints (min/max length, non-empty slices).
	if err := validate(); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return false
	}
	return true
}

// writeBodyReadError maps MaxBytesError to HTTP 413 and other stream read errors to HTTP 422.
func writeBodyReadError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	// Reject payloads exceeding maxBodyBytes (1 MiB) with 413 Request Entity Too Large.
	if errors.As(err, &maxErr) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum size")
		return
	}
	writeError(w, http.StatusUnprocessableEntity, "invalid request body")
}

// unmarshalStrictJSON decodes raw into dst, rejecting unknown fields, null roots, and trailing data.
func unmarshalStrictJSON(raw []byte, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	// Require a JSON object payload rather than empty or null bodies.
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("expected JSON object body")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	// Fail on unknown fields or type mismatches.
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	// Reject trailing tokens concatenated after the root JSON object.
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("unexpected trailing JSON input")
	}
	return nil
}

// writeTranslatedError maps domain errors to v0.5.1 HTTP statuses (502 upstream, 400 ValueError).
func (s *service) writeTranslatedError(w http.ResponseWriter, err error) {
	var valErr *validationError
	// Map domain ValueError equivalents to 400 Bad Request, matching _translated in playground_connectors.py.
	if errors.As(err, &valErr) {
		writeError(w, http.StatusBadRequest, valErr.Error())
		return
	}
	s.cfg.Logger.Warn("fused connector operation failed", "error", err.Error())
	writeError(w, http.StatusBadGateway, err.Error())
}

// writeProjectWriterError maps ProjectWriter persistence failures to appropriate HTTP error codes.
func writeProjectWriterError(w http.ResponseWriter, err error) {
	var statusCoder interface{ StatusCode() int }
	// Honor explicit HTTP status codes carried by Builder store errors when available.
	if errors.As(err, &statusCoder) {
		writeError(w, statusCoder.StatusCode(), err.Error())
		return
	}
	// Map duplicate resource or revision conflicts to 409 Conflict.
	if errors.Is(err, os.ErrExist) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeError(w, http.StatusUnprocessableEntity, err.Error())
}

// setNoStoreHeaders prevents browser caching and MIME sniffing on connector responses.
func setNoStoreHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

// writeJSON serializes payload as application/json with no-store headers.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	setNoStoreHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// writeError writes the FastAPI-compatible `{"detail": "..."}` JSON error envelope.
func writeError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

// writeHTML writes a UTF-8 HTML document with no-store headers.
func writeHTML(w http.ResponseWriter, status int, document string) {
	setNoStoreHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, document)
}

// oauthPage renders the styled Studio dark-surface OAuth callback card matching v0.5.1 _oauth_page.
func oauthPage(message string, ok bool) string {
	accent := "#dc2626"
	title := "Fused connection failed"
	// Switch to green success styling when rendering a positive outcome card.
	if ok {
		accent = "#16a34a"
		title = "Connected to Fused"
	}
	return fmt.Sprintf(`<!doctype html>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Fused workspace connection</title>
<body style="margin:0;min-height:100vh;display:grid;place-items:center;background:#0f1115;color:#e6e8ec;font-family:system-ui,sans-serif">
<main style="width:min(26rem,calc(100vw - 2rem));border:1px solid #2a2e38;border-left:4px solid %s;border-radius:.9rem;background:#171a21;padding:1.5rem;box-shadow:0 10px 30px rgba(0,0,0,.4)">
  <h1 style="margin:0 0 .5rem;font-size:1.05rem;color:#fff">%s</h1>
  <p style="margin:0;font-size:.9rem;color:#c6cad3">%s</p>
  <p style="margin:1rem 0 0;font-size:.8rem;color:#7b8190">Returning to the Studio…</p>
</main>
<script>setTimeout(function () { window.location.href = %q; }, 1500);</script>
</body>`, accent, html.EscapeString(title), html.EscapeString(message), mcpViewURL)
}
