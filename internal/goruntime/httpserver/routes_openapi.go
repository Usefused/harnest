// Package httpserver OpenAPI routes serve the dynamic v0.5.1 OpenAPI 3.1.0 JSON/YAML schemas
// and public /docs and /redoc viewers.
package httpserver

import (
	"fmt"
	"html"
	"net/http"

	"gopkg.in/yaml.v3"
)

// mountOpenAPIRoutes registers dynamic OpenAPI 3.1 JSON, YAML, Swagger-style /docs, and /redoc routes.
func (s *Server) mountOpenAPIRoutes() {
	s.mux.HandleFunc("GET /openapi.json", s.handleOpenAPISpec)
	s.mux.HandleFunc("GET /openapi.yaml", s.handleOpenAPISpecYAML)
	s.mux.HandleFunc("GET /docs", s.handleOpenAPIDocs)
	s.mux.HandleFunc("GET /redoc", s.handleOpenAPIRedoc)
}

// handleOpenAPISpec emits a public dynamic OpenAPI 3.1.0 JSON document covering all mounted runtime endpoints.
func (s *Server) handleOpenAPISpec(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.buildOpenAPISpec())
}

// handleOpenAPISpecYAML emits a public dynamic OpenAPI 3.1.0 YAML document covering all mounted runtime endpoints.
func (s *Server) handleOpenAPISpecYAML(w http.ResponseWriter, _ *http.Request) {
	data, err := yaml.Marshal(s.buildOpenAPISpec())
	// Surface unexpected YAML serialization errors as HTTP 500 instead of returning an empty schema.
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "Failed to encode OpenAPI YAML")
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// handleOpenAPIDocs serves a public dependency-free HTML viewer pointing at /openapi.json.
func (s *Server) handleOpenAPIDocs(w http.ResponseWriter, _ *http.Request) {
	name, desc := s.metadataIdentity()
	escapedName := html.EscapeString(name)
	escapedDesc := html.EscapeString(desc)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>%s API Docs</title></head>
<body><h1>%s</h1><p>%s</p><p>OpenAPI 3.1 spec: <a href="/openapi.json">/openapi.json</a> | <a href="/openapi.yaml">/openapi.yaml</a> | <a href="/redoc">/redoc</a></p>
<pre id="spec">Loading...</pre>
<script>fetch('/openapi.json').then(r=>r.json()).then(d=>{document.getElementById('spec').textContent=JSON.stringify(d,null,2);});</script>
</body></html>`, escapedName, escapedName, escapedDesc)
}

// handleOpenAPIRedoc serves a public ReDoc-style HTML viewer referencing /openapi.json.
func (s *Server) handleOpenAPIRedoc(w http.ResponseWriter, _ *http.Request) {
	name, desc := s.metadataIdentity()
	escapedName := html.EscapeString(name)
	escapedDesc := html.EscapeString(desc)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>%s ReDoc</title></head>
<body><h1>%s</h1><p>%s</p><redoc spec-url="/openapi.json"></redoc>
<p>OpenAPI schema: <a href="/openapi.json">/openapi.json</a> | <a href="/openapi.yaml">/openapi.yaml</a></p>
</body></html>`, escapedName, escapedName, escapedDesc)
}

// buildOpenAPISpec constructs an OpenAPI 3.1.0 map matching the server's currently enabled routes.
func (s *Server) buildOpenAPISpec() map[string]any {
	name, desc := s.metadataIdentity()
	card := s.buildAgentCard()
	version, _ := card["version"].(string)
	// Fall back to 0.0.0 when no version is declared on the agent card.
	if version == "" {
		version = "0.0.0"
	}
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       name,
			"description": desc,
			"version":     version,
		},
		"paths": s.buildOpenAPIPaths(),
	}
}

// buildOpenAPIPaths populates OpenAPI path entries for core and active optional v0.5.1 endpoints.
func (s *Server) buildOpenAPIPaths() map[string]any {
	paths := map[string]any{
		"/healthz":                       opGet("Liveness check"),
		"/agent":                         opGet("Agent metadata and enabled endpoints"),
		"/responses":                     opPost("Execute an agent response turn"),
		"/responses/{id}":                opGet("Retrieve stored response status"),
		"/responses/{id}/cancel":         opPost("Cancel an in-flight or suspended response"),
		"/responses/{id}/events":         opGet("Replay response event stream"),
		"/responses/{id}/signals/{name}": opPost("Deliver a named signal to a response"),
		"/responses/{id}/steps":          opGet("List completed response steps"),
		"/sessions":                      opGetPost("List sessions", "Create session"),
		"/sessions/{id}":                 opSessionItem(),
		"/sessions/{id}/messages":        opGet("List session messages"),
		"/approvals/{id}":                opPost("Resume an approval continuation"),
		"/client-tools/{id}":             opPost("Resume a client tool continuation"),
	}
	s.addProtocolOpenAPIPaths(paths)
	s.addStoreOpenAPIPaths(paths)
	return paths
}

// addProtocolOpenAPIPaths appends OpenAPI path specs for active optional protocol surfaces.
func (s *Server) addProtocolOpenAPIPaths(paths map[string]any) {
	// Include the Agent Card, card-declared JSON-RPC bindings, and HTTP+JSON routes when A2A is enabled.
	if s.doc.Runtime.Server.A2A {
		paths["/.well-known/agent-card.json"] = opGet("A2A agent card discovery")
		for _, rpcPath := range s.declaredA2AJSONRPCPaths() {
			paths[rpcPath] = opPost("A2A JSON-RPC endpoint")
		}
		paths["/a2a/message:send"] = opPost("A2A HTTP+JSON SendMessage")
		paths["/a2a/message:stream"] = opPost("A2A HTTP+JSON SendStreamingMessage")
		paths["/a2a/tasks"] = opGet("A2A HTTP+JSON ListTasks")
		paths["/a2a/tasks/{id}"] = opGet("A2A HTTP+JSON GetTask")
		paths["/a2a/tasks/{id}:cancel"] = opPost("A2A HTTP+JSON CancelTask")
		paths["/a2a/tasks/{id}:subscribe"] = opPost("A2A HTTP+JSON SubscribeToTask")
	}
	// Include canonical /agui OpenAPI path entry when AG-UI is active.
	if s.doc.Runtime.Server.AGUI {
		paths["/agui"] = opPost("AG-UI streaming SSE endpoint")
	}
	// Include WebSocket live route when enabled.
	if s.doc.Runtime.Server.Live {
		paths["/live"] = opGet("Bidirectional WebSocket live endpoint")
	}
	// Include OpenAPI schema and docs viewer routes when enabled.
	if s.doc.Runtime.Server.OpenAPI {
		paths["/openapi.json"] = opGet("OpenAPI 3.1 JSON schema")
		paths["/openapi.yaml"] = opGet("OpenAPI 3.1 YAML schema")
		paths["/docs"] = opGet("API documentation viewer")
		paths["/redoc"] = opGet("ReDoc API documentation viewer")
	}
}

// addStoreOpenAPIPaths appends OpenAPI path specs for active session assets, feedback, and online evals.
func (s *Server) addStoreOpenAPIPaths(paths map[string]any) {
	// Include session-scoped asset routes when AssetStore is wired.
	if s.assets != nil {
		paths["/sessions/{sessionId}/assets"] = opPost("Upload session binary asset")
		paths["/sessions/{sessionId}/assets/{assetId}"] = map[string]any{
			"head":   map[string]any{"summary": "Stat session asset"},
			"get":    map[string]any{"summary": "Download session asset"},
			"delete": map[string]any{"summary": "Delete session asset"},
		}
	}
	// Include canonical response feedback, session batch, and reviewer inbox routes when active.
	if s.feedbackEnabled() {
		paths["/responses/{responseId}/feedback"] = map[string]any{
			"get":    map[string]any{"summary": "Read response feedback form and vote"},
			"put":    map[string]any{"summary": "Submit or replace response feedback vote"},
			"delete": map[string]any{"summary": "Withdraw response feedback vote"},
		}
		paths["/sessions/{sessionId}/feedback"] = opGet("Read session feedback batch")
		paths["/feedback/inbox"] = map[string]any{
			"head": map[string]any{"summary": "Check feedback inbox access"},
			"get":  map[string]any{"summary": "List feedback inbox items"},
		}
		paths["/feedback/inbox/{responseId}"] = map[string]any{
			"get": map[string]any{"summary": "Read feedback inbox item"},
			"put": map[string]any{"summary": "Review feedback inbox item"},
		}
	}
	// Include canonical online evaluation summary routes when active.
	if s.onlineEvalEnabled() {
		paths["/evaluations/online"] = map[string]any{
			"head": map[string]any{"summary": "Check online evaluations review access"},
			"get":  map[string]any{"summary": "List online evaluation summaries"},
		}
	}
	// Include user-scoped MCP OAuth 2.1 endpoints when at least one OAuth MCP server is configured.
	if s.mcpOAuthEnabled() {
		paths["/mcp/oauth/status"] = opGet("List MCP OAuth connection status for the authenticated user")
		paths["/mcp/{server}/oauth/status"] = opGet("Get MCP OAuth connection status for one server")
		paths["/mcp/{server}/oauth/start"] = opPost("Start MCP OAuth 2.1 authorization-code + PKCE flow")
		paths["/mcp/{server}/oauth/callback"] = opGet("Complete MCP OAuth 2.1 authorization callback")
		paths["/mcp/{server}/oauth"] = map[string]any{
			"delete": map[string]any{"summary": "Disconnect authenticated user from an OAuth MCP server"},
		}
		paths["/mcp/{server}/oauth/disconnect"] = opPost("Disconnect authenticated user from an OAuth MCP server")
	}
}

// opGet builds a minimal OpenAPI GET path item.
func opGet(summary string) map[string]any {
	return map[string]any{"get": map[string]any{"summary": summary}}
}

// opPost builds a minimal OpenAPI POST path item.
func opPost(summary string) map[string]any {
	return map[string]any{"post": map[string]any{"summary": summary}}
}

// opGetPost builds a minimal OpenAPI path item supporting GET and POST.
func opGetPost(getSummary, postSummary string) map[string]any {
	return map[string]any{
		"get":  map[string]any{"summary": getSummary},
		"post": map[string]any{"summary": postSummary},
	}
}

// opSessionItem builds a minimal OpenAPI path item for /sessions/{id}.
func opSessionItem() map[string]any {
	return map[string]any{
		"get":    map[string]any{"summary": "Get session"},
		"patch":  map[string]any{"summary": "Patch session state"},
		"delete": map[string]any{"summary": "Delete session"},
	}
}
