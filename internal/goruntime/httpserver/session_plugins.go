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

// closeCachedSessionMCP closes all underlying MCP transports belonging to one session cache entry.
func closeCachedSessionMCP(cached *cachedSessionMCP) {
	if cached == nil {
		return
	}
	for _, c := range cached.closers {
		if c != nil {
			_ = c.Close()
		}
	}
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
	var skills []contract.SessionSkill
	mcpSpecs := map[string]agentir.MCPServerSpec{}
	for _, entry := range entries {
		skills = append(skills, entry.Skills...)
		for id, spec := range entry.MCPSpecs {
			if _, exists := mcpSpecs[id]; !exists {
				mcpSpecs[id] = spec
			}
		}
	}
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
	ps.mu.Lock()
	if cached, ok := ps.mcpByID[sessionID]; ok && cached.connected {
		tools := append([]contract.SessionPluginTool(nil), cached.tools...)
		ps.mu.Unlock()
		return tools, nil
	}
	ps.mu.Unlock()
	if dialer == nil {
		return nil, fmt.Errorf("per-session MCP plugin support is unavailable on this server")
	}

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
			for _, c := range closers {
				if c != nil {
					_ = c.Close()
				}
			}
			return nil, fmt.Errorf("connect per-session plugin MCP server %q: %w", id, err)
		}
		if closer != nil {
			closers = append(closers, closer)
		}
		connectedTools = append(connectedTools, tools...)
	}

	ps.mu.Lock()
	// Verify session was not deleted or populated concurrently while dialing outside the lock.
	if _, stillPresent := ps.byID[sessionID]; !stillPresent {
		ps.mu.Unlock()
		for _, c := range closers {
			if c != nil {
				_ = c.Close()
			}
		}
		return nil, nil
	}
	if existing, ok := ps.mcpByID[sessionID]; ok && existing.connected {
		tools := append([]contract.SessionPluginTool(nil), existing.tools...)
		ps.mu.Unlock()
		for _, c := range closers {
			if c != nil {
				_ = c.Close()
			}
		}
		return tools, nil
	}
	ps.mcpByID[sessionID] = &cachedSessionMCP{
		connected: true,
		tools:     append([]contract.SessionPluginTool(nil), connectedTools...),
		closers:   closers,
	}
	ps.mu.Unlock()
	return connectedTools, nil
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

// extractSafeZipFiles reads all regular files from zr while rejecting traversal, symlinks, and decompression bombs.
func extractSafeZipFiles(zr *zip.Reader) (map[string][]byte, []string, error) {
	files := make(map[string][]byte, len(zr.File))
	order := make([]string, 0, len(zr.File))
	var totalBytes int64
	for _, f := range zr.File {
		// Reject absolute paths, backslashes, and parent traversal segments inside uploaded plugin ZIPs.
		clean := filepath.Clean(f.Name)
		if filepath.IsAbs(f.Name) || strings.HasPrefix(f.Name, "/") || strings.HasPrefix(clean, "..") || strings.Contains(clean, string(filepath.Separator)+"..") {
			return nil, nil, fmt.Errorf("plugin zip contains unsafe path %q", f.Name)
		}
		// Reject symlink entries so archives cannot smuggle path escapes.
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("plugin zip contains disallowed symlink %q", f.Name)
		}
		order = append(order, f.Name)
		// Skip directory entries when buffering file bytes.
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, nil, fmt.Errorf("read plugin zip entry %q: %w", f.Name, err)
		}
		remaining := maxSessionPluginUncompressedBytes - totalBytes
		raw, readErr := io.ReadAll(io.LimitReader(rc, remaining+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, nil, fmt.Errorf("read plugin zip entry %q: %w", f.Name, readErr)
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

// stripOptionalRootDir strips a single shared top-level folder when the archive was zipped with a wrapper directory.
func stripOptionalRootDir(files map[string][]byte) map[string][]byte {
	// Keep paths intact if top-level plugin files already live at archive root.
	if _, hasManifest := files["plugin.json"]; hasManifest {
		return files
	}
	if _, hasMCP := files["mcp.json"]; hasMCP {
		return files
	}
	var commonRoot string
	for p := range files {
		if strings.HasPrefix(p, "__MACOSX/") {
			continue
		}
		slash := strings.IndexByte(p, '/')
		// If any real file is at root, do not strip a folder prefix.
		if slash <= 0 {
			return files
		}
		root := p[:slash]
		if commonRoot == "" {
			commonRoot = root
		} else if commonRoot != root {
			return files
		}
	}
	if commonRoot == "" {
		return files
	}
	prefix := commonRoot + "/"
	// Strip only when the single wrapper folder holds recognizable plugin structure.
	hasPluginContent := false
	for p := range files {
		rel := strings.TrimPrefix(p, prefix)
		if rel == "plugin.json" || rel == "mcp.json" || strings.HasPrefix(rel, "skills/") {
			hasPluginContent = true
			break
		}
	}
	if !hasPluginContent {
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
		switch strings.ToLower(rawTransport) {
		case "streamable-http", "streamable_http":
			spec.Transport = "streamable_http"
		case "sse":
			spec.Transport = "sse"
		case "stdio":
			// Strictly block subprocess execution from untrusted per-session uploads.
			return nil, fmt.Errorf("per-session plugin MCP server %q cannot use stdio transport; use streamable-http or sse", id)
		default:
			return nil, fmt.Errorf("per-session plugin MCP server %q has unsupported transport %q", id, rawTransport)
		}
		// Require an explicit http:// or https:// endpoint URL for remote per-session MCP servers.
		if spec.URL == nil || !isValidHTTPURL(*spec.URL) {
			return nil, fmt.Errorf("per-session plugin MCP server %q requires a valid http(s) url", id)
		}
		// Reject blank or CR/LF-injected static headers on uploaded plugin MCP configs.
		for hdr, val := range spec.Headers {
			if strings.TrimSpace(hdr) == "" || strings.ContainsAny(hdr, "\r\n") || strings.ContainsAny(val, "\r\n") {
				return nil, fmt.Errorf("per-session plugin MCP server %q has invalid header %q", id, hdr)
			}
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

// parseUploadedPluginSkills extracts public skills/<dir>/SKILL.md bundles and companion resource files from an archive.
func parseUploadedPluginSkills(files map[string][]byte) []contract.SessionSkill {
	type skillBucket struct {
		dir       string
		mdRaw     []byte
		resources map[string]string
	}
	buckets := map[string]*skillBucket{}
	for p, data := range files {
		if !strings.HasPrefix(p, "skills/") {
			continue
		}
		rest := strings.TrimPrefix(p, "skills/")
		parts := strings.SplitN(rest, "/", 2)
		// Require skills/<skill-dir>/<file> layout and ignore hidden/private entries.
		if len(parts) != 2 || !isPublicZipSegment(parts[0]) || !allPublicZipSegments(parts[1]) {
			continue
		}
		skillDir, relPath := parts[0], parts[1]
		b, ok := buckets[skillDir]
		if !ok {
			b = &skillBucket{dir: skillDir, resources: map[string]string{}}
			buckets[skillDir] = b
		}
		if relPath == "SKILL.md" {
			b.mdRaw = data
		} else {
			b.resources[relPath] = string(data)
		}
	}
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
		desc := firstString(fm, "description")
		out = append(out, contract.SessionSkill{
			Name:        skillName,
			Description: desc,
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
