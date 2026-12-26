// Implements the loopback-only Harnest Studio HTTP server, security middleware, and lifecycle.
package studio

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/llm"
)

const (
	defaultStudioPort  = 1940
	maxStudioFileBytes = 1024 * 1024
	maxStudioBodyBytes = 2 * 1024 * 1024
	studioReadTimeout  = 30 * time.Second
)

// Config configures one native Go Harnest Studio server instance.
type Config struct {
	Workspace  string
	Port       int
	CLIBinary  string
	CLICommand []string
	// AgentPack is set when the CLI creates every agent from one original, so init accepts no language or profile.
	AgentPack      bool
	Packs          []string
	TrustedUIPacks []string
	Options        map[string]string
	LLMClient      *llm.HTTPClient
	Token          string
	Stdout         io.Writer
	Stderr         io.Writer
}

// Server owns Studio's authenticated HTTP surface, UI packs, supervised jobs, previews, and AI builder.
type Server struct {
	cfg        Config
	workspace  string
	port       int
	token      string
	styleNonce string
	cookieKey  []byte
	cookieName string
	static     fs.FS
	mux        *http.ServeMux

	packs        []*loadedPack
	uiPacks      []*uiPack
	defaultPack  *uiPack
	packReviews  map[string]packReview
	mcpState     mcpManager
	jobs         jobManager
	previews     previewManager
	mu           sync.Mutex
	extraOpened  []string
	deletedStore map[string][]deletedCapability
	httpServer   *http.Server
}

// New constructs and validates a Studio server rooted at cfg.Workspace without opening a socket.
func New(cfg Config) (*Server, error) {
	ws, err := validateWorkspaceDir(cfg.Workspace)
	if err != nil {
		return nil, err
	}
	port, err := validateStudioPort(cfg.Port)
	if err != nil {
		return nil, err
	}
	static, err := staticFS()
	if err != nil {
		return nil, err
	}
	token, nonce, key, err := initServerSecrets(cfg.Token)
	if err != nil {
		return nil, err
	}
	s := newServerState(cfg, ws, port, token, nonce, key, static)
	if err := s.loadPacksAndUI(); err != nil {
		return nil, err
	}
	s.registerRoutes()
	return s, nil
}

// newServerState initializes Server fields and empty in-memory registries before loading packs.
func newServerState(
	cfg Config, ws string, port int, token, nonce string, key []byte, static fs.FS,
) *Server {
	s := &Server{
		cfg:          cfg,
		workspace:    ws,
		port:         port,
		token:        token,
		styleNonce:   nonce,
		cookieKey:    key,
		cookieName:   "harnest-studio-" + strconv.Itoa(port),
		static:       static,
		mux:          http.NewServeMux(),
		packReviews:  map[string]packReview{},
		deletedStore: map[string][]deletedCapability{},
	}
	s.jobs = newJobManager(s)
	s.previews = newPreviewManager(s)
	s.mcpState = newMCPManager()
	return s
}

// validateWorkspaceDir resolves and confirms cfg.Workspace is an existing directory.
func validateWorkspaceDir(raw string) (string, error) {
	// Default empty workspace input to the current working directory.
	if strings.TrimSpace(raw) == "" {
		raw = "."
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve Studio workspace: %w", err)
	}
	info, err := os.Stat(abs)
	// Fail clearly when the workspace path does not exist or is not a folder.
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("Studio workspace must be an existing directory: %s", abs)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	// Canonicalize symlinks so containment checks agree with OS paths (e.g. macOS /var -> /private/var).
	if err == nil {
		return resolved, nil
	}
	return abs, nil
}

// validateStudioPort accepts port 0 (ephemeral test port) or unprivileged TCP ports 1024-65535.
func validateStudioPort(port int) (int, error) {
	// Allow callers omitting Port to inherit the documented default 1940 only when explicitly requested via config.
	if port < 0 || (port > 0 && (port < 1024 || port > 65535)) {
		return 0, fmt.Errorf("--port must be between 1024 and 65535")
	}
	return port, nil
}

// initServerSecrets generates random launch token, CSP style nonce, and HMAC session cookie key.
func initServerSecrets(providedToken string) (string, string, []byte, error) {
	token := strings.TrimSpace(providedToken)
	// Mint a cryptographically random bearer token when the caller did not supply one.
	if token == "" {
		raw, err := randomHex(24)
		if err != nil {
			return "", "", nil, err
		}
		token = raw
	}
	nonce, err := randomHex(16)
	if err != nil {
		return "", "", nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", "", nil, err
	}
	return token, nonce, key, nil
}

// randomHex returns byteCount cryptographically random bytes encoded as lowercase hex.
func randomHex(byteCount int) (string, error) {
	buf := make([]byte, byteCount)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// Token returns the launch bearer token embedded in Studio's startup URL fragment.
func (s *Server) Token() string { return s.token }

// StyleNonce returns the per-launch CSP nonce injected into index.html.
func (s *Server) StyleNonce() string { return s.styleNonce }

// Handler returns the complete security-wrapped http.Handler for serving or httptest usage.
func (s *Server) Handler() http.Handler {
	return s.securityMiddleware(s.mux)
}

// Start binds a loopback TCP listener, serves Studio in a goroutine, and returns address and launch URL.
func (s *Server) Start(ctx context.Context) (string, string, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", s.port)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return "", "", fmt.Errorf("listen on %s: %w", addr, err)
	}
	actualPort := listener.Addr().(*net.TCPAddr).Port
	s.mu.Lock()
	s.port = actualPort
	s.cookieName = "harnest-studio-" + strconv.Itoa(actualPort)
	s.httpServer = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: studioReadTimeout,
	}
	srv := s.httpServer
	s.mu.Unlock()
	go func() {
		// Stop child processes and HTTP listener promptly when the caller cancels ctx.
		<-ctx.Done()
		_ = s.Close()
	}()
	go func() {
		_ = srv.Serve(listener)
	}()
	actualAddr := listener.Addr().String()
	launchURL := fmt.Sprintf("http://%s/#token=%s", actualAddr, s.token)
	return actualAddr, launchURL, nil
}

// Run starts Studio, announces its launch URL, and blocks until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	_, launchURL, err := s.Start(ctx)
	if err != nil {
		return err
	}
	out := s.cfg.Stdout
	// Fall back to os.Stdout when no output stream was injected.
	if out == nil {
		out = os.Stdout
	}
	fmt.Fprintf(out, "Harnest Studio listening on %s\n", launchURL)
	<-ctx.Done()
	return s.Close()
}

// Close shuts down supervised preview processes, running jobs, and the HTTP server gracefully.
func (s *Server) Close() error {
	s.previews.stopAll()
	s.jobs.stopAll()
	s.mu.Lock()
	srv := s.httpServer
	s.mu.Unlock()
	// Skip HTTP shutdown when tests used Handler() directly without binding a listener.
	if srv == nil {
		return nil
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// registerRoutes binds every Studio static, workspace, authoring, job, preview, MCP, and AI endpoint.
func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /", s.handleIndex)
	s.mux.HandleFunc("GET /assets/{filename}", s.handleStaticAsset)
	s.mux.HandleFunc("GET /api/ui", s.handleUICatalog)
	s.mux.HandleFunc("GET /ui-assets/{identity}/{revision}/{relative...}", s.handleUIAsset)
	s.mux.HandleFunc("GET /api/packs", s.handlePacksList)
	s.mux.HandleFunc("POST /api/packs/preview", s.handlePacksPreview)
	s.mux.HandleFunc("POST /api/packs/apply", s.handlePacksApply)

	s.mux.HandleFunc("GET /api/workspace", s.handleWorkspace)
	s.mux.HandleFunc("GET /api/folders", s.handleFolders)
	s.mux.HandleFunc("POST /api/project/open", s.handleProjectOpen)
	s.mux.HandleFunc("GET /api/file", s.handleFileGet)
	s.mux.HandleFunc("PUT /api/files", s.handleFilesPut)
	s.mux.HandleFunc("POST /api/diagnostics", s.handleDiagnostics)

	s.mux.HandleFunc("GET /api/project", s.handleProject)
	s.mux.HandleFunc("GET /api/evaluation-metrics", s.handleEvaluationMetrics)
	s.mux.HandleFunc("GET /api/extensions", s.handleExtensions)
	s.mux.HandleFunc("GET /api/transports", s.handleTransportsGet)
	s.mux.HandleFunc("POST /api/transports/preview", s.handleTransportsPreview)

	s.mux.HandleFunc("POST /api/component", s.handleComponentCreate)
	s.mux.HandleFunc("POST /api/capabilities/delete-preview", s.handleCapabilityDeletePreview)
	s.mux.HandleFunc("POST /api/capabilities/delete", s.handleCapabilityDelete)
	s.mux.HandleFunc("GET /api/capabilities/deleted", s.handleCapabilitiesDeleted)
	s.mux.HandleFunc("POST /api/capabilities/restore", s.handleCapabilityRestore)
	s.mux.HandleFunc("POST /api/ownership/preview", s.handleOwnershipPreview)
	s.mux.HandleFunc("PUT /api/ownership", s.handleOwnershipUpdate)
	s.mux.HandleFunc("PUT /api/graph", s.handleGraphUpdate)
	s.mux.HandleFunc("POST /api/graph/convert", s.handleGraphConvert)

	s.mux.HandleFunc("GET /api/jobs", s.handleJobsList)
	s.mux.HandleFunc("POST /api/command", s.handleCommand)
	s.mux.HandleFunc("POST /api/jobs/{id}/stop", s.handleJobStop)

	s.mux.HandleFunc("POST /api/preview/start", s.handlePreviewStart)
	s.mux.HandleFunc("GET /api/preview", s.handlePreviewGet)
	s.mux.HandleFunc("POST /api/preview/message", s.handlePreviewMessage)

	s.mux.HandleFunc("GET /api/mcp/status", s.handleMCPStatus)
	s.mux.HandleFunc("POST /api/mcp/connect", s.handleMCPConnect)
	s.mux.HandleFunc("GET /api/mcp/callback", s.handleMCPCallback)
	s.mux.HandleFunc("POST /api/mcp/disconnect", s.handleMCPDisconnect)
	s.mux.HandleFunc("GET /api/mcp/discover", s.handleMCPDiscover)
	s.mux.HandleFunc("POST /api/mcp/plan", s.handleMCPPlan)
	s.mux.HandleFunc("POST /api/mcp/apply", s.handleMCPApply)

	s.mux.HandleFunc("POST /api/propose", s.handlePropose)
	s.mux.HandleFunc("POST /api/agui", s.handleAGUI)
}

// securityMiddleware enforces loopback Host, Origin/Sec-Fetch-Site, CSP headers, and API authentication.
func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.applySecurityHeaders(w)
		if err := validateLoopbackOrigin(r); err != nil {
			writeDetailError(w, http.StatusForbidden, err.Error())
			return
		}
		// Require bearer token or HMAC session cookie on all API and UI-pack asset endpoints.
		if requiresAuth(r.URL.Path) {
			if !s.isAuthenticated(r) {
				writeDetailError(w, http.StatusUnauthorized, "Authentication required. Open the Studio launch URL from your terminal.")
				return
			}
			// Issue the HttpOnly cookie on bearer-authenticated workspace bootstrap so host.js can clear its token.
			if r.URL.Path == "/api/workspace" && r.Method == http.MethodGet && s.hasValidBearer(r) {
				s.setSessionCookie(w)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// applySecurityHeaders attaches strict CSP, nosniff, and no-referrer headers on every Studio response.
func (s *Server) applySecurityHeaders(w http.ResponseWriter) {
	csp := fmt.Sprintf(
		"default-src 'self'; script-src 'self'; style-src 'self' 'nonce-%s'; img-src 'self' data:; connect-src 'self'; frame-src 'self'; object-src 'none'; base-uri 'self'",
		s.styleNonce,
	)
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// requiresAuth reports whether path belongs to an authenticated Studio API or UI-pack namespace.
func requiresAuth(urlPath string) bool {
	return strings.HasPrefix(urlPath, "/api/") || strings.HasPrefix(urlPath, "/ui-assets/")
}

// validateLoopbackOrigin rejects non-loopback Host headers, mismatched Origins, and cross-site Fetch metadata.
func validateLoopbackOrigin(r *http.Request) error {
	hostOnly := extractHostOnly(r.Host)
	// Reject DNS-rebinding attempts where Host is not a loopback address or localhost.
	if !isLoopbackHost(hostOnly) {
		return errors.New("Studio accepts loopback requests only")
	}
	// Reject browser requests originating from a different scheme/host/port.
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		want := requestScheme(r) + "://" + r.Host
		if origin != want {
			return errors.New("Cross-origin Studio requests are forbidden")
		}
	}
	// Permit only same-origin, direct navigation ("none"), or missing Sec-Fetch-Site headers.
	site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if site != "" && site != "same-origin" && site != "none" {
		return errors.New("Cross-site Studio requests are forbidden")
	}
	return nil
}

// isAuthenticated accepts either the launch bearer token or a valid HMAC-signed session cookie.
func (s *Server) isAuthenticated(r *http.Request) bool {
	return s.hasValidBearer(r) || s.hasValidSessionCookie(r)
}

// hasValidBearer checks Authorization: Bearer <token> in constant time.
func (s *Server) hasValidBearer(r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(auth, "Bearer ") {
		return false
	}
	candidate := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.token)) == 1
}

// sessionCookieValue computes the deterministic HMAC-SHA256 value bound to this launch token.
func (s *Server) sessionCookieValue() string {
	mac := hmac.New(sha256.New, s.cookieKey)
	_, _ = mac.Write([]byte(s.token))
	return hex.EncodeToString(mac.Sum(nil))
}

// hasValidSessionCookie verifies the HttpOnly session cookie in constant time.
func (s *Server) hasValidSessionCookie(r *http.Request) bool {
	s.mu.Lock()
	name := s.cookieName
	s.mu.Unlock()
	cookie, err := r.Cookie(name)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(s.sessionCookieValue())) == 1
}

// setSessionCookie sets the HttpOnly SameSite=Strict cookie scoped to the Studio loopback origin.
func (s *Server) setSessionCookie(w http.ResponseWriter) {
	s.mu.Lock()
	name := s.cookieName
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    s.sessionCookieValue(),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

// requestScheme detects http vs https for exact Origin comparison.
func requestScheme(r *http.Request) string {
	if r.TLS != nil || strings.EqualFold(r.URL.Scheme, "https") {
		return "https"
	}
	return "http"
}

// extractHostOnly strips optional ports and IPv6 brackets from a host[:port] string.
func extractHostOnly(addr string) string {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(trimmed, "[]")
}

// isLoopbackHost reports whether host is localhost or a loopback IP address.
func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// writeJSON serializes payload as UTF-8 JSON with no-store caching headers.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Return a structured 500 JSON payload if encoding fails unexpectedly.
	if err := enc.Encode(payload); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"detail":"Internal serialization error"}`)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// writeDetailError writes a {"detail": ...} JSON error matching host.js expectations.
func writeDetailError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

// decodeJSONBody reads a bounded JSON request body into dst.
func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("request body is required")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxStudioBodyBytes+1))
	if err != nil {
		return errors.New("unable to read request body")
	}
	// Reject oversized payloads before JSON decoding to bound memory usage.
	if len(raw) > maxStudioBodyBytes {
		return errors.New("request body exceeds 2 MiB limit")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON payload: %w", err)
	}
	return nil
}
