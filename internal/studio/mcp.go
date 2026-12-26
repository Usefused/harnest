// Implements native Go MCP connection planning and declarative mcp/<name>.yaml writing for Studio.
package studio

import (
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
)

type mcpReview struct {
	Project string
	Files   []proposedFile
}

type mcpManager struct {
	mu        sync.Mutex
	connected bool
	engineURL string
	reviews   map[string]mcpReview
}

// newMCPManager initializes a disconnected local MCP planning manager.
func newMCPManager() mcpManager {
	return mcpManager{reviews: map[string]mcpReview{}}
}

// handleMCPStatus reports whether a Fused Engine connection is active.
func (s *Server) handleMCPStatus(w http.ResponseWriter, _ *http.Request) {
	s.mcpState.mu.Lock()
	connected, engineURL := s.mcpState.connected, s.mcpState.engineURL
	s.mcpState.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"connected": connected, "engine_url": engineURL})
}

// handleMCPConnect stores a validated Fused Engine URL for sign-in continuation.
func (s *Server) handleMCPConnect(w http.ResponseWriter, r *http.Request) {
	var body struct {
		EngineURL string `json:"engine_url"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	parsed, err := url.ParseRequestURI(strings.TrimSpace(body.EngineURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		writeDetailError(w, http.StatusBadRequest, "Enter a valid HTTP or HTTPS Fused Engine URL")
		return
	}
	s.mcpState.mu.Lock()
	s.mcpState.engineURL = strings.TrimRight(body.EngineURL, "/")
	s.mcpState.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"url": s.mcpState.engineURL})
}

// handleMCPCallback acknowledges an OAuth callback cleanly when invoked locally.
func (s *Server) handleMCPCallback(w http.ResponseWriter, _ *http.Request) {
	writeDetailError(w, http.StatusBadRequest, "No pending Fused OAuth sign-in flow.")
}

// handleMCPDisconnect clears the active Fused Engine connection state.
func (s *Server) handleMCPDisconnect(w http.ResponseWriter, _ *http.Request) {
	s.mcpState.mu.Lock()
	s.mcpState.connected = false
	s.mcpState.engineURL = ""
	s.mcpState.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"connected": false})
}

// handleMCPDiscover returns discovered servers/services or reports disconnected state cleanly.
func (s *Server) handleMCPDiscover(w http.ResponseWriter, _ *http.Request) {
	s.mcpState.mu.Lock()
	connected := s.mcpState.connected
	s.mcpState.mu.Unlock()
	if !connected {
		writeDetailError(w, http.StatusBadRequest, "Connect Fused Engine before discovering managed MCP servers.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "total": 0})
}

// handleMCPPlan creates a reviewable declarative mcp/<resource>.yaml proposal for HTTP MCP endpoints.
func (s *Server) handleMCPPlan(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project  string `json:"project"`
		Resource string `json:"resource"`
		Owner    string `json:"owner"`
		Kind     string `json:"kind"`
		URL      string `json:"url"`
		Bearer   string `json:"bearer"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if body.Kind != "http" {
		writeDetailError(w, http.StatusBadRequest, "Only direct HTTP MCP planning is available without a connected Fused Engine.")
		return
	}
	rootDir, err := s.resolveProjectDir(body.Project)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	reviewToken, proposal, err := s.buildHTTPMCPProposal(rootDir, body.Project, body.Resource, body.Owner, body.URL, body.Bearer != "")
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mcp_review": reviewToken,
		"connection": proposal.connection,
		"files":      proposal.files,
	})
}

type mcpProposal struct {
	connection map[string]any
	files      []proposedFile
}

// buildHTTPMCPProposal constructs the YAML file preview and stores a one-shot review token.
func (s *Server) buildHTTPMCPProposal(
	rootDir, project, resource, owner, rawURL string, hasBearer bool,
) (string, mcpProposal, error) {
	parsed, err := url.ParseRequestURI(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", mcpProposal{}, fmt.Errorf("invalid MCP HTTP URL")
	}
	name := strings.ReplaceAll(strings.TrimSpace(resource), "-", "_")
	if !componentNamePattern.MatchString(name) {
		return "", mcpProposal{}, fmt.Errorf("invalid MCP resource name %q", resource)
	}
	rel := mcpYAMLPath(owner, name)
	var vars []string
	content := fmt.Sprintf("transport: streamable_http\nurl: %s\n", strings.TrimSpace(rawURL))
	if hasBearer {
		envName := strings.ToUpper(name) + "_MCP_TOKEN"
		vars = append(vars, envName)
		content += fmt.Sprintf("headersEnv:\n  Authorization: \"Bearer ${%s}\"\n", envName)
	}
	content += "allowTools: []\ndenyTools: []\n"
	before, rev := readExistingRevision(rootDir, rel)
	files := []proposedFile{{Path: rel, Before: before, Text: content, Revision: rev}}
	token, err := randomHex(12)
	if err != nil {
		return "", mcpProposal{}, err
	}
	s.mcpState.mu.Lock()
	s.mcpState.reviews[token] = mcpReview{Project: project, Files: files}
	s.mcpState.mu.Unlock()
	conn := map[string]any{"owner": owner, "kind": "http", "name": name, "url": rawURL, "credential_variables": vars}
	return token, mcpProposal{connection: conn, files: files}, nil
}

// mcpYAMLPath places mcp/<name>.yaml beside the owning root or folder subagent.
func mcpYAMLPath(owner, name string) string {
	if strings.HasPrefix(owner, "subagents/") {
		return filepath.ToSlash(filepath.Dir(owner)) + "/mcp/" + name + ".yaml"
	}
	return "mcp/" + name + ".yaml"
}

// handleMCPApply writes a previously reviewed MCP configuration proposal atomically.
func (s *Server) handleMCPApply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Review string `json:"review"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	s.mcpState.mu.Lock()
	rev, ok := s.mcpState.reviews[body.Review]
	delete(s.mcpState.reviews, body.Review)
	s.mcpState.mu.Unlock()
	if !ok {
		writeDetailError(w, http.StatusNotFound, "MCP review token expired or unknown")
		return
	}
	rootDir, err := s.resolveProjectDir(rev.Project)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, f := range rev.Files {
		if err := writeCheckedFile(rootDir, f.Path, f.Text, f.Revision); err != nil {
			writeDetailError(w, http.StatusConflict, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"applied": len(rev.Files)})
}
