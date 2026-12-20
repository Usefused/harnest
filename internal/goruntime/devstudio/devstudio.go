// Package devstudio ports the v0.5.1 Harnest by Fused Playground Builder,
// Studio architecture projection, and local developer MCP inspection endpoints
// to the native Go runtime with exact wire parity.
package devstudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/mcp"
)

const (
	// maxSourceBytes caps authored document reads, writes, and Studio source previews at 1 MiB.
	maxSourceBytes = 1024 * 1024
	// maxRequestBodyBytes bounds JSON control payloads slightly above maxSourceBytes so 1 MiB documents decode cleanly before 413 checks.
	maxRequestBodyBytes = 2 * 1024 * 1024
	// errEditingDisabled matches the exact v0.5.1 HTTP 403 detail when reload authoring is inactive.
	errEditingDisabled = "Editing requires harnest serve --reload from the agent workspace"
	// errLocalOnlyMCP matches the exact v0.5.1 HTTP 403 detail when a non-loopback caller hits local developer routes.
	errLocalOnlyMCP = "MCP inspection is local development only; use harnest mcp from the agent folder"
)

// Compile-time check confirming *mcp.Client satisfies MCPSession without any adapter wrapper.
var _ MCPSession = (*mcp.Client)(nil)

// Route pairs a Go 1.22 ServeMux pattern (e.g. "PUT /_harnest/authoring/document") with its handler.
type Route struct {
	Pattern string
	Handler http.Handler
}

// MCPSession abstracts an active MCP connection so tests can fake it and callers can wrap internal/goruntime/mcp.Connect.
type MCPSession interface {
	Tools() []contract.ToolSchema
	ListResources(ctx context.Context) ([]mcp.Resource, error)
	ReadResource(ctx context.Context, uri string) ([]mcp.ResourceContent, error)
	ListPrompts(ctx context.Context) ([]mcp.Prompt, error)
	GetPrompt(ctx context.Context, name string, args map[string]any) (mcp.PromptResult, error)
	Close() error
}

// Config configures a Playground Builder, Studio, and developer MCP Store for one runtime generation.
type Config struct {
	ProjectDir    string
	Editable      bool              // true under `harnest serve --reload` (v0.5.1 configured_workspace semantics)
	EvalWorkspace string            // optional eval-suite-only writable root (v0.5.1 configured_eval_workspace)
	Document      *agentir.Document // compiled IR of the current generation
	Python        string            // optional host Python executable for agent.py projects ("" = unavailable)
	MCPConnect    func(ctx context.Context, name string, spec agentir.MCPServerSpec) (MCPSession, error)
	Logger        *slog.Logger
}

// StatusError pairs an HTTP status code with a client-safe v0.5.1 error detail string.
type StatusError struct {
	Status int
	Detail string
}

// Error returns the client-safe message carried by StatusError.
func (e *StatusError) Error() string {
	return e.Detail
}

// StatusCode exposes the HTTP status code for callers bridging StatusError across package boundaries.
func (e *StatusError) StatusCode() int {
	return e.Status
}

// newStatusError constructs a StatusError with the supplied HTTP status code and detail text.
func newStatusError(status int, detail string) *StatusError {
	return &StatusError{Status: status, Detail: detail}
}

// Store owns revision-checked authoring edits, Studio projection snapshots, and developer MCP queries.
type Store struct {
	cfg        Config
	mcpConnect func(ctx context.Context, name string, spec agentir.MCPServerSpec) (MCPSession, error)
	logger     *slog.Logger

	mu           sync.Mutex
	trackedPaths map[string]bool

	studioOnce sync.Once
	snapshot   *studioSnapshot
	studioErr  error
}

// NewStore constructs a Store bound to cfg, filling safe defaults for nil hooks.
func NewStore(cfg Config) *Store {
	connectFn := cfg.MCPConnect
	// Default to the native Go MCP client when callers do not supply a custom connector.
	if connectFn == nil {
		connectFn = defaultMCPConnect
	}
	logger := cfg.Logger
	// Discard structured audit logs rather than panicking when no logger is configured.
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Store{
		cfg:          cfg,
		mcpConnect:   connectFn,
		logger:       logger,
		trackedPaths: make(map[string]bool),
	}
}

// defaultMCPConnect dials an MCP server through internal/goruntime/mcp.Connect using the default HTTP client.
func defaultMCPConnect(ctx context.Context, name string, spec agentir.MCPServerSpec) (MCPSession, error) {
	return mcp.Connect(ctx, name, spec, nil)
}

// Routes constructs a new Store from cfg and returns its HTTP route table.
func Routes(cfg Config) []Route {
	return NewStore(cfg).Routes()
}

// Routes returns the full Go 1.22 ServeMux route table for Builder, Studio, and developer MCP APIs.
func (s *Store) Routes() []Route {
	return []Route{
		{Pattern: "GET /_harnest/authoring", Handler: http.HandlerFunc(s.handleAuthoringCatalog)},
		{Pattern: "GET /_harnest/authoring/document", Handler: http.HandlerFunc(s.handleAuthoringDocumentGet)},
		{Pattern: "PUT /_harnest/authoring/document", Handler: http.HandlerFunc(s.handleAuthoringDocumentPut)},
		{Pattern: "GET /_harnest/authoring/form", Handler: http.HandlerFunc(s.handleAuthoringFormGet)},
		{Pattern: "PUT /_harnest/authoring/form", Handler: http.HandlerFunc(s.handleAuthoringFormPut)},
		{Pattern: "POST /_harnest/authoring/mcp", Handler: http.HandlerFunc(s.handleAuthoringMCPPost)},
		{Pattern: "DELETE /_harnest/authoring/mcp", Handler: http.HandlerFunc(s.handleAuthoringMCPDelete)},
		{Pattern: "GET /_harnest/studio", Handler: http.HandlerFunc(s.handleStudioProjection)},
		{Pattern: "GET /_harnest/studio/source", Handler: http.HandlerFunc(s.handleStudioSource)},
		{Pattern: "POST /_harnest/studio/mcp/query", Handler: http.HandlerFunc(s.handleStudioMCPQuery)},
		{Pattern: "GET /_harnest/mcp", Handler: http.HandlerFunc(s.handleMCPList)},
		{Pattern: "POST /_harnest/mcp/{name}", Handler: http.HandlerFunc(s.handleMCPExecute)},
	}
}

// auditAuthoring records privacy-safe commit or failure events without logging authored file contents.
func (s *Store) auditAuthoring(operation string, err error) {
	// Log failed mutations at warning severity so local operators can correlate rejected writes.
	if err != nil {
		s.logger.Warn("authoring.failed", "operation", operation, "trigger", "user", "outcome", "failed")
		return
	}
	s.logger.Info("authoring.committed", "operation", operation, "trigger", "user", "outcome", "committed")
}

// setNoStoreHeaders disables browser caching and MIME sniffing on all development JSON endpoints.
func setNoStoreHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
}

// writeJSON serializes payload as UTF-8 JSON with unescaped HTML characters and no-store headers.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	setNoStoreHeaders(w)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Fall back to an internal error response only if payload marshaling fails unexpectedly.
	if err := enc.Encode(payload); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"detail":"Internal serialization error"}`)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// writeDetailError writes a FastAPI-compatible {"detail": ...} JSON error response.
func writeDetailError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

// writeErr translates a StatusError (or unexpected error) into a {"detail": ...} HTTP response.
func writeErr(w http.ResponseWriter, err error, fallbackStatus int, fallbackDetail string) {
	var se *StatusError
	// Preserve explicit v0.5.1 HTTP status codes and sanitized detail messages when present.
	if errors.As(err, &se) {
		writeDetailError(w, se.Status, se.Detail)
		return
	}
	writeDetailError(w, fallbackStatus, fallbackDetail)
}

// decodeStrictJSON reads a bounded JSON request body and rejects unknown or trailing JSON fields.
func decodeStrictJSON(r *http.Request, dst any) error {
	// Reject missing request bodies cleanly as validation errors instead of panicking.
	if r.Body == nil {
		return newStatusError(http.StatusUnprocessableEntity, "Request body is required")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	// Surface transport read errors as 422 malformed input.
	if err != nil {
		return newStatusError(http.StatusUnprocessableEntity, "Unable to read request body")
	}
	// Enforce an upper bound on control payloads so oversized requests cannot exhaust memory.
	if len(raw) > maxRequestBodyBytes {
		return newStatusError(http.StatusRequestEntityTooLarge, "Source exceeds 1 MiB")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	// Reject unknown fields, wrong scalar types, or invalid JSON syntax with 422.
	if err := dec.Decode(dst); err != nil {
		return newStatusError(http.StatusUnprocessableEntity, fmt.Sprintf("Invalid request payload: %v", err))
	}
	var trailing any
	// Reject concatenated JSON values after the root object.
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return newStatusError(http.StatusUnprocessableEntity, "Multiple JSON values are not allowed")
	}
	return nil
}

// requireLocal enforces v0.5.1 _require_local checks against remote IPs, DNS rebinding, and cross-origin requests.
func requireLocal(w http.ResponseWriter, r *http.Request) bool {
	err := checkLocalRequest(r)
	// Allow the handler to proceed when client, Host, Origin, and Sec-Fetch-Site are all local.
	if err == nil {
		return true
	}
	writeErr(w, err, http.StatusForbidden, errLocalOnlyMCP)
	return false
}

// isLocalAccess reports whether r satisfies local loopback, Host, Origin, and Sec-Fetch-Site checks.
func isLocalAccess(r *http.Request) bool {
	return checkLocalRequest(r) == nil
}

// checkLocalRequest validates client loopback address, Host header loopback, Origin match, and Sec-Fetch-Site.
func checkLocalRequest(r *http.Request) error {
	clientHost := extractHostOnly(r.RemoteAddr)
	reqNetloc := requestNetloc(r)
	reqHost := extractHostOnly(reqNetloc)
	// Reject non-loopback TCP peers and non-loopback Host headers to prevent remote access and DNS rebinding.
	if !isLoopbackHost(clientHost) || !isLoopbackHost(reqHost) {
		return newStatusError(http.StatusForbidden, errLocalOnlyMCP)
	}
	// Reject browser requests carrying an Origin header that does not match this server's exact scheme and netloc.
	if origin := r.Header.Get("Origin"); origin != "" && origin != expectedOrigin(r, reqNetloc) {
		return newStatusError(http.StatusForbidden, "Cross-origin MCP inspection is forbidden")
	}
	// Reject modern browser requests flagged as cross-site by Fetch Metadata headers.
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		return newStatusError(http.StatusForbidden, "Cross-site MCP inspection is forbidden")
	}
	return nil
}

// requestNetloc returns the effective Host authority from r.Host or r.URL.Host.
func requestNetloc(r *http.Request) string {
	// Prefer the parsed HTTP Host header field populated by net/http.
	if strings.TrimSpace(r.Host) != "" {
		return strings.TrimSpace(r.Host)
	}
	return strings.TrimSpace(r.URL.Host)
}

// expectedOrigin computes the expected Origin header value ("scheme://host[:port]") for r.
func expectedOrigin(r *http.Request, netloc string) string {
	scheme := "http"
	// Use https when serving over TLS or when an httptest URL explicitly specifies https.
	if r.TLS != nil || strings.EqualFold(r.URL.Scheme, "https") {
		scheme = "https"
	}
	return scheme + "://" + netloc
}

// extractHostOnly strips an optional port and IPv6 brackets from a host or host:port authority string.
func extractHostOnly(addr string) string {
	trimmed := strings.TrimSpace(addr)
	// Return empty immediately when no address was supplied.
	if trimmed == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(trimmed)
	// Use the split host whenever a port separator was present.
	if err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(trimmed, "[]")
}

// isLoopbackHost reports whether host is "localhost", "127.0.0.1", "::1", or another loopback IP.
func isLoopbackHost(host string) bool {
	// Empty hosts can never be trusted as local endpoints.
	if host == "" {
		return false
	}
	// Accept the standard localhost hostname case-insensitively.
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
