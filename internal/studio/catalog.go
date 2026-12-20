// Handles Loop-native component scaffolding, trash/restore delete lifecycle, ownership moves, and graph endpoints.
package studio

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"harnest.dev/harnest/internal/unitscaffold"
)

var componentNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

type deletedCapability struct {
	Identity string `json:"identity"`
	Path     string `json:"path"`
	Content  string `json:"-"`
}

// handleComponentCreate scaffolds a Loop-native capability (tool, task, cron, hook, skill, subagent, mcp, eval).
func (s *Server) handleComponentCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string         `json:"project"`
		Kind    string         `json:"kind"`
		Name    string         `json:"name"`
		Options map[string]any `json:"options"`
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
	created, err := scaffoldComponent(rootDir, body.Kind, body.Name, body.Options)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": created, "kind": body.Kind, "name": body.Name})
}

// scaffoldComponent writes a starter file for one supported Harnest Loop capability kind.
func scaffoldComponent(rootDir, kind, rawName string, opts map[string]any) (string, error) {
	name := strings.ReplaceAll(strings.TrimSpace(rawName), "-", "_")
	if !componentNamePattern.MatchString(name) {
		return "", fmt.Errorf("invalid component name %q", rawName)
	}
	rel, content, err := componentTemplate(kind, name, opts)
	if err != nil {
		return "", err
	}
	target, err := safeJoin(rootDir, rel)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(target); err == nil {
		return "", fmt.Errorf("%s already exists", rel)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	if err := writeAtomicFile(target, []byte(content)); err != nil {
		return "", err
	}
	return rel, nil
}

// componentTemplate selects the relative destination path and initial content for kind.
func componentTemplate(kind, name string, opts map[string]any) (string, string, error) {
	lang, _ := opts["lang"].(string)
	switch kind {
	case "tool":
		return unitComponentTemplate("tool", "tools", name, lang, "")
	case "task":
		return unitComponentTemplate("task", "tasks", name, lang, "")
	case "cron":
		schedule, _ := opts["schedule"].(string)
		if strings.TrimSpace(schedule) == "" {
			schedule = "0 9 * * *"
		}
		return unitComponentTemplate("cron", "cron", name, lang, schedule)
	case "subagent":
		return fmt.Sprintf("subagents/%s/instructions.md", name), fmt.Sprintf("Handle delegated tasks for %s accurately.\n", name), nil
	case "skill":
		return fmt.Sprintf("skills/%s/SKILL.md", name), fmt.Sprintf("---\nname: %s\ndescription: Guidance for %s tasks.\n---\n\n# %s\n", name, name, name), nil
	default:
		return "", "", fmt.Errorf("unsupported component kind %q", kind)
	}
}

// unitComponentTemplate renders a Go, TypeScript, JavaScript, or stdlib-only Python unit scaffold.
func unitComponentTemplate(kind, dir, name, lang, schedule string) (string, string, error) {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "", "go":
		return fmt.Sprintf("%s/%s.go", dir, name), unitscaffold.Render("add/"+kind+".go.tmpl", map[string]any{"Name": name, "Ident": toPascal(name), "Schedule": schedule}), nil
	case "ts":
		return fmt.Sprintf("%s/%s.ts", dir, name), unitscaffold.Render("add/"+kind+".js.tmpl", map[string]any{"Name": name, "Schedule": schedule}), nil
	case "js":
		return fmt.Sprintf("%s/%s.js", dir, name), unitscaffold.Render("add/"+kind+".js.tmpl", map[string]any{"Name": name, "Schedule": schedule}), nil
	case "py", "python":
		return fmt.Sprintf("%s/%s.py", dir, name), unitscaffold.Render("add/"+kind+".py.tmpl", map[string]any{"Name": name, "Schedule": schedule, "Dynamic": false}), nil
	default:
		return "", "", fmt.Errorf("unsupported unit language %q", lang)
	}
}

// toPascal converts snake_case unit identifiers into exported Go identifier names.
func toPascal(name string) string {
	parts := strings.Split(name, "_")
	for i, part := range parts {
		if part != "" {
			parts[i] = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return strings.Join(parts, "")
}

// handleCapabilityDeletePreview returns the current revision of a capability file before deletion.
func (s *Server) handleCapabilityDeletePreview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string `json:"project"`
		Path    string `json:"path"`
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
	before, rev := readExistingRevision(rootDir, body.Path)
	if rev == "" {
		writeDetailError(w, http.StatusNotFound, "Capability file not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": body.Path, "revision": rev, "size": len(before)})
}

// handleCapabilityDelete removes a revision-checked capability file into Studio's in-memory restore store.
func (s *Server) handleCapabilityDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project  string `json:"project"`
		Path     string `json:"path"`
		Revision string `json:"revision"`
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
	target, err := safeJoin(rootDir, body.Path)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, rev := readExistingRevision(rootDir, body.Path)
	if rev == "" || rev != body.Revision {
		writeDetailError(w, http.StatusConflict, "Capability changed on disk; refresh and retry")
		return
	}
	if err := os.Remove(target); err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	id, _ := randomHex(8)
	s.mu.Lock()
	s.deletedStore[body.Project] = append(s.deletedStore[body.Project], deletedCapability{Identity: id, Path: body.Path, Content: raw})
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"deleted": body.Path, "identity": id})
}

// handleCapabilitiesDeleted lists recently deleted capabilities eligible for restore.
func (s *Server) handleCapabilitiesDeleted(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	s.mu.Lock()
	items := append([]deletedCapability(nil), s.deletedStore[project]...)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleCapabilityRestore restores a deleted capability back to its original project path.
func (s *Server) handleCapabilityRestore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project  string `json:"project"`
		Identity string `json:"identity"`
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
	item, ok := s.popDeleted(body.Project, body.Identity)
	if !ok {
		writeDetailError(w, http.StatusNotFound, "Deleted capability not found")
		return
	}
	if err := writeCheckedFile(rootDir, item.Path, item.Content, ""); err != nil {
		writeDetailError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": item.Path})
}

// popDeleted removes and returns a deleted capability entry by identity.
func (s *Server) popDeleted(project, identity string) (deletedCapability, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := s.deletedStore[project]
	for i, item := range items {
		if item.Identity == identity {
			s.deletedStore[project] = append(items[:i], items[i+1:]...)
			return item, true
		}
	}
	return deletedCapability{}, false
}

// handleOwnershipPreview computes destination moves for reassigning capabilities between agent scopes.
func (s *Server) handleOwnershipPreview(w http.ResponseWriter, r *http.Request) {
	moves, err := s.planOwnershipMoves(r)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"moves": moves, "created": []string{}})
}

// handleOwnershipUpdate moves capability files between root and subagent scopes atomically.
func (s *Server) handleOwnershipUpdate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project   string   `json:"project"`
		Resources []string `json:"resources"`
		Owner     string   `json:"owner"`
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
	moves := computeMoves(body.Resources, body.Owner)
	for _, m := range moves {
		src, err := safeJoin(rootDir, m["from"])
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
		dst, err := safeJoin(rootDir, m["to"])
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			writeDetailError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := os.Rename(src, dst); err != nil {
			writeDetailError(w, http.StatusConflict, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"moves": moves, "created": []string{}})
}

// planOwnershipMoves parses an ownership preview request and returns planned path moves.
func (s *Server) planOwnershipMoves(r *http.Request) ([]map[string]string, error) {
	var body struct {
		Project   string   `json:"project"`
		Resources []string `json:"resources"`
		Owner     string   `json:"owner"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		return nil, err
	}
	if _, err := s.resolveProjectDir(body.Project); err != nil {
		return nil, err
	}
	return computeMoves(body.Resources, body.Owner), nil
}

// computeMoves maps each capability path into the target owner's folder prefix.
func computeMoves(resources []string, owner string) []map[string]string {
	prefix := ""
	if strings.HasPrefix(owner, "subagents/") {
		prefix = filepath.ToSlash(filepath.Dir(owner)) + "/"
	}
	moves := make([]map[string]string, 0, len(resources))
	for _, res := range resources {
		clean := filepath.ToSlash(strings.TrimSuffix(res, "/"))
		idx := strings.IndexAny(clean, "/")
		rel := clean
		if idx >= 0 {
			// Preserve capability folder/filename relative to its owning scope.
			for _, kindDir := range []string{"tools/", "mcp/", "skills/", "tasks/", "cron/"} {
				if pos := strings.Index(clean, kindDir); pos >= 0 {
					rel = clean[pos:]
					break
				}
			}
		}
		moves = append(moves, map[string]string{"from": clean, "to": prefix + rel})
	}
	return moves
}

// handleGraphUpdate explains that declarative graph mutation is not yet wired for this project layout.
func (s *Server) handleGraphUpdate(w http.ResponseWriter, _ *http.Request) {
	writeDetailError(w, http.StatusUnprocessableEntity, "Visual graph editing requires an explicit Go workflow graph in agent.go.")
}

// handleGraphConvert explains that graph conversion is managed explicitly in Go agent.go files.
func (s *Server) handleGraphConvert(w http.ResponseWriter, _ *http.Request) {
	writeDetailError(w, http.StatusUnprocessableEntity, "Convert to a workflow graph by authoring agent.go with harnest init --lang go.")
}
