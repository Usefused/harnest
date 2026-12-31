// Package httpserver implements HTTP, authentication, session policy, feedback, and online-evaluation lifecycle hooks.
package httpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/store"
)

// resolveStartupFeedbackConfig merges explicit Config.FeedbackConfig with optional PhaseFeedbackConfigure hook overrides.
func resolveStartupFeedbackConfig(base *contract.FeedbackConfig, hooks contract.HookExecutor, agentName string) *contract.FeedbackConfig {
	var resolved *contract.FeedbackConfig
	// Clone caller-supplied FeedbackConfig so per-server state stays isolated.
	if base != nil {
		cp := *base
		cp.Form = shallowCopyMap(base.Form)
		resolved = &cp
	}
	// Skip startup hook execution when no HookExecutor is wired.
	if hooks == nil {
		return resolved
	}
	resp, err := hooks.RunPhase(context.Background(), contract.HookRequest{
		Phase:     contract.PhaseFeedbackConfigure,
		Framework: "harnest",
		AgentName: agentName,
	})
	// Ignore unimplemented or failing startup feedback configuration hooks gracefully.
	if err != nil {
		return resolved
	}
	return applyFeedbackConfigureResponse(resolved, resp)
}

// applyFeedbackConfigureResponse applies TTL, enabled, and form metadata returned by PhaseFeedbackConfigure.
func applyFeedbackConfigureResponse(base *contract.FeedbackConfig, resp contract.HookResponse) *contract.FeedbackConfig {
	hasTTL := resp.TTLSeconds != nil && *resp.TTLSeconds > 0
	hasPayload := len(resp.Payload) > 0
	// Keep base unchanged when the startup hook returned an empty response.
	if !hasTTL && !hasPayload {
		return base
	}
	if base == nil {
		base = &contract.FeedbackConfig{Enabled: true}
	}
	if hasTTL {
		base.TTLSeconds = *resp.TTLSeconds
	}
	applyFeedbackPayloadFields(base, resp.Payload)
	return base
}

// applyFeedbackPayloadFields reads optional enabled, ttl_seconds, and form keys from a hook payload map.
func applyFeedbackPayloadFields(dst *contract.FeedbackConfig, payload map[string]any) {
	// Guard against nil payload maps.
	if len(payload) == 0 {
		return
	}
	if enabled, ok := payload["enabled"].(bool); ok {
		dst.Enabled = enabled
	}
	if ttl, ok := payload["ttl_seconds"].(float64); ok && ttl > 0 {
		dst.TTLSeconds = ttl
	}
	if form, ok := payload["form"].(map[string]any); ok && len(form) > 0 {
		dst.Form = shallowCopyMap(form)
	}
}

// buildHTTPHookRequest populates a canonical HookRequest with HTTP method, path, headers, query, cookies, transport, and principal.
func (s *Server) buildHTTPHookRequest(phase string, r *http.Request, principal contract.Principal, payload map[string]any) contract.HookRequest {
	req := contract.HookRequest{
		Phase:     phase,
		Framework: "harnest",
		AgentName: s.doc.Metadata.Name,
		Principal: principal,
		Payload:   payload,
	}
	// Populate HTTP routing, header, cookie, and transport metadata whenever an incoming http.Request is available.
	if r != nil {
		req.Method = r.Method
		req.Path = r.URL.Path
		req.Headers = extractHTTPHeaders(r)
		req.Query = extractHTTPQuery(r)
		req.Metadata = extractHTTPConnectionMeta(r)
	}
	return req
}

// extractHTTPConnectionMeta captures transport type and cookie values for auth and HTTP lifecycle hooks.
func extractHTTPConnectionMeta(r *http.Request) map[string]any {
	transport := "http"
	// Identify WebSocket upgrade handshakes so auth hooks can inspect transport context.
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		transport = "websocket"
	}
	cookies := map[string]string{}
	for _, c := range r.Cookies() {
		// Retain non-empty cookie names for hook inspection without mutating headers.
		if c.Name != "" {
			cookies[c.Name] = c.Value
		}
	}
	return map[string]any{
		"transport": transport,
		"cookies":   cookies,
	}
}

// extractHTTPHeaders copies request headers under both canonical and lowercase keys for Go and Python hook ergonomics.
func extractHTTPHeaders(r *http.Request) map[string]string {
	out := make(map[string]string, len(r.Header)*2)
	for k, vals := range r.Header {
		// Ignore empty header slices defensively.
		if len(vals) == 0 {
			continue
		}
		out[http.CanonicalHeaderKey(k)] = vals[0]
		out[strings.ToLower(k)] = vals[0]
	}
	return out
}

// extractHTTPQuery flattens URL query parameters to their primary string values.
func extractHTTPQuery(r *http.Request) map[string]string {
	if r == nil || r.URL == nil {
		return nil
	}
	q := r.URL.Query()
	out := make(map[string]string, len(q))
	for k, vals := range q {
		// Record the first value for each query key.
		if len(vals) > 0 {
			out[k] = vals[0]
		}
	}
	return out
}

// hookResponseRecorder intercepts HTTP status codes and headers so after_http and on_http_error observe exact outcomes.
type hookResponseRecorder struct {
	http.ResponseWriter
	status            int
	wroteHeader       bool
	hijacked          bool
	beforeWriteHeader func(status int, hdr http.Header) int
}

// WriteHeader runs pre-flush after_http header/status enrichment on all responses and records the final status code.
func (hr *hookResponseRecorder) WriteHeader(code int) {
	// Execute header/status hook once on the initial status write (including >= 400 error responses).
	if !hr.wroteHeader {
		hr.wroteHeader = true
		if hr.beforeWriteHeader != nil {
			if nextCode := hr.beforeWriteHeader(code, hr.ResponseWriter.Header()); nextCode >= 100 && nextCode <= 599 {
				code = nextCode
			}
		}
		hr.status = code
	}
	hr.ResponseWriter.WriteHeader(code)
}

// Write triggers an implicit 200 WriteHeader when the handler writes body bytes directly.
func (hr *hookResponseRecorder) Write(b []byte) (int, error) {
	// Ensure WriteHeader runs first so after_http headers attach before body bytes flush.
	if !hr.wroteHeader {
		hr.WriteHeader(http.StatusOK)
	}
	return hr.ResponseWriter.Write(b)
}

// Flush forwards streaming flushes to the underlying ResponseWriter when supported.
func (hr *hookResponseRecorder) Flush() {
	if fl, ok := hr.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

// Hijack delegates raw socket upgrades (such as WebSockets) to the underlying ResponseWriter.
func (hr *hookResponseRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := hr.ResponseWriter.(http.Hijacker)
	// Fail explicitly if the underlying ResponseWriter does not support connection hijacking.
	if !ok {
		return nil, nil, fmt.Errorf("response writer does not implement http.Hijacker")
	}
	hr.hijacked = true
	return hj.Hijack()
}

// withHTTPHooks wraps HTTP requests with http_scope, before_http, after_http, and on_http_error lifecycle hooks.
func (s *Server) withHTTPHooks(next http.Handler) http.Handler {
	// Return the inner handler directly with zero overhead when no HookExecutor is configured.
	if s.hooks == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Authenticate WebSocket upgrade handshakes while keeping streaming frames off HTTP response recorders.
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			s.serveWebSocketUpgradeWithHooks(w, r, next)
			return
		}
		s.serveHTTPWithHooks(w, r, next)
	})
}

// withAuthenticatedPrincipals attaches the verified caller Principal and optional AgentRuntimePrincipal onto ctx.
func withAuthenticatedPrincipals(ctx context.Context, principal contract.Principal, agentPrincipal *contract.AgentRuntimePrincipal) context.Context {
	ctx = context.WithValue(ctx, authPrincipalCtxKey, principal)
	// Forward the refined AgentRuntimePrincipal into request context for downstream tools and handlers.
	if agentPrincipal != nil {
		ctx = context.WithValue(ctx, agentPrincipalCtxKey, agentPrincipal)
		ctx = contract.WithAgentPrincipal(ctx, agentPrincipal)
	}
	return ctx
}

// serveWebSocketUpgradeWithHooks runs authentication hooks on WebSocket upgrades without wrapping the hijacked socket in HTTP hooks.
func (s *Server) serveWebSocketUpgradeWithHooks(w http.ResponseWriter, r *http.Request, next http.Handler) {
	authed, agentPrincipal, ok := s.authenticateWithAgentPrincipal(w, r)
	// Abort the upgrade handshake before hijacking when authentication fails.
	if !ok {
		return
	}
	next.ServeHTTP(w, r.WithContext(withAuthenticatedPrincipals(r.Context(), authed, agentPrincipal)))
}

// isPublicDiscoveryPath reports routes that must stay reachable without caller authentication.
func isPublicDiscoveryPath(path string) bool {
	// Permit browser redirects from external OAuth 2.1 authorization servers; the handler validates server-issued PKCE state.
	if isMCPOAuthCallbackPath(path) {
		return true
	}
	switch path {
	case "/healthz", "/openapi.json", "/openapi.yaml", "/docs", "/redoc", "/.well-known/agent-card.json":
		return true
	default:
		return false
	}
}

// isMCPOAuthCallbackPath reports whether path matches /mcp/{server}/oauth/callback exactly.
func isMCPOAuthCallbackPath(path string) bool {
	return strings.HasPrefix(path, "/mcp/") && strings.HasSuffix(path, "/oauth/callback") && strings.Count(path, "/") == 4
}

// serveHTTPWithHooks authenticates first (except public discovery), then runs http_scope, before_http, after_http, and on_http_error.
func (s *Server) serveHTTPWithHooks(w http.ResponseWriter, r *http.Request, next http.Handler) {
	var principal contract.Principal
	// Authenticate before HTTP hooks on protected routes so hooks observe the verified caller identity.
	if !isPublicDiscoveryPath(r.URL.Path) {
		authed, agentPrincipal, ok := s.authenticateWithAgentPrincipal(w, r)
		// Abort early when auth fails so unauthenticated callers never enter pre-hooks or handlers.
		if !ok {
			s.runAfterHTTPHook(r, principal, http.StatusUnauthorized, w.Header())
			s.notifyHTTPErrorHook(r, principal, http.StatusUnauthorized, "Unauthorized")
			return
		}
		principal = authed
		r = r.WithContext(withAuthenticatedPrincipals(r.Context(), principal, agentPrincipal))
	}
	// Run http_scope and before_http; abort early if either phase rejects or finishes the request.
	nextReq, proceed := s.runPreHTTPHooks(w, r, principal)
	if !proceed {
		return
	}
	r = nextReq
	rec := &hookResponseRecorder{
		ResponseWriter: w,
		status:         http.StatusOK,
		beforeWriteHeader: func(code int, hdr http.Header) int {
			return s.runAfterHTTPHook(r, principal, code, hdr)
		},
	}
	defer s.recoverHTTPHookPanic(w, r, principal, rec)
	next.ServeHTTP(rec, r)
	// Skip post-response HTTP hooks when the connection was hijacked.
	if rec.hijacked {
		return
	}
	// Fire after_http for empty 200 responses that returned without calling Write or WriteHeader.
	if !rec.wroteHeader {
		s.runAfterHTTPHook(r, principal, http.StatusOK, w.Header())
		return
	}
	// Notify on_http_error observers whenever the handler produced an HTTP 4xx or 5xx status.
	if rec.status >= http.StatusBadRequest {
		s.notifyHTTPErrorHook(r, principal, rec.status, "")
	}
}

// recoverHTTPHookPanic catches handler panics, notifies PhaseOnHTTPError, and writes HTTP 500 when possible.
func (s *Server) recoverHTTPHookPanic(w http.ResponseWriter, r *http.Request, principal contract.Principal, rec *hookResponseRecorder) {
	recovered := recover()
	// Normal return path when no panic occurred.
	if recovered == nil {
		return
	}
	errMsg := fmt.Sprint(recovered)
	s.notifyHTTPErrorHook(r, principal, http.StatusInternalServerError, errMsg)
	// Emit a safe 500 response if headers have not yet been sent.
	if !rec.wroteHeader && !rec.hijacked {
		rec.wroteHeader = true
		rec.status = http.StatusInternalServerError
		writeErrorJSON(w, http.StatusInternalServerError, "Internal Server Error")
	}
}

// runPreHTTPHooks runs PhaseHTTPScope followed by PhaseBeforeHTTP, applying routing rewrites and early finishes.
func (s *Server) runPreHTTPHooks(w http.ResponseWriter, r *http.Request, principal contract.Principal) (*http.Request, bool) {
	for _, phase := range []string{contract.PhaseHTTPScope, contract.PhaseBeforeHTTP} {
		resp, err := s.hooks.RunPhase(r.Context(), s.buildHTTPHookRequest(phase, r, principal, nil))
		applyResponseHeaders(w.Header(), resp.Headers)
		r = applyPreHTTPHookRewrite(r, resp.Payload)
		// Abort request processing when the hook returned an error or an explicit 4xx/5xx status code without FinishResult.
		if err != nil || resp.Error != "" || (resp.StatusCode >= http.StatusBadRequest && !isHTTPHookFinished(resp)) {
			s.writePreHTTPHookError(w, r, principal, resp, err)
			return r, false
		}
		// Short-circuit cleanly when the hook called Finish(...) with an explicit HTTP status and optional body.
		if isHTTPHookFinished(resp) {
			s.writePreHTTPHookFinished(w, r, principal, resp)
			return r, false
		}
	}
	return r, true
}

// applyPreHTTPHookRewrite returns a shallow-cloned *http.Request when a hook rewrote Method or Path.
func applyPreHTTPHookRewrite(r *http.Request, payload map[string]any) *http.Request {
	// Skip cloning when the hook returned no routing payload updates.
	if r == nil || len(payload) == 0 {
		return r
	}
	newMethod, _ := payload["rewritten_method"].(string)
	newPath, _ := payload["rewritten_path"].(string)
	// Return original request untouched when neither method nor path changed.
	if newMethod == "" && !strings.HasPrefix(newPath, "/") {
		return r
	}
	cp := *r
	// Update HTTP verb when rewritten_method is non-empty.
	if newMethod != "" {
		cp.Method = strings.ToUpper(newMethod)
	}
	// Clone r.URL before updating Path so caller-owned URL pointers stay immutable.
	if strings.HasPrefix(newPath, "/") && r.URL != nil {
		u := *r.URL
		u.Path = newPath
		u.RawPath = ""
		cp.URL = &u
	}
	return &cp
}

// isHTTPHookFinished reports whether a pre-HTTP hook explicitly short-circuited the request via Finish(...).
func isHTTPHookFinished(resp contract.HookResponse) bool {
	// Detect explicit Finish flag or non-nil FinishResult payload.
	if resp.FinishResult != nil {
		return true
	}
	finished, _ := resp.Payload["http_finished"].(bool)
	return finished
}

// writePreHTTPHookError runs after_http, writes a JSON error response, and notifies on_http_error.
func (s *Server) writePreHTTPHookError(w http.ResponseWriter, r *http.Request, principal contract.Principal, resp contract.HookResponse, err error) {
	status := resolveHookErrorStatus(resp.StatusCode, err, http.StatusBadRequest)
	detail := firstNonEmptyStr(hookFailureDetail(resp, err), "Request rejected")
	status = s.runAfterHTTPHook(r, principal, status, w.Header())
	writeErrorJSON(w, status, detail)
	s.notifyHTTPErrorHook(r, principal, status, detail)
}

// writePreHTTPHookFinished runs after_http, writes the hook's FinishResult body, and notifies on_http_error on >= 400.
func (s *Server) writePreHTTPHookFinished(w http.ResponseWriter, r *http.Request, principal contract.Principal, resp contract.HookResponse) {
	status := resp.StatusCode
	// Default omitted or out-of-range status codes to 200 OK.
	if status < 100 || status > 599 {
		status = http.StatusOK
	}
	status = s.runAfterHTTPHook(r, principal, status, w.Header())
	writeHTTPHookFinishBody(w, status, resp.FinishResult)
	// Notify on_http_error observers if the finished response carries a 4xx or 5xx status.
	if status >= http.StatusBadRequest {
		s.notifyHTTPErrorHook(r, principal, status, "")
	}
}

// writeHTTPHookFinishBody writes nil, string, []byte, or JSON-encoded FinishResult payloads to w.
func writeHTTPHookFinishBody(w http.ResponseWriter, status int, body any) {
	// Emit status header alone when body is nil or status forbids a response body.
	if body == nil || status == http.StatusNoContent || status == http.StatusNotModified {
		w.WriteHeader(status)
		return
	}
	switch v := body.(type) {
	case []byte:
		w.WriteHeader(status)
		_, _ = w.Write(v)
	case string:
		// Default Content-Type to text/plain when writing string bodies without a preset header.
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(v))
	default:
		// Default Content-Type to application/json for structured FinishResult payloads.
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
}

// runAfterHTTPHook executes PhaseAfterHTTP, applies returned headers, and returns an optional overridden status code.
func (s *Server) runAfterHTTPHook(r *http.Request, principal contract.Principal, statusCode int, hdr http.Header) int {
	resp, err := s.hooks.RunPhase(r.Context(), s.buildHTTPHookRequest(
		contract.PhaseAfterHTTP,
		r,
		principal,
		map[string]any{"status_code": statusCode},
	))
	// Attach hook-supplied headers and honor explicit HTTP status overrides on success.
	if err == nil {
		applyResponseHeaders(hdr, resp.Headers)
		if resp.StatusCode >= 100 && resp.StatusCode <= 599 {
			return resp.StatusCode
		}
	}
	return statusCode
}

// notifyHTTPErrorHook runs PhaseOnHTTPError best-effort with the principal, status code, and optional error text.
func (s *Server) notifyHTTPErrorHook(r *http.Request, principal contract.Principal, statusCode int, errText string) {
	payload := map[string]any{"status_code": statusCode}
	// Include error message detail when available.
	if errText != "" {
		payload["error"] = errText
	}
	_, _ = s.hooks.RunPhase(r.Context(), s.buildHTTPHookRequest(contract.PhaseOnHTTPError, r, principal, payload))
}

// applyResponseHeaders sets non-empty header key/value pairs onto hdr.
func applyResponseHeaders(hdr http.Header, extra map[string]string) {
	for k, v := range extra {
		// Skip empty header names defensively.
		if strings.TrimSpace(k) != "" {
			hdr.Set(k, v)
		}
	}
}

// agentPrincipalRequired reports whether server.agentPrincipal is configured in fail-closed "required" mode.
func (s *Server) agentPrincipalRequired() bool {
	return s.doc.Runtime.Server.AgentPrincipal != nil &&
		strings.EqualFold(strings.TrimSpace(*s.doc.Runtime.Server.AgentPrincipal), "required")
}

// hookPhaseCounter is optionally implemented by HookExecutors that report how many hooks are registered per phase.
type hookPhaseCounter interface {
	HookCount(phase string) int
}

// authenticateWithHooks runs PhaseAuthenticate and PhaseHTTPAgentPrincipal to resolve or refine the caller Principal.
func (s *Server) authenticateWithHooks(w http.ResponseWriter, r *http.Request, base contract.Principal) (contract.Principal, *contract.AgentRuntimePrincipal, bool) {
	// Enforce fail-closed agentPrincipal: required even when no HookExecutor is wired.
	if s.hooks == nil {
		if s.agentPrincipalRequired() {
			s.writeAuthErrorJSON(w, r, http.StatusForbidden, "Agent runtime principal required")
			return contract.Principal{}, nil, false
		}
		if base.UserID == "" {
			base.UserID = security.AnonymousUserID
		}
		return base, nil, true
	}
	authed, ok := s.runAuthenticatePhase(w, r, base)
	// Stop immediately when PhaseAuthenticate rejected the request.
	if !ok {
		return contract.Principal{}, nil, false
	}
	refined, agentPrincipal, ok := s.runAgentPrincipalPhase(w, r, authed)
	// Stop immediately when PhaseHTTPAgentPrincipal rejected the principal.
	if !ok {
		return contract.Principal{}, nil, false
	}
	if refined.UserID == "" {
		refined.UserID = security.AnonymousUserID
	}
	return refined, agentPrincipal, true
}

// runAuthenticatePhase dispatches PhaseAuthenticate, enforces user_id immutability, and fails closed on empty auth when configured.
func (s *Server) runAuthenticatePhase(w http.ResponseWriter, r *http.Request, base contract.Principal) (contract.Principal, bool) {
	resp, err := s.hooks.RunPhase(r.Context(), s.buildHTTPHookRequest(contract.PhaseAuthenticate, r, base, nil))
	// Reject with HTTP 401 (or hook status >= 400) whenever authenticate reports an error or unauthorized status.
	if err != nil || resp.Error != "" || resp.StatusCode >= http.StatusBadRequest {
		status := resolveHookErrorStatus(resp.StatusCode, err, http.StatusUnauthorized)
		s.writeAuthErrorJSON(w, r, status, safeAuthErrorMessage(status))
		return contract.Principal{}, false
	}
	// Reject empty results fail-closed and forbid user_id mutation across authenticate hooks.
	if msg := s.validateAuthenticateHookResult(base, resp.Principal); msg != "" {
		s.writeAuthErrorJSON(w, r, http.StatusUnauthorized, msg)
		return contract.Principal{}, false
	}
	// Replace/hydrate principal identity, claims, and ephemeral credentials when returned by the hook.
	if resp.Principal != nil {
		base = mergeHookPrincipal(base, resp.Principal, true)
	}
	return base, true
}

// validateAuthenticateHookResult checks fail-closed emptiness and immutable user_id invariants on auth hook output.
func (s *Server) validateAuthenticateHookResult(base contract.Principal, hp *contract.HookPrincipal) string {
	// Fail closed when auth is explicitly configured and the hook returned no authenticated identity.
	if s.requiresNonEmptyAuthResult() && base.UserID == "" && (hp == nil || strings.TrimSpace(hp.UserID) == "") {
		return "Unauthorized"
	}
	// Reject attempts by authenticate hooks to mutate an already-established non-anonymous user ID.
	if hp != nil && isFixedUserID(base.UserID) && hp.UserID != "" && hp.UserID != base.UserID {
		return "Authenticated user_id is immutable"
	}
	return ""
}

// isFixedUserID reports whether userID is already established to a non-anonymous principal.
func isFixedUserID(userID string) bool {
	return userID != "" && userID != security.AnonymousUserID
}

// requiresNonEmptyAuthResult reports whether an explicit non-anonymous auth mode is active on the server.
func (s *Server) requiresNonEmptyAuthResult() bool {
	if s.auth != nil {
		return true
	}
	// Treat nil Runtime.Auth as anonymous mode so local hook-only servers do not panic or fail closed.
	if s.doc.Runtime.Auth == nil {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(s.doc.Runtime.Auth.Mode))
	return mode != "" && mode != "anonymous"
}

// runAgentPrincipalPhase dispatches PhaseHTTPAgentPrincipal, enforces single-hook uniqueness, and fails closed when required.
func (s *Server) runAgentPrincipalPhase(w http.ResponseWriter, r *http.Request, base contract.Principal) (contract.Principal, *contract.AgentRuntimePrincipal, bool) {
	// Reject ambiguous configurations with multiple http.agent_principal hooks instead of silently picking one.
	if counter, ok := s.hooks.(hookPhaseCounter); ok && counter.HookCount(contract.PhaseHTTPAgentPrincipal) > 1 {
		s.writeAuthErrorJSON(w, r, http.StatusInternalServerError, "Duplicate http.agent_principal hooks configured")
		return contract.Principal{}, nil, false
	}
	resp, err := s.hooks.RunPhase(r.Context(), s.buildHTTPHookRequest(contract.PhaseHTTPAgentPrincipal, r, base, nil))
	// Reject with HTTP 403 (or explicit hook / AuthenticationError status >= 400) without leaking raw Go errors.
	if err != nil || resp.Error != "" || resp.StatusCode >= http.StatusBadRequest {
		status := resolveAgentPrincipalStatus(resp.StatusCode, err)
		s.writeAuthErrorJSON(w, r, status, safeAgentPrincipalError(resp, err, status))
		return contract.Principal{}, nil, false
	}
	// Fail closed under server.agentPrincipal: required when no AgentRuntimePrincipal grant was produced.
	if s.agentPrincipalRequired() && resp.AgentPrincipal == nil {
		s.writeAuthErrorJSON(w, r, http.StatusForbidden, "Agent runtime principal required")
		return contract.Principal{}, nil, false
	}
	// Overlay refined principal claims/credentials when the hook returned a HookPrincipal.
	if resp.Principal != nil {
		base = mergeHookPrincipal(base, resp.Principal, false)
	}
	return base, resp.AgentPrincipal, true
}

// resolveAgentPrincipalStatus picks an explicit >=400 hook or AuthenticationError status, defaulting to HTTP 403.
func resolveAgentPrincipalStatus(code int, err error) int {
	// Honor explicit 4xx/5xx status codes returned directly in HookResponse.
	if code >= http.StatusBadRequest {
		return code
	}
	var authErr *security.AuthenticationError
	// Honor explicit status codes carried by security.AuthenticationError.
	if errors.As(err, &authErr) && authErr != nil && authErr.StatusCode >= http.StatusBadRequest {
		return authErr.StatusCode
	}
	return http.StatusForbidden
}

// safeAgentPrincipalError returns only explicit hook policy messages, AuthenticationError.PublicMessage, or generic status text.
func safeAgentPrincipalError(resp contract.HookResponse, err error, status int) string {
	// Return explicit caller-facing messages returned via HookResponse.Error.
	if msg := strings.TrimSpace(resp.Error); msg != "" {
		return msg
	}
	var authErr *security.AuthenticationError
	// Return only PublicMessage from AuthenticationError so Cause/secrets never leak to clients.
	if errors.As(err, &authErr) && authErr != nil {
		return authErr.Error()
	}
	return safeAuthErrorMessage(status)
}

// mergeHookPrincipal combines a HookPrincipal into base, either replacing claims (auth) or refining them (agent_principal).
func mergeHookPrincipal(base contract.Principal, hp *contract.HookPrincipal, replaceClaims bool) contract.Principal {
	out := contract.Principal{
		UserID:      firstNonEmptyStr(hp.UserID, base.UserID, security.AnonymousUserID),
		Claims:      shallowCopyMap(base.Claims),
		Credentials: cloneStringMap(base.Credentials),
	}
	// Replace or overlay custom claims from the hook principal.
	if replaceClaims && hp.Claims != nil {
		out.Claims = shallowCopyMap(hp.Claims)
	} else if len(hp.Claims) > 0 {
		if out.Claims == nil {
			out.Claims = map[string]any{}
		}
		for k, v := range hp.Claims {
			out.Claims[k] = v
		}
	}
	// Overlay ephemeral credentials without ever serializing them to session storage.
	if len(hp.Credentials) > 0 {
		if out.Credentials == nil {
			out.Credentials = make(map[string]string, len(hp.Credentials))
		}
		for k, v := range hp.Credentials {
			out.Credentials[k] = v
		}
	}
	return out
}

// cloneStringMap returns a shallow copy of a string map or nil when empty.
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

// safeAuthErrorMessage maps authentication failure status codes to generic messages so internal errors never leak.
func safeAuthErrorMessage(status int) string {
	// Mask 5xx hook errors behind a generic server failure message.
	if status >= http.StatusInternalServerError {
		return "Internal Server Error"
	}
	// Preserve Forbidden phrasing when an auth hook explicitly returned 403.
	if status == http.StatusForbidden {
		return "Forbidden"
	}
	return "Unauthorized"
}

// stripClientState removes server-protected state keys and prefixes from untrusted client HTTP payloads.
func (s *Server) stripClientState(state map[string]any) map[string]any {
	return store.StripProtectedStateKeysAndPrefixes(state, s.protectedStateKeys, s.protectedStatePrefixes)
}

// createSessionWithHooks runs PhaseBeforeCreateSession, persists rec in SessionStore, and fires PhaseSessionCreated.
func (s *Server) createSessionWithHooks(ctx context.Context, r *http.Request, principal contract.Principal, rec *contract.SessionRecord) (int, string) {
	// Run before_create_session policy hook when a HookExecutor is configured.
	if s.hooks != nil {
		status, detail := s.applyBeforeCreateSession(ctx, r, principal, rec)
		if status != 0 {
			return status, detail
		}
	}
	// Recheck identity atomically after policy hooks, which may take time.
	if status, detail := s.insertSession(ctx, rec); status != 0 {
		return status, detail
	}
	s.sessionsMeta.ensure(rec.ID, rec.Metadata)
	// Notify session_created observers after durable persistence succeeds.
	if s.hooks != nil {
		req := s.buildHTTPHookRequest(contract.PhaseSessionCreated, r, principal, map[string]any{
			"session_id": rec.ID,
			"hidden":     rec.Hidden,
		})
		req.SessionID = rec.ID
		req.State = nonNilMapCopy(rec.State)
		req.ServerState = nonNilMapCopy(rec.ServerState)
		req.Metadata = nonNilMapCopy(rec.Metadata)
		_, _ = s.hooks.RunPhase(ctx, req)
	}
	return 0, ""
}

// insertSession prevents a simultaneous create from replacing another caller's session.
func (s *Server) insertSession(ctx context.Context, rec *contract.SessionRecord) (int, string) {
	var exists bool
	// Hooks run once before the conditional insert, outside the session lock.
	err := contract.UpdateSession(ctx, s.store, rec.ID, func(current *contract.SessionRecord) (*contract.SessionRecord, error) {
		// A retry that finds an existing session must not upsert it.
		if current != nil {
			exists = true
			return nil, nil
		}
		return rec, nil
	})
	// Surface storage errors independently of a concurrent create.
	if err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	// Preserve the established conflict response on duplicate IDs.
	if exists {
		return http.StatusConflict, "Session already exists"
	}
	return 0, ""
}

// applyBeforeCreateSession runs PhaseBeforeCreateSession and applies ServerState, Hidden, TTLSeconds, and StateDelta onto rec.
func (s *Server) applyBeforeCreateSession(ctx context.Context, r *http.Request, principal contract.Principal, rec *contract.SessionRecord) (int, string) {
	req := s.buildHTTPHookRequest(contract.PhaseBeforeCreateSession, r, principal, map[string]any{
		"state":    nonNilMapCopy(rec.State),
		"metadata": nonNilMapCopy(rec.Metadata),
	})
	req.SessionID = rec.ID
	req.State = nonNilMapCopy(rec.State)
	req.Metadata = nonNilMapCopy(rec.Metadata)

	resp, err := s.hooks.RunPhase(ctx, req)
	// Surface policy hook rejections before writing anything to SessionStore.
	if err != nil || resp.Error != "" || resp.StatusCode >= http.StatusBadRequest {
		status := resolveHookErrorStatus(resp.StatusCode, err, http.StatusBadRequest)
		return status, firstNonEmptyStr(hookFailureDetail(resp, err), "Session creation rejected")
	}
	applySessionPolicyResponse(rec, resp)
	return 0, ""
}

// applySessionPolicyResponse applies ServerState, Hidden, TTLSeconds, and trusted StateDelta from HookResponse onto rec.
func applySessionPolicyResponse(rec *contract.SessionRecord, resp contract.HookResponse) {
	// Merge server-only state that must never appear in public session payloads.
	if len(resp.ServerState) > 0 {
		if rec.ServerState == nil {
			rec.ServerState = map[string]any{}
		}
		for k, v := range resp.ServerState {
			rec.ServerState[k] = v
		}
	}
	if resp.Hidden != nil {
		rec.Hidden = *resp.Hidden
	}
	// Apply positive TTLSeconds or clear expiry when non-positive.
	if resp.TTLSeconds != nil {
		if *resp.TTLSeconds > 0 {
			ttl := *resp.TTLSeconds
			rec.TTLSeconds = &ttl
		} else {
			rec.TTLSeconds = nil
			rec.ExpiresAt = nil
		}
	}
	// Apply trusted hook StateDelta (which is allowed to set protected state keys).
	if len(resp.StateDelta) > 0 {
		if rec.State == nil {
			rec.State = map[string]any{}
		}
		for k, v := range resp.StateDelta {
			rec.State[k] = v
		}
	}
}

// resolveListSessionsIncludeHidden runs PhaseBeforeListSessions and reports whether hidden sessions should be included.
func (s *Server) resolveListSessionsIncludeHidden(ctx context.Context, r *http.Request, principal contract.Principal) (bool, int, string) {
	// Hide hidden sessions by default when no HookExecutor is configured.
	if s.hooks == nil {
		return false, 0, ""
	}
	resp, err := s.hooks.RunPhase(ctx, s.buildHTTPHookRequest(contract.PhaseBeforeListSessions, r, principal, nil))
	if err != nil || resp.Error != "" || resp.StatusCode >= http.StatusBadRequest {
		status := resolveHookErrorStatus(resp.StatusCode, err, http.StatusBadRequest)
		return false, status, firstNonEmptyStr(hookFailureDetail(resp, err), "Session listing rejected")
	}
	return resp.IncludeHidden != nil && *resp.IncludeHidden, 0, ""
}

// runFeedbackBefore runs PhaseFeedbackBefore and notifies PhaseFeedbackOnError if rejected.
func (s *Server) runFeedbackBefore(w http.ResponseWriter, r *http.Request, principal contract.Principal, sessID string, payload map[string]any) bool {
	// Allow immediately when no HookExecutor is configured.
	if s.hooks == nil {
		return true
	}
	req := s.buildHTTPHookRequest(contract.PhaseFeedbackBefore, r, principal, payload)
	req.SessionID = sessID
	resp, err := s.hooks.RunPhase(r.Context(), req)
	if err != nil || resp.Error != "" || resp.StatusCode >= http.StatusBadRequest {
		status := resolveHookErrorStatus(resp.StatusCode, err, http.StatusBadRequest)
		detail := "Feedback rejected"
		// Preserve explicit hook rejection text only when no unexpected Go error occurred.
		if err == nil && resp.Error != "" {
			detail = resp.Error
		}
		s.runFeedbackError(r, principal, sessID, payload, status, detail)
		writeErrorJSON(w, status, sanitizeFeedbackErrorText(status, detail))
		return false
	}
	return true
}

// runFeedbackAfter runs PhaseFeedbackAfter best-effort after a feedback vote or withdrawal succeeds.
func (s *Server) runFeedbackAfter(r *http.Request, principal contract.Principal, sessID string, payload map[string]any) {
	if s.hooks == nil {
		return
	}
	req := s.buildHTTPHookRequest(contract.PhaseFeedbackAfter, r, principal, payload)
	req.SessionID = sessID
	_, _ = s.hooks.RunPhase(r.Context(), req)
}

// runFeedbackError runs PhaseFeedbackOnError best-effort when feedback validation or concurrency fails.
func (s *Server) runFeedbackError(r *http.Request, principal contract.Principal, sessID string, basePayload map[string]any, status int, errMsg string) {
	if s.hooks == nil {
		return
	}
	payload := shallowCopyMap(basePayload)
	payload["status_code"] = status
	payload["error"] = sanitizeFeedbackErrorText(status, errMsg)
	req := s.buildHTTPHookRequest(contract.PhaseFeedbackOnError, r, principal, payload)
	req.SessionID = sessID
	_, _ = s.hooks.RunPhase(r.Context(), req)
}

// sanitizeFeedbackErrorText replaces raw internal or multi-line error strings with safe status-derived messages.
func sanitizeFeedbackErrorText(status int, errMsg string) string {
	// Always mask server-side failures so storage or driver errors never leak to hooks or clients.
	if status >= http.StatusInternalServerError {
		return "internal error"
	}
	trimmed := strings.TrimSpace(errMsg)
	// Supply a neutral fallback when no error message was provided.
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
		return "feedback error"
	}
	return trimmed
}

// hasOnlineEvalTarget reports whether at least one online evaluation hook, policy registry, deferred queue, capture sink, or exporter is configured.
func (s *Server) hasOnlineEvalTarget() bool {
	return s.evaluator != nil || s.hooks != nil || s.evalPolicies != nil || s.evalDeferred != nil || s.evalLocalCapture != nil || s.evalExporter != nil
}

// maybeRunOnlineEval honors env kill-switches, runs PhaseOnlineEval and PolicyRegistry, enqueues deferred work, and records local captures.
func (s *Server) maybeRunOnlineEval(ctx context.Context, principal contract.Principal, runID, sessionID string, input any, res contract.RunResult) {
	s.maybeRunOnlineEvalWithObservations(ctx, principal, runID, sessionID, input, res, nil)
}

// maybeRunOnlineEvalWithObservations executes online evals for both completed and failed turns, including tool observations.
func (s *Server) maybeRunOnlineEvalWithObservations(ctx context.Context, principal contract.Principal, runID, sessionID string, input any, res contract.RunResult, observations []evals.ToolObservation) {
	// Evaluate both completed and failed terminal turns so Selector.AlwaysCaptureFail fires on failures.
	if (res.Status != contract.StatusDone && res.Status != contract.StatusFailed) || !s.hasOnlineEvalTarget() {
		return
	}
	envCfg := evals.LoadEnvConfig()
	// Honor the process-wide HARNEST_EVAL_ONLINE kill-switch before running hooks, policies, or captures.
	if !envCfg.OnlineEnabled {
		return
	}
	detached := context.WithoutCancel(ctx)
	ev := s.buildOnlineEvalEvent(principal, runID, sessionID, res, observations)
	// Submit only admitted terminal turns after checking the global kill switch.
	s.evaluator.Submit(ev)
	s.runOnlineEvalPolicies(detached, envCfg, ev, principal, runID, sessionID, res)
	s.runOnlineEvalHook(detached, principal, runID, sessionID, input, res, ev.Outcome)
}

// onlineEvalOutcome maps a terminal contract.Status onto the canonical online eval outcome label.
func onlineEvalOutcome(status contract.Status) string {
	if status == contract.StatusFailed {
		return "failed"
	}
	return "completed"
}

// buildOnlineEvalEvent constructs the evals.OnlineEvent offered to PolicyRegistry, DeferredQueue, and LocalCaptureStore.
func (s *Server) buildOnlineEvalEvent(principal contract.Principal, runID, sessionID string, res contract.RunResult, observations []evals.ToolObservation) evals.OnlineEvent {
	meta := map[string]any{
		"output_text": res.Text,
	}
	if res.ErrorMessage != "" {
		meta["error"] = res.ErrorMessage
	}
	return evals.OnlineEvent{
		EventID:      newRandomID("evalev_"),
		Agent:        s.doc.Metadata.Name,
		ResponseID:   runID,
		SessionID:    sessionID,
		UserID:       principal.UserID,
		Outcome:      onlineEvalOutcome(res.Status),
		Observations: observations,
		Metadata:     meta,
		OccurredAt:   time.Now().UTC(),
	}
}

// runOnlineEvalPolicies runs s.evalPolicies.Process and EvaluateToolObservations when wired, or records direct captures.
func (s *Server) runOnlineEvalPolicies(ctx context.Context, envCfg evals.EnvConfig, ev evals.OnlineEvent, principal contract.Principal, runID, sessionID string, res contract.RunResult) {
	// Run registered ToolCallPolicies over observed tool calls whenever a registry is attached.
	if s.evalPolicies != nil && len(ev.Observations) > 0 {
		if toolScores, err := s.evalPolicies.EvaluateToolObservations(ctx, ev.Observations); err == nil && len(toolScores) > 0 {
			ev.Metadata["tool_observations"] = toolScores
		}
	}
	// Without any registered turn-level online policies, record directly to LocalCaptureStore when capture is enabled and sampled.
	if s.evalPolicies == nil || !s.evalPolicies.HasOnlinePolicies() {
		fields := map[string]any{
			"output_text": res.Text,
			"outcome":     ev.Outcome,
		}
		if s.appendSampledLocalCapture(envCfg, ev, fields) {
			s.exportOnlineEvalCapture(ctx, ev, fields)
		}
		return
	}
	decisions, _ := s.evalPolicies.Process(ctx, ev)
	for _, dec := range decisions {
		s.applyOnlinePolicyDecision(ctx, envCfg, dec, ev, principal, runID, sessionID, res)
	}
}

// applyOnlinePolicyDecision routes a single PolicyDecision to EvalCaptureStore, DeferredQueue, LocalCaptureStore, or EvaluationExporter.
func (s *Server) applyOnlinePolicyDecision(ctx context.Context, envCfg evals.EnvConfig, dec evals.PolicyDecision, ev evals.OnlineEvent, principal contract.Principal, runID, sessionID string, res contract.RunResult) {
	switch dec.Mode {
	case evals.PolicyModeDefer:
		// Enqueue deferred policy decisions when a DeferredQueue is configured.
		if s.evalDeferred != nil {
			s.evalDeferred.Enqueue(dec.PolicyName, dec.PolicyVersion, ev)
		}
	case evals.PolicyModeCapture:
		fields := map[string]any{
			"policy":         dec.PolicyName,
			"policy_version": dec.PolicyVersion,
			"mode":           dec.Mode,
			"output_text":    res.Text,
			"outcome":        ev.Outcome,
		}
		if s.appendSampledLocalCapture(envCfg, ev, fields) {
			s.evalPolicies.RecordPersisted()
			s.exportOnlineEvalCapture(ctx, ev, fields)
		}
	case evals.PolicyModeEvaluate:
		s.persistOnlineEvalPolicyScores(ctx, dec, ev, principal, runID, sessionID)
	}
}

// persistOnlineEvalPolicyScores saves synchronous policy scores to EvalCaptureStore and exports the capture event.
func (s *Server) persistOnlineEvalPolicyScores(ctx context.Context, dec evals.PolicyDecision, ev evals.OnlineEvent, principal contract.Principal, runID, sessionID string) {
	if len(dec.Scores) == 0 || s.evals == nil {
		return
	}
	meta := nonNilMapCopy(dec.Metadata)
	meta["policy"] = dec.PolicyName
	meta["policy_version"] = dec.PolicyVersion
	meta["mode"] = dec.Mode
	err := s.evals.Save(ctx, contract.EvalCaptureRecord{
		ID:         newRandomID("eval_"),
		ResponseID: runID,
		SessionID:  sessionID,
		UserID:     principal.UserID,
		Outcome:    ev.Outcome,
		Scores:     nonNilMapCopy(dec.Scores),
		Metadata:   meta,
		CreatedAt:  time.Now().UTC(),
	})
	if err == nil {
		s.evalPolicies.RecordPersisted()
		s.exportOnlineEvalCapture(ctx, ev, map[string]any{
			"policy":         dec.PolicyName,
			"policy_version": dec.PolicyVersion,
			"mode":           dec.Mode,
			"outcome":        ev.Outcome,
			"scores":         nonNilMapCopy(dec.Scores),
		})
	}
}

// exportOnlineEvalCapture delivers a recorded online evaluation capture to s.evalExporter when configured.
func (s *Server) exportOnlineEvalCapture(ctx context.Context, ev evals.OnlineEvent, fields map[string]any) {
	if s.evalExporter == nil {
		return
	}
	payload := nonNilMapCopy(fields)
	payload["agent"] = ev.Agent
	payload["response_id"] = ev.ResponseID
	payload["session_id"] = ev.SessionID
	payload["user_id"] = ev.UserID
	payload["outcome"] = ev.Outcome
	_ = evals.DeliverExport(ctx, s.evalExporter, evals.ExportEvent{
		EventID:    ev.EventID,
		Kind:       "online_eval_capture",
		Payload:    payload,
		OccurredAt: ev.OccurredAt,
	}, 2, 10*time.Millisecond)
}

// appendSampledLocalCapture writes a redacted CaptureRecord when s.evalLocalCapture is wired and capture env controls admit it.
func (s *Server) appendSampledLocalCapture(envCfg evals.EnvConfig, ev evals.OnlineEvent, fields map[string]any) bool {
	// Respect HARNEST_EVAL_CAPTURE kill-switch and missing LocalCaptureStore.
	if s.evalLocalCapture == nil || !envCfg.CaptureEnabled {
		return false
	}
	sel := evals.Selector{SampleRate: envCfg.CaptureSampleRate, AlwaysCaptureFail: true}
	// Enforce runtime HARNEST_EVAL_CAPTURE_SAMPLE_RATE deterministically while always capturing failures.
	if !sel.ShouldCapture(ev.ResponseID, ev.Outcome) {
		return false
	}
	_, err := s.evalLocalCapture.Append(evals.CaptureRecord{
		Agent:      ev.Agent,
		ResponseID: ev.ResponseID,
		SessionID:  ev.SessionID,
		UserID:     ev.UserID,
		Outcome:    ev.Outcome,
		Fields:     fields,
		CreatedAt:  ev.OccurredAt,
	})
	return err == nil
}

// runOnlineEvalHook executes PhaseOnlineEval and persists returned scores to EvalCaptureStore when hooks are configured.
func (s *Server) runOnlineEvalHook(ctx context.Context, principal contract.Principal, runID, sessionID string, input any, res contract.RunResult, outcome string) {
	// Skip hook dispatch when no HookExecutor is wired.
	if s.hooks == nil {
		return
	}
	resp, err := s.hooks.RunPhase(ctx, contract.HookRequest{
		Phase:        contract.PhaseOnlineEval,
		Framework:    "harnest",
		AgentName:    s.doc.Metadata.Name,
		InvocationID: runID,
		SessionID:    sessionID,
		Principal:    principal,
		Payload: map[string]any{
			"response_id": runID,
			"session_id":  sessionID,
			"input":       input,
			"output_text": res.Text,
			"text":        res.Text,
			"output":      res.Output,
			"status":      outcome,
		},
	})
	// Persist scored online evaluation results when scores were produced and an EvalCaptureStore is wired.
	if err == nil && len(resp.Scores) > 0 && s.evals != nil {
		saveErr := s.evals.Save(ctx, contract.EvalCaptureRecord{
			ID:         newRandomID("eval_"),
			ResponseID: runID,
			SessionID:  sessionID,
			UserID:     principal.UserID,
			Outcome:    outcome,
			Scores:     nonNilMapCopy(resp.Scores),
			Metadata:   nonNilMapCopy(resp.Payload),
			CreatedAt:  time.Now().UTC(),
		})
		// Export only committed scores, independently of the optional policy registry.
		if saveErr == nil {
			s.exportOnlineEvalCapture(ctx, evals.OnlineEvent{EventID: newRandomID("eval_"), ResponseID: runID, SessionID: sessionID, UserID: principal.UserID, Agent: s.doc.Metadata.Name, Outcome: outcome, OccurredAt: time.Now().UTC()}, map[string]any{"scores": resp.Scores})
		}
		if saveErr == nil && s.evalPolicies != nil {
			s.evalPolicies.RecordPersisted()
		}
	}
}

// resolveHookErrorStatus picks an explicit >=400 hook status code, 500 on Go error, or defaultStatus otherwise.
func resolveHookErrorStatus(code int, err error, defaultStatus int) int {
	if code >= http.StatusBadRequest {
		return code
	}
	if err != nil {
		return http.StatusInternalServerError
	}
	return defaultStatus
}

// hookFailureDetail extracts a descriptive error string from HookResponse.Error or a Go error.
func hookFailureDetail(resp contract.HookResponse, err error) string {
	if resp.Error != "" {
		return resp.Error
	}
	if err != nil {
		return err.Error()
	}
	return ""
}
