// Finds the agents in the workspace, opens folders outside it, and lets the browser pick folders.
package studio

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"harnest.dev/harnest/engine"
)

const (
	maxDiscoveryDepth = 4
	maxDiscoveryDirs  = 250
)

var skipDiscoveryDirs = map[string]bool{
	".git": true, ".harnest": true, ".cache": true, ".venv": true, "venv": true, "__pycache__": true,
	"node_modules": true, "compiled_units": true, "vendor": true, "dist": true, "build": true,
}

type projectSummary struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Label string `json:"label"`
	Path  string `json:"path"`
}

// workspaceInfo returns everything the browser needs before a project is open.
func (s *Server) workspaceInfo(*http.Request) (any, error) {
	command := s.cfg.CLICommand
	if len(command) == 0 {
		command = []string{"harnest"}
	}
	return map[string]any{
		"name":     filepath.Base(s.workspace),
		"path":     s.workspace,
		"projects": s.discoverProjects(),
		"catalog":  s.components(),
		"packs":    s.packCatalog(),
		"cli":      map[string]any{"command": command, "init_args": []string{}, "agent_pack": s.cfg.AgentPack},
		"llm":      s.builder.settings(),
	}, nil
}

// discoverProjects lists the agents below the workspace and the folders the user opened.
func (s *Server) discoverProjects() []projectSummary {
	found := map[string]projectSummary{}
	visited := 0
	s.walkProjectDir(s.workspace, 0, &visited, found)
	s.mu.Lock()
	opened := slices.Clone(s.extraOpened)
	s.mu.Unlock()
	for _, dir := range opened {
		if hasConfigYAML(dir) {
			s.addProject(dir, found)
		}
	}
	out := make([]projectSummary, 0, len(found))
	for _, project := range found {
		out = append(out, project)
	}
	slices.SortFunc(out, func(a, b projectSummary) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// addProject describes one agent. The label tells agents with the same name apart.
func (s *Server) addProject(dir string, found map[string]projectSummary) {
	id := projectIDForDir(s.workspace, dir)
	label := id
	if id == "." {
		label = filepath.Base(dir)
	}
	found[id] = projectSummary{ID: id, Name: projectDisplayName(dir), Label: label, Path: dir}
}

// walkProjectDir searches a few levels deep and never inside an agent, whose subagents are not projects.
func (s *Server) walkProjectDir(dir string, depth int, visited *int, found map[string]projectSummary) {
	// Large workspaces must not delay Studio's start.
	if depth > maxDiscoveryDepth || *visited >= maxDiscoveryDirs {
		return
	}
	*visited++
	if hasConfigYAML(dir) {
		s.addProject(dir, found)
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && !skipDiscoveryDirs[entry.Name()] && !strings.HasPrefix(entry.Name(), ".") {
			s.walkProjectDir(filepath.Join(dir, entry.Name()), depth+1, visited, found)
		}
	}
}

// hasConfigYAML reports whether dir is an agent folder.
func hasConfigYAML(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, "config.yaml"))
	return err == nil && info.Mode().IsRegular()
}

// projectIDForDir returns the path relative to the workspace, or the absolute path of a folder outside it.
func projectIDForDir(workspace, dir string) string {
	rel, err := filepath.Rel(workspace, dir)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return dir
}

// projectDisplayName reads metadata.name from config.yaml, or uses the folder name.
func projectDisplayName(dir string) string {
	if bundle, err := engine.LoadBundle(dir); err == nil && strings.TrimSpace(bundle.Config.Metadata.Name) != "" {
		return bundle.Config.Metadata.Name
	}
	return filepath.Base(dir)
}

// resolveProjectDir maps a project ID to its folder. Outside the workspace only opened folders are reachable.
func (s *Server) resolveProjectDir(id string) (string, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" || trimmed == "." {
		return s.workspace, nil
	}
	candidate := filepath.Clean(trimmed)
	if filepath.IsAbs(candidate) {
		s.mu.Lock()
		opened := slices.Contains(s.extraOpened, candidate)
		s.mu.Unlock()
		if !opened {
			return "", notFound("Open this folder in Studio first: %s", id)
		}
	} else {
		var err error
		if candidate, err = safeJoin(s.workspace, trimmed); err != nil {
			return "", err
		}
	}
	info, err := os.Stat(candidate)
	if err != nil || !info.IsDir() {
		return "", notFound("Project folder not found: %s", id)
	}
	return candidate, nil
}

// registerProject makes a folder reachable by its ID, also when it does not exist yet.
func (s *Server) registerProject(dir string) string {
	id := projectIDForDir(s.workspace, dir)
	s.mu.Lock()
	defer s.mu.Unlock()
	if filepath.IsAbs(id) && !slices.Contains(s.extraOpened, dir) {
		s.extraOpened = append(s.extraOpened, dir)
	}
	return id
}

// selectedFolder resolves a folder the user chose anywhere on this computer.
func selectedFolder(value string) (string, error) {
	if !filepath.IsAbs(strings.TrimSpace(value)) {
		return "", invalid("Choose an existing folder by its full path.")
	}
	dir, err := validateWorkspaceDir(value)
	if err != nil {
		return "", invalid("Choose an existing folder by its full path.")
	}
	return dir, nil
}

type folderEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Agent bool   `json:"agent"`
}

// browseFolder lists the visible folders below one folder. Files are never listed.
func (s *Server) browseFolder(r *http.Request) (any, error) {
	requested := r.URL.Query().Get("path")
	if strings.TrimSpace(requested) == "" {
		requested = s.workspace
	}
	dir, err := selectedFolder(requested)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, invalid("This folder cannot be read. Check its permissions.")
	}
	folders := []folderEntry{}
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			full := filepath.Join(dir, entry.Name())
			folders = append(folders, folderEntry{Name: entry.Name(), Path: full, Agent: hasConfigYAML(full)})
		}
	}
	return map[string]any{"path": dir, "parent": filepath.Dir(dir), "agent": hasConfigYAML(dir), "folders": folders}, nil
}

type folderChoice struct {
	Path string `json:"path"`
}

// openFolder gives Studio access to an agent folder outside the workspace.
func (s *Server) openFolder(_ *http.Request, body folderChoice) (any, error) {
	dir, err := selectedFolder(body.Path)
	if err != nil {
		return nil, err
	}
	if !hasConfigYAML(dir) {
		return nil, invalid("Choose an agent folder that contains config.yaml.")
	}
	return map[string]any{"project": s.registerProject(dir), "path": dir}, nil
}

// openFile returns one project file for the editor.
func (s *Server) openFile(r *http.Request) (any, error) {
	root, err := s.resolveProjectDir(r.URL.Query().Get("project"))
	if err != nil {
		return nil, err
	}
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	document, err := readSource(root, rel)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", rel, err)
	}
	return document, nil
}

type fileChanges struct {
	Project string           `json:"project"`
	Files   []sourceDocument `json:"files"`
}

// saveFiles applies the reviewed changes and returns the files with their new revisions.
func (s *Server) saveFiles(_ *http.Request, body fileChanges) (any, error) {
	root, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return nil, err
	}
	saved, err := applyChanges(root, body.Files)
	if err != nil {
		return nil, err
	}
	return map[string]any{"files": saved}, nil
}
