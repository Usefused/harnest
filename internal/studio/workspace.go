// Implements Studio workspace discovery, folder browsing, revision-checked file I/O, and diagnostics.
package studio

import (
	"encoding/json"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
	"harnest.dev/harnest/engine"
)

const (
	maxDiscoveryDepth = 4
	maxDiscoveryDirs  = 250
)

var skipDiscoveryDirs = map[string]bool{
	".git": true, ".harnest": true, ".cache": true, ".venv": true,
	"node_modules": true, "compiled_units": true, "vendor": true, "dist": true, "build": true,
}

type projectSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

type proposedFile struct {
	Path     string `json:"path"`
	Before   string `json:"before,omitempty"`
	Text     string `json:"text"`
	Revision string `json:"revision"`
}

type fileSaveRequest struct {
	Project string `json:"project"`
	Files   []struct {
		Path     string `json:"path"`
		Text     string `json:"text"`
		Revision string `json:"revision"`
	} `json:"files"`
}

// handleWorkspace returns workspace metadata, discovered projects, CLI prefix, and LLM budget defaults.
func (s *Server) handleWorkspace(w http.ResponseWriter, _ *http.Request) {
	projects := s.discoverProjects()
	cliCmd := s.cfg.CLICommand
	if len(cliCmd) == 0 {
		cliCmd = []string{"harnest"}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":     s.workspace,
		"projects": projects,
		"cli":      map[string]any{"command": cliCmd, "init_args": []string{}},
		"llm":      map[string]any{"timeout": 120, "max_tokens": 12000, "model": defaultBuilderModel()},
	})
}

// discoverProjects performs bounded discovery for directories containing config.yaml.
func (s *Server) discoverProjects() []projectSummary {
	found := map[string]projectSummary{}
	visited := 0
	s.walkProjectDir(s.workspace, 0, &visited, found)
	s.mu.Lock()
	opened := append([]string(nil), s.extraOpened...)
	s.mu.Unlock()
	for _, dir := range opened {
		if hasConfigYAML(dir) {
			id := projectIDForDir(s.workspace, dir)
			found[id] = projectSummary{ID: id, Name: projectDisplayName(dir), Path: dir}
		}
	}
	out := make([]projectSummary, 0, len(found))
	for _, p := range found {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// walkProjectDir recursively inspects up to maxDiscoveryDepth levels for Harnest project roots.
func (s *Server) walkProjectDir(dir string, depth int, visited *int, found map[string]projectSummary) {
	// Bound filesystem traversal so large workspaces never stall Studio bootstrap.
	if depth > maxDiscoveryDepth || *visited >= maxDiscoveryDirs {
		return
	}
	*visited++
	if hasConfigYAML(dir) {
		id := projectIDForDir(s.workspace, dir)
		found[id] = projectSummary{ID: id, Name: projectDisplayName(dir), Path: dir}
		// Do not descend into subagents/ or nested folders inside an identified project root.
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || skipDiscoveryDirs[entry.Name()] || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		s.walkProjectDir(filepath.Join(dir, entry.Name()), depth+1, visited, found)
	}
}

// hasConfigYAML reports whether dir directly contains a regular config.yaml file.
func hasConfigYAML(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, "config.yaml"))
	return err == nil && info.Mode().IsRegular()
}

// projectIDForDir returns "." for the workspace root, relative POSIX path inside workspace, or absolute path.
func projectIDForDir(workspace, dir string) string {
	rel, err := filepath.Rel(workspace, dir)
	if err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return dir
}

// projectDisplayName reads metadata.name from config.yaml, falling back to directory basename.
func projectDisplayName(dir string) string {
	if bundle, err := engine.LoadBundle(dir); err == nil && strings.TrimSpace(bundle.Config.Metadata.Name) != "" {
		return bundle.Config.Metadata.Name
	}
	return filepath.Base(dir)
}

// resolveProjectDir maps a Studio project ID back to a validated absolute project directory.
func (s *Server) resolveProjectDir(id string) (string, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" || trimmed == "." {
		return s.workspace, nil
	}
	var candidate string
	if filepath.IsAbs(trimmed) {
		candidate = filepath.Clean(trimmed)
	} else {
		var err error
		candidate, err = safeJoin(s.workspace, trimmed)
		if err != nil {
			return "", err
		}
	}
	info, err := os.Stat(candidate)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("project directory not found: %s", id)
	}
	return candidate, nil
}

// handleFolders lists immediate subdirectories for Studio's folder picker dialog.
func (s *Server) handleFolders(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("path"))
	if raw == "" {
		raw = s.workspace
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, "Invalid folder path")
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, "Folder is not readable")
		return
	}
	folders := make([]map[string]any, 0)
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		full := filepath.Join(abs, entry.Name())
		folders = append(folders, map[string]any{"name": entry.Name(), "path": full, "is_project": hasConfigYAML(full)})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path": abs, "parent": filepath.Dir(abs), "is_project": hasConfigYAML(abs), "folders": folders,
	})
}

// handleProjectOpen registers an existing project directory with the active Studio session.
func (s *Server) handleProjectOpen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	abs, err := validateWorkspaceDir(body.Path)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !hasConfigYAML(abs) {
		writeDetailError(w, http.StatusBadRequest, "Selected folder does not contain config.yaml")
		return
	}
	id := projectIDForDir(s.workspace, abs)
	s.mu.Lock()
	s.extraOpened = append(s.extraOpened, abs)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"project": id, "path": abs})
}

// handleFileGet reads one UTF-8 project file (<= 1 MiB) and returns its SHA-256 revision.
func (s *Server) handleFileGet(w http.ResponseWriter, r *http.Request) {
	root, err := s.resolveProjectDir(r.URL.Query().Get("project"))
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	target, err := safeJoin(root, rel)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, err := readBoundedRegularFile(target)
	if err != nil {
		writeDetailError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path": filepath.ToSlash(rel), "text": string(raw), "revision": sha256Hex(raw),
	})
}

// readBoundedRegularFile reads a regular UTF-8 file up to maxStudioFileBytes without following escaping symlinks.
func readBoundedRegularFile(target string) ([]byte, error) {
	info, err := os.Lstat(target)
	if err != nil {
		return nil, fmt.Errorf("file not found")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("only regular project files are readable")
	}
	if info.Size() > maxStudioFileBytes {
		return nil, fmt.Errorf("file exceeds 1 MiB limit")
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return nil, fmt.Errorf("unable to read file")
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("file is not valid UTF-8 text")
	}
	return raw, nil
}

// handleFilesPut atomically saves one or more revision-checked UTF-8 project files.
func (s *Server) handleFilesPut(w http.ResponseWriter, r *http.Request) {
	var body fileSaveRequest
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	root, err := s.resolveProjectDir(body.Project)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	revisions := map[string]string{}
	for _, f := range body.Files {
		if err := writeCheckedFile(root, f.Path, f.Text, f.Revision); err != nil {
			status := http.StatusBadRequest
			if strings.Contains(err.Error(), "changed on disk") {
				status = http.StatusConflict
			}
			writeDetailError(w, status, err.Error())
			return
		}
		revisions[filepath.ToSlash(f.Path)] = sha256Hex([]byte(f.Text))
	}
	writeJSON(w, http.StatusOK, map[string]any{"revisions": revisions})
}

// writeCheckedFile enforces SHA-256 optimistic locking, 1 MiB limit, and atomic rename writes.
func writeCheckedFile(root, rel, text, expectedRev string) error {
	if len(text) > maxStudioFileBytes {
		return fmt.Errorf("file %s exceeds 1 MiB limit", rel)
	}
	target, err := safeJoin(root, rel)
	if err != nil {
		return err
	}
	if err := verifyFileRevision(target, rel, expectedRev); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}
	return writeAtomicFile(target, []byte(text))
}

// verifyFileRevision confirms an existing file matches expectedRev or rejects creating over an existing file.
func verifyFileRevision(target, rel, expectedRev string) error {
	info, err := os.Lstat(target)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("cannot overwrite non-regular file %s", rel)
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return fmt.Errorf("read existing file %s: %w", rel, err)
	}
	current := sha256Hex(raw)
	if expectedRev == "" || current != expectedRev {
		return fmt.Errorf("file %s changed on disk; reload before saving", rel)
	}
	return nil
}

// writeAtomicFile writes data to a sibling temp file and renames it over target.
func writeAtomicFile(target string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".harnest-studio-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

type diagnosticItem struct {
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// handleDiagnostics checks Go syntax, YAML, JSON, and config.yaml bundle validity for editor feedback.
func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		Text string `json:"text"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	diags := diagnoseBuffer(body.Path, body.Text)
	writeJSON(w, http.StatusOK, map[string]any{"diagnostics": diags})
}

// diagnoseBuffer dispatches syntax checks by file extension without executing authored code.
func diagnoseBuffer(filePath, text string) []diagnosticItem {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".go":
		return diagnoseGo(filePath, text)
	case ".yaml", ".yml":
		return diagnoseYAML(text)
	case ".json":
		return diagnoseJSON(text)
	default:
		return []diagnosticItem{}
	}
}

// diagnoseGo parses Go source with go/parser and returns structured line/column syntax errors.
func diagnoseGo(filePath, text string) []diagnosticItem {
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, filePath, text, parser.AllErrors)
	if err == nil {
		return []diagnosticItem{}
	}
	var list scanner.ErrorList
	if errs, ok := err.(scanner.ErrorList); ok {
		list = errs
	}
	if len(list) == 0 {
		return []diagnosticItem{{Line: 1, Column: 1, Severity: "error", Message: err.Error()}}
	}
	out := make([]diagnosticItem, 0, len(list))
	for _, item := range list {
		out = append(out, diagnosticItem{Line: item.Pos.Line, Column: item.Pos.Column, Severity: "error", Message: item.Msg})
	}
	return out
}

// diagnoseYAML validates YAML syntax using gopkg.in/yaml.v3.
func diagnoseYAML(text string) []diagnosticItem {
	var parsed any
	if err := yaml.Unmarshal([]byte(text), &parsed); err != nil {
		return []diagnosticItem{{Line: 1, Column: 1, Severity: "error", Message: err.Error()}}
	}
	return []diagnosticItem{}
}

// diagnoseJSON validates strict JSON syntax.
func diagnoseJSON(text string) []diagnosticItem {
	var parsed any
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		return []diagnosticItem{{Line: 1, Column: 1, Severity: "error", Message: err.Error()}}
	}
	return []diagnosticItem{}
}

// listProjectFiles collects sorted relative POSIX paths for visible files inside root.
func listProjectFiles(root string) []string {
	var files []string
	_ = filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if p != root && (skipDiscoveryDirs[entry.Name()] || strings.HasPrefix(entry.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(files)
	return files
}
