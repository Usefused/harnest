// Package connectors serves the Playground's Fused connector routes for native
// Harnest by Fused projects. It is a wire-compatible Go port of the v0.5.1
// Python implementation: a developer authenticates into their Fused workspace
// with OAuth (dynamic client registration + authorization code + PKCE), then
// lists Engine-hosted MCP servers and workspace services, deploys new MCP
// servers, mints one-time execution tokens, and adds a pinned server to the
// served agent through the Builder's revision-checked project writer.
//
// OAuth access tokens live only in process memory, keyed by an HttpOnly session
// cookie, and are never exposed to the browser or written to disk.
package connectors

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
)

const (
	// sessionCookie names the opaque browser-session cookie; it carries no credential.
	sessionCookie = "_harnest_fused_session"
	// oauthCallbackPath is the Engine redirect target registered for each temporary client.
	oauthCallbackPath = "/_harnest/connectors/oauth/callback"
	// mcpViewURL is where the Studio returns after OAuth, matching where connect originates.
	mcpViewURL = "/?view=studio&studioView=connections"
	// serverListLimit bounds the one listing used to resolve both list and version pickers.
	serverListLimit = 200
	// tokenTTLSeconds bounds Studio-minted execution tokens so a label becomes reusable after expiry.
	tokenTTLSeconds = 7 * 24 * 3600
	// flowTTL is how long a pending OAuth login stays redeemable.
	flowTTL = 600 * time.Second
	// maxPendingFlows caps concurrent pending logins so the in-memory map stays bounded.
	maxPendingFlows = 32
	// registerTimeout matches the v0.5.1 urlopen timeout for dynamic client registration.
	registerTimeout = 30 * time.Second
	// maxBodyBytes bounds JSON request bodies accepted from the browser.
	maxBodyBytes = 1 << 20
	// editingUnavailable is the v0.5.1 Builder detail when source persistence is unavailable.
	editingUnavailable = "Editing requires harnest serve --reload from the agent workspace"
)

// defaultScopes are the delegated grants the Studio needs to list, deploy, and
// mint tokens; the Engine intersects every grant with these.
var defaultScopes = []string{
	"app.read", "app.create", "app.manage", "app.tokens.manage",
	"service.read", "service.consume",
	"workspace.read",
	"bucket.use",
	"catalogue.read",
}

// Route pairs a Go 1.22 ServeMux pattern with its handler for the coordinator to mount.
type Route struct {
	Pattern string
	Handler http.Handler
}

// ProjectWriter adds an MCP connection to the served agent through the Builder's revision-checked store.
type ProjectWriter interface {
	AddMCP(ctx context.Context, name string, spec agentir.MCPServerSpec) (map[string]any, error)
}

// Config wires the connector routes to the served project and its environment.
type Config struct {
	ProjectDir string
	Editable   bool          // v0.5.1: adding connectors requires an editable workspace (serve --reload)
	Writer     ProjectWriter // nil = adding unavailable (return the v0.5.1 shape for that case)
	HTTPClient *http.Client
	Getenv     func(string) string // defaults to os.Getenv; lets tests inject config
	Now        func() time.Time
	Logger     *slog.Logger
}

// service holds the per-process OAuth state and upstream configuration.
type service struct {
	cfg       Config
	engineURL string
	scopes    []string
	client    *http.Client

	// mu guards flows, sessions, and every mutable session field.
	mu       sync.Mutex
	flows    map[string]oauthFlow
	sessions map[string]*oauthSession
	// refreshMu serializes token refreshes so one expired grant rotates once.
	refreshMu sync.Mutex
}

// Routes builds every v0.5.1 connector route bound to one shared in-memory service.
func Routes(cfg Config) []Route {
	svc := newService(cfg)
	return []Route{
		{Pattern: "GET /_harnest/connectors", Handler: http.HandlerFunc(svc.handleStatus)},
		{Pattern: "POST /_harnest/connectors/oauth/start", Handler: http.HandlerFunc(svc.handleOAuthStart)},
		{Pattern: "GET " + oauthCallbackPath, Handler: http.HandlerFunc(svc.handleOAuthCallback)},
		{Pattern: "POST /_harnest/connectors/oauth/disconnect", Handler: http.HandlerFunc(svc.handleOAuthDisconnect)},
		{Pattern: "GET /_harnest/connectors/servers", Handler: http.HandlerFunc(svc.handleServers)},
		{Pattern: "GET /_harnest/connectors/servers/{name}/versions", Handler: http.HandlerFunc(svc.handleVersions)},
		{Pattern: "POST /_harnest/connectors/add", Handler: http.HandlerFunc(svc.handleAdd)},
		{Pattern: "GET /_harnest/connectors/services", Handler: http.HandlerFunc(svc.handleServices)},
		{Pattern: "GET /_harnest/connectors/services/{service_id}/operations", Handler: http.HandlerFunc(svc.handleOperations)},
		{Pattern: "POST /_harnest/connectors/create", Handler: http.HandlerFunc(svc.handleCreate)},
		{Pattern: "POST /_harnest/connectors/token", Handler: http.HandlerFunc(svc.handleToken)},
	}
}

// newService fills Config defaults and reads the Engine URL and scopes once, like v0.5.1.
func newService(cfg Config) *service {
	cfg = withDefaults(cfg)
	svc := &service{
		cfg:       cfg,
		engineURL: strings.TrimRight(envValue(cfg.Getenv, "HARNEST_FUSED_ENGINE_URL"), "/"),
		scopes:    defaultScopes,
		client:    cfg.HTTPClient,
		flows:     map[string]oauthFlow{},
		sessions:  map[string]*oauthSession{},
	}
	// Explicit environment scopes override the built-in development defaults;
	// like v0.5.1 the list is split on commas without trimming each entry.
	if scopes := envValue(cfg.Getenv, "HARNEST_FUSED_OAUTH_SCOPES"); scopes != "" {
		svc.scopes = strings.Split(scopes, ",")
	}
	return svc
}

// withDefaults substitutes process defaults for every optional Config hook.
func withDefaults(cfg Config) Config {
	// Tests inject Getenv; production reads the real process environment.
	if cfg.Getenv == nil {
		cfg.Getenv = os.Getenv
	}
	// A nil clock means wall-clock time.
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	// Upstream calls rely on request contexts for cancellation, as v0.5.1 had no global timeout.
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	// A nil logger discards diagnostics rather than panicking.
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return cfg
}

// envValue reads a non-empty environment value, treating blank input as absent.
func envValue(getenv func(string) string, name string) string {
	return strings.TrimSpace(getenv(name))
}

// available reports whether connecting is possible; only the Engine URL is required.
func (s *service) available() bool {
	return s.engineURL != ""
}
