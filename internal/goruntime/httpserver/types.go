// Package httpserver exposes the native Go HTTP, SSE, A2A, and AG-UI runtime endpoints.
package httpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

type ctxKey string

const (
	traceparentCtxKey ctxKey = "traceparent"
	maxCachedEntries         = 1000
	defaultCacheTTL          = time.Hour
)

// AuthFunc authenticates an incoming HTTP request and returns its Principal.
type AuthFunc func(r *http.Request) (contract.Principal, error)

// Config configures the HTTP server around a compiled IR Document and entrypoint Runnable.
type Config struct {
	Document       *agentir.Document
	Runnable       contract.Runnable
	Store          contract.SessionStore
	Auth           AuthFunc
	MaxConcurrency int
	MaxBodyBytes   int64
	RequestTimeout time.Duration
}

// pendingContinuation tracks suspended runs by continuation ID for approval/client-tool HTTP endpoints.
type pendingContinuation struct {
	RunID     string
	SessionID string
	UserID    string
	Reason    string
	State     map[string]any
	CreatedAt time.Time
}

// cachedEntry stores an owner-scoped HTTP response or A2A task with eviction metadata.
type cachedEntry struct {
	UserID    string
	SessionID string
	Payload   map[string]any
	UpdatedAt time.Time
}

// Server serves the Fused Go runtime HTTP API over standard net/http.
type Server struct {
	doc            *agentir.Document
	runnable       contract.Runnable
	store          contract.SessionStore
	auth           AuthFunc
	sem            chan struct{}
	maxBodyBytes   int64
	requestTimeout time.Duration
	mux            *http.ServeMux
	mu             sync.RWMutex
	continuations  map[string]pendingContinuation
	responses      map[string]cachedEntry
	a2aTasks       map[string]cachedEntry
}

// New constructs an HTTP Server with core routes and opt-in A2A/AG-UI/telemetry support.
func New(cfg Config) (*Server, error) {
	if cfg.Document == nil {
		return nil, fmt.Errorf("httpserver requires non-nil IR Document")
	}
	if cfg.Runnable == nil {
		return nil, fmt.Errorf("httpserver requires non-nil entrypoint Runnable")
	}
	maxConc := cfg.MaxConcurrency
	// Default to 64 concurrent in-flight executions when not specified.
	if maxConc <= 0 {
		maxConc = 64
	}
	maxBody := cfg.MaxBodyBytes
	// Default to 4 MiB JSON request limit to prevent unbounded body allocation.
	if maxBody <= 0 {
		maxBody = 4 << 20
	}
	s := &Server{
		doc:            cfg.Document,
		runnable:       cfg.Runnable,
		store:          cfg.Store,
		auth:           cfg.Auth,
		sem:            make(chan struct{}, maxConc),
		maxBodyBytes:   maxBody,
		requestTimeout: cfg.RequestTimeout,
		mux:            http.NewServeMux(),
		continuations:  make(map[string]pendingContinuation),
		responses:      make(map[string]cachedEntry),
		a2aTasks:       make(map[string]cachedEntry),
	}
	s.registerRoutes()
	return s, nil
}

// Handler returns the http.Handler wrapped with telemetry propagation middleware.
func (s *Server) Handler() http.Handler {
	return s.withTelemetry(s.mux)
}

// ServeHTTP implements http.Handler directly on Server.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Handler().ServeHTTP(w, r)
}

// registerRoutes mounts core routes unconditionally and optional protocols only when enabled in IR.
func (s *Server) registerRoutes() {
	s.mountMetaRoutes()
	s.mountSessionRoutes()
	s.mountResponseRoutes()
	// Mount A2A discovery and RPC endpoints only when opted in via runtime.server.a2a.
	if s.doc.Runtime.Server.A2A {
		s.mountA2ARoutes()
	}
	// Mount AG-UI SSE endpoint only when opted in via runtime.server.agui.
	if s.doc.Runtime.Server.AGUI {
		s.mountAGUIRoutes()
	}
}

// withTelemetry propagates or mints W3C traceparent headers when runtime.telemetry.enabled is true.
func (s *Server) withTelemetry(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.doc.Runtime.Telemetry.Enabled {
			next.ServeHTTP(w, r)
			return
		}
		tp := strings.TrimSpace(r.Header.Get("traceparent"))
		// Generate a synthetic W3C traceparent when inbound caller did not supply one.
		if tp == "" {
			tp = generateTraceparent()
		}
		w.Header().Set("traceparent", tp)
		ctx := context.WithValue(r.Context(), traceparentCtxKey, tp)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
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

// authenticate resolves the request Principal via AuthFunc or falls back to default principal.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (contract.Principal, bool) {
	if s.auth == nil {
		return contract.Principal{UserID: "default"}, true
	}
	p, err := s.auth(r)
	if err != nil {
		writeErrorJSON(w, http.StatusUnauthorized, err.Error())
		return contract.Principal{}, false
	}
	if p.UserID == "" {
		p.UserID = "default"
	}
	return p, true
}

// acquireSlot enforces the server concurrency semaphore while respecting client cancellation.
func (s *Server) acquireSlot(ctx context.Context) (func(), bool) {
	select {
	case s.sem <- struct{}{}:
		return func() { <-s.sem }, true
	case <-ctx.Done():
		return nil, false
	}
}

// readJSONObject decodes a bounded JSON object body from an HTTP request.
func (s *Server) readJSONObject(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	defer r.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return nil, false
	}
	if payload == nil {
		writeErrorJSON(w, http.StatusBadRequest, "expected JSON object")
		return nil, false
	}
	return payload, true
}

// writeJSON serializes value as JSON with the given HTTP status code.
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// writeErrorJSON emits a structured error payload with the supplied HTTP status code.
func writeErrorJSON(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]any{"detail": detail, "error": detail})
}

// withRequestTimeout wraps ctx with Config.RequestTimeout when a positive duration is configured.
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

// formatTurnUserMessage converts a turn input value into a canonical user Message when non-empty.
func formatTurnUserMessage(input any) (contract.Message, bool) {
	// Omit blank user messages.
	if input == nil {
		return contract.Message{}, false
	}
	var text string
	if s, ok := input.(string); ok {
		text = s
	} else {
		raw, _ := json.Marshal(input)
		text = string(raw)
	}
	if strings.TrimSpace(text) == "" {
		return contract.Message{}, false
	}
	return contract.Message{
		Role:    "user",
		Content: []contract.ContentPart{{Type: "text", Text: text}},
	}, true
}

// cleanupSessionEntries drops cached continuations, responses, and A2A tasks belonging to a deleted session.
func (s *Server) cleanupSessionEntries(sessID string) {
	// Skip cleanup when session ID is blank.
	if sessID == "" {
		return
	}
	s.mu.Lock()
	for id, c := range s.continuations {
		if c.SessionID == sessID {
			delete(s.continuations, id)
		}
	}
	for id, r := range s.responses {
		if r.SessionID == sessID {
			delete(s.responses, id)
		}
	}
	for id, t := range s.a2aTasks {
		if t.SessionID == sessID {
			delete(s.a2aTasks, id)
		}
	}
	s.mu.Unlock()
}

// evictCachedEntries removes expired entries and trims the oldest record if the map exceeds maxCachedEntries.
func evictCachedEntries(entries map[string]cachedEntry, now time.Time) {
	for id, entry := range entries {
		if now.Sub(entry.UpdatedAt) > defaultCacheTTL {
			delete(entries, id)
		}
	}
	for len(entries) >= maxCachedEntries {
		oldestID := ""
		var oldestTime time.Time
		for id, entry := range entries {
			if oldestID == "" || entry.UpdatedAt.Before(oldestTime) {
				oldestID = id
				oldestTime = entry.UpdatedAt
			}
		}
		delete(entries, oldestID)
	}
}

// evictContinuations removes expired continuations and trims the oldest record if the map exceeds maxCachedEntries.
func evictContinuations(entries map[string]pendingContinuation, now time.Time) {
	for id, entry := range entries {
		if now.Sub(entry.CreatedAt) > defaultCacheTTL {
			delete(entries, id)
		}
	}
	for len(entries) >= maxCachedEntries {
		oldestID := ""
		var oldestTime time.Time
		for id, entry := range entries {
			if oldestID == "" || entry.CreatedAt.Before(oldestTime) {
				oldestID = id
				oldestTime = entry.CreatedAt
			}
		}
		delete(entries, oldestID)
	}
}

// newRandomID generates a prefixed random hex identifier for runs and sessions.
func newRandomID(prefix string) string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return prefix + hex.EncodeToString(buf[:])
}
