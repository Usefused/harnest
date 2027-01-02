// Implements the loopback-only Harnest Studio HTTP server, security middleware, and lifecycle.
package studio

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	AgentPack bool
	// StartAgent writes a new agent made from that original into a folder that does not exist yet.
	StartAgent func(directory, name string) error
	// Setup is the company's own version of Studio, or nil for the standard one.
	Setup     *Setup
	LLMClient *llm.HTTPClient
	Token     string
	Stdout    io.Writer
	Stderr    io.Writer
	// Guides holds the Harnest documentation that Build with AI can open.
	Guides fs.FS
	// Samples returns a project's language and starter files in it.
	Samples func(project string) (string, map[string]string)
}

// Server owns Studio's authenticated HTTP surface, company screens, supervised jobs, previews, and AI builder.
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

	packs       []*loadedPack
	uiPacks     []*uiPack
	defaultPack *uiPack
	builder     builderConfig
	fused       *fusedConnection
	packReviews reviewStore[packReview]
	mcpReviews  reviewStore[*mcpReview]
	jobs        *jobManager
	previews    previewManager
	// changes keeps two edits of project files from overlapping.
	changes     sync.Mutex
	mu          sync.Mutex
	extraOpened []string
	httpServer  *http.Server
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
	if err := s.loadUI(); err != nil {
		return nil, err
	}
	if s.builder, err = newBuilderConfig(s.packs); err != nil {
		return nil, err
	}
	if s.fused, err = newFusedConnection(); err != nil {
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
		cfg:        cfg,
		workspace:  ws,
		port:       port,
		token:      token,
		styleNonce: nonce,
		cookieKey:  key,
		cookieName: "harnest-studio-" + strconv.Itoa(port),
		static:     static,
		mux:        http.NewServeMux(),
	}
	s.jobs = newJobManager(s)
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

// Close stops every command, the preview included, and then the HTTP server.
func (s *Server) Close() error {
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
