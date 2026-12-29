// Package httpserver meta routes serve the v0.5.1 /healthz liveness signal and /agent discovery payload.
package httpserver

import (
	"net/http"
)

// mountMetaRoutes registers /healthz and /agent discovery handlers.
func (s *Server) mountMetaRoutes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /agent", s.handleAgentInfo)
}

// handleHealthz returns a dependency-free liveness indicator.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleAgentInfo returns compiled metadata, agent card summary, framework/mode labels, and enabled endpoints.
func (s *Server) handleAgentInfo(w http.ResponseWriter, r *http.Request) {
	// Enforce configured authentication before disclosing discovery metadata.
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	displayName, desc := s.metadataIdentity()
	inSchema, outSchema := s.entrypointSchemas()
	payload := map[string]any{
		"id":                               s.doc.Metadata.Name,
		"name":                             displayName,
		"description":                      desc,
		"entrypoint":                       s.doc.Entrypoint,
		"card":                             s.buildAgentCard(),
		"endpoints":                        s.enabledEndpoints(),
		"resources":                        s.discoveryResources(),
		"inputSchema":                      inSchema,
		"outputSchema":                     outSchema,
		"lifecycleCoverage":                s.lifecycleCoverage(),
		"agentPrincipalProjectionComplete": s.agentPrincipalProjectionComplete(),
		"framework":                        s.discoveryFramework(),
		"mode":                             "managed",
	}
	// Show how many rules are active, without what they contain.
	if s.rules != nil {
		payload["rules"] = s.rules
	}
	// Expose Playground feedback UI capability flag when feedback routes are mounted.
	if s.feedbackEnabled() {
		payload["feedback"] = map[string]any{"playground": true}
	}
	writeJSON(w, http.StatusOK, payload)
}

// discoveryFramework returns the configured entrypoint framework name, defaulting to "harnest".
func (s *Server) discoveryFramework() string {
	if s.framework != "" {
		return s.framework
	}
	return "harnest"
}

// feedbackEnabled reports whether feedback routes are active on this server.
func (s *Server) feedbackEnabled() bool {
	// Respect explicit FeedbackConfig overrides when present.
	if s.feedbackCfg != nil {
		return s.feedbackCfg.Enabled || s.feedbackCfg.TTLSeconds > 0 || len(s.feedbackCfg.Form) > 0
	}
	return s.feedback != nil || s.doc.Runtime.Server.Feedback
}

// onlineEvalEnabled reports whether online evaluation routes are active on this server.
func (s *Server) onlineEvalEnabled() bool {
	// Only mount /evaluations/online when an EvalCaptureStore is actually attached.
	return s.evals != nil
}

// discoveryResources returns advertised OpenAPI discovery resources or an empty slice when disabled.
func (s *Server) discoveryResources() []map[string]any {
	// Emit an empty array when OpenAPI discovery is disabled so clients see a consistent type.
	if !s.doc.Runtime.Server.OpenAPI {
		return []map[string]any{}
	}
	return []map[string]any{
		{"name": "openapi", "path": "/openapi.json", "mediaType": "application/json"},
		{"name": "openapiYaml", "path": "/openapi.yaml", "mediaType": "application/yaml"},
	}
}

// entrypointSchemas returns input and output JSON schemas declared by the compiled entrypoint agent or graph.
func (s *Server) entrypointSchemas() (any, any) {
	// Read input/output schemas from the entrypoint agent definition when present.
	if s.doc.Entrypoint.Kind == "agent" {
		if ag, ok := s.doc.Agents[s.doc.Entrypoint.ID]; ok {
			return ag.InputSchema, ag.OutputSchema
		}
	}
	// Graphs declare only an optional output schema in Agent IR.
	if s.doc.Entrypoint.Kind == "graph" {
		if g, ok := s.doc.Graphs[s.doc.Entrypoint.ID]; ok {
			return nil, g.OutputSchema
		}
	}
	return nil, nil
}

// lifecycleCoverage reports whether HTTP and runtime lifecycle hook execution is wired on this server.
func (s *Server) lifecycleCoverage() map[string]any {
	wired := s.hooks != nil
	return map[string]any{
		"http":    wired,
		"runtime": wired,
		"auth":    s.auth != nil || wired,
	}
}

// agentPrincipalProjectionComplete reports whether server.agentPrincipal enforcement is fully wired.
func (s *Server) agentPrincipalProjectionComplete() bool {
	// Projection is complete when agentPrincipal is not required or when lifecycle hooks can produce a principal grant.
	return !s.agentPrincipalRequired() || s.hooks != nil
}

// metadataIdentity resolves display name and description strings from compiled IR metadata.
func (s *Server) metadataIdentity() (string, string) {
	desc := ""
	// Read optional IR description pointer when set.
	if s.doc.Metadata.Description != nil {
		desc = *s.doc.Metadata.Description
	}
	displayName := s.doc.Metadata.Name
	// Prefer explicit displayName over technical metadata.name when non-empty.
	if s.doc.Metadata.DisplayName != nil && *s.doc.Metadata.DisplayName != "" {
		displayName = *s.doc.Metadata.DisplayName
	}
	return displayName, desc
}

// enabledEndpoints builds the v0.5.1 discovery map matching every currently mounted public HTTP route.
func (s *Server) enabledEndpoints() map[string]string {
	endpoints := map[string]string{
		"healthz":         "/healthz",
		"responses":       "/responses",
		"responseStatus":  "/responses/{responseId}",
		"sessions":        "/sessions",
		"sessionMessages": "/sessions/{sessionId}/messages",
		"approvals":       "/approvals/{approvalId}",
		"clientTools":     "/client-tools/{requestId}",
	}
	s.addProtocolEndpoints(endpoints)
	s.addOptionalStoreEndpoints(endpoints)
	return endpoints
}

// addProtocolEndpoints advertises enabled A2A, AG-UI, live, OpenAPI, and Playground routes.
func (s *Server) addProtocolEndpoints(endpoints map[string]string) {
	// Advertise the well-known Agent Card URL only when runtime.server.a2a is enabled.
	if s.doc.Runtime.Server.A2A {
		endpoints["agentCard"] = "/.well-known/agent-card.json"
	}
	// Advertise canonical v0.5.1 /agui path when AG-UI is enabled.
	if s.doc.Runtime.Server.AGUI {
		endpoints["agui"] = "/agui"
	}
	// Advertise WebSocket live transport when runtime.server.live is enabled.
	if s.doc.Runtime.Server.Live {
		endpoints["live"] = "/live"
	}
	// Advertise OpenAPI schema and viewer routes when runtime.server.openapi is enabled.
	if s.doc.Runtime.Server.OpenAPI {
		endpoints["openapi"] = "/openapi.json"
		endpoints["openapiYaml"] = "/openapi.yaml"
		endpoints["docs"] = "/docs"
		endpoints["redoc"] = "/redoc"
	}
	// Advertise canonical root Playground URL when Playground is active.
	if s.playgroundEnabled() {
		endpoints["playground"] = "/"
	}
}

// addOptionalStoreEndpoints advertises mounted session-scoped assets, feedback, and online eval endpoints.
func (s *Server) addOptionalStoreEndpoints(endpoints map[string]string) {
	// Advertise canonical session-scoped asset upload and item routes when AssetStore is wired.
	if s.assets != nil {
		endpoints["assets"] = "/sessions/{sessionId}/assets"
		endpoints["asset"] = "/sessions/{sessionId}/assets/{assetId}"
	}
	// Advertise canonical response feedback and reviewer inbox routes when feedback is enabled.
	if s.feedbackEnabled() {
		endpoints["feedback"] = "/responses/{responseId}/feedback"
		endpoints["feedbackInbox"] = "/feedback/inbox"
	}
	// Advertise canonical online evaluations route when online evaluations are enabled.
	if s.onlineEvalEnabled() {
		endpoints["onlineEvaluations"] = "/evaluations/online"
	}
	// Advertise user-scoped MCP OAuth 2.1 routes when at least one OAuth MCP server is configured.
	if s.mcpOAuthEnabled() {
		endpoints["mcpOAuthStatus"] = "/mcp/oauth/status"
		endpoints["mcpOAuthServerStatus"] = "/mcp/{server}/oauth/status"
		endpoints["mcpOAuthStart"] = "/mcp/{server}/oauth/start"
		endpoints["mcpOAuthCallback"] = "/mcp/{server}/oauth/callback"
		endpoints["mcpOAuthDisconnect"] = "/mcp/{server}/oauth"
	}
}

// buildAgentCard merges runtime.agentCard (from agent-card.yaml) with compiled IR defaults.
func (s *Server) buildAgentCard() map[string]any {
	displayName, desc := s.metadataIdentity()
	card := cloneCardMap(s.doc.Runtime.AgentCard)
	setCardDefault(card, "name", displayName)
	setCardDefault(card, "description", desc)
	setCardDefault(card, "version", "0.0.0")
	setCardDefault(card, "defaultInputModes", []string{"text"})
	setCardDefault(card, "defaultOutputModes", []string{"text"})
	setCardDefault(card, "capabilities", map[string]any{"streaming": true})
	return card
}

// cloneCardMap shallow-copies an optional map so callers cannot mutate compiled IR state.
func cloneCardMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src)+8)
	for k, v := range src {
		out[k] = v
	}
	return out
}

// setCardDefault populates key only when absent or empty-string in card.
func setCardDefault(card map[string]any, key string, fallback any) {
	val, exists := card[key]
	// Populate missing or nil card attributes with compiled IR defaults.
	if !exists || val == nil {
		card[key] = fallback
		return
	}
	// Replace blank string placeholders with compiled IR defaults.
	if s, ok := val.(string); ok && s == "" {
		card[key] = fallback
	}
}
