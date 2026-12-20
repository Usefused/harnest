// Package httpserver Playground static routes serve the v0.5.1 root UI (GET /) and /_harnest/* browser assets.
package httpserver

import (
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

const (
	openAPIMarkerStart = "<!-- openapi:start -->"
	openAPIMarkerEnd   = "<!-- openapi:end -->"
)

// mountPlaygroundRoutes serves the canonical v0.5.1 root Playground HTML, /_harnest/* static assets, and dev APIs.
func (s *Server) mountPlaygroundRoutes() {
	s.mux.HandleFunc("GET /{$}", s.servePlaygroundIndex)
	s.mountPlaygroundDevRoutes()
	s.mux.HandleFunc("GET /_harnest/{asset...}", s.serveHarnestStaticAsset)
}

// serveHarnestStaticAsset serves browser assets mounted at /_harnest/{asset...} without SPA fallback.
func (s *Server) serveHarnestStaticAsset(w http.ResponseWriter, r *http.Request) {
	rawAsset := firstNonEmptyStr(r.PathValue("asset"), strings.TrimPrefix(r.URL.Path, "/_harnest/"))
	escapedRel := strings.TrimPrefix(r.URL.EscapedPath(), "/_harnest/")
	// Reject empty paths, traversal attempts, and hidden dotfiles with 404.
	if rawAsset == "" || hasUnsafePlaygroundPath(rawAsset) || hasUnsafePlaygroundPath(escapedRel) {
		http.NotFound(w, r)
		return
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+rawAsset), "/")
	// Reject degenerate root lookups or missing files under /_harnest/*.
	if cleaned == "" || cleaned == "." || !s.writePlaygroundFile(w, cleaned) {
		http.NotFound(w, r)
		return
	}
}

// writePlaygroundFile writes a non-directory file from playgroundFS with accurate Content-Type and no-store headers.
func (s *Server) writePlaygroundFile(w http.ResponseWriter, relPath string) bool {
	info, err := fs.Stat(s.playgroundFS, relPath)
	// Skip absent entries or directories so directory listings are never exposed.
	if err != nil || info.IsDir() {
		return false
	}
	data, err := fs.ReadFile(s.playgroundFS, relPath)
	// Fail closed if reading the verified asset fails.
	if err != nil {
		return false
	}
	setPlaygroundNoStoreHeaders(w)
	w.Header().Set("Content-Type", playgroundContentType(relPath, data))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
	return true
}

// servePlaygroundIndex writes index.html with reload generation metadata and conditional OpenAPI link stripping.
func (s *Server) servePlaygroundIndex(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(s.playgroundFS, "index.html")
	// Return 404 when the configured PlaygroundFS does not contain index.html.
	if err != nil {
		http.NotFound(w, r)
		return
	}
	contents := string(data)
	// Inject the active reload generation onto <body> so idle browser tabs detect process restarts.
	if s.reloadGeneration != "" {
		contents = injectReloadGeneration(contents, s.reloadGeneration)
	}
	// Strip OpenAPI developer links before JavaScript loads when OpenAPI routes are disabled.
	if !s.doc.Runtime.Server.OpenAPI {
		contents = stripOpenAPIBlock(contents)
	}
	setPlaygroundNoStoreHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(contents))
}

// injectReloadGeneration attaches data-reload-generation="<escaped>" onto the HTML <body> tag.
func injectReloadGeneration(contents, generation string) string {
	escaped := html.EscapeString(generation)
	// Match the canonical bare <body> tag used by Playground index.html.
	if strings.Contains(contents, "<body>") {
		return strings.Replace(contents, "<body>", fmt.Sprintf(`<body data-reload-generation="%s">`, escaped), 1)
	}
	// Support custom index templates whose <body> element already carries attributes.
	if strings.Contains(contents, "<body ") && !strings.Contains(contents, "data-reload-generation=") {
		return strings.Replace(contents, "<body ", fmt.Sprintf(`<body data-reload-generation="%s" `, escaped), 1)
	}
	return contents
}

// stripOpenAPIBlock removes the <!-- openapi:start -->...<!-- openapi:end --> block when present.
func stripOpenAPIBlock(contents string) string {
	startIdx := strings.Index(contents, openAPIMarkerStart)
	// Leave custom HTML unchanged when OpenAPI markers are not present.
	if startIdx < 0 {
		return contents
	}
	rest := contents[startIdx+len(openAPIMarkerStart):]
	endIdx := strings.Index(rest, openAPIMarkerEnd)
	// Leave HTML unchanged if the closing marker is missing.
	if endIdx < 0 {
		return contents
	}
	return contents[:startIdx] + rest[endIdx+len(openAPIMarkerEnd):]
}

// setPlaygroundNoStoreHeaders prevents stale browser caches and MIME sniffing on development assets.
func setPlaygroundNoStoreHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

// playgroundContentType maps static Playground asset extensions to explicit UTF-8 media types.
func playgroundContentType(relPath string, data []byte) string {
	ext := strings.ToLower(path.Ext(relPath))
	// Dispatch known Playground static file extensions explicitly to avoid OS mime-table variance.
	switch ext {
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".txt":
		return "text/plain; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	default:
		return http.DetectContentType(data)
	}
}

// hasUnsafePlaygroundPath rejects parent traversal segments, percent-encoded dots, backslashes, and dotfiles.
func hasUnsafePlaygroundPath(raw string) bool {
	// Reject raw or percent-encoded path separator/traversal characters immediately.
	if hasForbiddenPathChars(raw) {
		return true
	}
	for _, seg := range strings.Split(raw, "/") {
		// Ignore empty segments caused by leading or duplicate slashes.
		if seg == "" {
			continue
		}
		// Reject parent traversal and any hidden dotfile or dot-directory segment.
		if seg == ".." || strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

// hasForbiddenPathChars detects backslashes, null bytes, or percent-encoded traversal characters.
func hasForbiddenPathChars(raw string) bool {
	// Reject raw Windows separators or null bytes.
	if strings.Contains(raw, "\\") || strings.ContainsRune(raw, 0) {
		return true
	}
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c")
}
