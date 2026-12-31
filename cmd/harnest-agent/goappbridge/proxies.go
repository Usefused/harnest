// HTTP runtime bridge proxies for Go tools, lifecycle hooks, credentials, skills, telemetry, sandboxes, and custom routes.
package goappbridge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
)

// wirePrincipal serializes Principal including ephemeral Credentials across the authenticated loopback bridge.
type wirePrincipal struct {
	UserID      string            `json:"user_id,omitempty"`
	Claims      map[string]any    `json:"claims,omitempty"`
	Credentials map[string]string `json:"credentials,omitempty"`
}

// toWirePrincipal converts a runtime contract.Principal into wirePrincipal without dropping Credentials.
func toWirePrincipal(p contract.Principal) wirePrincipal {
	return wirePrincipal{
		UserID:      p.UserID,
		Claims:      p.Claims,
		Credentials: p.Credentials,
	}
}

// toContractPrincipal converts a wirePrincipal back into a runtime contract.Principal.
func toContractPrincipal(p wirePrincipal) contract.Principal {
	return contract.Principal{
		UserID:      p.UserID,
		Claims:      p.Claims,
		Credentials: p.Credentials,
	}
}

// wireNativeGoUnits populates opts.NativeGoTools for all native_go tools, tasks, and inline crons in doc.
func (b *Bridge) wireNativeGoUnits(doc *agentir.Document, opts *goruntime.BuildOptions) {
	// Skip unit registration when no IR document was supplied.
	if doc == nil {
		return
	}
	// Initialize NativeGoTools map lazily before inserting unit proxies.
	if opts.NativeGoTools == nil {
		opts.NativeGoTools = make(map[string]contract.ToolExecutor)
	}
	b.wireNativeGoTools(doc.Tools, opts.NativeGoTools)
	b.wireNativeGoTasksAndCrons(doc.Tasks, doc.Crons, opts.NativeGoTools)
	b.wireNativeGoHookUnits(doc.Hooks, opts)
}

// wireNativeGoTools registers server-executed native_go tools into dst.
func (b *Bridge) wireNativeGoTools(tools map[string]agentir.ToolSpec, dst map[string]contract.ToolExecutor) {
	for id, spec := range tools {
		// Register only server-executed native_go tools.
		if isServerNativeGoTool(spec) {
			b.registerUnitProxy(dst, id, spec.Name, spec.Runtime.Symbol)
		}
	}
}

// isServerNativeGoTool reports whether spec targets native_go execution rather than a client-side tool.
func isServerNativeGoTool(spec agentir.ToolSpec) bool {
	return spec.Runtime.Kind == "native_go" && (spec.Options == nil || !spec.Options.ClientTool)
}

// wireNativeGoTasksAndCrons registers native_go background tasks and inline cron jobs into dst.
func (b *Bridge) wireNativeGoTasksAndCrons(
	tasks map[string]agentir.TaskSpec,
	crons map[string]agentir.CronSpec,
	dst map[string]contract.ToolExecutor,
) {
	for id, spec := range tasks {
		// Register native_go background task units.
		if spec.Runtime.Kind == "native_go" {
			b.registerUnitProxy(dst, id, spec.Name, spec.Runtime.Symbol)
		}
	}
	for id, spec := range crons {
		// Register inline native_go cron units that do not delegate to a separate task.
		if spec.Runtime != nil && spec.Runtime.Kind == "native_go" {
			b.registerUnitProxy(dst, id, spec.Name, spec.Runtime.Symbol)
		}
	}
}

// wireNativeGoHookUnits binds private native_go hook units into opts.HookUnits.
func (b *Bridge) wireNativeGoHookUnits(hooks map[string]agentir.HookUnitSpec, opts *goruntime.BuildOptions) {
	// Skip allocation when no IR hooks map exists.
	if len(hooks) == 0 {
		return
	}
	for id, spec := range hooks {
		// Bind only native_go private hook units onto opts.HookUnits.
		if spec.Runtime.Kind != "native_go" {
			continue
		}
		if opts.HookUnits == nil {
			opts.HookUnits = make(map[string]contract.HookExecutor, len(hooks))
		}
		opts.HookUnits[id] = &hookUnitProxy{
			tool: &toolProxy{bridge: b, symbol: resolveNativeSymbol(id, spec.Name, spec.Runtime.Symbol)},
		}
	}
}

// hookUnitProxy adapts a native_go private hook unit executed via /tool/execute into contract.HookExecutor.
type hookUnitProxy struct {
	tool *toolProxy
}

// RunPhase invokes the private native_go hook unit with req encoded as its JSON input object.
func (h *hookUnitProxy) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	rawReq, _ := json.Marshal(req)
	var inMap map[string]any
	_ = json.Unmarshal(rawReq, &inMap)
	res, err := h.tool.Execute(ctx, contract.ToolCallRequest{
		InvocationID: req.InvocationID,
		CallID:       req.CallID,
		SessionID:    req.SessionID,
		Input:        inMap,
		Principal:    contract.Principal{UserID: req.Principal.UserID, Claims: req.Principal.Claims, Credentials: req.Principal.Credentials},
	})
	// Propagate transport or execution failures directly.
	if err != nil {
		return contract.HookResponse{}, err
	}
	if res.IsErr {
		return contract.HookResponse{Error: res.Error}, nil
	}
	rawOut, _ := json.Marshal(res.Output)
	var resp contract.HookResponse
	_ = json.Unmarshal(rawOut, &resp)
	return resp, nil
}

// registerUnitProxy binds a toolProxy under both its IR map ID and authored Name in dst without replacing pre-bound executors.
func (b *Bridge) registerUnitProxy(dst map[string]contract.ToolExecutor, id, name string, sym *string) {
	// Keep pre-bound executors (such as attached company Pack tools) intact instead of routing them through the app bridge.
	if _, exists := dst[id]; exists {
		return
	}
	proxy := &toolProxy{bridge: b, symbol: resolveNativeSymbol(id, name, sym)}
	dst[id] = proxy
	// Index by authored name as well so direct name lookups match immediately.
	if strings.TrimSpace(name) != "" {
		if _, exists := dst[name]; !exists {
			dst[name] = proxy
		}
	}
}

// resolveNativeSymbol returns the explicit runtime.symbol when present, otherwise name or id.
func resolveNativeSymbol(id, name string, sym *string) string {
	// Prefer explicit runtime.symbol emitted by sdk/go/harnest.
	if sym != nil && strings.TrimSpace(*sym) != "" {
		return strings.TrimSpace(*sym)
	}
	// Fall back to declared unit name when non-empty.
	if strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	return id
}

// toolProxy implements contract.ResumableToolExecutor backed by POST /tool/execute and POST /tool/resume.
type toolProxy struct {
	bridge *Bridge
	symbol string
}

// bridgeUnitContext serializes the same normalized fields as the Python and process workers.
func bridgeUnitContext(ctx context.Context, call contract.ToolCallRequest) map[string]any {
	fields := map[string]any{}
	hostops.PopulateExtendedWireCtx(ctx, call, fields)
	return fields
}

// Execute invokes the Go tool/task/cron inside agent-app via POST /tool/execute.
func (t *toolProxy) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	cbURL, cbTok, release := t.bridge.bindCallback(ctx, call)
	defer release()
	reqBody := map[string]any{
		"invocation_id":  call.InvocationID,
		"call_id":        call.CallID,
		"session_id":     call.SessionID,
		"unit_context":   bridgeUnitContext(ctx, call),
		"name":           t.symbol,
		"input":          nonNilMap(call.Input),
		"principal":      toWirePrincipal(call.Principal),
		"callback_url":   cbURL,
		"callback_token": cbTok,
	}
	var res contract.ToolCallResult
	// Propagate bridge transport errors directly.
	if err := t.bridge.postJSON(ctx, "/tool/execute", reqBody, &res); err != nil {
		return contract.ToolCallResult{}, err
	}
	return res, nil
}

// Resume invokes a suspended Go tool's OnResume callback via POST /tool/resume.
func (t *toolProxy) Resume(
	ctx context.Context,
	call contract.ToolCallRequest,
	approved bool,
	reason string,
	state map[string]any,
) (contract.ToolCallResult, error) {
	cbURL, cbTok, release := t.bridge.bindCallback(ctx, call)
	defer release()
	reqBody := map[string]any{
		"invocation_id":  call.InvocationID,
		"call_id":        call.CallID,
		"session_id":     call.SessionID,
		"unit_context":   bridgeUnitContext(ctx, call),
		"name":           t.symbol,
		"input":          nonNilMap(call.Input),
		"principal":      toWirePrincipal(call.Principal),
		"approved":       approved,
		"reason":         reason,
		"state":          state,
		"callback_url":   cbURL,
		"callback_token": cbTok,
	}
	var res contract.ToolCallResult
	// Propagate bridge transport errors directly.
	if err := t.bridge.postJSON(ctx, "/tool/resume", reqBody, &res); err != nil {
		return contract.ToolCallResult{}, err
	}
	return res, nil
}

type activeCallback struct {
	ctx  context.Context
	call contract.ToolCallRequest
}

// bindCallback associates a private URL with the original context even across processes.
func (b *Bridge) bindCallback(ctx context.Context, call contract.ToolCallRequest) (string, string, func()) {
	url, token := b.ensureCallbackServer()
	// Keep standalone tools on their local handlers when no reverse channel exists.
	if url == "" {
		return "", "", func() {}
	}
	key := rand.Text()
	b.activeCalls.Store(key, activeCallback{ctx, call})
	return url + "?id=" + key, token, func() { b.activeCalls.Delete(key) }
}

// ensureCallbackServer returns the in-memory callback URL or lazily starts an ephemeral loopback HTTP listener.
func (b *Bridge) ensureCallbackServer() (string, string) {
	// Skip reverse callback wiring when no runtime callbacks provider was configured.
	if b.callbacks == nil {
		return "", ""
	}
	// Use zero-TCP in-memory callback routing when running single-process.
	if b.inproc {
		return b.cbServerURL, b.cbServerTok
	}
	b.cbServerOnce.Do(func() {
		tok, err := generateBridgeToken()
		if err != nil {
			return
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return
		}
		srv := &http.Server{
			Handler:           b.reverseCallbackHandler(tok),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() { _ = srv.Serve(ln) }()
		b.cbServerURL = "http://" + ln.Addr().String() + "/callback"
		b.cbServerTok = tok
		b.cbServerStop = func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}
	})
	return b.cbServerURL, b.cbServerTok
}

// reverseCallbackHandler validates callback Bearer tokens and dispatches reverse tool/sandbox/storage calls into goruntime.
func (b *Bridge) reverseCallbackHandler(token string) http.Handler {
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actual := []byte(strings.TrimSpace(r.Header.Get("Authorization")))
		// Reject unauthorized reverse callback calls in constant time.
		if subtle.ConstantTimeCompare(actual, expected) != 1 {
			writeJSONReply(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		b.handleReverseCallbackRequest(w, r)
	})
}

type reverseCallbackPayload struct {
	Op           string         `json:"op"`
	InvocationID string         `json:"invocation_id"`
	SessionID    string         `json:"session_id"`
	CallID       string         `json:"call_id"`
	Principal    wirePrincipal  `json:"principal"`
	Args         map[string]any `json:"args"`
}

// handleReverseCallbackRequest decodes one reverse op from agent-app and forwards it to runtime HarnessCallbacks via hostops.
func (b *Bridge) handleReverseCallbackRequest(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	cb := b.callbacks()
	// Fail cleanly if callbacks are not yet wired.
	if cb == nil {
		writeJSONReply(w, http.StatusServiceUnavailable, map[string]any{"error": "runtime callbacks unavailable"})
		return
	}
	var payload reverseCallbackPayload
	// Reject malformed JSON reverse callback requests.
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&payload); err != nil {
		writeJSONReply(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	value, ok := b.activeCalls.Load(r.URL.Query().Get("id"))
	// A stale worker cannot supply a replacement identity, scope or emitter.
	if !ok {
		writeJSONReply(w, http.StatusForbidden, map[string]any{"error": "expired host callback"})
		return
	}
	active := value.(activeCallback)
	active.call.CronWorker = (&toolProxy{bridge: b, symbol: contract.CronCallbackUnit}).Execute
	val, kind, msg := hostops.Dispatch(active.ctx, cb, active.call, nil, payload.Op, payload.Args)
	// Return structured error envelope preserving the canonical hostops error kind when the operation fails.
	if kind != "" {
		writeJSONReply(w, http.StatusOK, map[string]any{"error": map[string]any{"kind": kind, "message": msg}})
		return
	}
	writeJSONReply(w, http.StatusOK, map[string]any{"ok": val})
}

// writeJSONReply writes status and JSON payload onto w.
func writeJSONReply(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// hookProxy implements contract.HookExecutor and contract.HookPhaseCounter for phases advertised by agent-app.
type hookProxy struct {
	bridge      *Bridge
	phases      map[string]bool
	phaseCounts map[string]int
}

var _ contract.HookPhaseCounter = (*hookProxy)(nil)

// newHookProxy constructs a hookProxy filtering to the phases and counts registered in agent-app.
func newHookProxy(bridge *Bridge, phases []string, counts map[string]int) *hookProxy {
	set := make(map[string]bool, len(phases))
	for _, p := range phases {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			set[trimmed] = true
		}
	}
	var copiedCounts map[string]int
	if len(counts) > 0 {
		copiedCounts = make(map[string]int, len(counts))
		for k, v := range counts {
			copiedCounts[strings.TrimSpace(k)] = v
		}
	}
	return &hookProxy{bridge: bridge, phases: set, phaseCounts: copiedCounts}
}

// HookCount reports how many lifecycle hooks agent-app registered for phase so duplicate critical hooks fail closed.
func (h *hookProxy) HookCount(phase string) int {
	trimmed := strings.TrimSpace(phase)
	// Return explicit count when emitted in capabilities.phaseCounts.
	if h != nil && h.phaseCounts != nil {
		if n, ok := h.phaseCounts[trimmed]; ok {
			return n
		}
	}
	// Fall back to 1 when the phase was advertised without explicit counts metadata.
	if h != nil && h.phases[trimmed] {
		return 1
	}
	return 0
}

// RunPhase executes ordered Go lifecycle hooks via POST /hook/run when req.Phase is registered.
func (h *hookProxy) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	// Skip loopback HTTP round-trips for lifecycle phases that have no Go listeners.
	if !h.phases[req.Phase] {
		return contract.HookResponse{}, nil
	}
	cbURL, cbTok, release := h.bridge.bindCallback(ctx, contract.ToolCallRequest{InvocationID: req.InvocationID, CallID: req.CallID, SessionID: req.SessionID, Principal: req.Principal})
	defer release()
	body := map[string]any{
		"phase":         req.Phase,
		"framework":     req.Framework,
		"agent_name":    req.AgentName,
		"invocation_id": req.InvocationID,
		"session_id":    req.SessionID,
		"call_id":       req.CallID,
		"method":        req.Method,
		"path":          req.Path,
		"headers":       req.Headers,
		"query":         req.Query,
		"metadata":      req.Metadata,
		"state":         req.State,
		"server_state":  req.ServerState,
		"principal":     toWirePrincipal(req.Principal),
		"payload":       req.Payload,
		// A hook may ask the runtime, for example its decision model, as tools can.
		"callback_url":   cbURL,
		"callback_token": cbTok,
	}
	var resp contract.HookResponse
	// Propagate bridge transport failures directly.
	if err := h.bridge.postJSON(ctx, "/hook/run", body, &resp); err != nil {
		return contract.HookResponse{}, err
	}
	return resp, nil
}

// credentialProxy forwards ResolveCredential and ResolveScopedCredential requests to POST /credential/resolve.
type credentialProxy struct {
	bridge *Bridge
}

var _ contract.ScopedCredentialProvider = (*credentialProxy)(nil)

// ResolveCredential resolves an ephemeral credential for audience, scopes, and context session ID inside agent-app.
func (c *credentialProxy) ResolveCredential(
	ctx context.Context,
	audience string,
	scopes []string,
	principal contract.Principal,
) (string, error) {
	var out struct {
		Credential string `json:"credential"`
	}
	payload := map[string]any{
		"name":      audience,
		"audience":  audience,
		"scopes":    scopes,
		"principal": toWirePrincipal(principal),
	}
	// Forward active session ID when attached to ctx so session-scoped providers receive it.
	if sessionID := contract.SessionIDFromContext(ctx); sessionID != "" {
		payload["session_id"] = sessionID
	}
	err := c.bridge.postJSON(ctx, "/credential/resolve", payload, &out)
	return out.Credential, err
}

// ResolveScopedCredential forwards full CredentialRequest metadata across POST /credential/resolve and wraps the secret.
func (c *credentialProxy) ResolveScopedCredential(ctx context.Context, req contract.CredentialRequest) (contract.Credential, error) {
	sessionID := strings.TrimSpace(req.SessionID)
	// Fill session ID from context when callers leave req.SessionID unset.
	if sessionID == "" {
		sessionID = contract.SessionIDFromContext(ctx)
	}
	var out struct {
		Credential string `json:"credential"`
	}
	err := c.bridge.postJSON(ctx, "/credential/resolve", map[string]any{
		"name":          req.Name,
		"audience":      req.Audience,
		"scopes":        req.Scopes,
		"framework":     req.Framework,
		"agent_name":    req.AgentName,
		"invocation_id": req.InvocationID,
		"session_id":    sessionID,
		"principal":     toWirePrincipal(req.Principal),
	}, &out)
	if err != nil {
		return contract.Credential{}, err
	}
	return contract.NewCredential(out.Credential), nil
}

// skillSourceProxy forwards dynamic SkillSource calls to POST /skill/{list,load,resource}.
type skillSourceProxy struct {
	bridge *Bridge
	source string
}

// ListSkills fetches a paginated SkillPage from the named Go SkillSource.
func (s *skillSourceProxy) ListSkills(ctx context.Context, query, cursor string, limit int) (contract.SkillPage, error) {
	var page contract.SkillPage
	err := s.bridge.postJSON(ctx, "/skill/list", map[string]any{
		"source": s.source,
		"query":  query,
		"cursor": cursor,
		"limit":  limit,
	}, &page)
	return page, err
}

// LoadSkill loads one full SkillDocument from the named Go SkillSource.
func (s *skillSourceProxy) LoadSkill(ctx context.Context, id, version string) (contract.SkillDocument, error) {
	var doc contract.SkillDocument
	err := s.bridge.postJSON(ctx, "/skill/load", map[string]any{
		"source":  s.source,
		"id":      id,
		"version": version,
	}, &doc)
	return doc, err
}

// LoadSkillResource loads one supporting skill file from the named Go SkillSource.
func (s *skillSourceProxy) LoadSkillResource(ctx context.Context, id, path, version string) (contract.SkillResource, error) {
	var res contract.SkillResource
	err := s.bridge.postJSON(ctx, "/skill/resource", map[string]any{
		"source":  s.source,
		"id":      id,
		"path":    path,
		"version": version,
	}, &res)
	return res, err
}

// spanExporterProxy forwards completed tracing spans to POST /telemetry/export.
type spanExporterProxy struct {
	bridge *Bridge
}

// ExportSpans delivers spans to the custom Go SpanExporter registered in agent-app.
func (s *spanExporterProxy) ExportSpans(ctx context.Context, spans []contract.ExportedSpan) error {
	// Skip empty span batches without making an HTTP call.
	if len(spans) == 0 {
		return nil
	}
	return s.bridge.postJSON(ctx, "/telemetry/export", map[string]any{"spans": spans}, nil)
}

// Shutdown drains portable exporters explicitly. Native Go exporters flush during POST /shutdown.
func (s *spanExporterProxy) Shutdown(ctx context.Context) error {
	// Portable callbacks do not own the Go App process.
	if s.bridge.provider != nil {
		return s.bridge.provider.invoke(ctx, "telemetry.shutdown", nil, nil, nil)
	}
	return nil
}

// sandboxProxy forwards isolated sandbox runs to POST /sandbox/run.
type sandboxProxy struct {
	bridge *Bridge
	name   string
}

// Run executes req inside the named custom Go SandboxProvider in agent-app.
func (s *sandboxProxy) Run(ctx context.Context, req contract.SandboxRunRequest) (contract.SandboxRunResult, error) {
	// Default empty sandbox name to this provider's registered identifier.
	if strings.TrimSpace(req.Name) == "" {
		req.Name = s.name
	}
	var res contract.SandboxRunResult
	err := s.bridge.postJSON(ctx, "/sandbox/run", req, &res)
	return res, err
}

// customRouteHandler forwards custom HTTP routes registered via harnest.RegisterHTTPRoute to /custom-route/... on agent-app.
func (b *Bridge) customRouteHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetURL := b.buildCustomRouteTargetURL(r)
		proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
		// Report request construction failures cleanly as HTTP 502.
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		copyProxyRequestHeaders(proxyReq.Header, r.Header, b.token)
		resp, err := b.streamClient.Do(proxyReq)
		// Report upstream worker transport errors as HTTP 502.
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		copyProxyResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
}

// buildCustomRouteTargetURL prefixes r.URL.Path with /custom-route and preserves any query string.
func (b *Bridge) buildCustomRouteTargetURL(r *http.Request) string {
	path := r.URL.Path
	// Ensure path always begins with a leading slash.
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	target := b.baseURL + "/custom-route" + path
	// Preserve raw query parameters verbatim when present.
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	return target
}

// copyProxyRequestHeaders copies incoming headers while preserving caller Authorization under X-Harnest-Original-Authorization.
func copyProxyRequestHeaders(dst, src http.Header, bridgeToken string) {
	copyProxyResponseHeaders(dst, src)
	// Preserve any caller-supplied Authorization header so custom Go routes can inspect it.
	if orig := src.Get("Authorization"); orig != "" {
		dst.Set("X-Harnest-Original-Authorization", orig)
	}
	dst.Set("Authorization", "Bearer "+bridgeToken)
}

// copyProxyResponseHeaders forwards response headers returned by a custom Go HTTP route back to the client.
func copyProxyResponseHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

// nonNilMap returns m when non-nil or an empty map so JSON marshaling never emits null input objects.
func nonNilMap(m map[string]any) map[string]any {
	// Normalize nil maps to empty objects.
	if m == nil {
		return map[string]any{}
	}
	return m
}
