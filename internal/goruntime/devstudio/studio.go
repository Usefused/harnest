// Package devstudio builds non-executing Studio architecture projections and
// serves local-only Studio source previews for native and Python workspaces.
package devstudio

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/agentir"
)

// ignoredWorkspaceDirs mirrors v0.5.1 source_tree.IGNORED_SOURCE_DIRECTORIES plus Studio's "cache" exclusion.
var ignoredWorkspaceDirs = map[string]bool{
	".adk":          true,
	".git":          true,
	".harnest":      true,
	".mypy_cache":   true,
	".pytest_cache": true,
	".ruff_cache":   true,
	".venv":         true,
	"__pycache__":   true,
	"node_modules":  true,
	"venv":          true,
	"cache":         true,
}

// ignoredWorkspaceFiles mirrors v0.5.1 source_tree._IGNORED_SOURCE_FILES plus OS metadata artifacts.
var ignoredWorkspaceFiles = map[string]bool{
	"harnest-development.lock": true,
	"harnest-eval.lock":        true,
	"harnest-compile.lock":     true,
	".DS_Store":                true,
}

// studioFile captures file identity and metadata without exposing raw source contents.
type studioFile struct {
	Path       string   `json:"path"`
	Digest     string   `json:"digest"`
	Size       int64    `json:"size"`
	MtimeNs    int64    `json:"mtime_ns"`
	Language   string   `json:"language"`
	LibImports []string `json:"lib_imports"`
}

// studioBlock describes one statically recognized declaration or graph node on the Studio canvas.
type studioBlock struct {
	ID      string         `json:"id"`
	Kind    string         `json:"kind"`
	Name    string         `json:"name"`
	Path    string         `json:"path"`
	Line    int            `json:"line"`
	EndLine int            `json:"end_line"`
	Config  map[string]any `json:"config"`
}

// studioConnection represents a directed workflow, capability, or delegation edge between two blocks.
type studioConnection struct {
	Kind   string `json:"kind"`
	Graph  string `json:"graph"`
	Source string `json:"source"`
	Target string `json:"target"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Route  any    `json:"route,omitempty"`
}

// studioDiagnostic records a static workspace inspection warning or error without raw source bodies.
type studioDiagnostic struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
}

// studioSnapshot holds one immutable per-generation Studio architecture projection.
type studioSnapshot struct {
	Framework    string
	Mode         string
	SourceDigest string
	Scopes       []string
	Files        []studioFile
	Blocks       []studioBlock
	Connections  []studioConnection
	Diagnostics  []studioDiagnostic
}

// handleStudioProjection serves GET /_harnest/studio with architecture blocks, edges, files, and local source flag.
func (s *Store) handleStudioProjection(w http.ResponseWriter, r *http.Request) {
	// Return 404 when neither a ProjectDir nor an IR Document is available for this runtime.
	if strings.TrimSpace(s.cfg.ProjectDir) == "" && s.cfg.Document == nil {
		writeDetailError(w, http.StatusNotFound, "Architecture is unavailable for this runtime; serve a compiled Harnest agent")
		return
	}
	snap, err := s.getStudioSnapshot(r.Context())
	// Sanitize workspace inspection errors as 422 without leaking local filesystem paths.
	if err != nil || snap == nil {
		writeDetailError(w, http.StatusUnprocessableEntity, "Unable to inspect this build's source")
		return
	}
	sourceAvail := isLocalAccess(r) && strings.TrimSpace(s.cfg.ProjectDir) != ""
	writeJSON(w, http.StatusOK, snap.toResponseMap(sourceAvail))
}

// handleStudioSource serves GET /_harnest/studio/source?path=<rel> for local unchanged indexed files.
func (s *Store) handleStudioSource(w http.ResponseWriter, r *http.Request) {
	// Enforce local loopback, Host, Origin, and Sec-Fetch-Site checks before reading any file metadata.
	if !isLocalAccess(r) {
		writeDetailError(w, http.StatusForbidden, "Source previews are available only in local development")
		return
	}
	// Return 404 when serving an IR-only artifact with no source directory.
	if strings.TrimSpace(s.cfg.ProjectDir) == "" {
		writeDetailError(w, http.StatusNotFound, "Source is unavailable for this runtime")
		return
	}
	// Require explicit path query parameter.
	if !r.URL.Query().Has("path") {
		writeDetailError(w, http.StatusUnprocessableEntity, "Query parameter 'path' is required")
		return
	}
	payload, err := s.readIndexedStudioSource(r.Context(), r.URL.Query().Get("path"))
	// Surface 404, 409, 413, or 422 errors with exact v0.5.1 detail strings.
	if err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "Unable to read this build's source")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// readIndexedStudioSource reads relPath only if it belongs to the cached snapshot and matches its build digest.
func (s *Store) readIndexedStudioSource(ctx interface{ Done() <-chan struct{} }, relPath string) (map[string]string, error) {
	_ = ctx
	snap, err := s.getStudioSnapshot(nil)
	// Report 422 when the underlying build snapshot could not be constructed.
	if err != nil || snap == nil {
		return nil, newStatusError(http.StatusUnprocessableEntity, "Unable to read this build's source")
	}
	expectedDigest, found := snap.lookupFileDigest(relPath)
	// Restrict previews strictly to indexed snapshot files carrying allowed text suffixes.
	if !found || !hasAllowedSourceExt(relPath) {
		return nil, newStatusError(http.StatusNotFound, "Source file not available")
	}
	root, err := canonicalWorkspaceDir(s.cfg.ProjectDir)
	// Reject previews if the project directory vanished after startup.
	if err != nil {
		return nil, newStatusError(http.StatusUnprocessableEntity, "Unable to read this build's source")
	}
	return readVerifiedSnapshotFile(root, relPath, expectedDigest)
}

// readVerifiedSnapshotFile verifies symlink-free containment, 1 MiB preview bound, and sha256 snapshot match.
func readVerifiedSnapshotFile(root, relPath, expectedDigest string) (map[string]string, error) {
	parts, err := splitSafeRelativePath(relPath)
	// Reject traversal, hidden files, or invalid path syntax with 404.
	if err != nil {
		return nil, err
	}
	absPath, err := resolveContainedTarget(root, parts)
	// Reject symlink swaps made after snapshot indexing (test_playground_studio.py:85-93).
	if err != nil {
		return nil, err
	}
	text, digest, exists, err := readBoundedUTF8File(absPath, true)
	// Propagate 413 oversized preview or UTF-8 errors.
	if err != nil {
		return nil, err
	}
	// Report 404 if the indexed file was deleted from disk.
	if !exists {
		return nil, newStatusError(http.StatusNotFound, "Source file not available")
	}
	// Return 409 Conflict when on-disk contents diverged from the served build snapshot.
	if digest != expectedDigest {
		return nil, newStatusError(http.StatusConflict, "Build source changed; restart the server to inspect the new build")
	}
	return map[string]string{"path": relPath, "text": text}, nil
}

// lookupFileDigest finds the recorded sha256 hex digest for relPath in snap.Files.
func (snap *studioSnapshot) lookupFileDigest(relPath string) (string, bool) {
	for _, f := range snap.Files {
		// Match exact POSIX relative file path.
		if f.Path == relPath {
			return f.Digest, true
		}
	}
	return "", false
}

// toResponseMap formats snap into the JSON wire response for GET /_harnest/studio.
func (snap *studioSnapshot) toResponseMap(sourceAvailable bool) map[string]any {
	warnings := make([]studioDiagnostic, 0, len(snap.Diagnostics))
	for _, d := range snap.Diagnostics {
		// Collect warning-severity diagnostics into the warnings alias array.
		if d.Severity == "warning" {
			warnings = append(warnings, d)
		}
	}
	return map[string]any{
		"read_only":        true,
		"source_available": sourceAvailable,
		"framework":        snap.Framework,
		"mode":             snap.Mode,
		"source_digest":    snap.SourceDigest,
		"scopes":           nonNilStringSlice(snap.Scopes),
		"files":            nonNilSlice(snap.Files),
		"blocks":           nonNilSlice(snap.Blocks),
		"connections":      nonNilSlice(snap.Connections),
		"edges":            nonNilSlice(snap.Connections),
		"diagnostics":      nonNilSlice(snap.Diagnostics),
		"warnings":         warnings,
	}
}

// nonNilSlice guarantees empty slices serialize as [] rather than JSON null.
func nonNilSlice[T any](items []T) []T {
	// Allocate a zero-length slice when items is nil.
	if items == nil {
		return []T{}
	}
	return items
}

// nonNilStringSlice returns items when non-nil or an empty string slice.
func nonNilStringSlice(items []string) []string {
	return nonNilSlice(items)
}

// getStudioSnapshot computes and caches the generation's Studio projection on first access.
func (s *Store) getStudioSnapshot(ctx interface{ Done() <-chan struct{} }) (*studioSnapshot, error) {
	_ = ctx
	s.studioOnce.Do(func() {
		s.snapshot, s.studioErr = s.computeGenerationSnapshot()
	})
	return s.snapshot, s.studioErr
}

// computeGenerationSnapshot builds the initial Studio projection from ProjectDir and/or Config.Document.
func (s *Store) computeGenerationSnapshot() (*studioSnapshot, error) {
	// When no ProjectDir is configured, synthesize a read-only projection strictly from Config.Document.
	if strings.TrimSpace(s.cfg.ProjectDir) == "" {
		return buildDocumentOnlySnapshot(s.cfg.Document), nil
	}
	root, err := canonicalWorkspaceDir(s.cfg.ProjectDir)
	// Return an error so handleStudioProjection responds with 422 on missing directories.
	if err != nil {
		return nil, err
	}
	return s.currentWorkspaceProjection(nil, root)
}

// currentWorkspaceProjection inspects root live (using Python inspector for agent.py when available, else native Go).
func (s *Store) currentWorkspaceProjection(_ any, root string) (*studioSnapshot, error) {
	mode := detectWorkspaceMode(root)
	// Delegate Python-authored projects to harnest.playground_studio when a host Python interpreter is configured.
	if isPythonProjectDir(root) && strings.TrimSpace(s.cfg.Python) != "" {
		snap, err := s.pythonInspectWorkspace(root, mode)
		// Return the Python AST projection when subprocess inspection succeeds; otherwise fall back to native indexing.
		if err == nil {
			return snap, nil
		}
	}
	return buildNativeWorkspaceSnapshot(root, mode, s.cfg.Document), nil
}

// buildDocumentOnlySnapshot projects blocks and edges purely from doc when no source folder is mounted.
func buildDocumentOnlySnapshot(doc *agentir.Document) *studioSnapshot {
	snap := &studioSnapshot{
		Framework:    detectDocumentFramework(doc, ""),
		Mode:         "managed",
		SourceDigest: "",
		Scopes:       []string{"."},
		Files:        []studioFile{},
		Blocks:       []studioBlock{},
		Connections:  []studioConnection{},
		Diagnostics:  []studioDiagnostic{},
	}
	// Return an empty projection safely if doc is nil.
	if doc == nil {
		return snap
	}
	snap.SourceDigest = doc.Digest
	projectIRIntoSnapshot(snap, "", doc, "managed")
	sortSnapshotEntities(snap)
	return snap
}

// buildNativeWorkspaceSnapshot walks workspace files and projects native YAML, plugins, skills, and IR declarations.
func buildNativeWorkspaceSnapshot(root, mode string, configuredDoc *agentir.Document) *studioSnapshot {
	var diags []studioDiagnostic
	files := walkWorkspaceSourceFiles(root, &diags)
	doc := resolveProjectionDocument(root, configuredDoc, &diags)
	snap := &studioSnapshot{
		Framework:    detectDocumentFramework(doc, root),
		Mode:         mode,
		SourceDigest: computeWorkspaceSourceDigest(files),
		Files:        files,
		Blocks:       []studioBlock{},
		Connections:  []studioConnection{},
		Diagnostics:  diags,
	}
	appendWorkspaceConfigBlock(root, &snap.Blocks, &snap.Diagnostics)
	appendInstructionsBlocks(files, &snap.Blocks)
	appendPluginManifestBlocks(root, files, &snap.Blocks, &snap.Diagnostics)
	projectIRIntoSnapshot(snap, root, doc, mode)
	appendUncompiledDiskResources(root, doc, &snap.Blocks, &snap.Diagnostics)
	sortSnapshotEntities(snap)
	scopes, _ := deriveScopesFromBlocks(root, snap.Blocks)
	snap.Scopes = scopes
	return snap
}

// resolveProjectionDocument returns configuredDoc when set, or attempts LoadDeclarativeBundle on native folders.
func resolveProjectionDocument(root string, configuredDoc *agentir.Document, diags *[]studioDiagnostic) *agentir.Document {
	// Prefer the caller-supplied compiled IR Document of the active generation.
	if configuredDoc != nil {
		return configuredDoc
	}
	// Do not invoke LoadDeclarativeBundle on Python-rooted workspaces.
	if isPythonProjectDir(root) {
		return nil
	}
	doc, err := agentir.LoadDeclarativeBundle(root, filepath.Base(root))
	// Record bundle load errors as diagnostics when a native workspace root (config.yaml + instructions.md/agent.go) exists.
	if err != nil {
		if regularFileExists(filepath.Join(root, "config.yaml")) && (regularFileExists(filepath.Join(root, "instructions.md")) || regularFileExists(filepath.Join(root, "agent.go"))) {
			*diags = append(*diags, studioDiagnostic{
				Severity: "error",
				Code:     "bundle_parse_error",
				Message:  "Unable to load native agent bundle",
				Path:     "config.yaml",
				Line:     1,
			})
		}
		return nil
	}
	return doc
}

// walkWorkspaceSourceFiles enumerates non-ignored regular files under root without following symlinks.
func walkWorkspaceSourceFiles(root string, diags *[]studioDiagnostic) []studioFile {
	var files []studioFile
	walkWorkspaceDir(root, "", &files, diags)
	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	return files
}

// walkWorkspaceDir recursively scans one symlink-free directory inside root in lexicographical order.
func walkWorkspaceDir(root, relDir string, files *[]studioFile, diags *[]studioDiagnostic) {
	absDir := root
	// Join relative subdirectory when descending below the workspace root.
	if relDir != "" {
		absDir = filepath.Join(root, filepath.FromSlash(relDir))
	}
	entries, err := os.ReadDir(absDir)
	// Stop descending if the directory cannot be listed.
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		relPath := joinPOSIXRel(relDir, name)
		// Prune ignored cache, lock, secret .env, and temporary editor files before Lstat inspection.
		if isIgnoredWorkspaceEntry(name, entry.IsDir()) {
			continue
		}
		inspectWalkEntry(root, relPath, filepath.Join(absDir, name), files, diags)
	}
}

// inspectWalkEntry hashes regular files, recurses into real directories, and records warnings for symlinks.
func inspectWalkEntry(root, relPath, absPath string, files *[]studioFile, diags *[]studioDiagnostic) {
	info, err := os.Lstat(absPath)
	// Ignore entries that disappeared concurrently during walking.
	if err != nil {
		return
	}
	// Refuse to follow symlinked files or directories and emit a v0.5.1 symlink_ignored warning.
	if info.Mode()&os.ModeSymlink != 0 {
		recordSymlinkDiagnostic(diags, relPath, info)
		return
	}
	// Recurse into real directories when not in ignoredWorkspaceDirs.
	if info.IsDir() {
		if !ignoredWorkspaceDirs[path.Base(relPath)] {
			walkWorkspaceDir(root, relPath, files, diags)
		}
		return
	}
	// Index regular files by content sha256 digest and size.
	if info.Mode().IsRegular() {
		if sf, ok := hashStudioSourceFile(relPath, absPath, info); ok {
			*files = append(*files, sf)
		}
	}
}

// recordSymlinkDiagnostic appends a symlink_ignored warning when diags collector is non-nil.
func recordSymlinkDiagnostic(diags *[]studioDiagnostic, relPath string, _ os.FileInfo) {
	// Skip diagnostic collection during lightweight path indexing calls.
	if diags == nil {
		return
	}
	*diags = append(*diags, studioDiagnostic{
		Severity: "warning",
		Code:     "symlink_ignored",
		Message:  "Studio does not inspect symlinked entries",
		Path:     relPath,
		Line:     0,
	})
}

// isIgnoredWorkspaceEntry reports whether name matches ignored directories, lockfiles, .env secrets, or temp files.
func isIgnoredWorkspaceEntry(name string, isDir bool) bool {
	// Exclude cache and virtualenv directories immediately.
	if isDir && ignoredWorkspaceDirs[name] {
		return true
	}
	// Exclude lockfiles, .env*, and atomic write temp files (.harnest-edit-*).
	if ignoredWorkspaceFiles[name] || name == ".env" || strings.HasPrefix(name, ".env.") {
		return true
	}
	return strings.HasPrefix(name, ".harnest-edit-")
}

// joinPOSIXRel joins dir and name with a forward slash when dir is non-empty.
func joinPOSIXRel(dir, name string) string {
	// Keep root-level filenames bare without a leading slash.
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// hashStudioSourceFile computes the sha256 hex digest and language tag for one regular workspace file.
func hashStudioSourceFile(relPath, absPath string, info os.FileInfo) (studioFile, bool) {
	raw, err := os.ReadFile(absPath)
	// Skip unreadable files quietly rather than failing the whole projection.
	if err != nil {
		return studioFile{}, false
	}
	sum := sha256.Sum256(raw)
	return studioFile{
		Path:       relPath,
		Digest:     hex.EncodeToString(sum[:]),
		Size:       info.Size(),
		MtimeNs:    info.ModTime().UnixNano(),
		Language:   classifyFileLanguage(relPath),
		LibImports: []string{},
	}, true
}

// classifyFileLanguage maps file extensions to Studio language identifiers matching v0.5.1 _language().
func classifyFileLanguage(relPath string) string {
	// Match v0.5.1 language labels plus native Go/TypeScript unit extensions.
	switch strings.ToLower(path.Ext(relPath)) {
	case ".json":
		// Classify JSON schemas, plugin manifests, and eval suites.
		return "json"
	case ".md", ".mdx":
		// Classify instructions.md and SKILL.md documents.
		return "markdown"
	case ".py":
		// Classify Python entrypoints and unit modules.
		return "python"
	case ".toml":
		// Classify pyproject.toml configuration files.
		return "toml"
	case ".yaml", ".yml":
		// Classify native declarative YAML specifications.
		return "yaml"
	case ".go":
		// Classify Go unit source files.
		return "go"
	case ".ts":
		// Classify TypeScript unit source files.
		return "typescript"
	case ".js", ".mjs":
		// Classify JavaScript unit source files.
		return "javascript"
	default:
		return "text"
	}
}

// computeWorkspaceSourceDigest combines sorted file paths and digests identically to v0.5.1 _source_digest.
func computeWorkspaceSourceDigest(files []studioFile) string {
	h := sha256.New()
	for _, f := range files {
		_, _ = h.Write([]byte(f.Path))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(f.Digest))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// detectWorkspaceMode reads spec.framework.mode from config.yaml when present, defaulting to "managed".
func detectWorkspaceMode(root string) string {
	// Default to managed mode when no root directory is available.
	if strings.TrimSpace(root) == "" {
		return "managed"
	}
	cfgMap, ok := readSafeConfigYAML(filepath.Join(root, "config.yaml"), nil)
	// Default to managed mode when config.yaml is absent or omitted framework.mode.
	if !ok {
		return "managed"
	}
	// Honor explicit spec.framework.mode ("managed" or "advanced") when set in config.yaml.
	if mode, exists := cfgMap["framework_mode"].(string); exists && strings.TrimSpace(mode) != "" {
		return strings.TrimSpace(mode)
	}
	return "managed"
}

// detectDocumentFramework resolves the declared framework label for Studio responses.
func detectDocumentFramework(_ *agentir.Document, root string) string {
	// Check config.yaml spec.framework.name if authored explicitly.
	if strings.TrimSpace(root) != "" {
		if cfgMap, ok := readSafeConfigYAML(filepath.Join(root, "config.yaml"), nil); ok {
			// Map legacy "native" framework alias to canonical "harnest" while preserving adk/langgraph labels.
			if fw, exists := cfgMap["framework_name"].(string); exists && fw != "" && fw != "native" {
				return fw
			}
		}
	}
	return "harnest"
}

// readSafeConfigYAML extracts only public identity fields from config.yaml, never environment or secrets.
func readSafeConfigYAML(absConfigPath string, diags *[]studioDiagnostic) (map[string]any, bool) {
	info, err := os.Lstat(absConfigPath)
	// Skip absent or symlinked config.yaml files.
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSourceBytes {
		return nil, false
	}
	raw, err := os.ReadFile(absConfigPath)
	// Skip unreadable config.yaml files.
	if err != nil {
		return nil, false
	}
	var parsed map[string]any
	// Record a config_parse_error diagnostic if config.yaml contains invalid YAML.
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		appendDiagnostic(diags, "error", "config_parse_error", "Unable to parse config.yaml", "config.yaml", 1)
		return nil, false
	}
	// Require a top-level YAML mapping in config.yaml.
	if parsed == nil {
		appendDiagnostic(diags, "error", "invalid_config", "config.yaml must contain a mapping", "config.yaml", 1)
		return nil, false
	}
	return extractPublicConfigFields(parsed), true
}

// extractPublicConfigFields copies public metadata and framework strings from a decoded config.yaml map.
func extractPublicConfigFields(parsed map[string]any) map[string]any {
	out := map[string]any{}
	copyPublicStrings(out, asSubMap(parsed, "metadata"), "", "name", "displayName")
	spec := asSubMap(parsed, "spec")
	copyPublicStrings(out, spec, "", "entrypoint")
	copyPublicStrings(out, asSubMap(spec, "framework"), "framework_", "name", "mode")
	copyPublicStrings(out, asSubMap(spec, "runtime"), "runtime_", "version")
	return out
}

// asSubMap returns m[key] when it is a map[string]any, or nil otherwise.
func asSubMap(m map[string]any, key string) map[string]any {
	// Guard against nil parent maps.
	if m == nil {
		return nil
	}
	sub, _ := m[key].(map[string]any)
	return sub
}

// copyPublicStrings copies non-empty string entries named in keys from src into dst with keyPrefix.
func copyPublicStrings(dst, src map[string]any, keyPrefix string, keys ...string) {
	// Skip nil subsections cleanly.
	if src == nil {
		return
	}
	for _, k := range keys {
		// Copy only public string scalars, omitting maps, slices, or secrets.
		if s, ok := src[k].(string); ok && s != "" {
			dst[keyPrefix+k] = s
		}
	}
}

// appendDiagnostic appends a studioDiagnostic when diags is non-nil.
func appendDiagnostic(diags *[]studioDiagnostic, severity, code, msg, relPath string, line int) {
	// Allow callers that do not collect diagnostics to pass nil.
	if diags == nil {
		return
	}
	*diags = append(*diags, studioDiagnostic{
		Severity: severity,
		Code:     code,
		Message:  msg,
		Path:     relPath,
		Line:     line,
	})
}

// appendWorkspaceConfigBlock adds the config.yaml:workspace block when config.yaml exists in root.
func appendWorkspaceConfigBlock(root string, blocks *[]studioBlock, diags *[]studioDiagnostic) {
	cfgFields, ok := readSafeConfigYAML(filepath.Join(root, "config.yaml"), diags)
	// Omit workspace block when config.yaml is absent or invalid.
	if !ok {
		return
	}
	wsName, _ := cfgFields["name"].(string)
	// Fall back to the workspace folder basename when metadata.name is omitted.
	if wsName == "" {
		wsName = filepath.Base(root)
	}
	*blocks = append(*blocks, studioBlock{
		ID:      "config.yaml:workspace",
		Kind:    "workspace",
		Name:    wsName,
		Path:    "config.yaml",
		Line:    1,
		EndLine: 1,
		Config:  cfgFields,
	})
}

// appendInstructionsBlocks emits an instructions block for every indexed instructions.md file matching playground_studio.py:40-46.
func appendInstructionsBlocks(files []studioFile, blocks *[]studioBlock) {
	for _, f := range files {
		// Match root instructions.md as well as subagents/*/instructions.md.
		if path.Base(f.Path) == "instructions.md" {
			*blocks = append(*blocks, studioBlock{
				ID:      f.Path + ":instructions",
				Kind:    "instructions",
				Name:    "Instructions",
				Path:    f.Path,
				Line:    1,
				EndLine: 1,
				Config:  map[string]any{},
			})
		}
	}
}

// appendPluginManifestBlocks projects agent-plugins/*/plugin.json blocks without reading secrets.
func appendPluginManifestBlocks(root string, files []studioFile, blocks *[]studioBlock, diags *[]studioDiagnostic) {
	for _, f := range files {
		parts := strings.Split(f.Path, "/")
		// Match canonical agent-plugins/<name>/plugin.json manifests.
		if len(parts) == 3 && parts[0] == "agent-plugins" && parts[2] == "plugin.json" {
			projectSingleAgentPlugin(root, f.Path, parts[1], blocks, diags)
		}
	}
}

// projectSingleAgentPlugin reads public Agent Plugins 1.0 metadata from relPath into blocks.
func projectSingleAgentPlugin(root, relPath, fallbackName string, blocks *[]studioBlock, diags *[]studioDiagnostic) {
	absPath := filepath.Join(root, filepath.FromSlash(relPath))
	raw, err := os.ReadFile(absPath)
	// Skip unreadable plugin manifests with a warning diagnostic.
	if err != nil || len(raw) > maxSourceBytes {
		appendDiagnostic(diags, "warning", "plugin_manifest_error", "Unable to project plugin manifest", relPath, 1)
		return
	}
	var obj map[string]any
	// Reject malformed JSON plugin manifests with a warning diagnostic.
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		appendDiagnostic(diags, "warning", "plugin_manifest_error", "Unable to project plugin manifest", relPath, 1)
		return
	}
	name, _ := obj["name"].(string)
	// Fall back to the plugin directory name when name is absent.
	if name == "" {
		name = fallbackName
	}
	pluginDir := filepath.Dir(absPath)
	cfg := map[string]any{
		"standard": "Agent Plugins 1.0",
		"mcp":      regularFileExists(filepath.Join(pluginDir, "mcp.json")),
		"skills":   dirExistsNoSymlink(filepath.Join(pluginDir, "skills")),
	}
	copyPublicStrings(cfg, obj, "", "name", "version", "description")
	*blocks = append(*blocks, studioBlock{
		ID:      relPath + ":agent_plugin:" + name,
		Kind:    "agent_plugin",
		Name:    name,
		Path:    relPath,
		Line:    1,
		EndLine: 1,
		Config:  cfg,
	})
}

// projectIRIntoSnapshot converts compiled agentir.Document entities and managed relationships into Studio blocks and edges.
func projectIRIntoSnapshot(snap *studioSnapshot, root string, doc *agentir.Document, mode string) {
	// Skip IR projection when no compiled Document is available.
	if doc == nil {
		return
	}
	defaultFile := defaultRootDeclarationPath(root)
	agentBlocks := projectIRAgents(snap, root, doc, defaultFile)
	modelBlocks := projectIRModels(snap, doc, defaultFile)
	toolBlocks := projectIRTools(snap, root, doc, defaultFile)
	mcpBlocks := projectIRMCPServers(snap, root, doc, defaultFile)
	skillBlocks := projectIRSkills(snap, doc, defaultFile)
	sandboxBlocks := projectIRSandboxes(snap, root, doc, defaultFile)
	projectIRTasksCronsHooksExtensions(snap, root, doc, defaultFile)
	projectIRGraphs(snap, doc, defaultFile, agentBlocks, toolBlocks)
	// Connect managed agent capabilities and subagent delegations when running in managed mode.
	if mode == "managed" {
		connectManagedIRComposition(snap, doc, agentBlocks, modelBlocks, toolBlocks, mcpBlocks, skillBlocks, sandboxBlocks)
	}
}

// defaultRootDeclarationPath picks agent.go, agent.py, config.yaml, or instructions.md as the fallback root declaration path.
func defaultRootDeclarationPath(root string) string {
	// Default to config.yaml when projecting an IR-only snapshot without a workspace directory.
	if strings.TrimSpace(root) == "" {
		return "config.yaml"
	}
	for _, candidate := range []string{"agent.go", "agent.py", "config.yaml", "instructions.md"} {
		// Return the first existing regular root file.
		if regularFileExists(filepath.Join(root, candidate)) {
			return candidate
		}
	}
	return "config.yaml"
}

// regularFileExists reports whether absPath exists as a non-symlink regular file.
func regularFileExists(absPath string) bool {
	info, err := os.Lstat(absPath)
	return err == nil && info.Mode().IsRegular()
}

// dirExistsNoSymlink reports whether absPath exists as a non-symlink directory.
func dirExistsNoSymlink(absPath string) bool {
	info, err := os.Lstat(absPath)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

// projectIRAgents creates studioBlock entries for every AgentSpec in doc.Agents.
func projectIRAgents(snap *studioSnapshot, root string, doc *agentir.Document, defaultFile string) map[string]studioBlock {
	byID := make(map[string]studioBlock, len(doc.Agents))
	for _, id := range sortedMapKeys(doc.Agents) {
		ag := doc.Agents[id]
		relPath := locateAgentSourcePath(root, id, defaultFile)
		name := firstNonEmpty(ag.Name, id)
		block := studioBlock{
			ID:      relPath + ":agent:" + id,
			Kind:    "agent",
			Name:    name,
			Path:    relPath,
			Line:    1,
			EndLine: 1,
			Config:  buildSafeAgentBlockConfig(ag, name),
		}
		snap.Blocks = append(snap.Blocks, block)
		byID[id] = block
	}
	return byID
}

// locateAgentSourcePath resolves a subagent folder or file path when present, falling back to defaultFile.
func locateAgentSourcePath(root, id, defaultFile string) string {
	// Return defaultFile immediately when projecting without a workspace folder.
	if strings.TrimSpace(root) == "" {
		return defaultFile
	}
	candidates := []string{
		"subagents/" + id + "/agent.go",
		"subagents/" + id + "/agent.py",
		"subagents/" + id + "/instructions.md",
		"subagents/" + id + ".go",
		"subagents/" + id + ".py",
	}
	for _, rel := range candidates {
		// Select the exact subagent file when present on disk.
		if regularFileExists(filepath.Join(root, filepath.FromSlash(rel))) {
			return rel
		}
	}
	return defaultFile
}

// buildSafeAgentBlockConfig projects non-secret AgentSpec fields onto a Studio block config map.
func buildSafeAgentBlockConfig(ag agentir.AgentSpec, name string) map[string]any {
	cfg := map[string]any{"name": name, "model": ag.Model}
	// Copy optional public string and list metadata without exposing inline system instructions.
	if ag.Description != nil && *ag.Description != "" {
		cfg["description"] = *ag.Description
	}
	// Include history persistence policy when explicitly configured.
	if ag.History != "" {
		cfg["history"] = ag.History
	}
	// Include session state output_key when configured.
	if ag.OutputKey != nil && *ag.OutputKey != "" {
		cfg["output_key"] = *ag.OutputKey
	}
	copyNonEmptySlice(cfg, "tools", ag.Tools)
	copyNonEmptySlice(cfg, "mcp", ag.MCP)
	copyNonEmptySlice(cfg, "skills", ag.Skills)
	copyNonEmptySlice(cfg, "subagents", ag.Subagents)
	copyNonEmptySlice(cfg, "sandboxes", ag.Sandboxes)
	return cfg
}

// copyNonEmptySlice sets dst[key] to a cloned slice when items is non-empty.
func copyNonEmptySlice(dst map[string]any, key string, items []string) {
	// Omit empty capability arrays to keep block configs concise.
	if len(items) > 0 {
		dst[key] = append([]string(nil), items...)
	}
}

// projectIRModels creates studioBlock entries for declared ModelSpec configurations without API keys or headers.
func projectIRModels(snap *studioSnapshot, doc *agentir.Document, defaultFile string) map[string]studioBlock {
	byID := make(map[string]studioBlock, len(doc.Models))
	for _, id := range sortedMapKeys(doc.Models) {
		m := doc.Models[id]
		cfg := map[string]any{"provider": m.Provider, "model": m.Model}
		// Expose public baseUrl and temperature when statically configured.
		if m.BaseURL != nil && *m.BaseURL != "" {
			cfg["api_base"] = *m.BaseURL
		}
		// Include default sampling temperature when configured on GenerationSpec.
		if m.Generation != nil && m.Generation.Temperature != nil {
			cfg["temperature"] = *m.Generation.Temperature
		}
		block := studioBlock{
			ID: defaultFile + ":model:" + id, Kind: "model", Name: id,
			Path: defaultFile, Line: 1, EndLine: 1, Config: cfg,
		}
		snap.Blocks = append(snap.Blocks, block)
		byID[id] = block
	}
	return byID
}

// projectIRTools creates studioBlock entries for declared ToolSpec units.
func projectIRTools(snap *studioSnapshot, root string, doc *agentir.Document, defaultFile string) map[string]studioBlock {
	byID := make(map[string]studioBlock, len(doc.Tools))
	for _, id := range sortedMapKeys(doc.Tools) {
		t := doc.Tools[id]
		relPath := locateUnitSourcePath(root, "tools", id, t.Runtime.Entrypoint, defaultFile)
		cfg := map[string]any{"runtime": t.Runtime.Kind}
		// Include public description and durability flags when configured.
		if t.Description != nil && *t.Description != "" {
			cfg["description"] = *t.Description
		}
		// Surface durable execution flag when opted in on ToolOptionsSpec.
		if t.Options != nil && t.Options.Durable {
			cfg["durable"] = true
		}
		block := studioBlock{
			ID: relPath + ":tool:" + id, Kind: "tool", Name: firstNonEmpty(t.Name, id),
			Path: relPath, Line: 1, EndLine: 1, Config: cfg,
		}
		snap.Blocks = append(snap.Blocks, block)
		byID[id] = block
	}
	return byID
}

// projectIRMCPServers creates studioBlock entries for MCPServerSpec entries without exposing URLs or headersEnv.
func projectIRMCPServers(snap *studioSnapshot, root string, doc *agentir.Document, defaultFile string) map[string]studioBlock {
	byID := make(map[string]studioBlock, len(doc.MCPServers))
	for _, id := range sortedMapKeys(doc.MCPServers) {
		m := doc.MCPServers[id]
		relPath := locateResourceFile(root, "mcp", id, []string{".yaml", ".yml", ".json", ".py"}, defaultFile)
		block := buildMCPStudioBlock(relPath, id, m)
		snap.Blocks = append(snap.Blocks, block)
		byID[id] = block
	}
	return byID
}

// buildMCPStudioBlock constructs one secret-free and URL-free MCP studioBlock matching v0.5.1 _SAFE_KEYWORDS["mcp"].
func buildMCPStudioBlock(relPath, id string, m agentir.MCPServerSpec) studioBlock {
	cfg := map[string]any{"transport": m.Transport}
	// Expose non-secret prefix, timeoutSeconds, and allowTools metadata only.
	if m.Prefix != nil && *m.Prefix != "" {
		cfg["prefix"] = *m.Prefix
	}
	// Expose per-request RPC timeout seconds when configured.
	if m.TimeoutSeconds != nil {
		cfg["timeout_seconds"] = *m.TimeoutSeconds
	}
	// Expose SSE stream read timeout seconds when configured.
	if m.SSEReadTimeoutSeconds != nil {
		cfg["read_timeout_seconds"] = *m.SSEReadTimeoutSeconds
	}
	// Expose static tool allowlist under v0.5.1 "tools" config key.
	if len(m.AllowTools) > 0 {
		cfg["tools"] = append([]string(nil), m.AllowTools...)
	}
	return studioBlock{
		ID: relPath + ":mcp:" + id, Kind: "mcp", Name: id,
		Path: relPath, Line: 1, EndLine: 1, Config: cfg,
	}
}

// projectIRSkills creates studioBlock entries for progressive-disclosure SkillSpec definitions.
func projectIRSkills(snap *studioSnapshot, doc *agentir.Document, defaultFile string) map[string]studioBlock {
	byID := make(map[string]studioBlock, len(doc.Skills))
	for _, id := range sortedMapKeys(doc.Skills) {
		sk := doc.Skills[id]
		relPath := firstNonEmpty(sk.Path, defaultFile)
		name := firstNonEmpty(sk.Name, id)
		cfg := map[string]any{"name": name}
		// Include public skill description without reading instructional body text.
		if sk.Description != "" {
			cfg["description"] = sk.Description
		}
		block := studioBlock{
			ID: relPath + ":skill:" + id, Kind: "skill", Name: name,
			Path: relPath, Line: 1, EndLine: 1, Config: cfg,
		}
		snap.Blocks = append(snap.Blocks, block)
		byID[id] = block
	}
	return byID
}

// projectIRSandboxes creates studioBlock entries for declared SandboxSpec profiles.
func projectIRSandboxes(snap *studioSnapshot, root string, doc *agentir.Document, defaultFile string) map[string]studioBlock {
	byID := make(map[string]studioBlock, len(doc.Sandboxes))
	for _, id := range sortedMapKeys(doc.Sandboxes) {
		sb := doc.Sandboxes[id]
		relPath := locateResourceFile(root, "sandbox", id, []string{".yaml", ".yml", ".py"}, defaultFile)
		cfg := map[string]any{"name": firstNonEmpty(sb.Name, id), "provider": sb.Provider}
		// Expose public container image and timeout limits when set.
		if sb.Image != nil && *sb.Image != "" {
			cfg["image"] = *sb.Image
		}
		// Include sandbox execution timeout seconds when configured.
		if sb.TimeoutSeconds != nil {
			cfg["timeout_seconds"] = *sb.TimeoutSeconds
		}
		block := studioBlock{
			ID: relPath + ":sandbox:" + id, Kind: "sandbox", Name: firstNonEmpty(sb.Name, id),
			Path: relPath, Line: 1, EndLine: 1, Config: cfg,
		}
		snap.Blocks = append(snap.Blocks, block)
		byID[id] = block
	}
	return byID
}

// projectIRTasksCronsHooksExtensions projects tasks, schedules, lifecycle hooks, and extensions from doc.
func projectIRTasksCronsHooksExtensions(snap *studioSnapshot, root string, doc *agentir.Document, defaultFile string) {
	for _, id := range sortedMapKeys(doc.Tasks) {
		tk := doc.Tasks[id]
		relPath := locateResourceFile(root, "tasks", id, []string{".yaml", ".yml", ".go", ".ts", ".js", ".py", ".wasm"}, defaultFile)
		cfg := map[string]any{"queue": firstNonEmpty(tk.Queue, "default")}
		snap.Blocks = append(snap.Blocks, studioBlock{
			ID: relPath + ":task:" + id, Kind: "task", Name: firstNonEmpty(tk.Name, id),
			Path: relPath, Line: 1, EndLine: 1, Config: cfg,
		})
	}
	for _, id := range sortedMapKeys(doc.Crons) {
		cr := doc.Crons[id]
		relPath := locateResourceFile(root, "cron", id, []string{".yaml", ".yml", ".go", ".ts", ".js", ".py", ".wasm"}, defaultFile)
		cfg := map[string]any{"schedule": cr.Schedule}
		snap.Blocks = append(snap.Blocks, studioBlock{
			ID: relPath + ":schedule:" + id, Kind: "schedule", Name: firstNonEmpty(cr.Name, id),
			Path: relPath, Line: 1, EndLine: 1, Config: cfg,
		})
	}
	projectIRHooksAndExtensions(snap, root, doc, defaultFile)
}

// projectIRHooksAndExtensions appends lifecycle hook blocks and extension blocks from doc.
func projectIRHooksAndExtensions(snap *studioSnapshot, root string, doc *agentir.Document, defaultFile string) {
	for _, id := range sortedMapKeys(doc.Hooks) {
		hk := doc.Hooks[id]
		relPath := locateHookSourcePath(root, id, hk.Runtime.Entrypoint, defaultFile)
		snap.Blocks = append(snap.Blocks, studioBlock{
			ID: relPath + ":lifecycle:" + id, Kind: "lifecycle", Name: firstNonEmpty(hk.Name, id),
			Path: relPath, Line: 1, EndLine: 1, Config: map[string]any{"runtime": hk.Runtime.Kind},
		})
	}
	for _, id := range sortedMapKeys(doc.Extensions) {
		ext := doc.Extensions[id]
		relPath := firstNonEmpty(ext.Path, "extensions/"+id) + "/extension.yaml"
		snap.Blocks = append(snap.Blocks, studioBlock{
			ID: relPath + ":extension:" + id, Kind: "extension", Name: firstNonEmpty(ext.Name, id),
			Path: relPath, Line: 1, EndLine: 1, Config: map[string]any{"name": firstNonEmpty(ext.Name, id), "version": ext.Version},
		})
	}
}

// locateUnitSourcePath prefers an explicit contained runtime entrypoint (e.g. from extensions/) before scanning subdir.
func locateUnitSourcePath(root, subdir, id string, entrypoint *string, fallback string) string {
	// Prefer explicit bundle-relative entrypoint when present on disk.
	if strings.TrimSpace(root) != "" && entrypoint != nil && *entrypoint != "" {
		if regularFileExists(filepath.Join(root, filepath.FromSlash(*entrypoint))) {
			return *entrypoint
		}
	}
	return locateResourceFile(root, subdir, id, []string{".yaml", ".yml", ".go", ".ts", ".js", ".py", ".wasm"}, fallback)
}

// locateHookSourcePath resolves lifecycle hook files across explicit entrypoints, lifecycle/, and hooks/.
func locateHookSourcePath(root, id string, entrypoint *string, fallback string) string {
	exts := []string{".yaml", ".yml", ".go", ".ts", ".js", ".py", ".wasm"}
	// Check explicit runtime entrypoint and lifecycle/ first before falling back to hooks/.
	if p := locateUnitSourcePath(root, "lifecycle", id, entrypoint, ""); p != "" {
		return p
	}
	return locateResourceFile(root, "hooks", id, exts, fallback)
}

// projectIRGraphs projects GraphSpec containers, START input sentinels, and workflow connections.
func projectIRGraphs(snap *studioSnapshot, doc *agentir.Document, defaultFile string, agents, tools map[string]studioBlock) {
	for _, id := range sortedMapKeys(doc.Graphs) {
		gr := doc.Graphs[id]
		graphBlockID := defaultFile + ":graph:" + id
		nodeIDs := resolveIRGraphNodeIDs(graphBlockID, gr, defaultFile, agents, tools, &snap.Blocks)
		cfg := map[string]any{"nodes": nodeIDs}
		// Copy optional public Graph description and maxConcurrency settings.
		if gr.Description != nil && *gr.Description != "" {
			cfg["description"] = *gr.Description
		}
		// Include parallel node execution limit when configured on GraphSpec.
		if gr.MaxConcurrency != nil {
			cfg["max_concurrency"] = *gr.MaxConcurrency
		}
		snap.Blocks = append(snap.Blocks, studioBlock{
			ID: graphBlockID, Kind: "graph", Name: firstNonEmpty(gr.Name, id),
			Path: defaultFile, Line: 1, EndLine: 1, Config: cfg,
		})
		appendIRGraphEdges(snap, graphBlockID, defaultFile, gr.Edges, nodeIDs)
	}
}

// resolveIRGraphNodeIDs maps each graph node name (plus START) to its target studioBlock ID.
func resolveIRGraphNodeIDs(graphID string, gr agentir.GraphSpec, defaultFile string, agents, tools map[string]studioBlock, blocks *[]studioBlock) map[string]string {
	startID := graphID + "/START"
	nodeIDs := map[string]string{"START": startID}
	*blocks = append(*blocks, studioBlock{
		ID: startID, Kind: "input", Name: "START", Path: defaultFile, Line: 1, EndLine: 1, Config: map[string]any{},
	})
	for _, nodeName := range sortedMapKeys(gr.Nodes) {
		n := gr.Nodes[nodeName]
		nodeIDs[nodeName] = resolveSingleGraphNodeBlock(graphID, nodeName, n, defaultFile, agents, tools, blocks)
	}
	return nodeIDs
}

// resolveSingleGraphNodeBlock matches a GraphNodeSpec to an existing agent/tool block or synthesizes a node block.
func resolveSingleGraphNodeBlock(graphID, nodeName string, n agentir.GraphNodeSpec, defaultFile string, agents, tools map[string]studioBlock, blocks *[]studioBlock) string {
	ref := nodeName
	// Dereference explicit target entity ID when specified on GraphNodeSpec.
	if n.Ref != nil && *n.Ref != "" {
		ref = *n.Ref
	}
	// Reuse existing agent or tool block IDs so workflow edges connect directly to declared blocks.
	if n.Kind == "agent" {
		if b, ok := agents[ref]; ok {
			return b.ID
		}
	}
	// Resolve tool-backed graph nodes directly to their declared tool block ID.
	if n.Kind == "tool" {
		// Return matching tool block ID when present in doc.Tools.
		if b, ok := tools[ref]; ok {
			return b.ID
		}
	}
	synthID := graphID + "/nodes/" + nodeName
	*blocks = append(*blocks, studioBlock{
		ID: synthID, Kind: firstNonEmpty(n.Kind, "function"), Name: nodeName,
		Path: defaultFile, Line: 1, EndLine: 1, Config: map[string]any{},
	})
	return synthID
}

// appendIRGraphEdges converts GraphEdgeSpec items into Studio workflow connections.
func appendIRGraphEdges(snap *studioSnapshot, graphID, defaultFile string, edges []agentir.GraphEdgeSpec, nodeIDs map[string]string) {
	for _, e := range edges {
		srcID, okSrc := nodeIDs[e.Source]
		dstID, okDst := nodeIDs[e.Target]
		// Skip edges targeting END or unresolved nodes.
		if !okSrc || !okDst {
			continue
		}
		conn := studioConnection{
			Kind: "workflow", Graph: graphID, Source: srcID, Target: dstID, Path: defaultFile, Line: 1,
		}
		// Preserve conditional route label when present.
		if e.Route != nil && *e.Route != "" {
			conn.Route = *e.Route
		}
		snap.Connections = append(snap.Connections, conn)
	}
}

// connectManagedIRComposition emits capability and delegation connections for each AgentSpec in managed mode.
func connectManagedIRComposition(
	snap *studioSnapshot,
	doc *agentir.Document,
	agents, models, tools, mcps, skills, sandboxes map[string]studioBlock,
) {
	for _, id := range sortedMapKeys(doc.Agents) {
		ag := doc.Agents[id]
		agBlock := agents[id]
		// Connect agent -> model capability edge when model block exists.
		if mBlock, ok := models[ag.Model]; ok {
			appendUniqueConnection(&snap.Connections, agBlock, mBlock, "capability")
		}
		connectReferencedBlocks(&snap.Connections, agBlock, ag.Tools, tools, "capability")
		connectReferencedBlocks(&snap.Connections, agBlock, ag.MCP, mcps, "capability")
		connectReferencedBlocks(&snap.Connections, agBlock, ag.Skills, skills, "capability")
		connectReferencedBlocks(&snap.Connections, agBlock, ag.Sandboxes, sandboxes, "capability")
		connectReferencedBlocks(&snap.Connections, agBlock, ag.Subagents, agents, "delegation")
	}
}

// connectReferencedBlocks appends connections from owner to each referenced block ID present in targets.
func connectReferencedBlocks(conns *[]studioConnection, owner studioBlock, refs []string, targets map[string]studioBlock, kind string) {
	for _, ref := range refs {
		// Connect only resolved target blocks.
		if target, ok := targets[ref]; ok {
			appendUniqueConnection(conns, owner, target, kind)
		}
	}
}

// appendUniqueConnection appends a connection from src to dst if no edge between them exists yet.
func appendUniqueConnection(conns *[]studioConnection, src, dst studioBlock, kind string) {
	for _, existing := range *conns {
		// Deduplicate edges sharing identical endpoints.
		if existing.Source == src.ID && existing.Target == dst.ID {
			return
		}
	}
	*conns = append(*conns, studioConnection{
		Kind:   kind,
		Graph:  src.ID,
		Source: src.ID,
		Target: dst.ID,
		Path:   dst.Path,
		Line:   dst.Line,
	})
}

// appendUncompiledDiskResources scans mcp/*.{yaml,yml,json} on disk when doc is nil so uncompiled MCP files remain visible.
func appendUncompiledDiskResources(root string, doc *agentir.Document, blocks *[]studioBlock, diags *[]studioDiagnostic) {
	// Skip fallback disk scan when compiled IR already projected all bundle resources.
	if doc != nil || strings.TrimSpace(root) == "" {
		return
	}
	for id, entry := range discoverDiskMCPServers(root) {
		*blocks = append(*blocks, buildMCPStudioBlock(entry.RelPath, id, entry.Spec))
	}
	_ = diags
}

// locateResourceFile searches dir/<id><ext> inside root and returns its POSIX path or fallback.
func locateResourceFile(root, subdir, id string, exts []string, fallback string) string {
	// Return fallback immediately when no workspace directory is mounted.
	if strings.TrimSpace(root) == "" {
		return fallback
	}
	for _, ext := range exts {
		rel := subdir + "/" + id + ext
		// Select the first matching regular file on disk.
		if regularFileExists(filepath.Join(root, filepath.FromSlash(rel))) {
			return rel
		}
	}
	return fallback
}

// sortSnapshotEntities orders blocks, connections, and diagnostics deterministically matching v0.5.1 playground_inspector.py.
func sortSnapshotEntities(snap *studioSnapshot) {
	sort.Slice(snap.Blocks, func(i, j int) bool {
		return compareBlocks(snap.Blocks[i], snap.Blocks[j])
	})
	sort.Slice(snap.Connections, func(i, j int) bool {
		return compareConnections(snap.Connections[i], snap.Connections[j])
	})
	sort.Slice(snap.Diagnostics, func(i, j int) bool {
		return compareDiagnostics(snap.Diagnostics[i], snap.Diagnostics[j])
	})
}

// compareBlocks orders blocks by (Path, Line, Kind, ID).
func compareBlocks(a, b studioBlock) bool {
	// Order primarily by relative file path.
	if a.Path != b.Path {
		return a.Path < b.Path
	}
	// Break ties within a file by 1-based declaration line number.
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	// Order same-line declarations deterministically by block kind.
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.ID < b.ID
}

// compareConnections orders connections by (Graph, Source, Target, Line).
func compareConnections(a, b studioConnection) bool {
	// Group edges by owning graph or agent block ID first.
	if a.Graph != b.Graph {
		return a.Graph < b.Graph
	}
	// Order edges within a graph by source block ID.
	if a.Source != b.Source {
		return a.Source < b.Source
	}
	// Order parallel fan-out edges by target block ID.
	if a.Target != b.Target {
		return a.Target < b.Target
	}
	return a.Line < b.Line
}

// compareDiagnostics orders diagnostics by (Path, Line, Code).
func compareDiagnostics(a, b studioDiagnostic) bool {
	// Group diagnostics by workspace-relative path first.
	if a.Path != b.Path {
		return a.Path < b.Path
	}
	// Order diagnostics within a file by line number.
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	return a.Code < b.Code
}

// attachReadOnlyIRSummaries populates read-only /_harnest/authoring metadata summaries from doc.
func attachReadOnlyIRSummaries(payload map[string]any, doc *agentir.Document) {
	displayName := doc.Metadata.Name
	// Prefer explicit displayName when present in IR metadata.
	if doc.Metadata.DisplayName != nil && *doc.Metadata.DisplayName != "" {
		displayName = *doc.Metadata.DisplayName
	}
	desc := ""
	// Copy optional metadata description when present.
	if doc.Metadata.Description != nil {
		desc = *doc.Metadata.Description
	}
	payload["metadata"] = map[string]any{"name": doc.Metadata.Name, "displayName": displayName, "description": desc}
	payload["entrypoint"] = map[string]any{"kind": doc.Entrypoint.Kind, "id": doc.Entrypoint.ID}
	payload["models"] = summarizeReadOnlyModels(doc.Models)
	payload["agents"] = summarizeReadOnlyAgents(doc.Agents)
	payload["tools"] = summarizeReadOnlyTools(doc.Tools)
	payload["skills"] = summarizeReadOnlySkills(doc.Skills)
	payload["subagents"] = summarizeReadOnlySubagents(doc.Agents)
	payload["mcpServers"] = summarizeReadOnlyMCPServers(doc.MCPServers)
}

// summarizeReadOnlyModels formats non-secret IR model entries for read-only /_harnest/authoring responses.
func summarizeReadOnlyModels(models map[string]agentir.ModelSpec) []map[string]any {
	keys := sortedMapKeys(models)
	out := make([]map[string]any, 0, len(keys))
	for _, id := range keys {
		m := models[id]
		out = append(out, map[string]any{"id": id, "provider": m.Provider, "model": m.Model, "apiStyle": m.APIStyle})
	}
	return out
}

// summarizeReadOnlyAgents formats IR agent entries for read-only /_harnest/authoring responses.
func summarizeReadOnlyAgents(agents map[string]agentir.AgentSpec) []map[string]any {
	keys := sortedMapKeys(agents)
	out := make([]map[string]any, 0, len(keys))
	for _, id := range keys {
		a := agents[id]
		out = append(out, map[string]any{
			"id": id, "name": a.Name, "model": a.Model,
			"tools": nonNilStringSlice(a.Tools), "skills": nonNilStringSlice(a.Skills),
			"subagents": nonNilStringSlice(a.Subagents), "mcp": nonNilStringSlice(a.MCP),
		})
	}
	return out
}

// summarizeReadOnlyTools formats IR tool entries for read-only /_harnest/authoring responses.
func summarizeReadOnlyTools(tools map[string]agentir.ToolSpec) []map[string]any {
	keys := sortedMapKeys(tools)
	out := make([]map[string]any, 0, len(keys))
	for _, id := range keys {
		t := tools[id]
		desc := ""
		// Copy optional tool description when present in IR.
		if t.Description != nil {
			desc = *t.Description
		}
		out = append(out, map[string]any{
			"id": id, "name": firstNonEmpty(t.Name, id), "description": desc,
			"runtimeKind": t.Runtime.Kind,
			"clientTool":  t.Options != nil && t.Options.ClientTool,
			"approval":    t.Options != nil && t.Options.Approval.RequiresApproval(),
		})
	}
	return out
}

// summarizeReadOnlySkills formats IR skill entries for read-only /_harnest/authoring responses.
func summarizeReadOnlySkills(skills map[string]agentir.SkillSpec) []map[string]any {
	keys := sortedMapKeys(skills)
	out := make([]map[string]any, 0, len(keys))
	for _, id := range keys {
		sk := skills[id]
		out = append(out, map[string]any{"id": id, "name": firstNonEmpty(sk.Name, id), "description": sk.Description})
	}
	return out
}

// summarizeReadOnlySubagents returns sorted deduplicated subagent IDs across doc.Agents.
func summarizeReadOnlySubagents(agents map[string]agentir.AgentSpec) []string {
	seen := map[string]bool{}
	for _, a := range agents {
		for _, sub := range a.Subagents {
			seen[sub] = true
		}
	}
	return sortedBoolMapKeys(seen)
}

// summarizeReadOnlyMCPServers formats IR MCP servers without exposing secret header values.
func summarizeReadOnlyMCPServers(servers map[string]agentir.MCPServerSpec) []map[string]any {
	keys := sortedMapKeys(servers)
	out := make([]map[string]any, 0, len(keys))
	for _, id := range keys {
		srv := servers[id]
		item := map[string]any{
			"id": id, "name": id, "transport": srv.Transport,
			"resources": srv.Resources, "prompts": srv.Prompts,
		}
		// Include configured endpoint URL only when present.
		if srv.URL != nil && *srv.URL != "" {
			item["url"] = *srv.URL
		}
		out = append(out, item)
	}
	return out
}

// sortedMapKeys returns lexicographically sorted keys of m.
func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// firstNonEmpty returns a when non-empty, otherwise b.
func firstNonEmpty(a, b string) string {
	// Prefer primary value when non-empty.
	if a != "" {
		return a
	}
	return b
}
