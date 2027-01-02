// Binds every address of Studio's API to the file that serves it.
package studio

import ()

// registerRoutes binds every Studio static, workspace, authoring, job, preview, MCP, and AI endpoint.
func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /", s.handleIndex)
	s.mux.HandleFunc("GET /assets/{filename}", s.handleStaticAsset)
	s.mux.HandleFunc("GET /api/ui", s.handleUICatalog)
	s.mux.HandleFunc("GET /ui-assets/{identity}/{revision}/{relative...}", s.handleUIAsset)
	s.registerProjectRoutes()
	s.registerRunRoutes()
	s.registerIntegrationRoutes()
}

// registerProjectRoutes binds everything that reads or changes the source of an agent.
func (s *Server) registerProjectRoutes() {
	s.mux.HandleFunc("GET /api/workspace", query(s.workspaceInfo))
	s.mux.HandleFunc("GET /api/folders", query(s.browseFolder))
	s.mux.HandleFunc("POST /api/project/open", action(s.openFolder))
	s.mux.HandleFunc("GET /api/project", query(s.describeProject))
	s.mux.HandleFunc("GET /api/file", query(s.openFile))
	s.mux.HandleFunc("PUT /api/files", change(s, s.saveFiles))
	s.mux.HandleFunc("POST /api/diagnostics", action(s.checkDraft))
	s.mux.HandleFunc("GET /api/evaluation-metrics", query(s.evaluationMetrics))
	s.mux.HandleFunc("GET /api/extensions", query(s.listExtensions))
	s.mux.HandleFunc("GET /api/transports", query(s.readTransports))
	s.mux.HandleFunc("POST /api/transports/preview", action(s.previewTransports))
	s.mux.HandleFunc("POST /api/component", change(s, s.createComponent))
	s.mux.HandleFunc("POST /api/capabilities/delete-preview", action(s.previewDeletion))
	s.mux.HandleFunc("POST /api/capabilities/delete", change(s, s.deleteCapability))
	s.mux.HandleFunc("GET /api/capabilities/deleted", query(s.listDeleted))
	s.mux.HandleFunc("POST /api/capabilities/restore", change(s, s.restoreCapability))
	s.mux.HandleFunc("POST /api/ownership/preview", action(s.previewOwnership))
	s.mux.HandleFunc("PUT /api/ownership", change(s, s.applyOwnership))
	s.mux.HandleFunc("PUT /api/graph", change(s, s.connectSteps))
	s.mux.HandleFunc("POST /api/graph/convert", change(s, s.convertToWorkflow))
	s.mux.HandleFunc("POST /api/graph/steps", change(s, s.addStep))
	s.mux.HandleFunc("POST /api/graph/steps/remove", change(s, s.removeStep))
}

// registerRunRoutes binds commands and the test conversation with the agent.
func (s *Server) registerRunRoutes() {
	s.mux.HandleFunc("GET /api/jobs", query(s.listJobs))
	s.mux.HandleFunc("POST /api/command", action(s.runCommand))
	s.mux.HandleFunc("POST /api/jobs/{id}/stop", query(s.stopJob))
	s.mux.HandleFunc("POST /api/preview/start", action(s.startPreview))
	s.mux.HandleFunc("GET /api/preview", query(s.previewState))
	s.mux.HandleFunc("POST /api/preview/message", action(s.sendPreview))
}

// registerIntegrationRoutes binds packs, MCP connections and Build with AI.
func (s *Server) registerIntegrationRoutes() {
	s.mux.HandleFunc("GET /api/packs", query(s.listPacks))
	s.mux.HandleFunc("POST /api/packs/preview", action(s.previewPack))
	s.mux.HandleFunc("POST /api/packs/apply", change(s, s.applyPack))
	s.mux.HandleFunc("GET /api/mcp/status", query(s.fusedStatus))
	s.mux.HandleFunc("POST /api/mcp/connect", action(s.connectFused))
	s.mux.HandleFunc("GET "+fusedCallbackPath, s.finishFusedSignIn)
	s.mux.HandleFunc("POST /api/mcp/disconnect", query(s.disconnectFused))
	s.mux.HandleFunc("GET /api/mcp/discover", query(s.discoverFused))
	s.mux.HandleFunc("POST /api/mcp/plan", action(s.planMCP))
	s.mux.HandleFunc("POST /api/mcp/apply", change(s, s.applyMCP))
	s.mux.HandleFunc("POST /api/propose", action(s.proposeChanges))
	s.mux.HandleFunc("POST /api/agui", s.streamChanges)
}
