// Package httpserver exposes the native Go HTTP, SSE, A2A, AG-UI, and live runtime endpoints.
package httpserver

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	features "harnest.dev/harnest/internal/nativefeatures"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/durability"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/feedback"
	"harnest.dev/harnest/internal/goruntime/telemetry"
)

var embeddedPlayground fs.FS
var mountLive func(*Server)

type ctxKey string

const (
	traceparentCtxKey    ctxKey = "traceparent"
	authPrincipalCtxKey  ctxKey = "auth_principal"
	agentPrincipalCtxKey ctxKey = "agent_principal"
	agentInvokerCtxKey   ctxKey = "agent_invoker"
	a2aJSONRPCCtxKey     ctxKey = "a2a_jsonrpc"
	defaultMaxBody              = 1 << 20
	defaultMaxConc              = 8
	defaultReqTimeout           = 300 * time.Second
)

// AuthFunc authenticates an incoming HTTP request and returns its Principal.
type AuthFunc func(r *http.Request) (contract.Principal, error)

// AgentInvokerFunc invokes the entrypoint agent from a custom HTTP route handler.
type AgentInvokerFunc func(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error)

// UIEventSinkCallback receives live UI event payloads emitted during an active turn.
type UIEventSinkCallback func(ctx context.Context, payload map[string]any) error

// AttachUIEventSinkFunc binds a UIEventSinkCallback onto a turn execution context.
type AttachUIEventSinkFunc func(ctx context.Context, emit UIEventSinkCallback) context.Context

// CustomRoute mounts an application-defined HTTP handler on the runtime mux.
type CustomRoute struct {
	Pattern string
	Handler http.Handler
}

// Config configures the HTTP server around a compiled IR Document and entrypoint Runnable.
type Config struct {
	Document               *agentir.Document
	Runnable               contract.Runnable
	Store                  contract.SessionStore
	Durability             contract.DurabilityStore
	RunCoordinator         *durability.RunCoordinator
	Assets                 contract.AssetStore
	Feedback               contract.FeedbackStore
	DurableFeedbackStore   feedback.DurableFeedbackStore
	FeedbackOutbox         feedback.FeedbackOutbox
	Evals                  contract.EvalCaptureStore
	PolicyRegistry         *evals.PolicyRegistry
	DeferredQueue          *evals.DeferredQueue
	LocalCaptureStore      *evals.LocalCaptureStore
	EvalExporter           evals.EvaluationExporter
	Work                   contract.TaskDispatcher
	Telemetry              contract.TelemetryRecorder
	Hooks                  contract.HookExecutor
	FeedbackConfig         *contract.FeedbackConfig
	ProtectedStateKeys     []string
	ProtectedStatePrefixes []string
	AttachUIEventSink      AttachUIEventSinkFunc
	AgentInvoker           AgentInvokerFunc
	Auth                   AuthFunc
	Governance             any
	Framework              string
	CustomRoutes           []CustomRoute
	PlaygroundFS           fs.FS
	ReloadGeneration       string
	MaxConcurrency         int
	MaxBodyBytes           int64
	RequestTimeout         time.Duration
	AllowRemote            bool
}

// Server serves the Fused Go runtime HTTP API over standard net/http.
type Server struct {
	doc                    *agentir.Document
	runnable               contract.Runnable
	store                  contract.SessionStore
	durability             contract.DurabilityStore
	runCoordinator         *durability.RunCoordinator
	assets                 contract.AssetStore
	feedback               contract.FeedbackStore
	durableFeedback        feedback.DurableFeedbackStore
	feedbackOutbox         feedback.FeedbackOutbox
	evals                  contract.EvalCaptureStore
	evalPolicies           *evals.PolicyRegistry
	evalDeferred           *evals.DeferredQueue
	evalLocalCapture       *evals.LocalCaptureStore
	evalExporter           evals.EvaluationExporter
	work                   contract.TaskDispatcher
	telemetry              contract.TelemetryRecorder
	hooks                  contract.HookExecutor
	feedbackCfg            *contract.FeedbackConfig
	protectedStateKeys     []string
	protectedStatePrefixes []string
	attachUIEventSink      AttachUIEventSinkFunc
	agentInvoker           AgentInvokerFunc
	auth                   AuthFunc
	governance             any
	framework              string
	customRoutes           []CustomRoute
	a2aJSONRPCPaths        map[string]bool
	playgroundFS           fs.FS
	reloadGeneration       string
	allowRemote            bool
	sem                    chan struct{}
	maxBodyBytes           int64
	requestTimeout         time.Duration
	mux                    *http.ServeMux
	traces                 *playgroundTraceStore
	evalRuns               *playgroundEvalRunStore
	runEvents              *responseEventStore
	sessionsMeta           *sessionMetaStore
	sessionAssets          *sessionAssetIndex
	sessionPlugins         *sessionPluginStore
	feedbackState          *feedbackStateStore
	workTracker            *playgroundWorkTracker
}

// New constructs an HTTP Server with core routes and opt-in protocol, storage, and UI surfaces.
func New(cfg Config) (*Server, error) {
	// Require compiled IR document before reading runtime configuration flags.
	if cfg.Document == nil {
		return nil, fmt.Errorf("httpserver requires non-nil IR Document")
	}
	// Require an executable entrypoint Runnable to serve turn requests.
	if cfg.Runnable == nil {
		return nil, fmt.Errorf("httpserver requires non-nil entrypoint Runnable")
	}
	// Reject unsupported A2A card capabilities and gRPC interfaces before serving requests.
	if cfg.Document.Runtime.Server.A2A {
		if err := validateA2ACardCapabilities(cfg.Document.Runtime.AgentCard); err != nil {
			return nil, err
		}
	}
	durStore := cfg.Durability
	// Default to an in-memory DurabilityStore so continuations, runs, and A2A tasks never rely on ad-hoc maps.
	if durStore == nil {
		durStore = durability.NewMemoryStore(nil)
	}
	s := &Server{
		doc:                    cfg.Document,
		runnable:               cfg.Runnable,
		store:                  cfg.Store,
		durability:             durStore,
		runCoordinator:         cfg.RunCoordinator,
		assets:                 cfg.Assets,
		feedback:               cfg.Feedback,
		durableFeedback:        cfg.DurableFeedbackStore,
		feedbackOutbox:         cfg.FeedbackOutbox,
		evals:                  cfg.Evals,
		evalPolicies:           cfg.PolicyRegistry,
		evalDeferred:           cfg.DeferredQueue,
		evalLocalCapture:       cfg.LocalCaptureStore,
		evalExporter:           cfg.EvalExporter,
		work:                   cfg.Work,
		telemetry:              cfg.Telemetry,
		hooks:                  cfg.Hooks,
		feedbackCfg:            resolveStartupFeedbackConfig(cfg.FeedbackConfig, cfg.Hooks, cfg.Document.Metadata.Name),
		protectedStateKeys:     append([]string(nil), cfg.ProtectedStateKeys...),
		protectedStatePrefixes: append([]string(nil), cfg.ProtectedStatePrefixes...),
		attachUIEventSink:      cfg.AttachUIEventSink,
		agentInvoker:           resolveAgentInvoker(cfg),
		auth:                   cfg.Auth,
		governance:             cfg.Governance,
		framework:              cfg.Framework,
		customRoutes:           cfg.CustomRoutes,
		playgroundFS:           resolvePlaygroundFS(cfg),
		reloadGeneration:       resolveReloadGeneration(cfg.ReloadGeneration),
		allowRemote:            cfg.AllowRemote || cfg.Document.Runtime.Server.AllowRemote,
		sem:                    make(chan struct{}, resolveMaxConcurrency(cfg)),
		maxBodyBytes:           resolveMaxBodyBytes(cfg),
		requestTimeout:         resolveRequestTimeout(cfg),
		mux:                    http.NewServeMux(),
		runEvents:              newResponseEventStore(200),
		sessionsMeta:           newSessionMetaStore(),
		sessionAssets:          newSessionAssetIndex(),
		sessionPlugins:         newSessionPluginStore(),
	}
	// An executable with no developer UI must not retain prompts in a trace buffer.
	if s.playgroundEnabled() {
		s.traces = newPlaygroundTraceStore(100)
		s.evalRuns = newPlaygroundEvalRunStore(50)
		s.workTracker = newPlaygroundWorkTracker(cfg.Document)
	}
	if s.feedbackEnabled() {
		s.feedbackState = newFeedbackStateStoreWithConfig(s.feedbackCfg)
	}
	// Fail server construction when custom routes collide with reserved runtime endpoints.
	if err := s.registerRoutes(); err != nil {
		return nil, err
	}
	return s, nil
}

// resolveAgentInvoker preserves an explicit AgentInvoker callback or falls back to cfg.Runnable.Run.
func resolveAgentInvoker(cfg Config) AgentInvokerFunc {
	if cfg.AgentInvoker != nil {
		return cfg.AgentInvoker
	}
	if cfg.Runnable == nil {
		return nil
	}
	return cfg.Runnable.Run
}

// resolvePlaygroundFS falls back to embedded Playground assets when Playground is enabled without an override FS.
func resolvePlaygroundFS(cfg Config) fs.FS {
	// Preserve caller-supplied filesystem overrides (such as custom or test assets).
	if cfg.PlaygroundFS != nil {
		return cfg.PlaygroundFS
	}
	// Fall back to embedded v0.5.1 Playground files when Playground is enabled in IR.
	if cfg.Document != nil && cfg.Document.Runtime.Server.Playground {
		return embeddedPlayground
	}
	return nil
}

// resolveReloadGeneration keeps an explicit supervisor generation or mints a stable server boot ID.
func resolveReloadGeneration(raw string) string {
	trimmed := strings.TrimSpace(raw)
	// Preserve explicit reload supervisor generation tokens verbatim.
	if trimmed != "" {
		return trimmed
	}
	return newRandomID("gen_")
}

// playgroundEnabled reports whether the Playground UI and dev endpoints are active on this server.
func (s *Server) playgroundEnabled() bool {
	return features.Playground && s.doc.Runtime.Server.Playground && s.playgroundFS != nil
}

// resolveMaxConcurrency prefers Config, then IR runtime.server.maxConcurrentRequests, then 8.
func resolveMaxConcurrency(cfg Config) int {
	// Honor explicit Go caller override first.
	if cfg.MaxConcurrency > 0 {
		return cfg.MaxConcurrency
	}
	// Honor IR runtime.server.maxConcurrentRequests when positive.
	if cfg.Document.Runtime.Server.MaxConcurrentRequests != nil && *cfg.Document.Runtime.Server.MaxConcurrentRequests > 0 {
		return *cfg.Document.Runtime.Server.MaxConcurrentRequests
	}
	return defaultMaxConc
}

// resolveMaxBodyBytes prefers explicit Config, then IR runtime.server.maxRequestBytes, then 1 MiB.
func resolveMaxBodyBytes(cfg Config) int64 {
	// Honor explicit Go caller override first.
	if cfg.MaxBodyBytes > 0 {
		return cfg.MaxBodyBytes
	}
	// Honor IR runtime.server.maxRequestBytes when positive.
	if cfg.Document.Runtime.Server.MaxRequestBytes != nil && *cfg.Document.Runtime.Server.MaxRequestBytes > 0 {
		return *cfg.Document.Runtime.Server.MaxRequestBytes
	}
	return defaultMaxBody
}

// resolveRequestTimeout prefers explicit Config, then IR runtime.server.requestTimeoutSeconds, then 300s.
func resolveRequestTimeout(cfg Config) time.Duration {
	// Honor explicit Go caller override first.
	if cfg.RequestTimeout > 0 {
		return cfg.RequestTimeout
	}
	// Honor IR runtime.server.requestTimeoutSeconds when positive.
	if cfg.Document.Runtime.Server.RequestTimeoutSeconds != nil && *cfg.Document.Runtime.Server.RequestTimeoutSeconds > 0 {
		return time.Duration(*cfg.Document.Runtime.Server.RequestTimeoutSeconds * float64(time.Second))
	}
	return defaultReqTimeout
}

// Handler returns the http.Handler wrapped with telemetry, CORS, HTTP lifecycle hooks, and JSON 404 fallback.
func (s *Server) Handler() http.Handler {
	return s.withTelemetry(s.withCORS(s.withHTTPHooks(s.withJSONNotFound(s.mux))))
}

// withJSONNotFound converts ServeMux plain-text 404 replies into canonical JSON error envelopes.
func (s *Server) withJSONNotFound(next *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Return a JSON error body when no route pattern matches the incoming request.
		if _, pattern := next.Handler(r); pattern == "" {
			writeErrorJSON(w, http.StatusNotFound, "Not Found")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ServeHTTP implements http.Handler directly on Server.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Handler().ServeHTTP(w, r)
}

// registerRoutes mounts core routes unconditionally and optional surfaces only when enabled or wired.
func (s *Server) registerRoutes() error {
	s.mountMetaRoutes()
	s.mountSessionRoutes()
	s.mountResponseRoutes()
	s.mountDurabilityRoutes()
	s.mountOptionalProtocolRoutes()
	s.mountOptionalStoreRoutes()
	return s.mountCustomRoutes()
}

// mountOptionalProtocolRoutes registers A2A, AG-UI, Live WS, OpenAPI, and Playground routes when enabled.
func (s *Server) mountOptionalProtocolRoutes() {
	// Mount the Agent Card plus card-declared A2A bindings only when opted in via runtime.server.a2a.
	if features.A2A && s.doc.Runtime.Server.A2A {
		s.mountA2ARoutes()
	}
	// Mount AG-UI SSE endpoint only when opted in via runtime.server.agui.
	if features.AGUI && s.doc.Runtime.Server.AGUI {
		s.mountAGUIRoutes()
	}
	// Mount bidirectional WebSocket live endpoint only when opted in via runtime.server.live.
	if features.Live && s.doc.Runtime.Server.Live {
		mountLive(s)
	}
	// Mount dynamic OpenAPI spec and docs viewer only when opted in via runtime.server.openapi.
	if features.OpenAPI && s.doc.Runtime.Server.OpenAPI {
		s.mountOpenAPIRoutes()
	}
	// Mount embedded playground static assets and dev endpoints when enabled.
	if s.playgroundEnabled() {
		s.mountPlaygroundRoutes()
	}
}

// mountOptionalStoreRoutes registers assets, feedback, and online eval routes when backed or enabled.
func (s *Server) mountOptionalStoreRoutes() {
	// Mount asset upload/download/delete only when an AssetStore is wired.
	if s.assets != nil {
		s.mountAssetRoutes()
	}
	// Mount feedback endpoints when a FeedbackStore is wired or explicitly enabled in IR.
	if features.Feedback && s.feedbackEnabled() {
		s.mountFeedbackRoutes()
	}
	// Mount the online evaluation review endpoint when an EvalCaptureStore is wired or explicitly enabled in IR.
	if features.OnlineEval && s.onlineEvalEnabled() {
		s.mountOnlineEvalRoutes()
	}
}

// statusRecorder captures the HTTP response status code for privacy-safe telemetry attributes.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

// WriteHeader records the status code before delegating to the underlying ResponseWriter.
func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

// Flush forwards SSE flushes to the wrapped ResponseWriter when supported.
func (sr *statusRecorder) Flush() {
	if fl, ok := sr.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

// Hijack forwards raw connection upgrades (such as WebSockets) to the wrapped ResponseWriter.
func (sr *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := sr.ResponseWriter.(http.Hijacker)
	// Return an explicit error if the underlying ResponseWriter cannot hijack sockets.
	if !ok {
		return nil, nil, fmt.Errorf("response writer does not implement http.Hijacker")
	}
	return hj.Hijack()
}

// withTelemetry propagates W3C traceparent headers and wraps requests with TelemetryRecorder spans.
func (s *Server) withTelemetry(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		// Propagate or generate W3C traceparent when telemetry is enabled in IR.
		if s.doc.Runtime.Telemetry.Enabled {
			tp := strings.TrimSpace(r.Header.Get("traceparent"))
			// Mint a valid W3C traceparent header when the caller omitted one.
			if tp == "" {
				tp = generateTraceparent()
			}
			w.Header().Set("traceparent", tp)
			ctx = context.WithValue(ctx, traceparentCtxKey, tp)
			ctx = telemetry.WithTraceparent(ctx, tp)
		}
		// Skip span creation when no TelemetryRecorder is configured.
		if s.telemetry == nil {
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		s.serveWithSpan(w, r.WithContext(ctx), next)
	})
}

// serveWithSpan runs next inside a telemetry span containing only privacy-safe HTTP metadata.
func (s *Server) serveWithSpan(w http.ResponseWriter, r *http.Request, next http.Handler) {
	// Never attach prompts, bodies, query strings, headers, or secrets as span attributes.
	ctx, span := s.telemetry.StartSpan(r.Context(), "http.request", map[string]any{
		"http.method": r.Method,
	})
	defer span.End()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	next.ServeHTTP(rec, r.WithContext(ctx))
	// Prefer the matched route pattern (no path parameter values) when populated by ServeMux.
	if r.Pattern != "" {
		span.SetAttribute("http.route", r.Pattern)
	}
	span.SetAttribute("http.status_code", rec.status)
	if rec.status >= http.StatusInternalServerError {
		span.RecordError(fmt.Errorf("http status %d", rec.status))
	}
}

// traceparentFromContext reads the active traceparent header value if telemetry is enabled.
func traceparentFromContext(ctx context.Context) string {
	val, _ := ctx.Value(traceparentCtxKey).(string)
	return val
}

// generateTraceparent creates a valid W3C trace-context traceparent header.
func generateTraceparent() string {
	var traceID [16]byte
	var spanID [8]byte
	_, _ = rand.Read(traceID[:])
	_, _ = rand.Read(spanID[:])
	return fmt.Sprintf("00-%s-%s-01", hex.EncodeToString(traceID[:]), hex.EncodeToString(spanID[:]))
}

// authenticate resolves the request Principal via context cache, AuthFunc, lifecycle auth hooks, or the default principal.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (contract.Principal, bool) {
	principal, _, ok := s.authenticateWithAgentPrincipal(w, r)
	return principal, ok
}

// authenticateWithAgentPrincipal resolves both the caller Principal and optional refined AgentRuntimePrincipal.
func (s *Server) authenticateWithAgentPrincipal(w http.ResponseWriter, r *http.Request) (contract.Principal, *contract.AgentRuntimePrincipal, bool) {
	// Reuse the principal resolved earlier by HTTP lifecycle middleware so auth hooks execute only once.
	if cached, ok := r.Context().Value(authPrincipalCtxKey).(contract.Principal); ok {
		ap, _ := r.Context().Value(agentPrincipalCtxKey).(*contract.AgentRuntimePrincipal)
		return cached, ap, true
	}
	var p contract.Principal
	// Run configured AuthFunc first when provided.
	if s.auth != nil {
		var err error
		p, err = s.auth(r)
		// Reject invalid or missing credentials with sanitized HTTP 401 without leaking raw errors.
		if err != nil {
			s.writeAuthErrorJSON(w, r, http.StatusUnauthorized, safeAuthErrorMessage(http.StatusUnauthorized))
			return contract.Principal{}, nil, false
		}
	}
	return s.authenticateWithHooks(w, r, p)
}

// acquireSlot acquires a concurrency slot immediately without blocking so saturated servers answer 503.
func (s *Server) acquireSlot(_ context.Context) (func(), bool) {
	select {
	case s.sem <- struct{}{}:
		return func() { <-s.sem }, true
	default:
		return nil, false
	}
}

// writeJSON serializes value as JSON with the given HTTP status code.
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// withRequestTimeout wraps ctx with the configured request timeout when positive.
func (s *Server) withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	// Skip creating a timer when no server-wide request timeout is set.
	if s.requestTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, s.requestTimeout)
}

// checkSessionAccess verifies an existing session belongs to principal, responding 404 on mismatch.
func (s *Server) checkSessionAccess(w http.ResponseWriter, r *http.Request, sessID string, principal contract.Principal) (int, bool) {
	// Skip ownership lookup when store is disabled or request has no session ID.
	if s.store == nil || sessID == "" {
		return 0, true
	}
	rec, err := s.store.GetSession(r.Context(), sessID)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return 0, false
	}
	// Reject access when another principal owns this session ID.
	if rec != nil && rec.UserID != principal.UserID {
		writeErrorJSON(w, http.StatusNotFound, "Session not found")
		return 0, false
	}
	if rec == nil {
		return 0, true
	}
	return len(rec.Messages), true
}

// persistTurnMessages records user/assistant turns for runnables that do not write SessionRecord.Messages themselves.
func (s *Server) persistTurnMessages(ctx context.Context, principal contract.Principal, sessID string, input any, res contract.RunResult, priorCount int) {
	// Skip persistence when no store or session ID is active or when the turn failed.
	if s.store == nil || sessID == "" || res.Status == contract.StatusFailed {
		return
	}
	rec, err := s.store.GetSession(ctx, sessID)
	// Avoid duplicating turns already persisted by the native loop runnable.
	if err != nil || (rec != nil && len(rec.Messages) > priorCount) {
		return
	}
	rec = normalizeSessionForTurn(rec, sessID, principal.UserID)
	appendTurnMessages(rec, input, res)
	s.sessionsMeta.touch(sessID)
	_ = s.store.PutSession(ctx, rec)
}

// normalizeSessionForTurn ensures a SessionRecord has initialized ownership and state before appending messages.
func normalizeSessionForTurn(rec *contract.SessionRecord, sessID, userID string) *contract.SessionRecord {
	if rec == nil {
		return &contract.SessionRecord{ID: sessID, UserID: userID, State: map[string]any{}}
	}
	if rec.UserID == "" {
		rec.UserID = userID
	}
	if rec.State == nil {
		rec.State = map[string]any{}
	}
	return rec
}

// appendTurnMessages appends user input, assistant text, and stateDelta onto rec.
func appendTurnMessages(rec *contract.SessionRecord, input any, res contract.RunResult) {
	if userMsg, ok := formatTurnUserMessage(input); ok {
		rec.Messages = append(rec.Messages, userMsg)
	}
	if res.Text != "" {
		rec.Messages = append(rec.Messages, contract.Message{
			Role:    "assistant",
			Content: []contract.ContentPart{{Type: "text", Text: res.Text}},
		})
	}
	for k, v := range res.StateDelta {
		rec.State[k] = v
	}
}

// formatTurnUserMessage converts a text or multimodal turn input into a canonical user Message when non-empty.
func formatTurnUserMessage(input any) (contract.Message, bool) {
	// Omit blank user messages.
	if input == nil {
		return contract.Message{}, false
	}
	if parts, ok := parseMultimodalParts(input); ok && len(parts) > 0 {
		return contract.Message{Role: "user", Content: parts}, true
	}
	text := stringifyInputValue(input)
	if strings.TrimSpace(text) == "" {
		return contract.Message{}, false
	}
	return contract.Message{
		Role:    "user",
		Content: []contract.ContentPart{{Type: "text", Text: text}},
	}, true
}

// stringifyInputValue converts a string or JSON-serializable input into text.
func stringifyInputValue(input any) string {
	if s, ok := input.(string); ok {
		return s
	}
	raw, _ := json.Marshal(input)
	return string(raw)
}

// parseMultimodalParts converts a JSON array of content part maps into canonical ContentPart values.
func parseMultimodalParts(input any) ([]contract.ContentPart, bool) {
	items, ok := input.([]any)
	if !ok {
		return nil, false
	}
	parts := make([]contract.ContentPart, 0, len(items))
	for _, item := range items {
		if part, ok := decodeContentPart(item); ok {
			parts = append(parts, part)
		}
	}
	return parts, true
}

// decodeContentPart converts a single raw content part value into a contract.ContentPart.
func decodeContentPart(item any) (contract.ContentPart, bool) {
	if s, ok := item.(string); ok && s != "" {
		return contract.ContentPart{Type: "text", Text: s}, true
	}
	m, ok := item.(map[string]any)
	if !ok {
		return contract.ContentPart{}, false
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return contract.ContentPart{}, false
	}
	var part contract.ContentPart
	if err := json.Unmarshal(raw, &part); err != nil {
		return contract.ContentPart{}, false
	}
	if part.Type == "" {
		part.Type = "text"
	}
	return part, true
}

// sessionAssetIndex tracks uploaded asset IDs per session so session deletion cleans up binary blobs.
type sessionAssetIndex struct {
	mu   sync.Mutex
	byID map[string][]string
}

// newSessionAssetIndex creates an empty session-to-asset index.
func newSessionAssetIndex() *sessionAssetIndex {
	return &sessionAssetIndex{byID: map[string][]string{}}
}

// add records assetID as belonging to sessionID.
func (idx *sessionAssetIndex) add(sessionID, assetID string) {
	// Skip blank identifiers defensively.
	if idx == nil || sessionID == "" || assetID == "" {
		return
	}
	idx.mu.Lock()
	idx.byID[sessionID] = append(idx.byID[sessionID], assetID)
	idx.mu.Unlock()
}

// drain removes and returns all asset IDs recorded for sessionID.
func (idx *sessionAssetIndex) drain(sessionID string) []string {
	// Return nil when index is absent or sessionID is empty.
	if idx == nil || sessionID == "" {
		return nil
	}
	idx.mu.Lock()
	ids := idx.byID[sessionID]
	delete(idx.byID, sessionID)
	idx.mu.Unlock()
	return ids
}

// trackSessionAsset records a newly uploaded asset ID for post-delete cleanup.
func (s *Server) trackSessionAsset(sessionID, assetID string) {
	s.sessionAssets.add(sessionID, assetID)
}

// sessionPluginEntry retains validated plugin archive metadata uploaded on POST /sessions.
type sessionPluginEntry struct {
	Name    string
	Files   []string
	Archive []byte
}

// sessionPluginStore holds validated per-session plugin archives in memory until session deletion.
type sessionPluginStore struct {
	mu   sync.Mutex
	byID map[string][]sessionPluginEntry
}

// newSessionPluginStore creates an empty per-session plugin archive store.
func newSessionPluginStore() *sessionPluginStore {
	return &sessionPluginStore{byID: map[string][]sessionPluginEntry{}}
}

// put saves validated plugin entries for sessionID.
func (ps *sessionPluginStore) put(sessionID string, entries []sessionPluginEntry) {
	// Skip empty plugin slices or missing session IDs.
	if ps == nil || sessionID == "" || len(entries) == 0 {
		return
	}
	ps.mu.Lock()
	ps.byID[sessionID] = append([]sessionPluginEntry(nil), entries...)
	ps.mu.Unlock()
}

// get returns a copy of stored plugin entries for sessionID, or nil when absent.
func (ps *sessionPluginStore) get(sessionID string) []sessionPluginEntry {
	// Skip lookup when store is nil or sessionID is empty.
	if ps == nil || sessionID == "" {
		return nil
	}
	ps.mu.Lock()
	entries := ps.byID[sessionID]
	ps.mu.Unlock()
	if len(entries) == 0 {
		return nil
	}
	return append([]sessionPluginEntry(nil), entries...)
}

// delete removes stored plugin archives for sessionID.
func (ps *sessionPluginStore) delete(sessionID string) {
	// Ignore blank session IDs.
	if ps == nil || sessionID == "" {
		return
	}
	ps.mu.Lock()
	delete(ps.byID, sessionID)
	ps.mu.Unlock()
}

// durabilitySessionCleaner is optionally implemented by DurabilityStores that can purge session statuses.
type durabilitySessionCleaner interface {
	DeleteSessionStatuses(ctx context.Context, sessionID, userID string) error
}

// cleanupSessionEntries deletes waits, buffered events, plugin archives, assets, and metadata for a deleted session.
func (s *Server) cleanupSessionEntries(ctx context.Context, sessID, userID string) {
	// Skip cleanup when session ID is blank.
	if sessID == "" {
		return
	}
	s.sessionsMeta.delete(sessID)
	s.sessionPlugins.delete(sessID)
	s.runEvents.deleteSession(sessID)
	s.cleanupSessionAssets(ctx, sessID)
	s.cleanupSessionDurability(ctx, sessID, userID)
}

// cleanupSessionAssets removes tracked binary assets scoped to sessID from the configured AssetStore.
func (s *Server) cleanupSessionAssets(ctx context.Context, sessID string) {
	ids := s.sessionAssets.drain(sessID)
	// Skip asset deletion when no AssetStore is wired or no assets were tracked.
	if s.assets == nil || len(ids) == 0 {
		return
	}
	for _, assetID := range ids {
		_ = s.assets.Delete(ctx, assetID)
	}
}

// cleanupSessionDurability removes pending waits and any optional session-scoped run statuses.
func (s *Server) cleanupSessionDurability(ctx context.Context, sessID, userID string) {
	// Skip durability cleanup when no durability store is configured.
	if s.durability == nil {
		return
	}
	// Purge durable run statuses when the backend implements DeleteSessionStatuses.
	if cleaner, ok := s.durability.(durabilitySessionCleaner); ok {
		_ = cleaner.DeleteSessionStatuses(ctx, sessID, userID)
	}
	waits, err := s.durability.ListWaits(ctx, userID)
	// Ignore wait listing errors during best-effort post-delete cleanup.
	if err != nil {
		return
	}
	for _, w := range waits {
		// Remove only pending continuations scoped to the deleted session.
		if w.SessionID == sessID {
			_ = s.durability.DeleteWait(ctx, w.ContinuationID)
		}
	}
}

// newRandomID generates a prefixed random hex identifier for runs, sessions, and assets.
func newRandomID(prefix string) string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return prefix + hex.EncodeToString(buf[:])
}
