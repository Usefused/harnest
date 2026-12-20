// Package devstudio implements the /_harnest/authoring, /_harnest/authoring/document,
// and /_harnest/authoring/mcp HTTP handlers plus programmatic Store.AddMCP persistence.
package devstudio

import (
	"context"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"harnest.dev/harnest/internal/agentir"
)

// documentWriteRequest models PUT /_harnest/authoring/document payloads.
type documentWriteRequest struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
	Text     string `json:"text"`
}

// connectionWriteRequest models POST /_harnest/authoring/mcp payloads (v0.5.1 ConnectionWrite plus native aliases).
type connectionWriteRequest struct {
	Scope      string            `json:"scope"`
	Name       string            `json:"name"`
	Transport  string            `json:"transport"`
	Endpoint   string            `json:"endpoint"`
	URL        string            `json:"url"`
	Arguments  []string          `json:"arguments"`
	Command    []string          `json:"command"`
	Tools      *[]string         `json:"tools"`
	AllowTools []string          `json:"allowTools"`
	DenyTools  []string          `json:"denyTools"`
	TokenEnv   string            `json:"token_env"`
	HeadersEnv map[string]string `json:"headersEnv"`
	Prefix     string            `json:"prefix"`
}

// connectionRemoveRequest models DELETE /_harnest/authoring/mcp payloads.
type connectionRemoveRequest struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
}

// isPythonProjectDir reports whether root contains a regular (non-symlink) agent.py entrypoint.
func isPythonProjectDir(root string) bool {
	// Return false immediately when no project root is configured.
	if strings.TrimSpace(root) == "" {
		return false
	}
	info, err := os.Lstat(filepath.Join(root, "agent.py"))
	return err == nil && info.Mode().IsRegular()
}

// resolveWritableWorkspace determines the canonical workspace root and evalOnly flag for document operations.
func (s *Store) resolveWritableWorkspace(allowEvalCapture bool) (string, bool, error) {
	// Full reload authoring mode grants access to ProjectDir across all permitted workspace documents.
	if s.cfg.Editable && strings.TrimSpace(s.cfg.ProjectDir) != "" {
		root, err := canonicalWorkspaceDir(s.cfg.ProjectDir)
		// Report 422 if the configured workspace directory no longer exists.
		if err != nil {
			return "", false, newStatusError(http.StatusUnprocessableEntity, "Authoring workspace is unavailable")
		}
		return root, false, nil
	}
	// Plain serve capture mode grants suite-only access when EvalWorkspace is configured and allowed by the route.
	if allowEvalCapture && strings.TrimSpace(s.cfg.EvalWorkspace) != "" {
		root, err := canonicalWorkspaceDir(s.cfg.EvalWorkspace)
		// Report 422 if the configured eval capture root cannot be resolved.
		if err != nil {
			return "", true, newStatusError(http.StatusUnprocessableEntity, "Evaluation workspace is unavailable")
		}
		return root, true, nil
	}
	return "", false, newStatusError(http.StatusForbidden, errEditingDisabled)
}

// handleAuthoringCatalog serves GET /_harnest/authoring with Editable, eval-capture, or read-only metadata.
func (s *Store) handleAuthoringCatalog(w http.ResponseWriter, r *http.Request) {
	// Enforce local loopback and same-origin protections matching v0.5.1.
	if !requireLocal(w, r) {
		return
	}
	// Return full reload authoring catalog when Editable is enabled on a valid ProjectDir.
	if s.cfg.Editable && strings.TrimSpace(s.cfg.ProjectDir) != "" {
		cat, err := s.buildEditableCatalog(r.Context())
		// Surface workspace inspection errors as 422 without exposing host paths.
		if err != nil {
			writeErr(w, err, http.StatusUnprocessableEntity, "Unable to inspect authoring workspace")
			return
		}
		writeJSON(w, http.StatusOK, cat)
		return
	}
	// Return capture-only catalog when EvalWorkspace is configured without --reload.
	if strings.TrimSpace(s.cfg.EvalWorkspace) != "" {
		cat, err := s.buildEvalCaptureCatalog()
		// Surface invalid EvalWorkspace directories cleanly as 422.
		if err != nil {
			writeErr(w, err, http.StatusUnprocessableEntity, "Unable to inspect evaluation workspace")
			return
		}
		writeJSON(w, http.StatusOK, cat)
		return
	}
	writeJSON(w, http.StatusOK, s.buildReadOnlyCatalog())
}

// buildEditableCatalog assembles scopes, connectionScopes, suites, and sorted editable files for Editable mode.
func (s *Store) buildEditableCatalog(ctx context.Context) (map[string]any, error) {
	root, err := canonicalWorkspaceDir(s.cfg.ProjectDir)
	// Abort if ProjectDir is missing or not a directory.
	if err != nil {
		return nil, newStatusError(http.StatusUnprocessableEntity, "Authoring workspace is unavailable")
	}
	scopes, connScopes, files := s.discoverAuthoringTopology(ctx, root)
	suites := s.collectEvalSuites(root, scopes, false)
	return map[string]any{
		"available":        true,
		"reload":           true,
		"scopes":           scopes,
		"connectionScopes": connScopes,
		"suites":           suites,
		"files":            files,
	}, nil
}

// buildEvalCaptureCatalog lists root eval suites for plain-serve conversation capture mode.
func (s *Store) buildEvalCaptureCatalog() (map[string]any, error) {
	root, err := canonicalWorkspaceDir(s.cfg.EvalWorkspace)
	// Abort if EvalWorkspace cannot be resolved.
	if err != nil {
		return nil, newStatusError(http.StatusUnprocessableEntity, "Evaluation workspace is unavailable")
	}
	suites := s.collectEvalSuites(root, []string{"."}, true)
	return map[string]any{
		"available":        false,
		"captureAvailable": true,
		"scopes":           []string{},
		"suites":           suites,
		"files":            []string{},
		"reload":           false,
	}, nil
}

// buildReadOnlyCatalog builds the unavailable authoring response enriched with non-secret IR summaries when Document is set.
func (s *Store) buildReadOnlyCatalog() map[string]any {
	payload := map[string]any{
		"available": false,
		"readOnly":  true,
		"scopes":    []string{},
		"suites":    []any{},
		"files":     []string{},
	}
	// Attach compiled IR metadata summaries when an IR Document was provided to Config.
	if s.cfg.Document != nil {
		attachReadOnlyIRSummaries(payload, s.cfg.Document)
	}
	return payload
}

// discoverAuthoringTopology returns sorted scopes, connectionScopes, and editable file paths for root.
func (s *Store) discoverAuthoringTopology(ctx context.Context, root string) ([]string, []string, []string) {
	snap, err := s.currentWorkspaceProjection(ctx, root)
	// Fall back to direct filesystem scanning if projection fails (e.g. broken draft syntax).
	if err != nil || snap == nil {
		return fallbackAuthoringTopology(root, s.snapshotTrackedPaths())
	}
	fileSet := s.snapshotTrackedPaths()
	for _, f := range snap.Files {
		fileSet[f.Path] = true
	}
	scopes, connScopes := deriveScopesFromBlocks(root, snap.Blocks)
	return scopes, connScopes, sortedBoolMapKeys(fileSet)
}

// fallbackAuthoringTopology derives root scopes and tracked files when Studio inspection is unavailable.
func fallbackAuthoringTopology(root string, tracked map[string]bool) ([]string, []string, []string) {
	scopes := []string{"."}
	connScopes := []string{}
	// Grant root MCP connection ownership when declarative agent files or agent.py exist.
	if hasRootAgentFile(root) {
		connScopes = append(connScopes, ".")
	}
	return scopes, connScopes, sortedBoolMapKeys(tracked)
}

// hasRootAgentFile reports whether root contains agent.go, config.yaml, instructions.md, or agent.py.
func hasRootAgentFile(root string) bool {
	for _, name := range []string{"agent.go", "config.yaml", "instructions.md", "agent.py"} {
		info, err := os.Lstat(filepath.Join(root, name))
		// Match as soon as any regular root agent file is found.
		if err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// deriveScopesFromBlocks extracts sorted authoring scopes and MCP connectionScopes from projected blocks.
func deriveScopesFromBlocks(root string, blocks []studioBlock) ([]string, []string) {
	scopeSet := map[string]bool{}
	connSet := map[string]bool{}
	isPy := isPythonProjectDir(root)
	for _, b := range blocks {
		addBlockScope(b, isPy, scopeSet, connSet)
	}
	// Ensure native declarative workspaces always expose "." when root agent files exist.
	if !isPy && hasRootAgentFile(root) {
		scopeSet["."] = true
		connSet["."] = true
	}
	return sortedBoolMapKeys(scopeSet), sortedBoolMapKeys(connSet)
}

// addBlockScope records authoring and connection scopes contributed by a single Studio block.
func addBlockScope(b studioBlock, isPy bool, scopeSet, connSet map[string]bool) {
	// Only agent and graph blocks establish authoring ownership scopes.
	if b.Kind != "agent" && b.Kind != "graph" {
		return
	}
	dir := path.Dir(b.Path)
	// Skip flat subagents/<name>.{go,py} files when computing directory scopes; their parent scope is ".".
	if path.Base(dir) == "subagents" {
		scopeSet["."] = true
		return
	}
	scopeSet[dir] = true
	// Only scopes containing an Agent (agent.py for Python, or agent.go/config.yaml/instructions.md for native) accept MCP connections.
	if b.Kind == "agent" && isConnectionOwnerFile(path.Base(b.Path), isPy) {
		connSet[dir] = true
	}
}

// isConnectionOwnerFile reports whether baseName owns a directory scope's mcp/ folder.
func isConnectionOwnerFile(baseName string, isPy bool) bool {
	// Python projects require agent.py in the scope to consume mcp/<name>.py factories.
	if isPy {
		return baseName == "agent.py"
	}
	return baseName == "agent.go" || baseName == "config.yaml" || baseName == "instructions.md"
}

// collectEvalSuites reads valid non-symlink *.evalset.json suites across scopes.
func (s *Store) collectEvalSuites(root string, scopes []string, evalOnly bool) []map[string]any {
	suites := []map[string]any{}
	seen := map[string]bool{}
	for _, scope := range scopes {
		for _, folder := range evalFoldersForScope(scope, evalOnly) {
			suites = append(suites, s.readSuitesInFolder(root, scope, folder, evalOnly, seen)...)
		}
	}
	return suites
}

// evalFoldersForScope returns scope-relative eval directories to scan for *.evalset.json suites.
func evalFoldersForScope(scope string, evalOnly bool) []string {
	prefix := ""
	// Prefix nested subagent scopes ahead of tests/evals and evals.
	if scope != "." && scope != "" {
		prefix = scope + "/"
	}
	// Eval-only capture mode scans strictly root tests/evals.
	if evalOnly {
		return []string{"tests/evals"}
	}
	return []string{prefix + "tests/evals", prefix + "evals"}
}

// readSuitesInFolder reads regular *.evalset.json files inside one contained folder.
func (s *Store) readSuitesInFolder(root, scope, relFolder string, evalOnly bool, seen map[string]bool) []map[string]any {
	parts, err := splitSafeRelativePath(relFolder)
	// Skip malformed folder paths.
	if err != nil {
		return nil
	}
	absFolder := filepath.Join(root, filepath.FromSlash(relFolder))
	// Verify every folder component is symlink-free and is an existing directory.
	if err := verifyExistingDirChain(root, parts); err != nil {
		return nil
	}
	entries, err := os.ReadDir(absFolder)
	// Ignore absent eval folders quietly.
	if err != nil {
		return nil
	}
	out := []map[string]any{}
	for _, entry := range entries {
		item, ok := readSuiteEntry(root, scope, relFolder, entry.Name(), evalOnly, seen)
		// Append only public, regular, bounded UTF-8 suite documents.
		if ok {
			out = append(out, item)
		}
	}
	return out
}

// verifyExistingDirChain confirms every component in parts under root exists as a real non-symlink directory.
func verifyExistingDirChain(root string, parts []string) error {
	cur := root
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		// Reject missing paths, symlinks, or non-directories.
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return os.ErrNotExist
		}
	}
	return nil
}

// readSuiteEntry loads one *.evalset.json entry when public, regular, and permitted.
func readSuiteEntry(root, scope, relFolder, name string, evalOnly bool, seen map[string]bool) (map[string]any, bool) {
	relPath := relFolder + "/" + name
	// Skip hidden/scaffold entries, non-evalset files, disallowed evalOnly paths, or duplicates.
	if !isEligibleSuitePath(name, relPath, evalOnly, seen) {
		return nil, false
	}
	absPath := filepath.Join(root, filepath.FromSlash(relPath))
	// Skip symlinks or directories masquerading as .evalset.json files.
	if !regularFileExists(absPath) {
		return nil, false
	}
	text, rev, exists, err := readBoundedUTF8File(absPath, false)
	// Skip unreadable or oversized files during catalog enumeration.
	if err != nil || !exists {
		return nil, false
	}
	seen[relPath] = true
	return map[string]any{
		"path":     relPath,
		"text":     text,
		"revision": rev,
		"scope":    scope,
	}, true
}

// isEligibleSuitePath checks filename safety, .evalset.json suffix, evalOnly scope rules, and deduplication.
func isEligibleSuitePath(name, relPath string, evalOnly bool, seen map[string]bool) bool {
	// Exclude dotfiles, underscore scaffolds (_example.evalset.json), non-suite files, or already-seen paths.
	if !isSafePathSegment(name) || !strings.HasSuffix(name, ".evalset.json") || seen[relPath] {
		return false
	}
	return !evalOnly || rootEvalSuitePattern.MatchString(relPath)
}

// handleAuthoringDocumentGet serves GET /_harnest/authoring/document?path=<rel>.
func (s *Store) handleAuthoringDocumentGet(w http.ResponseWriter, r *http.Request) {
	// Require local loopback access before inspecting workspace documents.
	if !requireLocal(w, r) {
		return
	}
	root, evalOnly, err := s.resolveWritableWorkspace(true)
	// Return 403 when neither Editable nor EvalWorkspace is active.
	if err != nil {
		writeErr(w, err, http.StatusForbidden, errEditingDisabled)
		return
	}
	// Require the path query parameter explicitly matching FastAPI query binding.
	if !r.URL.Query().Has("path") {
		writeDetailError(w, http.StatusUnprocessableEntity, "Query parameter 'path' is required")
		return
	}
	doc, err := s.readAuthoringDocument(r.Context(), root, r.URL.Query().Get("path"), evalOnly)
	// Surface 404, 413, or 422 errors with exact v0.5.1 JSON details.
	if err != nil {
		writeErr(w, err, http.StatusNotFound, "Source file not available")
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

// handleAuthoringDocumentPut serves PUT /_harnest/authoring/document with validation and sha256 revision checks.
func (s *Store) handleAuthoringDocumentPut(w http.ResponseWriter, r *http.Request) {
	// Require local loopback access before mutating workspace documents.
	if !requireLocal(w, r) {
		return
	}
	root, evalOnly, err := s.resolveWritableWorkspace(true)
	// Return 403 when neither Editable nor EvalWorkspace is active.
	if err != nil {
		s.auditAuthoring("save", err)
		writeErr(w, err, http.StatusForbidden, errEditingDisabled)
		return
	}
	var body documentWriteRequest
	// Reject malformed JSON or extra fields with 422.
	if err := decodeStrictJSON(r, &body); err != nil {
		s.auditAuthoring("save", err)
		writeErr(w, err, http.StatusUnprocessableEntity, "Invalid document payload")
		return
	}
	saved, err := s.saveAuthoringDocument(r.Context(), root, body.Path, body.Text, body.Revision, evalOnly)
	s.auditAuthoring("save", err)
	// Return 404, 409, 413, or 422 on validation or conflict errors.
	if err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "Unable to save document")
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

// authoringDoc holds a document's workspace-relative path, UTF-8 text, and sha256 revision token.
type authoringDoc struct {
	Path     string `json:"path"`
	Text     string `json:"text"`
	Revision string `json:"revision"`
}

// resolvePermittedAuthoringTarget validates path syntax, extension, symlink containment, and workspace policy.
func (s *Store) resolvePermittedAuthoringTarget(ctx context.Context, root, rel string, evalOnly bool) ([]string, string, error) {
	parts, err := splitSafeRelativePath(rel)
	// Reject unsafe path segments or dotfiles immediately with 404.
	if err != nil {
		return nil, "", err
	}
	// Reject non-text extensions (.wasm, .sqlite, binaries) with 404.
	if !hasAllowedSourceExt(rel) {
		return nil, "", newStatusError(http.StatusNotFound, "Source file not available")
	}
	absTarget, err := resolveContainedTarget(root, parts)
	// Reject symlinks or escapes outside root.
	if err != nil {
		return nil, "", err
	}
	indexed := s.collectIndexedPathSet(ctx, root, evalOnly)
	// Reject unindexed arbitrary filenames (such as "other.py") or non-suite paths in evalOnly mode.
	if !s.isPermittedAuthoringPath(rel, parts, evalOnly, indexed, isPythonProjectDir(root)) {
		return nil, "", newStatusError(http.StatusNotFound, "Source file not available")
	}
	return parts, absTarget, nil
}

// collectIndexedPathSet returns the union of Studio-indexed files and previously saved authoring paths.
func (s *Store) collectIndexedPathSet(ctx context.Context, root string, evalOnly bool) map[string]bool {
	out := s.snapshotTrackedPaths()
	// Skip full workspace indexing in evalOnly capture mode.
	if evalOnly {
		return out
	}
	// Include files discovered from the workspace tree without failing if Python inspection is unavailable.
	for _, f := range walkWorkspaceSourceFiles(root, nil) {
		out[f.Path] = true
	}
	_ = ctx
	return out
}

// snapshotTrackedPaths returns a copy of paths committed during this Store's lifetime.
func (s *Store) snapshotTrackedPaths() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]bool, len(s.trackedPaths))
	for k, v := range s.trackedPaths {
		cp[k] = v
	}
	return cp
}

// recordTrackedPath remembers rel as a known workspace file after a successful save.
func (s *Store) recordTrackedPath(rel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trackedPaths[rel] = true
}

// forgetTrackedPath removes rel from trackedPaths after an MCP deletion.
func (s *Store) forgetTrackedPath(rel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.trackedPaths, rel)
}

// readAuthoringDocument reads bounded UTF-8 text and sha256 revision (or empty revision when absent).
func (s *Store) readAuthoringDocument(ctx context.Context, root, rel string, evalOnly bool) (authoringDoc, error) {
	_, absTarget, err := s.resolvePermittedAuthoringTarget(ctx, root, rel, evalOnly)
	// Return 404 when rel is disallowed or traverses symlinks.
	if err != nil {
		return authoringDoc{}, err
	}
	text, rev, exists, err := readBoundedUTF8File(absTarget, false)
	// Propagate 413 oversized or 422 invalid UTF-8 errors.
	if err != nil {
		return authoringDoc{}, err
	}
	// Absent documents return empty text and empty revision "" so new files can be created with revision "".
	if !exists {
		return authoringDoc{Path: rel, Text: "", Revision: ""}, nil
	}
	return authoringDoc{Path: rel, Text: text, Revision: rev}, nil
}

// saveAuthoringDocument validates text, verifies revision under s.mu, and atomically writes rel.
func (s *Store) saveAuthoringDocument(ctx context.Context, root, rel, text, revision string, evalOnly bool) (authoringDoc, error) {
	// Enforce the 1 MiB ceiling before running parsers or acquiring write locks.
	if len(text) > maxSourceBytes {
		return authoringDoc{}, newStatusError(http.StatusRequestEntityTooLarge, "Source exceeds 1 MiB")
	}
	parts, absTarget, err := s.resolvePermittedAuthoringTarget(ctx, root, rel, evalOnly)
	// Reject disallowed paths or symlinks with 404.
	if err != nil {
		return authoringDoc{}, err
	}
	// Validate syntax and schema before locking or touching the filesystem.
	if err := s.validateDocument(ctx, rel, text); err != nil {
		return authoringDoc{}, err
	}
	return s.commitCheckedWrite(root, rel, parts, absTarget, text, revision)
}

// commitCheckedWrite checks revision under s.mu, performs atomic replacement, and returns the new revision.
func (s *Store) commitCheckedWrite(root, rel string, parts []string, absTarget, text, expectedRev string) (authoringDoc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, currentRev, _, err := readBoundedUTF8File(absTarget, false)
	// Abort if reading the existing file fails (e.g. oversized file on disk).
	if err != nil {
		return authoringDoc{}, err
	}
	// Reject stale revisions with 409 Conflict so concurrent edits are never overwritten.
	if currentRev != expectedRev {
		return authoringDoc{}, newStatusError(http.StatusConflict, "This file changed. Reopen it to review the latest version before saving")
	}
	// Perform atomic write + rename inside the target folder.
	if err := atomicReplaceFile(root, parts, absTarget, text); err != nil {
		return authoringDoc{}, err
	}
	s.trackedPaths[rel] = true
	newText, newRev, _, err := readBoundedUTF8File(absTarget, false)
	// Propagate any unexpected post-write read error.
	if err != nil {
		return authoringDoc{}, err
	}
	return authoringDoc{Path: rel, Text: newText, Revision: newRev}, nil
}

// AddMCP writes a secret-free MCP server configuration to mcp/<name>.yaml (or mcp/<name>.py for agent.py projects).
func (s *Store) AddMCP(ctx context.Context, name string, spec agentir.MCPServerSpec) (map[string]any, error) {
	root, _, err := s.resolveWritableWorkspace(false)
	// Require Editable reload mode before adding MCP resources to the workspace.
	if err != nil {
		s.auditAuthoring("add_connection", err)
		return nil, err
	}
	saved, err := s.persistMCPInScope(ctx, root, ".", name, spec, "")
	s.auditAuthoring("add_connection", err)
	// Propagate validation or 409 conflict errors directly.
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"path":     saved.Path,
		"text":     saved.Text,
		"revision": saved.Revision,
	}, nil
}

// handleAuthoringMCPPost serves POST /_harnest/authoring/mcp for native and agent.py workspaces.
func (s *Store) handleAuthoringMCPPost(w http.ResponseWriter, r *http.Request) {
	// Enforce local loopback and same-origin protections.
	if !requireLocal(w, r) {
		return
	}
	root, _, err := s.resolveWritableWorkspace(false)
	// Reject MCP additions with 403 when Editable mode is disabled.
	if err != nil {
		s.auditAuthoring("add_connection", err)
		writeErr(w, err, http.StatusForbidden, errEditingDisabled)
		return
	}
	var body connectionWriteRequest
	// Decode strict JSON payload.
	if err := decodeStrictJSON(r, &body); err != nil {
		s.auditAuthoring("add_connection", err)
		writeErr(w, err, http.StatusUnprocessableEntity, "Invalid MCP connection payload")
		return
	}
	saved, err := s.addMCPFromRequest(r.Context(), root, body)
	s.auditAuthoring("add_connection", err)
	// Surface 409 collisions or 422 validation errors cleanly.
	if err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "Unable to create MCP connection")
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

// addMCPFromRequest validates scope ownership, lowers ConnectionWrite to MCPServerSpec, and saves the MCP file.
func (s *Store) addMCPFromRequest(ctx context.Context, root string, body connectionWriteRequest) (authoringDoc, error) {
	scope := strings.TrimSpace(body.Scope)
	// Default empty scope to "." matching v0.5.1 ConnectionWrite.
	if scope == "" {
		scope = "."
	}
	// Ensure the workspace is in managed mode and scope owns an Agent capable of consuming MCP servers.
	if err := s.verifyConnectionScope(ctx, root, scope); err != nil {
		return authoringDoc{}, err
	}
	spec, tokenEnv, err := buildMCPSpecFromWriteRequest(body)
	// Propagate token_env or transport validation failures.
	if err != nil {
		return authoringDoc{}, err
	}
	return s.persistMCPInScope(ctx, root, scope, body.Name, spec, tokenEnv)
}

// verifyConnectionScope checks that workspace mode is "managed" and scope is a known Agent connection scope.
func (s *Store) verifyConnectionScope(ctx context.Context, root, scope string) error {
	mode := detectWorkspaceMode(root)
	_, connScopes, _ := s.discoverAuthoringTopology(ctx, root)
	// Reject unmanaged workspaces or forged/graph-only scopes matching playground_builder.py:135-136.
	if mode != "managed" || !containsString(connScopes, scope) {
		return newStatusError(http.StatusUnprocessableEntity, "Choose a managed scope containing an Agent. Graphs need an Agent node to consume MCP connections")
	}
	return nil
}

// buildMCPSpecFromWriteRequest converts a browser ConnectionWrite payload into an agentir.MCPServerSpec.
func buildMCPSpecFromWriteRequest(body connectionWriteRequest) (agentir.MCPServerSpec, string, error) {
	transport := strings.TrimSpace(body.Transport)
	// Default transport to streamable_http matching v0.5.1 ConnectionWrite.
	if transport == "" {
		transport = mcpTransportStreamableHTTP
	}
	spec := agentir.MCPServerSpec{
		Transport: transport,
		DenyTools: body.DenyTools,
	}
	populateMCPEndpointOrCommand(&spec, body)
	populateMCPToolSelection(&spec, body)
	// Attach optional tool name prefix when specified.
	if pref := strings.TrimSpace(body.Prefix); pref != "" {
		spec.Prefix = &pref
	}
	tokenEnv, err := populateMCPHeadersEnv(&spec, body)
	return spec, tokenEnv, err
}

// populateMCPEndpointOrCommand sets spec.Command for stdio or spec.URL for HTTP/SSE transports.
func populateMCPEndpointOrCommand(spec *agentir.MCPServerSpec, body connectionWriteRequest) {
	// Populate stdio command argv from explicit command slice or endpoint + arguments.
	if spec.Transport == mcpTransportStdio {
		// Prefer explicit command slice when supplied by native callers.
		if len(body.Command) > 0 {
			spec.Command = append([]string(nil), body.Command...)
			return
		}
		// Build command argv from v0.5.1 endpoint executable and arguments list.
		if strings.TrimSpace(body.Endpoint) != "" {
			spec.Command = append([]string{body.Endpoint}, body.Arguments...)
		}
		return
	}
	endpoint := strings.TrimSpace(body.Endpoint)
	// Accept url as a native alias when endpoint was omitted.
	if endpoint == "" {
		endpoint = strings.TrimSpace(body.URL)
	}
	// Populate URL pointer when non-empty so validateMCPSpec can verify scheme and credentials.
	if endpoint != "" {
		spec.URL = &endpoint
	}
}

// populateMCPToolSelection maps body.Tools or body.AllowTools onto spec.AllowTools.
func populateMCPToolSelection(spec *agentir.MCPServerSpec, body connectionWriteRequest) {
	// Prefer explicit v0.5.1 tools array pointer when provided.
	if body.Tools != nil {
		spec.AllowTools = append([]string{}, (*body.Tools)...)
		return
	}
	// Fall back to native allowTools slice when non-empty.
	if len(body.AllowTools) > 0 {
		spec.AllowTools = append([]string(nil), body.AllowTools...)
	}
}

// populateMCPHeadersEnv validates token_env and merges headersEnv without storing literal secret values.
func populateMCPHeadersEnv(spec *agentir.MCPServerSpec, body connectionWriteRequest) (string, error) {
	headers := make(map[string]string)
	for k, v := range body.HeadersEnv {
		headers[k] = v
	}
	tokenEnv := strings.TrimSpace(body.TokenEnv)
	// Convert token_env into an Authorization: "Bearer ${TOKEN_ENV}" reference after identifier validation.
	if tokenEnv != "" {
		if _, err := requireName(tokenEnv); err != nil {
			return "", err
		}
		headers["Authorization"] = "Bearer ${" + tokenEnv + "}"
	}
	// Attach headersEnv map only when at least one header reference was declared.
	if len(headers) > 0 {
		spec.HeadersEnv = headers
	}
	return tokenEnv, nil
}

// persistMCPInScope validates spec, renders mcp/<name>.yaml (or mcp/<name>.py), and saves with revision "" collision protection.
func (s *Store) persistMCPInScope(ctx context.Context, root, scope, rawName string, spec agentir.MCPServerSpec, tokenEnv string) (authoringDoc, error) {
	name, err := requireName(strings.TrimSpace(rawName))
	// Reject invalid MCP server names with 422.
	if err != nil {
		return authoringDoc{}, err
	}
	validated, err := validateMCPSpec(name, spec)
	// Reject bad URLs, transports, or literal secrets with 422.
	if err != nil {
		return authoringDoc{}, err
	}
	// Route Python-authored projects through host Python mcp_source so mcp/<name>.py retains v0.5.1 factory format.
	if isPythonProjectDir(root) {
		relPath := scopedRelativePath(scope, "mcp/"+name+".py")
		pyText, pyErr := s.generatePythonMCPSource(ctx, name, validated, tokenEnv)
		// Abort without writing if host Python is unavailable or rejected factory parameters.
		if pyErr != nil {
			return authoringDoc{}, pyErr
		}
		return s.saveAuthoringDocument(ctx, root, relPath, pyText, "", false)
	}
	// Prevent duplicate MCP server definitions across .yaml, .yml, and .json extensions in the same scope.
	if err := checkExistingNativeMCPCollision(root, scope, name); err != nil {
		return authoringDoc{}, err
	}
	yamlText, err := renderNativeMCPYAML(validated)
	// Surface unexpected YAML marshaling errors cleanly.
	if err != nil {
		return authoringDoc{}, err
	}
	relPath := scopedRelativePath(scope, "mcp/"+name+".yaml")
	return s.saveAuthoringDocument(ctx, root, relPath, yamlText, "", false)
}

// checkExistingNativeMCPCollision returns 409 Conflict if mcp/<name>.{yaml,yml,json} already exists in scope.
func checkExistingNativeMCPCollision(root, scope, name string) error {
	for _, ext := range []string{".yaml", ".yml", ".json"} {
		rel := scopedRelativePath(scope, "mcp/"+name+ext)
		abs := filepath.Join(root, filepath.FromSlash(rel))
		// Report 409 Conflict if any MCP declaration already claims this server stem.
		if _, err := os.Lstat(abs); err == nil {
			return newStatusError(http.StatusConflict, "MCP connection already exists in this scope")
		}
	}
	return nil
}

// scopedRelativePath joins scope and rel without adding a leading "./" prefix for root scope ".".
func scopedRelativePath(scope, rel string) string {
	// Root scope paths stay bare relative paths (e.g. "mcp/docs.yaml").
	if scope == "" || scope == "." {
		return rel
	}
	return scope + "/" + rel
}

// handleAuthoringMCPDelete serves DELETE /_harnest/authoring/mcp with revision verification.
func (s *Store) handleAuthoringMCPDelete(w http.ResponseWriter, r *http.Request) {
	// Enforce local loopback and same-origin protections.
	if !requireLocal(w, r) {
		return
	}
	root, _, err := s.resolveWritableWorkspace(false)
	// Require Editable reload mode before deleting MCP files.
	if err != nil {
		s.auditAuthoring("remove_connection", err)
		writeErr(w, err, http.StatusForbidden, errEditingDisabled)
		return
	}
	var body connectionRemoveRequest
	// Decode strict JSON payload.
	if err := decodeStrictJSON(r, &body); err != nil {
		s.auditAuthoring("remove_connection", err)
		writeErr(w, err, http.StatusUnprocessableEntity, "Invalid MCP removal payload")
		return
	}
	err = s.removeMCPFile(r.Context(), root, body.Path, body.Revision)
	s.auditAuthoring("remove_connection", err)
	// Surface 404, 409, or 422 errors cleanly.
	if err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "Unable to remove MCP connection")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"saved": true})
}

// removeMCPFile verifies rel is an mcp/<name> connection file, checks revision under lock, and unlinks it.
func (s *Store) removeMCPFile(ctx context.Context, root, rel, expectedRev string) error {
	_, absTarget, err := s.resolvePermittedAuthoringTarget(ctx, root, rel, false)
	// Reject traversal, symlinks, or disallowed paths with 404.
	if err != nil {
		return err
	}
	// Refuse to delete non-MCP documents (such as instructions.md or config.yaml) with 422 matching v0.5.1.
	if !isRemovableMCPPath(rel, isPythonProjectDir(root)) {
		return newStatusError(http.StatusUnprocessableEntity, "Only MCP connection files can be removed here")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, currentRev, exists, err := readBoundedUTF8File(absTarget, false)
	// Surface unexpected read failures.
	if err != nil {
		return err
	}
	// Reject stale or mismatched revisions with 409 Conflict before checking absence.
	if currentRev != expectedRev {
		return newStatusError(http.StatusConflict, "This file changed. Reopen it to review the latest version before saving")
	}
	// Report 404 if the file is already absent on disk.
	if !exists {
		return newStatusError(http.StatusNotFound, "Source file not available")
	}
	// Unlink only the verified MCP file.
	if err := os.Remove(absTarget); err != nil {
		return newStatusError(http.StatusInternalServerError, "Unable to delete MCP connection file")
	}
	delete(s.trackedPaths, rel)
	return nil
}

// isRemovableMCPPath checks that rel resides directly inside an mcp/ folder and has a valid MCP extension.
func isRemovableMCPPath(rel string, isPy bool) bool {
	// Require direct parent folder name "mcp".
	if path.Base(path.Dir(rel)) != "mcp" {
		return false
	}
	ext := strings.ToLower(path.Ext(rel))
	// Python projects own mcp/<name>.py factories; also allow declarative YAML/JSON MCP files.
	if isPy && ext == ".py" {
		return true
	}
	return ext == ".yaml" || ext == ".yml" || ext == ".json"
}

// containsString reports whether items contains target.
func containsString(items []string, target string) bool {
	for _, item := range items {
		// Return true on exact string match.
		if item == target {
			return true
		}
	}
	return false
}

// sortedBoolMapKeys returns sorted keys whose value in m is true, returning []string{} rather than nil when empty.
func sortedBoolMapKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k, active := range m {
		// Include only active keys in the output slice.
		if active {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}
