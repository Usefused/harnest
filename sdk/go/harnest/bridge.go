// Local HTTP runtime bridge handlers (--serve-app) for tools, hooks, model streaming, skills, telemetry, sandboxes, and custom routes.
package harnest

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// AppBridgeTokenEnv names the environment variable holding the shared loopback Bearer token for --serve-app.
const AppBridgeTokenEnv = "HARNEST_APP_BRIDGE_TOKEN"

// registerBridgeRoutes wires all --serve-app endpoints onto mux.
func (s *AppServer) registerBridgeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("POST /tool/execute", s.handleToolExecute)
	mux.HandleFunc("POST /tool/resume", s.handleToolResume)
	mux.HandleFunc("POST /hook/run", s.handleHookRun)
	mux.HandleFunc("POST /model/stream", s.handleModelStream)
	mux.HandleFunc("POST /credential/resolve", s.handleCredentialResolve)
	mux.HandleFunc("POST /skill/list", s.handleSkillList)
	mux.HandleFunc("POST /skill/load", s.handleSkillLoad)
	mux.HandleFunc("POST /skill/resource", s.handleSkillResource)
	mux.HandleFunc("POST /telemetry/export", s.handleTelemetryExport)
	mux.HandleFunc("POST /sandbox/run", s.handleSandboxRun)
	mux.HandleFunc("/custom-route/", s.handleCustomRoute)
	mux.HandleFunc("POST /shutdown", s.handleShutdown)
	s.registerStoreBridgeRoutes(mux)
}

// withBridgeAuth wraps next with constant-time Bearer token enforcement when token is non-empty.
func withBridgeAuth(token string, next http.Handler) http.Handler {
	// Skip auth wrapper when HARNEST_APP_BRIDGE_TOKEN is unset or empty.
	if token == "" {
		return next
	}
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actual := []byte(strings.TrimSpace(r.Header.Get("Authorization")))
		// Reject missing or mismatched Bearer tokens in constant time.
		if subtle.ConstantTimeCompare(actual, expected) != 1 {
			writeBridgeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleHealthz returns a lightweight readiness check payload.
func (s *AppServer) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleToolExecute executes a registered Go tool, task, or cron unit via POST /tool/execute.
func (s *AppServer) handleToolExecute(w http.ResponseWriter, r *http.Request) {
	var req BridgeToolExecuteRequest
	// Reject malformed JSON tool invocation payloads with HTTP 400.
	if !decodeBridgeJSON(w, r, &req) {
		return
	}
	res := s.units.Execute(r.Context(), req)
	writeBridgeJSON(w, http.StatusOK, res)
}

// handleToolResume resumes a suspended Go tool's OnResume callback via POST /tool/resume.
func (s *AppServer) handleToolResume(w http.ResponseWriter, r *http.Request) {
	var req BridgeToolResumeRequest
	// Reject malformed JSON resume payloads with HTTP 400.
	if !decodeBridgeJSON(w, r, &req) {
		return
	}
	res := s.units.Resume(r.Context(), req)
	writeBridgeJSON(w, http.StatusOK, res)
}

// handleHookRun executes ordered lifecycle hooks for a phase via POST /hook/run.
func (s *AppServer) handleHookRun(w http.ResponseWriter, r *http.Request) {
	// The callback stays out of HookRequest, so listeners never see its token.
	var req struct {
		HookRequest
		CallbackURL   string `json:"callback_url"`
		CallbackToken string `json:"callback_token"`
	}
	// Reject malformed JSON hook requests with HTTP 400.
	if !decodeBridgeJSON(w, r, &req) {
		return
	}
	ctx := s.units.withHookHost(r.Context(), req.HookRequest, req.CallbackURL, req.CallbackToken)
	resp := s.reg.RunHookPhase(ctx, req.HookRequest)
	writeBridgeJSON(w, http.StatusOK, resp)
}

// handleModelStream streams NDJSON LLM events using the model's custom ModelLifecycle via POST /model/stream.
func (s *AppServer) handleModelStream(w http.ResponseWriter, r *http.Request) {
	var req ModelStreamRequest
	// Reject malformed JSON model stream payloads before switching to NDJSON streaming headers.
	if !decodeBridgeJSON(w, r, &req) {
		return
	}
	model, err := s.resolveStreamModel(req.ModelID, req.Model)
	// Return HTTP 500 when a registered custom ModelProvider fails to build the inline model config.
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Return HTTP 404 when no matching model was registered or supplied.
	if model == nil {
		writeBridgeError(w, http.StatusNotFound, fmt.Sprintf("model %q is not registered", req.ModelID))
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	var writeMu sync.Mutex
	flusher, _ := w.(http.Flusher)
	writeEvent := func(ev ModelStreamEvent) {
		writeMu.Lock()
		defer writeMu.Unlock()
		encoded, err := json.Marshal(ev)
		// Skip unserializable events defensively.
		if err != nil {
			return
		}
		_, _ = w.Write(append(encoded, '\n'))
		// Flush immediately so incremental tokens reach the runtime without buffering.
		if flusher != nil {
			flusher.Flush()
		}
	}

	res, err := model.Stream(r.Context(), req, writeEvent)
	// Emit terminal error event line when upstream streaming or lifecycle hooks fail.
	if err != nil {
		writeEvent(ModelStreamEvent{
			Type:  "error",
			Error: err.Error(),
			Data:  map[string]any{"error": err.Error()},
		})
		return
	}
	writeEvent(ModelStreamEvent{
		Type:   "done",
		Result: &res,
	})
}

// resolveStreamModel resolves a registered *Model, custom ModelProvider, or ephemeral inline ModelConfig.
func (s *AppServer) resolveStreamModel(modelID string, inline *ModelConfig) (*Model, error) {
	targetID := strings.TrimSpace(modelID)
	// Default empty model_id to "default".
	if targetID == "" {
		targetID = "default"
	}
	s.reg.mu.RLock()
	found := s.reg.models[targetID]
	// Fall back to the single registered model when only one exists.
	if found == nil && len(s.reg.models) == 1 {
		for _, m := range s.reg.models {
			// Background models have their own address and key, so a conversation must never reach one by accident.
			if !s.reg.isRoleModel(m) {
				found = m
			}
		}
	}
	s.reg.mu.RUnlock()

	// Return registered model immediately when present in registry.
	if found != nil {
		return found, nil
	}
	// Delegate inline configs to a registered custom ModelProvider matching inline.Provider when available.
	if inline != nil {
		if provider, ok := s.reg.ModelProvider(inline.Provider); ok {
			return provider.BuildModel(*inline)
		}
		return &Model{cfg: normalizeModelConfig(*inline)}, nil
	}
	return nil, nil
}

// handleCredentialResolve resolves an ephemeral credential via POST /credential/resolve.
func (s *AppServer) handleCredentialResolve(w http.ResponseWriter, r *http.Request) {
	var req CredentialRequest
	// Reject malformed credential resolution payloads.
	if !decodeBridgeJSON(w, r, &req) {
		return
	}
	s.reg.mu.RLock()
	scopedProvider := s.reg.scopedCredentialProvider
	provider := s.reg.credentialProvider
	s.reg.mu.RUnlock()
	// Prefer scoped opaque Credential provider when registered so callers receive full identity metadata.
	if scopedProvider != nil {
		cred, err := scopedProvider(r.Context(), req)
		if err != nil {
			writeBridgeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"credential": cred.Reveal()})
		return
	}
	// Fail explicitly when no CredentialProvider was registered.
	if provider == nil {
		writeBridgeError(w, http.StatusNotFound, "credential provider is not registered")
		return
	}
	audience := firstString(req.Audience, req.Name)
	cred, err := provider(r.Context(), audience, req.Scopes, req.Principal)
	// Surface credential resolution failures as HTTP 500 errors.
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeBridgeJSON(w, http.StatusOK, map[string]any{"credential": cred})
}

// lookupSkillSource retrieves a named SkillSource from the registry or writes HTTP 404.
func (s *AppServer) lookupSkillSource(w http.ResponseWriter, name string) (SkillSource, bool) {
	s.reg.mu.RLock()
	src := s.reg.skillSources[strings.TrimSpace(name)]
	s.reg.mu.RUnlock()
	// Report missing skill sources with HTTP 404.
	if src == nil {
		writeBridgeError(w, http.StatusNotFound, fmt.Sprintf("skill source %q is not registered", name))
		return nil, false
	}
	return src, true
}

// dispatchSkillJSON decodes a typed JSON request, resolves its named SkillSource, invokes run, and writes JSON or HTTP 500.
func dispatchSkillJSON[Req any](s *AppServer, w http.ResponseWriter, r *http.Request, sourceOf func(Req) string, run func(SkillSource, Req) (any, error)) {
	var req Req
	// Reject malformed skill request payloads with HTTP 400.
	if !decodeBridgeJSON(w, r, &req) {
		return
	}
	src, ok := s.lookupSkillSource(w, sourceOf(req))
	// Stop immediately when lookupSkillSource already wrote an HTTP 404 response.
	if !ok {
		return
	}
	res, err := run(src, req)
	// Surface SkillSource failures as HTTP 500 responses.
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeBridgeJSON(w, http.StatusOK, res)
}

// handleSkillList lists paginated skills from a registered SkillSource via POST /skill/list.
func (s *AppServer) handleSkillList(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		Source string `json:"source"`
		Query  string `json:"query"`
		Cursor string `json:"cursor"`
		Limit  int    `json:"limit"`
	}
	dispatchSkillJSON(s, w, r, func(req reqType) string { return req.Source }, func(src SkillSource, req reqType) (any, error) {
		return src.ListSkills(r.Context(), req.Query, req.Cursor, req.Limit)
	})
}

// handleSkillLoad loads one full SkillDocument from a registered SkillSource via POST /skill/load.
func (s *AppServer) handleSkillLoad(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		Source  string `json:"source"`
		ID      string `json:"id"`
		Version string `json:"version"`
	}
	dispatchSkillJSON(s, w, r, func(req reqType) string { return req.Source }, func(src SkillSource, req reqType) (any, error) {
		return src.LoadSkill(r.Context(), req.ID, req.Version)
	})
}

// handleSkillResource loads one supporting file from a registered SkillSource via POST /skill/resource.
func (s *AppServer) handleSkillResource(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		Source  string `json:"source"`
		ID      string `json:"id"`
		Path    string `json:"path"`
		Version string `json:"version"`
	}
	dispatchSkillJSON(s, w, r, func(req reqType) string { return req.Source }, func(src SkillSource, req reqType) (any, error) {
		return src.LoadSkillResource(r.Context(), req.ID, req.Path, req.Version)
	})
}

// handleTelemetryExport forwards completed tracing spans to a registered SpanExporter via POST /telemetry/export.
func (s *AppServer) handleTelemetryExport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Spans []ExportedSpan `json:"spans"`
	}
	// Reject malformed telemetry export payloads.
	if !decodeBridgeJSON(w, r, &req) {
		return
	}
	s.reg.mu.RLock()
	exporter := s.reg.telemetryExporter
	s.reg.mu.RUnlock()
	// Report HTTP 404 when no SpanExporter was configured.
	if exporter == nil {
		writeBridgeError(w, http.StatusNotFound, "telemetry exporter is not registered")
		return
	}
	// Surface span export errors as HTTP 500 responses.
	if err := exporter.ExportSpans(r.Context(), req.Spans); err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleSandboxRun executes code inside a registered SandboxProvider via POST /sandbox/run.
func (s *AppServer) handleSandboxRun(w http.ResponseWriter, r *http.Request) {
	var req SandboxRequest
	// Reject malformed sandbox requests.
	if !decodeBridgeJSON(w, r, &req) {
		return
	}
	s.reg.mu.RLock()
	provider := s.reg.sandboxProviders[strings.TrimSpace(req.Name)]
	s.reg.mu.RUnlock()
	// Report HTTP 404 when named sandbox provider is absent.
	if provider == nil {
		writeBridgeError(w, http.StatusNotFound, fmt.Sprintf("sandbox provider %q is not registered", req.Name))
		return
	}
	res, err := provider(r.Context(), req)
	// Surface sandbox execution errors as HTTP 500 responses.
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeBridgeJSON(w, http.StatusOK, res)
}

// handleCustomRoute strips /custom-route and dispatches to HTTP routes registered via RegisterHTTPRoute.
func (s *AppServer) handleCustomRoute(w http.ResponseWriter, r *http.Request) {
	subPath := strings.TrimPrefix(r.URL.Path, "/custom-route")
	// Ensure stripped path always starts with "/" for http.ServeMux routing.
	if !strings.HasPrefix(subPath, "/") {
		subPath = "/" + subPath
	}
	cloned := r.Clone(r.Context())
	cloned.URL = &url.URL{}
	*cloned.URL = *r.URL
	cloned.URL.Path = subPath
	cloned.URL.RawPath = ""
	cloned.RequestURI = subPath
	// Restore caller Authorization header when proxied by goruntime alongside bridge auth.
	if origAuth := r.Header.Get("X-Harnest-Original-Authorization"); origAuth != "" {
		cloned.Header.Set("Authorization", origAuth)
	}
	s.reg.httpMux.ServeHTTP(w, cloned)
}

// handleShutdown closes managed resources and model lifecycles cleanly and schedules HTTP listener shutdown.
func (s *AppServer) handleShutdown(w http.ResponseWriter, r *http.Request) {
	err := s.closeResources(r.Context())
	// Report resource teardown errors while still scheduling server stop.
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		s.triggerAsyncStop()
		return
	}
	writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})
	s.triggerAsyncStop()
}

// decodeBridgeJSON decodes a bounded JSON request body into target or writes an HTTP 400 error response.
func decodeBridgeJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	// Surface I/O stream failures as HTTP 400.
	if err != nil {
		writeBridgeError(w, http.StatusBadRequest, fmt.Sprintf("read request body: %v", err))
		return false
	}
	// Treat empty request bodies as "{}" for zero-argument endpoints.
	if len(strings.TrimSpace(string(raw))) == 0 {
		raw = []byte("{}")
	}
	// Reject syntactically invalid or type-mismatched JSON bodies with HTTP 400.
	if err := json.Unmarshal(raw, target); err != nil {
		writeBridgeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return false
	}
	return true
}

// writeBridgeJSON writes status and JSON-encodes payload onto w.
func writeBridgeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// writeBridgeError writes a standard {"error": message} JSON response with HTTP status.
func writeBridgeError(w http.ResponseWriter, status int, message string) {
	writeBridgeJSON(w, status, map[string]any{"error": message})
}

// AgentResponse carries the output, state delta, and optional error returned by an AgentInvoker call.
type AgentResponse struct {
	AgentName  string         `json:"agent_name,omitempty"`
	SessionID  string         `json:"session_id,omitempty"`
	Text       string         `json:"text,omitempty"`
	Output     any            `json:"output,omitempty"`
	StateDelta map[string]any `json:"state_delta,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// AgentInvoker executes a named peer or subagent inside the active runtime context.
type AgentInvoker interface {
	Invoke(ctx context.Context, agentName string, input any, state map[string]any) (AgentResponse, error)
}

// agentInvokerContextKey is the unexported context key carrying the active AgentInvoker.
type agentInvokerContextKey struct{}

// WithAgentInvoker returns a derived context carrying inv for downstream tool or hook delegation.
func WithAgentInvoker(ctx context.Context, inv AgentInvoker) context.Context {
	return context.WithValue(ctx, agentInvokerContextKey{}, inv)
}

// AgentInvokerFromContext retrieves the active AgentInvoker from ctx, or nil when absent.
func AgentInvokerFromContext(ctx context.Context) AgentInvoker {
	// Return nil safely on nil contexts passed from unit tests.
	if ctx == nil {
		return nil
	}
	inv, _ := ctx.Value(agentInvokerContextKey{}).(AgentInvoker)
	return inv
}
