// Connects Studio to Fused: sign-in, its callback, and the discovery of servers and services.
package studio

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/goruntime/connectors"
)

const (
	fusedCallbackPath = "/fused/oauth/callback"
	fusedPageSize     = 50
	maxFusedOffset    = 10000
)

// fusedClient is the part of the Fused client that Studio uses. Tests replace it.
type fusedClient interface {
	EngineURL() string
	Connected(session string) bool
	Authorize(ctx context.Context, callback, session string) (string, error)
	Complete(ctx context.Context, code, state, callback, session string) error
	Disconnect(session string)
	Servers(ctx context.Context, session string, limit, offset int) ([]connectors.Server, int, error)
	Services(ctx context.Context, session string) ([]connectors.Service, error)
	Operations(ctx context.Context, session, serviceID, version string) ([]connectors.Operation, error)
	Endpoint(page []connectors.Server, name, version string) (string, error)
	Deploy(ctx context.Context, session string, config map[string]any, ownerTeam string) (string, error)
	IssueToken(ctx context.Context, session, server, label string) (string, error)
}

// fusedConnection is the one sign-in of this Studio. Studio has one user, so it needs one session.
type fusedConnection struct {
	mu      sync.Mutex
	client  fusedClient
	session string
	connect func(engineURL string) fusedClient
}

// newFusedConnection uses the Engine from the environment until the user enters another one.
func newFusedConnection() (*fusedConnection, error) {
	session, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	connect := func(engineURL string) fusedClient { return connectors.NewClient(engineURL, nil) }
	return &fusedConnection{client: connect(""), session: session, connect: connect}, nil
}

// current returns the client and its session.
func (f *fusedConnection) current() (fusedClient, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.client, f.session
}

// connected reports whether Studio is signed in.
func (f *fusedConnection) connected() bool {
	client, session := f.current()
	return client.Connected(session)
}

// use selects an Engine and forgets the previous one.
func (f *fusedConnection) use(engineURL string) (fusedClient, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.client.EngineURL() != engineURL {
		f.client = f.connect(engineURL)
	}
	return f.client, f.session
}

// fusedFailure hides the original error, because it can repeat credentials from the request.
func fusedFailure(action string) error {
	return upstream("Fused could not %s. Check the Engine address, your access to the workspace, and the connection.", action)
}

// fusedStatus returns the Engine address and whether Studio is signed in.
func (s *Server) fusedStatus(*http.Request) (any, error) {
	client, session := s.fused.current()
	return map[string]any{"engine_url": client.EngineURL(), "connected": client.Connected(session)}, nil
}

type fusedEngine struct {
	EngineURL string `json:"engine_url"`
}

// connectFused starts a sign-in and returns the page that the browser opens.
func (s *Server) connectFused(r *http.Request, body fusedEngine) (any, error) {
	engine := strings.TrimRight(strings.TrimSpace(body.EngineURL), "/")
	parsed, err := url.Parse(engine)
	if err != nil || checkEndpoint(engine) != nil || parsed.Path != "" {
		return nil, invalid("Enter the address of your Fused Engine without a path.")
	}
	if parsed.Scheme != "https" && !isLoopbackHost(parsed.Hostname()) {
		return nil, invalid("Use https for a Fused Engine on another computer.")
	}
	client, session := s.fused.use(engine)
	page, err := client.Authorize(r.Context(), fusedCallback(r), session)
	if err != nil {
		return nil, fusedFailure("start the sign-in")
	}
	return map[string]any{"url": page}, nil
}

// fusedCallback is the address the Engine sends the browser back to.
func fusedCallback(r *http.Request) string {
	return requestScheme(r) + "://" + r.Host + fusedCallbackPath
}

// finishFusedSignIn accepts only the one-time state of a sign-in that this Studio started.
func (s *Server) finishFusedSignIn(w http.ResponseWriter, r *http.Request) {
	client, session := s.fused.current()
	code, state := r.URL.Query().Get("code"), r.URL.Query().Get("state")
	status, page := http.StatusOK, "<h1>Connected to Fused</h1><p>Close this tab and go back to Studio.</p>"
	if code == "" || state == "" || client.Complete(r.Context(), code, state, fusedCallback(r), session) != nil {
		status, page = http.StatusBadRequest, "<h1>The sign-in did not finish</h1><p>Go back to Studio and connect to Fused again.</p>"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte("<!doctype html><title>Harnest Studio</title>" + page))
}

// disconnectFused forgets the sign-in. Tokens of saved connections keep working.
func (s *Server) disconnectFused(*http.Request) (any, error) {
	client, session := s.fused.current()
	client.Disconnect(session)
	return map[string]any{"connected": false}, nil
}

// discoveryQuery is the complete list of things that can be read from Fused.
type discoveryQuery struct {
	Action    string `json:"action"`
	ServiceID string `json:"service_id"`
	Version   string `json:"version"`
	Offset    int    `json:"offset"`
}

// discoverFused answers the lists in the browser.
func (s *Server) discoverFused(r *http.Request) (any, error) {
	values := r.URL.Query()
	offset, _ := strconv.Atoi(values.Get("offset"))
	return s.fused.discover(r.Context(), discoveryQuery{
		Action: values.Get("action"), ServiceID: values.Get("service_id"), Version: values.Get("version"), Offset: offset,
	})
}

// discover reads servers, services or operations. Build with AI uses it as well, if the user allows it.
func (f *fusedConnection) discover(ctx context.Context, query discoveryQuery) (any, error) {
	client, session := f.current()
	if !client.Connected(session) {
		return nil, conflict("Connect to Fused first.")
	}
	var items any
	var err error
	total := 0
	switch query.Action {
	case "servers":
		items, total, err = client.Servers(ctx, session, fusedPageSize, min(max(query.Offset, 0), maxFusedOffset))
	case "services":
		items, err = client.Services(ctx, session)
	case "operations":
		items, err = client.Operations(ctx, session, query.ServiceID, query.Version)
	default:
		return nil, invalid("Choose servers, services or operations.")
	}
	if err != nil {
		return nil, fusedFailure("list its " + query.Action)
	}
	return map[string]any{"items": items, "total": total}, nil
}
