// File session_plugins.go validates uploaded per-session ZIP plugin archives, extracts skills/MCP specs, and caches per-session MCP tools.
package httpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// maxSessionPluginFiles limits ZIP entry count per uploaded plugin archive to prevent archive-bomb DoS.
	maxSessionPluginFiles = 256
	// maxSessionPluginUncompressedBytes caps total uncompressed bytes per uploaded plugin archive (10 MiB).
	maxSessionPluginUncompressedBytes = 10 << 20
)

// SessionMCPDialer connects one validated per-session HTTP/SSE MCP server and returns its discovered tools and a closer.
type SessionMCPDialer func(ctx context.Context, id string, spec agentir.MCPServerSpec) ([]contract.SessionPluginTool, io.Closer, error)

// sessionPluginEntry retains validated plugin archive metadata plus parsed skills and remote MCP declarations.
type sessionPluginEntry struct {
	Name     string
	Files    []string
	Archive  []byte
	Skills   []contract.SessionSkill
	MCPSpecs map[string]agentir.MCPServerSpec
}

// cachedSessionMCP holds lazily connected MCP tool bindings and their transport closers for one session.
type cachedSessionMCP struct {
	connected bool
	tools     []contract.SessionPluginTool
	closers   []io.Closer
}

// sessionPluginStore holds validated per-session plugin archives and cached remote MCP connections until session deletion.
type sessionPluginStore struct {
	mu      sync.Mutex
	byID    map[string][]sessionPluginEntry
	mcpByID map[string]*cachedSessionMCP
}

// newSessionPluginStore creates an empty per-session plugin archive and MCP connection cache.
func newSessionPluginStore() *sessionPluginStore {
	return &sessionPluginStore{
		byID:    map[string][]sessionPluginEntry{},
		mcpByID: map[string]*cachedSessionMCP{},
	}
}

// put saves validated plugin entries for sessionID.
func (ps *sessionPluginStore) put(sessionID string, entries []sessionPluginEntry) {
	// Skip empty plugin slices or missing session IDs.
	if ps == nil || sessionID == "" || len(entries) == 0 {
		return
	}
	ps.mu.Lock()
	ps.byID[sessionID] = append([]sessionPluginEntry(nil), entries...)
	ps.mu.Unlock()
}

// get returns a copy of stored plugin entries for sessionID, or nil when absent.
func (ps *sessionPluginStore) get(sessionID string) []sessionPluginEntry {
	// Skip lookup when store is nil or sessionID is empty.
	if ps == nil || sessionID == "" {
		return nil
	}
	ps.mu.Lock()
	entries := ps.byID[sessionID]
	ps.mu.Unlock()
	if len(entries) == 0 {
		return nil
	}
	return append([]sessionPluginEntry(nil), entries...)
}

// delete removes stored plugin archives and closes any active per-session MCP clients for sessionID.
func (ps *sessionPluginStore) delete(sessionID string) {
	// Ignore blank session IDs.
	if ps == nil || sessionID == "" {
		return
	}
	ps.mu.Lock()
	delete(ps.byID, sessionID)
	cached := ps.mcpByID[sessionID]
	delete(ps.mcpByID, sessionID)
	ps.mu.Unlock()
	closeCachedSessionMCP(cached)
}

// closeAll tears down every cached per-session MCP client when the HTTP server shuts down.
func (ps *sessionPluginStore) closeAll() {
	if ps == nil {
		return
	}
	ps.mu.Lock()
	all := make([]*cachedSessionMCP, 0, len(ps.mcpByID))
	for id, cached := range ps.mcpByID {
		all = append(all, cached)
		delete(ps.mcpByID, id)
	}
	ps.mu.Unlock()
	for _, cached := range all {
		closeCachedSessionMCP(cached)
	}
}

// closeAllClosers closes every non-nil io.Closer in closers, ignoring individual close errors.
func closeAllClosers(closers []io.Closer) {
	for _, c := range closers {
		// Guard against nil closers returned by stateless dialers.
		if c != nil {
			_ = c.Close()
		}
	}
}

// closeCachedSessionMCP closes all underlying MCP transports belonging to one session cache entry.
func closeCachedSessionMCP(cached *cachedSessionMCP) {
	if cached == nil {
		return
	}
	closeAllClosers(cached.closers)
}

// collectSessionPluginResources aggregates uploaded plugin skills and deduplicated MCP specs across entries.
func collectSessionPluginResources(entries []sessionPluginEntry) ([]contract.SessionSkill, map[string]agentir.MCPServerSpec) {
	var skills []contract.SessionSkill
	mcpSpecs := map[string]agentir.MCPServerSpec{}
	for _, entry := range entries {
		skills = append(skills, entry.Skills...)
		for id, spec := range entry.MCPSpecs {
			// Keep the first plugin declaration when duplicate MCP server IDs appear in one session.
			if _, exists := mcpSpecs[id]; !exists {
				mcpSpecs[id] = spec
			}
		}
	}
	return skills, mcpSpecs
}

// attachSessionPlugins loads uploaded plugin skills and lazily connects HTTP/SSE MCP tools scoped to sessionID.
func (s *Server) attachSessionPlugins(ctx context.Context, sessionID string) (context.Context, error) {
	// Reuse existing attachment when resumeTurn is reached via executeTurn with plugins already bound.
	if contract.SessionPluginsFromContext(ctx) != nil || s.sessionPlugins == nil || strings.TrimSpace(sessionID) == "" {
		return ctx, nil
	}
	entries := s.sessionPlugins.get(sessionID)
	// Fast path: skip allocation when the session has no uploaded plugins.
	if len(entries) == 0 {
		return ctx, nil
	}
	skills, mcpSpecs := collectSessionPluginResources(entries)
	tools, err := s.sessionPlugins.ensureMCPTools(ctx, sessionID, mcpSpecs, s.sessionMCPDialer)
	// Surface per-session MCP dial failures instead of silently omitting declared plugin tools.
	if err != nil {
		return ctx, err
	}
	if len(skills) == 0 && len(tools) == 0 {
		return ctx, nil
	}
	return contract.WithSessionPlugins(ctx, &contract.SessionPluginAttachment{
		Skills: skills,
		Tools:  tools,
	}), nil
}

// cachedMCPTools returns a defensive copy of already-connected MCP tools for sessionID when cached.
func (ps *sessionPluginStore) cachedMCPTools(sessionID string) ([]contract.SessionPluginTool, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	// Serve directly from cache once the session's remote MCP servers have been dialed.
	if cached, ok := ps.mcpByID[sessionID]; ok && cached.connected {
		return append([]contract.SessionPluginTool(nil), cached.tools...), true
	}
	return nil, false
}

// dialSessionMCPServers connects all specs in deterministic ID order, closing partial connections on failure.
func dialSessionMCPServers(
	ctx context.Context,
	specs map[string]agentir.MCPServerSpec,
	dialer SessionMCPDialer,
) ([]contract.SessionPluginTool, []io.Closer, error) {
	ids := make([]string, 0, len(specs))
	for id := range specs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var connectedTools []contract.SessionPluginTool
	var closers []io.Closer
	for _, id := range ids {
		tools, closer, err := dialer(ctx, id, specs[id])
		// Close already-opened session MCP connections before reporting a dial error.
		if err != nil {
			closeAllClosers(closers)
			return nil, nil, fmt.Errorf("connect per-session plugin MCP server %q: %w", id, err)
		}
		if closer != nil {
			closers = append(closers, closer)
		}
		connectedTools = append(connectedTools, tools...)
	}
	return connectedTools, closers, nil
}

// storeConnectedMCPTools commits newly dialed MCP tools unless the session was deleted or populated concurrently.
func (ps *sessionPluginStore) storeConnectedMCPTools(
	sessionID string,
	connectedTools []contract.SessionPluginTool,
	closers []io.Closer,
) []contract.SessionPluginTool {
	ps.mu.Lock()
	// Discard connections if the session was deleted while dialing outside the lock.
	if _, stillPresent := ps.byID[sessionID]; !stillPresent {
		ps.mu.Unlock()
		closeAllClosers(closers)
		return nil
	}
	// Reuse the winning concurrent dialer's tools and close redundant transports.
	if existing, ok := ps.mcpByID[sessionID]; ok && existing.connected {
		tools := append([]contract.SessionPluginTool(nil), existing.tools...)
		ps.mu.Unlock()
		closeAllClosers(closers)
		return tools
	}
	ps.mcpByID[sessionID] = &cachedSessionMCP{
		connected: true,
		tools:     append([]contract.SessionPluginTool(nil), connectedTools...),
		closers:   closers,
	}
	ps.mu.Unlock()
	return connectedTools
}

// ensureMCPTools lazily connects and caches remote HTTP/SSE MCP tools for sessionID.
func (ps *sessionPluginStore) ensureMCPTools(
	ctx context.Context,
	sessionID string,
	specs map[string]agentir.MCPServerSpec,
	dialer SessionMCPDialer,
) ([]contract.SessionPluginTool, error) {
	// Skip dialing when the session's uploaded plugins declare no MCP servers.
	if len(specs) == 0 {
		return nil, nil
	}
	if cached, ok := ps.cachedMCPTools(sessionID); ok {
		return cached, nil
	}
	if dialer == nil {
		return nil, fmt.Errorf("per-session MCP plugin support is unavailable on this server")
	}
	connectedTools, closers, err := dialSessionMCPServers(ctx, specs, dialer)
	if err != nil {
		return nil, err
	}
	return ps.storeConnectedMCPTools(sessionID, connectedTools, closers), nil
}

// validateAndParsePluginZip validates base64, ZIP structure/safety, plugin.json, mcp.json (no stdio), and skills/.
func validateAndParsePluginZip(name, encoded string) (sessionPluginEntry, error) {
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return sessionPluginEntry{}, fmt.Errorf("invalid plugin zip base64")
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return sessionPluginEntry{}, fmt.Errorf("invalid plugin zip archive")
	}
	// Cap total archive entries to defend against zip-bomb file exhaustion.
	if len(zr.File) > maxSessionPluginFiles {
		return sessionPluginEntry{}, fmt.Errorf("plugin zip exceeds maximum %d files", maxSessionPluginFiles)
	}
	rawFiles, fileOrder, err := extractSafeZipFiles(zr)
	if err != nil {
		return sessionPluginEntry{}, err
	}
	normalized := stripOptionalRootDir(rawFiles)
	resolvedName, err := validateUploadedPluginManifest(name, normalized)
	if err != nil {
		return sessionPluginEntry{}, err
	}
	mcpSpecs, err := parseUploadedPluginMCP(normalized)
	if err != nil {
		return sessionPluginEntry{}, err
	}
	skills := parseUploadedPluginSkills(normalized)
	return sessionPluginEntry{
		Name:     resolvedName,
		Files:    fileOrder,
		Archive:  data,
		Skills:   skills,
		MCPSpecs: mcpSpecs,
	}, nil
}

// validateSafeZipEntry rejects path traversal, absolute paths, and symlink entries inside uploaded plugin archives.
func validateSafeZipEntry(f *zip.File) error {
	clean := filepath.Clean(f.Name)
	// Reject absolute paths and parent traversal segments inside uploaded plugin ZIPs.
	if filepath.IsAbs(f.Name) || strings.HasPrefix(f.Name, "/") || strings.HasPrefix(clean, "..") || strings.Contains(clean, string(filepath.Separator)+"..") {
		return fmt.Errorf("plugin zip contains unsafe path %q", f.Name)
	}
	// Reject symlink entries so archives cannot smuggle path escapes.
	if f.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("plugin zip contains disallowed symlink %q", f.Name)
	}
	return nil
}

// readSafeZipEntry reads up to remaining+1 bytes from f so callers can enforce cumulative decompression caps.
func readSafeZipEntry(f *zip.File, remaining int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("read plugin zip entry %q: %w", f.Name, err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(rc, remaining+1))
	_ = rc.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read plugin zip entry %q: %w", f.Name, readErr)
	}
	return raw, nil
}

// extractSafeZipFiles reads all regular files from zr while rejecting traversal, symlinks, and decompression bombs.
func extractSafeZipFiles(zr *zip.Reader) (map[string][]byte, []string, error) {
	files := make(map[string][]byte, len(zr.File))
	order := make([]string, 0, len(zr.File))
	var totalBytes int64
	for _, f := range zr.File {
		if err := validateSafeZipEntry(f); err != nil {
			return nil, nil, err
		}
		order = append(order, f.Name)
		// Skip directory entries when buffering file bytes.
		if f.FileInfo().IsDir() {
			continue
		}
		raw, err := readSafeZipEntry(f, maxSessionPluginUncompressedBytes-totalBytes)
		if err != nil {
			return nil, nil, err
		}
		totalBytes += int64(len(raw))
		// Enforce cumulative uncompressed size cap to mitigate decompression bombs.
		if totalBytes > maxSessionPluginUncompressedBytes {
			return nil, nil, fmt.Errorf("plugin zip exceeds maximum %d uncompressed bytes", maxSessionPluginUncompressedBytes)
		}
		normPath := strings.TrimPrefix(path.Clean(filepath.ToSlash(f.Name)), "./")
		files[normPath] = raw
	}
	return files, order, nil
}

// singleZipRootFolder returns the sole top-level directory shared by all non-macOS metadata files, or "".
func singleZipRootFolder(files map[string][]byte) string {
	var commonRoot string
	for p := range files {
		// Ignore macOS archive metadata entries when detecting a single wrapper folder.
		if strings.HasPrefix(p, "__MACOSX/") {
			continue
		}
		slash := strings.IndexByte(p, '/')
		// If any real file lives at archive root, there is no single wrapper folder.
		if slash <= 0 {
			return ""
		}
		root := p[:slash]
		if commonRoot == "" {
			commonRoot = root
		} else if commonRoot != root {
			return ""
		}
	}
	return commonRoot
}

// hasRecognizedPluginContent reports whether prefix wraps plugin.json, mcp.json, or a skills/ directory.
func hasRecognizedPluginContent(files map[string][]byte, prefix string) bool {
	for p := range files {
		rel := strings.TrimPrefix(p, prefix)
		// Confirm the wrapper folder actually holds Agent Plugin files before stripping it.
		if rel == "plugin.json" || rel == "mcp.json" || strings.HasPrefix(rel, "skills/") {
			return true
		}
	}
	return false
}

// stripOptionalRootDir strips a single shared top-level folder when the archive was zipped with a wrapper directory.
func stripOptionalRootDir(files map[string][]byte) map[string][]byte {
	// Keep paths intact if top-level plugin files already live at archive root.
	if _, hasManifest := files["plugin.json"]; hasManifest {
		return files
	}
	if _, hasMCP := files["mcp.json"]; hasMCP {
		return files
	}
	commonRoot := singleZipRootFolder(files)
	if commonRoot == "" {
		return files
	}
	prefix := commonRoot + "/"
	// Strip only when the single wrapper folder holds recognizable plugin structure.
	if !hasRecognizedPluginContent(files, prefix) {
		return files
	}
	out := make(map[string][]byte, len(files))
	for p, data := range files {
		if strings.HasPrefix(p, prefix) {
			out[strings.TrimPrefix(p, prefix)] = data
		}
	}
	return out
}

// validateUploadedPluginManifest validates plugin.json when present and resolves the effective plugin name.
func validateUploadedPluginManifest(fallbackName string, files map[string][]byte) (string, error) {
	raw, exists := files["plugin.json"]
	// Permit minimal archives without plugin.json (e.g. skill-only or legacy fixtures).
	if !exists {
		return fallbackName, nil
	}
	var manifest struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", fmt.Errorf("invalid plugin.json: %w", err)
	}
	trimmed := strings.TrimSpace(manifest.Name)
	// Reject manifests with blank or missing plugin name.
	if trimmed == "" {
		return "", fmt.Errorf("plugin.json requires a non-empty name")
	}
	if strings.TrimSpace(fallbackName) != "" {
		return fallbackName, nil
	}
	return trimmed, nil
}

// normalizeUploadedMCPTransport validates and canonicalizes a per-session MCP server transport, blocking stdio.
func normalizeUploadedMCPTransport(id, rawTransport string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(rawTransport)) {
	case "streamable-http", "streamable_http":
		return "streamable_http", nil
	case "sse":
		return "sse", nil
	case "stdio":
		// Strictly block subprocess execution from untrusted per-session uploads.
		return "", fmt.Errorf("per-session plugin MCP server %q cannot use stdio transport; use streamable-http or sse", id)
	default:
		return "", fmt.Errorf("per-session plugin MCP server %q has unsupported transport %q", id, rawTransport)
	}
}

// validateStaticMCPHeaders rejects blank names or CR/LF header injection in uploaded plugin MCP headers.
func validateStaticMCPHeaders(id string, headers map[string]string) error {
	for hdr, val := range headers {
		// Prevent HTTP header smuggling via blank keys or CR/LF sequences.
		if strings.TrimSpace(hdr) == "" || strings.ContainsAny(hdr, "\r\n") || strings.ContainsAny(val, "\r\n") {
			return fmt.Errorf("per-session plugin MCP server %q has invalid header %q", id, hdr)
		}
	}
	return nil
}

// parseUploadedPluginMCP decodes mcp.json, rejects stdio subprocess servers, and validates remote HTTP/SSE endpoints.
func parseUploadedPluginMCP(files map[string][]byte) (map[string]agentir.MCPServerSpec, error) {
	raw, exists := files["mcp.json"]
	if !exists {
		return nil, nil
	}
	var payload struct {
		MCPServers map[string]struct {
			agentir.MCPServerSpec
			Type string `json:"type,omitempty"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("invalid plugin mcp.json: %w", err)
	}
	if len(payload.MCPServers) == 0 {
		return nil, nil
	}
	out := make(map[string]agentir.MCPServerSpec, len(payload.MCPServers))
	for id, entry := range payload.MCPServers {
		spec := entry.MCPServerSpec
		rawTransport := strings.TrimSpace(spec.Transport)
		if rawTransport == "" {
			rawTransport = strings.TrimSpace(entry.Type)
		}
		transport, err := normalizeUploadedMCPTransport(id, rawTransport)
		if err != nil {
			return nil, err
		}
		spec.Transport = transport
		// Require an explicit http:// or https:// endpoint URL for remote per-session MCP servers.
		if spec.URL == nil || !isValidHTTPURL(*spec.URL) {
			return nil, fmt.Errorf("per-session plugin MCP server %q requires a valid http(s) url", id)
		}
		if err := validateStaticMCPHeaders(id, spec.Headers); err != nil {
			return nil, err
		}
		out[id] = spec
	}
	return out, nil
}

// isValidHTTPURL checks that raw parses as an http:// or https:// URL with a non-empty host.
func isValidHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// uploadedSkillBucket groups SKILL.md bytes and companion resources for one skills/<dir>/ folder.
type uploadedSkillBucket struct {
	dir       string
	mdRaw     []byte
	resources map[string]string
}

// collectUploadedSkillBuckets groups public skills/<dir>/* entries into per-skill buckets.
func collectUploadedSkillBuckets(files map[string][]byte) map[string]*uploadedSkillBucket {
	buckets := map[string]*uploadedSkillBucket{}
	for p, data := range files {
		if !strings.HasPrefix(p, "skills/") {
			continue
		}
		parts := strings.SplitN(strings.TrimPrefix(p, "skills/"), "/", 2)
		// Require skills/<skill-dir>/<file> layout and ignore hidden/private entries.
		if len(parts) != 2 || !isPublicZipSegment(parts[0]) || !allPublicZipSegments(parts[1]) {
			continue
		}
		skillDir, relPath := parts[0], parts[1]
		b, ok := buckets[skillDir]
		if !ok {
			b = &uploadedSkillBucket{dir: skillDir, resources: map[string]string{}}
			buckets[skillDir] = b
		}
		if relPath == "SKILL.md" {
			b.mdRaw = data
		} else {
			b.resources[relPath] = string(data)
		}
	}
	return buckets
}

// parseUploadedPluginSkills extracts public skills/<dir>/SKILL.md bundles and companion resource files from an archive.
func parseUploadedPluginSkills(files map[string][]byte) []contract.SessionSkill {
	buckets := collectUploadedSkillBuckets(files)
	dirs := make([]string, 0, len(buckets))
	for d, b := range buckets {
		// Include only skill directories that contain a SKILL.md document.
		if len(b.mdRaw) > 0 {
			dirs = append(dirs, d)
		}
	}
	sort.Strings(dirs)
	out := make([]contract.SessionSkill, 0, len(dirs))
	for _, d := range dirs {
		b := buckets[d]
		fm, body := splitSkillMarkdown(string(b.mdRaw))
		skillName := firstString(fm, "name")
		if skillName == "" {
			skillName = d
		}
		out = append(out, contract.SessionSkill{
			Name:        skillName,
			Description: firstString(fm, "description"),
			Frontmatter: fm,
			Body:        body,
			Resources:   b.resources,
		})
	}
	return out
}

// isPublicZipSegment reports whether a single path segment is non-empty and not hidden/private.
func isPublicZipSegment(seg string) bool {
	return seg != "" && !strings.HasPrefix(seg, ".") && !strings.HasPrefix(seg, "_")
}

// allPublicZipSegments reports whether every slash-delimited segment of relPath is public.
func allPublicZipSegments(relPath string) bool {
	for _, seg := range strings.Split(relPath, "/") {
		if !isPublicZipSegment(seg) {
			return false
		}
	}
	return true
}

// splitSkillMarkdown splits optional YAML frontmatter from the markdown body of a SKILL.md document.
func splitSkillMarkdown(raw string) (map[string]any, string) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	// Parse leading --- YAML frontmatter block when present.
	if !strings.HasPrefix(norm, "---\n") {
		return nil, strings.TrimSpace(norm)
	}
	rest := norm[4:]
	endIdx := strings.Index(rest, "\n---\n")
	endLen := 5
	if endIdx < 0 && strings.HasSuffix(rest, "\n---") {
		endIdx = len(rest) - 4
		endLen = 4
	}
	if endIdx < 0 {
		return nil, strings.TrimSpace(norm)
	}
	var fm map[string]any
	if err := yaml.Unmarshal([]byte(rest[:endIdx]), &fm); err != nil {
		return nil, strings.TrimSpace(norm)
	}
	return fm, strings.TrimSpace(rest[endIdx+endLen:])
}
