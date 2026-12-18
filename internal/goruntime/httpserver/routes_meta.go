// Package httpserver exposes the native Go HTTP, SSE, A2A, and AG-UI runtime endpoints.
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

// handleAgentInfo returns compiled metadata, agent card summary, and enabled endpoints.
func (s *Server) handleAgentInfo(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(w, r); !ok {
		return
	}
	desc := ""
	if s.doc.Metadata.Description != nil {
		desc = *s.doc.Metadata.Description
	}
	displayName := s.doc.Metadata.Name
	if s.doc.Metadata.DisplayName != nil && *s.doc.Metadata.DisplayName != "" {
		displayName = *s.doc.Metadata.DisplayName
	}
	endpoints := s.enabledEndpoints()
	writeJSON(w, http.StatusOK, map[string]any{
		"id":          s.doc.Metadata.Name,
		"name":        displayName,
		"description": desc,
		"entrypoint":  s.doc.Entrypoint,
		"card":        s.buildAgentCard(),
		"endpoints":   endpoints,
		"mode":        "go-native",
	})
}

// enabledEndpoints builds the discovery map matching only currently active HTTP routes.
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
	// Advertise A2A endpoints only when enabled in IR server configuration.
	if s.doc.Runtime.Server.A2A {
		endpoints["agentCard"] = "/.well-known/agent-card.json"
		endpoints["a2a"] = "/a2a"
	}
	// Advertise AG-UI endpoint only when enabled in IR server configuration.
	if s.doc.Runtime.Server.AGUI {
		endpoints["agui"] = "/ag-ui"
	}
	return endpoints
}

// buildAgentCard constructs the A2A-compatible agent card payload from compiled IR metadata.
func (s *Server) buildAgentCard() map[string]any {
	desc := ""
	if s.doc.Metadata.Description != nil {
		desc = *s.doc.Metadata.Description
	}
	displayName := s.doc.Metadata.Name
	if s.doc.Metadata.DisplayName != nil && *s.doc.Metadata.DisplayName != "" {
		displayName = *s.doc.Metadata.DisplayName
	}
	return map[string]any{
		"name":               displayName,
		"description":        desc,
		"version":            "1.0.0",
		"url":                "/a2a",
		"defaultInputModes":  []string{"text"},
		"defaultOutputModes": []string{"text"},
		"capabilities": map[string]any{
			"streaming": true,
		},
	}
}
