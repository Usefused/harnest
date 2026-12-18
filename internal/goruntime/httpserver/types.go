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

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

type ctxKey string

const traceparentCtxKey ctxKey = "traceparent"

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
}

// pendingContinuation tracks suspended runs by continuation ID for approval/client-tool HTTP endpoints.
type pendingContinuation struct {
	RunID     string
	SessionID string
	UserID    string
	Reason    string
	State     map[string]any
}

// Server serves the Fused Go runtime HTTP API over standard net/http.
type Server struct {
	doc           *agentir.Document
	runnable      contract.Runnable
	store         contract.SessionStore
	auth          AuthFunc
	sem           chan struct{}
	maxBodyBytes  int64
	mux           *http.ServeMux
	mu            sync.RWMutex
	continuations map[string]pendingContinuation
	responses     map[string]map[string]any
	a2aTasks      map[string]map[string]any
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
		doc:           cfg.Document,
		runnable:      cfg.Runnable,
		store:         cfg.Store,
		auth:          cfg.Auth,
		sem:           make(chan struct{}, maxConc),
		maxBodyBytes:  maxBody,
		mux:           http.NewServeMux(),
		continuations: make(map[string]pendingContinuation),
		responses:     make(map[string]map[string]any),
		a2aTasks:      make(map[string]map[string]any),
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

// newRandomID generates a prefixed random hex identifier for runs and sessions.
func newRandomID(prefix string) string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return prefix + hex.EncodeToString(buf[:])
}
