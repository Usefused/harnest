// Serves Harnest Loop project metadata, evaluation metrics, extensions, and transport previews.
package studio

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/goruntime/evals"
)

// handleProject inspects a Loop project directory and returns files, root, ownership, and graph metadata.
func (s *Server) handleProject(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("project")
	rootDir, err := s.resolveProjectDir(id)
	if err != nil {
		writeDetailError(w, http.StatusNotFound, err.Error())
		return
	}
	files := listProjectFiles(rootDir)
	rootFile := resolveProjectRootFile(files)
	name := projectDisplayName(rootDir)
	framework := "harnest"
	if bundle, loadErr := engine.LoadBundle(rootDir); loadErr == nil {
		if strings.TrimSpace(bundle.Config.Metadata.Name) != "" {
			name = bundle.Config.Metadata.Name
		}
		if fw := strings.TrimSpace(bundle.Config.Spec.Framework.Name); fw != "" {
			framework = fw
		}
	}
	ownership := buildOwnershipSnapshot(rootDir, rootFile, files)
	writeJSON(w, http.StatusOK, map[string]any{
		"id":        projectIDForDir(s.workspace, rootDir),
		"path":      rootDir,
		"root":      rootFile,
		"files":     files,
		"config":    map[string]any{"name": name, "framework": framework, "mode": "managed"},
		"graph":     map[string]any{"available": false, "nodes": []any{}, "edges": []any{}, "revision": sha256Hex([]byte(strings.Join(files, "\n")))},
		"ownership": ownership,
	})
}

// resolveProjectRootFile recognizes each code-first root before using the declarative fallback.
func resolveProjectRootFile(files []string) string {
	for _, file := range []string{"agent.go", "agent.py", "agent.ts", "agent.js", "agent.mts", "agent.mjs"} {
		// Prefer the actual entry module so Studio edits the source of truth.
		if slices.Contains(files, file) {
			return file
		}
	}
	return "config.yaml"
}

// buildOwnershipSnapshot summarizes root and subagent scopes plus movable capability resources.
func buildOwnershipSnapshot(rootDir, rootFile string, files []string) map[string]any {
	agents := []map[string]any{{
		"id": rootFile, "path": rootFile, "folder": "", "flat": false, "name": projectDisplayName(rootDir),
	}}
	seenSubagents := map[string]bool{}
	var resources []map[string]any
	for _, f := range files {
		if sub, ok := detectFolderSubagent(f); ok && !seenSubagents[sub.id] {
			seenSubagents[sub.id] = true
			agents = append(agents, map[string]any{
				"id": sub.id, "path": sub.id, "folder": sub.folder, "flat": false, "name": sub.name,
			})
		}
		if res, ok := classifyOwnedResource(rootFile, f); ok {
			resources = append(resources, res)
		}
	}
	rev := sha256Hex([]byte(strings.Join(files, "\n")))
	return map[string]any{"available": true, "revision": rev, "agents": agents, "resources": resources}
}

type subagentEntry struct {
	id, folder, name string
}

// detectFolderSubagent recognizes the same entry filenames as the project root.
func detectFolderSubagent(rel string) (subagentEntry, bool) {
	parts := strings.Split(rel, "/")
	// Only direct entry modules establish a child scope.
	if len(parts) != 3 || parts[0] != "subagents" {
		return subagentEntry{}, false
	}
	leaf := parts[2]
	// Ignore helper modules when enumerating child agents.
	if leaf != "instructions.md" && leaf != resolveProjectRootFile([]string{leaf}) {
		return subagentEntry{}, false
	}
	folder := "subagents/" + parts[1] + "/"
	return subagentEntry{id: folder + leaf, folder: folder, name: parts[1]}, true
}

// classifyOwnedResource maps root-level capability files to Studio ownership entries.
func classifyOwnedResource(rootFile, rel string) (map[string]any, bool) {
	if strings.HasPrefix(rel, "tools/") && !strings.HasPrefix(filepath.Base(rel), "_") {
		return map[string]any{"path": rel, "kind": "tool", "owner": rootFile, "name": trimFileExt(filepath.Base(rel))}, true
	}
	if strings.HasPrefix(rel, "mcp/") && !strings.HasPrefix(filepath.Base(rel), "_") {
		return map[string]any{"path": rel, "kind": "mcp", "owner": rootFile, "name": trimFileExt(filepath.Base(rel))}, true
	}
	if strings.HasPrefix(rel, "skills/") && strings.HasSuffix(rel, "/SKILL.md") {
		dir := filepath.ToSlash(filepath.Dir(rel))
		return map[string]any{"path": dir, "kind": "skill", "owner": rootFile, "name": filepath.Base(dir)}, true
	}
	return nil, false
}

// trimFileExt strips the final extension from a resource filename.
func trimFileExt(name string) string {
	return strings.TrimSuffix(name, filepath.Ext(name))
}

// handleEvaluationMetrics returns Harnest Loop built-in evaluation metric choices plus custom Go scorers.
func (s *Server) handleEvaluationMetrics(w http.ResponseWriter, _ *http.Request) {
	metrics := []map[string]any{
		{"id": evals.MetricResponseMatch, "label": "Response similarity", "backend": "Harnest Loop"},
		{"id": evals.MetricToolTrajectory, "label": "Tool trajectory", "backend": "Harnest Loop"},
		{"id": evals.MetricResponseRubric, "label": "Response rubric", "backend": "Harnest Loop LLM judge"},
		{"id": "custom", "label": "Custom metric", "backend": "Go (lib/)"},
	}
	writeJSON(w, http.StatusOK, map[string]any{"metrics": metrics})
}

// handleExtensions lists local Harnest Extensions installed inside a project's extensions/ folder.
func (s *Server) handleExtensions(w http.ResponseWriter, r *http.Request) {
	rootDir, err := s.resolveProjectDir(r.URL.Query().Get("project"))
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	extRoot := filepath.Join(rootDir, "extensions")
	entries, err := os.ReadDir(extRoot)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"extensions": []any{}})
		return
	}
	items := make([]map[string]any, 0)
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		items = append(items, readExtensionSummary(filepath.Join(extRoot, entry.Name()), entry.Name()))
	}
	writeJSON(w, http.StatusOK, map[string]any{"extensions": items})
}

// readExtensionSummary loads basic extension metadata from extension.yaml if readable.
func readExtensionSummary(dir, fallback string) map[string]any {
	raw, err := os.ReadFile(filepath.Join(dir, "extension.yaml"))
	if err != nil {
		return map[string]any{"name": fallback, "version": "unknown", "path": "extensions/" + fallback}
	}
	var mf struct {
		Metadata struct {
			Name    string `yaml:"name"`
			Version string `yaml:"version"`
		} `yaml:"metadata"`
	}
	_ = yaml.Unmarshal(raw, &mf)
	name := mf.Metadata.Name
	if name == "" {
		name = fallback
	}
	return map[string]any{"name": name, "version": mf.Metadata.Version, "path": "extensions/" + fallback}
}

// handleTransportsGet reports server transport toggles (e.g., AG-UI) declared in config.yaml.
func (s *Server) handleTransportsGet(w http.ResponseWriter, r *http.Request) {
	rootDir, err := s.resolveProjectDir(r.URL.Query().Get("project"))
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	agui := readAGUIToggle(rootDir)
	writeJSON(w, http.StatusOK, map[string]any{"agui": agui})
}

// readAGUIToggle reads server.agui from config.yaml, defaulting to true when omitted.
func readAGUIToggle(rootDir string) bool {
	raw, err := os.ReadFile(filepath.Join(rootDir, "config.yaml"))
	if err != nil {
		return true
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return true
	}
	server, ok := doc["server"].(map[string]any)
	if !ok {
		return true
	}
	val, exists := server["agui"].(bool)
	if !exists {
		return true
	}
	return val
}

// handleTransportsPreview returns a reviewable config.yaml diff toggling server.agui.
func (s *Server) handleTransportsPreview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string `json:"project"`
		AGUI    bool   `json:"agui"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	rootDir, err := s.resolveProjectDir(body.Project)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	before, rev := readExistingRevision(rootDir, "config.yaml")
	updated, err := updateAGUIToggleYAML(before, body.AGUI)
	if err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"summary": fmt.Sprintf("Set server.agui to %t in config.yaml.", body.AGUI),
		"files":   []proposedFile{{Path: "config.yaml", Before: before, Text: updated, Revision: rev}},
	})
}

// updateAGUIToggleYAML sets server.agui cleanly while preserving existing top-level config fields.
func updateAGUIToggleYAML(source string, enabled bool) (string, error) {
	doc := map[string]any{}
	if strings.TrimSpace(source) != "" {
		if err := yaml.Unmarshal([]byte(source), &doc); err != nil {
			return "", fmt.Errorf("parse config.yaml: %w", err)
		}
	}
	server, _ := doc["server"].(map[string]any)
	if server == nil {
		server = map[string]any{}
	}
	server["agui"] = enabled
	doc["server"] = server
	out, err := yaml.Marshal(doc)
	if err != nil {
		return "", err
	}
	return string(out), nil
}
