// Embeds Studio host static assets and default UI pack files with safe serving helpers.
package studio

import (
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"

	playground "harnest.dev/harnest/internal/playground"
)

//go:embed assets
var embeddedAssets embed.FS

// staticFS returns the embedded host shell filesystem rooted at assets/static.
func staticFS() (fs.FS, error) {
	return fs.Sub(embeddedAssets, "assets/static")
}

// defaultUIPackFS returns the embedded default fused-studio UI pack filesystem.
func defaultUIPackFS() (fs.FS, error) {
	return fs.Sub(embeddedAssets, "assets/ui_packs/default")
}

// handleIndex serves the Studio host shell HTML with the per-launch CSP style nonce injected.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	// Serve the SPA shell only on the exact root path so unknown routes return 404.
	if r.URL.Path != "/" {
		writeDetailError(w, http.StatusNotFound, "Not found")
		return
	}
	data, err := fs.ReadFile(s.static, "index.html")
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "Studio shell is unavailable")
		return
	}
	rendered := strings.ReplaceAll(string(data), "__EDITOR_STYLE_NONCE__", s.styleNonce)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(rendered))
}

// handleStaticAsset serves host shell static files plus shared selects.{js,css} from internal/playground.
func (s *Server) handleStaticAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("filename"))
	// Reject path separators and traversal segments so only flat host asset names are served.
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		writeDetailError(w, http.StatusNotFound, "Asset not found")
		return
	}
	data, err := readHostAsset(s.static, name)
	if err != nil {
		writeDetailError(w, http.StatusNotFound, "Asset not found")
		return
	}
	w.Header().Set("Content-Type", contentTypeForAsset(name))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// readHostAsset loads a file from assets/static or falls back to shared Playground select assets.
func readHostAsset(static fs.FS, name string) ([]byte, error) {
	// Reuse selects.js and selects.css directly from internal/playground to avoid duplication.
	if name == "selects.js" || name == "selects.css" {
		return fs.ReadFile(playground.Files, name)
	}
	return fs.ReadFile(static, name)
}

// contentTypeForAsset returns a deterministic MIME type for served JS, CSS, HTML, SVG, and JSON assets.
func contentTypeForAsset(filename string) string {
	ext := strings.ToLower(path.Ext(filename))
	switch ext {
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".html":
		return "text/html; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".txt", ".md":
		return "text/plain; charset=utf-8"
	default:
		// Fall back to Go's mime table and default to octet-stream for unknown suffixes.
		if detected := mime.TypeByExtension(ext); detected != "" {
			return detected
		}
		return "application/octet-stream"
	}
}
