// Package goruntime verifies end-to-end MCP OAuth 2.1 lazy startup, HTTP routes, per-user isolation, refresh, and disconnect.
package goruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/mcp"
	"harnest.dev/harnest/internal/goruntime/store"
)

// e2eOAuthMCPServer mocks a full RFC 9728 + RFC 8414 + RFC 7591 + PKCE S256 + MCP server for HTTP runtime E2E tests.
type e2eOAuthMCPServer struct {
	server        *httptest.Server
	mu            sync.Mutex
	seq           atomic.Int32
	codes         map[string]e2eCodeGrant
	accessOwners  map[string]string
	refreshOwners map[string]string
}

// e2eCodeGrant binds one issued authorization code to its PKCE challenge, redirect URI, resource, and user identity.
type e2eCodeGrant struct {
	userID    string
	challenge string
	redirect  string
	resource  string
	scope     string
}

// newE2EOAuthMCPServer starts a mock OAuth 2.1 + Streamable HTTP MCP server returning 401 before login.
func newE2EOAuthMCPServer(t *testing.T) *e2eOAuthMCPServer {
	t.Helper()
	m := &e2eOAuthMCPServer{
		codes:         make(map[string]e2eCodeGrant),
		accessOwners:  make(map[string]string),
		refreshOwners: make(map[string]string),
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

// handle routes well-known discovery, DCR, token exchange/refresh, and OAuth-protected MCP RPC requests.
func (m *e2eOAuthMCPServer) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource":
		writeE2EJSON(w, http.StatusOK, map[string]any{
			"resource":              m.server.URL + "/mcp",
			"authorization_servers": []string{m.server.URL},
			"scopes_supported":      []string{"repo"},
		})
	case "/.well-known/oauth-authorization-server":
		writeE2EJSON(w, http.StatusOK, map[string]any{
			"issuer":                           m.server.URL,
			"authorization_endpoint":           m.server.URL + "/authorize",
			"token_endpoint":                   m.server.URL + "/token",
			"registration_endpoint":            m.server.URL + "/register",
			"code_challenge_methods_supported": []string{"S256"},
		})
	case "/register":
		writeE2EJSON(w, http.StatusCreated, map[string]any{
			"client_id":                  "e2e-dcr-client",
			"token_endpoint_auth_method": "none",
		})
	case "/token":
		m.handleToken(w, r)
	case "/mcp":
		m.handleMCP(w, r)
	default:
		http.NotFound(w, r)
	}
}

// approve simulates consent on authURL for userID and returns the callback code and state.
func (m *e2eOAuthMCPServer) approve(t *testing.T, authURL, userID string) (string, string) {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authorizationUrl: %v", err)
	}
	q := u.Query()
	code := fmt.Sprintf("e2e-code-%s-%d", userID, m.seq.Add(1))
	m.mu.Lock()
	m.codes[code] = e2eCodeGrant{
		userID:    userID,
		challenge: q.Get("code_challenge"),
		redirect:  q.Get("redirect_uri"),
		resource:  q.Get("resource"),
		scope:     q.Get("scope"),
	}
	m.mu.Unlock()
	return code, q.Get("state")
}

// handleToken verifies PKCE S256 on authorization_code exchange and rotates tokens on refresh_token.
func (m *e2eOAuthMCPServer) handleToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	switch r.FormValue("grant_type") {
	case "authorization_code":
		code := r.FormValue("code")
		m.mu.Lock()
		grant, ok := m.codes[code]
		delete(m.codes, code)
		m.mu.Unlock()
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		// Reject unknown codes or mismatched PKCE S256 verifiers.
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != grant.challenge {
			writeE2EJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			return
		}
		m.mintTokens(w, grant.userID, grant.scope)
	case "refresh_token":
		m.mu.Lock()
		uid, ok := m.refreshOwners[r.FormValue("refresh_token")]
		m.mu.Unlock()
		if !ok {
			writeE2EJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			return
		}
		m.mintTokens(w, uid, "repo")
	}
}

// mintTokens records and returns a fresh user-bound access and refresh token pair.
func (m *e2eOAuthMCPServer) mintTokens(w http.ResponseWriter, userID, scope string) {
	id := m.seq.Add(1)
	access := fmt.Sprintf("tok-access-%s-%d", userID, id)
	refresh := fmt.Sprintf("tok-refresh-%s-%d", userID, id)
	m.mu.Lock()
	m.accessOwners[access] = userID
	m.refreshOwners[refresh] = userID
	m.mu.Unlock()
	writeE2EJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    300,
		"refresh_token": refresh,
		"scope":         scope,
	})
}

// revokeAllAccessFor deletes active access tokens for userID to trigger 401 auto-refresh on next call.
func (m *e2eOAuthMCPServer) revokeAllAccessFor(userID string) {
	m.mu.Lock()
	for tok, owner := range m.accessOwners {
		if owner == userID {
			delete(m.accessOwners, tok)
		}
	}
	m.mu.Unlock()
}

// handleMCP rejects unauthenticated requests with 401 + RFC 9728 header and serves tools/list + tools/call per user.
func (m *e2eOAuthMCPServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	m.mu.Lock()
	owner, ok := m.accessOwners[tok]
	m.mu.Unlock()
	if !ok {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, m.server.URL))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var req struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	switch req.Method {
	case "initialize":
		writeE2EJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2024-11-05"}})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		writeE2EJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
			"tools": []map[string]any{{"name": "list_repos", "description": "List user repositories"}},
		}})
	case "tools/call":
		writeE2EJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": "repos-for-" + owner}},
		}})
	}
}

// writeE2EJSON writes a JSON response for mock E2E OAuth servers.
func writeE2EJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// repoCallingLLM invokes list_repos on step 1 and echoes the observed tool output on step 2.
type repoCallingLLM struct{}

// Stream issues list_repos when discovered, or mcp_connect_github during cold start, then echoes the tool result.
func (repoCallingLLM) Stream(_ context.Context, req llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		// Finish the turn with the observed tool output once the tool step returns.
		if req.Messages[i].Role == "tool" && len(req.Messages[i].Content) > 0 {
			return llm.StreamResult{Text: "tool_observed=" + req.Messages[i].Content[0].Text}, nil
		}
	}
	// Prefer the discovered list_repos tool once available, falling back to cold-start mcp_connect_github.
	for _, tool := range req.Tools {
		if tool.Name == "list_repos" {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "call-1", Name: "list_repos"}}}, nil
		}
	}
	for _, tool := range req.Tools {
		if tool.Name == "mcp_connect_github" {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "call-connect", Name: "mcp_connect_github"}}}, nil
		}
	}
	return llm.StreamResult{Text: "no_github_tools"}, nil
}

// TestMCPOAuthHTTPRuntimeEndToEnd verifies lazy boot, HTTP start/callback/status/disconnect, isolation, refresh, and OpenAPI routes.
func TestMCPOAuthHTTPRuntimeEndToEnd(t *testing.T) {
	upstream := newE2EOAuthMCPServer(t)
	defer upstream.server.Close()

	rt := buildE2EOAuthRuntime(t, upstream)
	defer func() { _ = rt.Close() }()

	appSrv := httptest.NewServer(rt.Handler)
	defer appSrv.Close()

	assertOAuthDiscoveryAndInitialStatus(t, appSrv)
	// Before ANY user connects, cold-start turns must expose mcp_connect_github returning oauth_authorization_required.
	assertAgentTurnResult(t, appSrv, "alice", "/mcp/github/oauth/start")
	completeHTTPOAuthLogin(t, appSrv, upstream, "alice", "/chat")
	assertAgentTurnResult(t, appSrv, "alice", "repos-for-alice")
	// Bob has not connected yet and must receive actionable authorization-required without using Alice's token.
	assertAgentTurnResult(t, appSrv, "bob", "/mcp/github/oauth/start")

	// Connect Bob and verify independent tokens work concurrently.
	completeHTTPOAuthLoginJSON(t, appSrv, upstream, "bob")
	assertAgentTurnResult(t, appSrv, "bob", "repos-for-bob")

	// Revoke Alice's active access token upstream and confirm transparent 401 refresh succeeds on the next turn.
	upstream.revokeAllAccessFor("alice")
	assertAgentTurnResult(t, appSrv, "alice", "repos-for-alice")

	// Disconnect Alice and verify Alice requires re-auth while Bob stays connected.
	disconnectUser(t, appSrv, "alice", http.MethodDelete, "/mcp/github/oauth")
	assertAgentTurnResult(t, appSrv, "alice", "/mcp/github/oauth/start")
	assertAgentTurnResult(t, appSrv, "bob", "repos-for-bob")

	// Also verify POST /mcp/github/oauth/disconnect works for Bob.
	disconnectUser(t, appSrv, "bob", http.MethodPost, "/mcp/github/oauth/disconnect")
	assertOAuthErrorAndOpenRedirectGuards(t, appSrv)
}

// TestMCPOAuthSQLiteRestartAndCrossReplica verifies start on Replica A, callback on Replica B, and persisted token survival across full Runtime restart.
func TestMCPOAuthSQLiteRestartAndCrossReplica(t *testing.T) {
	t.Setenv(mcp.MCPOAuthEncryptionKeyEnv, "e2e-restart-encryption-secret")
	upstream := newE2EOAuthMCPServer(t)
	defer upstream.server.Close()

	dbPath := t.TempDir() + "/mcp_oauth.db"
	rtA := buildE2EOAuthRuntimeWithSQLite(t, upstream, dbPath)
	rtB := buildE2EOAuthRuntimeWithSQLite(t, upstream, dbPath)
	srvA := httptest.NewServer(rtA.Handler)
	srvB := httptest.NewServer(rtB.Handler)

	// Start PKCE flow on Replica A, complete browser callback on Replica B!
	start := callOAuthStart(t, srvA, "alice", map[string]any{"returnUrl": "/after-login"})
	code, state := upstream.approve(t, start.AuthorizationURL, "alice")
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	cbURL := fmt.Sprintf("%s/mcp/github/oauth/callback?code=%s&state=%s", srvB.URL, url.QueryEscape(code), url.QueryEscape(state))
	// Override Host header so ExpectedRedirectURI matches Replica A's host (as behind a shared load balancer).
	cbReq, _ := http.NewRequest(http.MethodGet, cbURL, nil)
	cbReq.Host = strings.TrimPrefix(srvA.URL, "http://")
	cbResp, err := noRedirect.Do(cbReq)
	if err != nil {
		t.Fatalf("cross-replica callback failed: %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusSeeOther || cbResp.Header.Get("Location") != "/after-login" {
		t.Fatalf("expected 303 redirect to /after-login on Replica B, got %d loc=%q", cbResp.StatusCode, cbResp.Header.Get("Location"))
	}
	// Verify Replica A immediately executes Alice's MCP tool using the token persisted by Replica B.
	assertAgentTurnResult(t, srvA, "alice", "repos-for-alice")

	// Tear down both replicas completely to simulate a full process restart.
	srvA.Close()
	srvB.Close()
	_ = rtA.Close()
	_ = rtB.Close()

	// Boot fresh Replica C against the same SQLite DB: upstream still returns 401 on boot, yet Alice runs immediately without re-login!
	rtC := buildE2EOAuthRuntimeWithSQLite(t, upstream, dbPath)
	defer func() { _ = rtC.Close() }()
	srvC := httptest.NewServer(rtC.Handler)
	defer srvC.Close()

	assertAgentTurnResult(t, srvC, "alice", "repos-for-alice")
}

// TestMCPOAuthFallsBackToCustomSessionStore verifies custom SessionStore automatically persists MCP OAuth state while staying hidden from /sessions.
func TestMCPOAuthFallsBackToCustomSessionStore(t *testing.T) {
	t.Setenv(mcp.MCPOAuthEncryptionKeyEnv, "session-fallback-encryption-key")
	upstream := newE2EOAuthMCPServer(t)
	defer upstream.server.Close()

	// Shared custom SessionStore simulates a user's external DB registered via lifecycle.sessionStore.
	sharedSessions := store.NewMemoryStore()
	rt1 := buildE2EOAuthRuntimeWithSessionStore(t, upstream, sharedSessions)
	srv1 := httptest.NewServer(rt1.Handler)

	completeHTTPOAuthLoginJSON(t, srv1, upstream, "alice")
	assertAgentTurnResult(t, srv1, "alice", "repos-for-alice")
	assertOAuthRecordsHiddenFromSessionRoutes(t, srv1)

	// Close Runtime #1 and boot Runtime #2 wired ONLY to the same custom SessionStore (zero mcpOAuthStore!).
	srv1.Close()
	_ = rt1.Close()

	rt2 := buildE2EOAuthRuntimeWithSessionStore(t, upstream, sharedSessions)
	defer func() { _ = rt2.Close() }()
	srv2 := httptest.NewServer(rt2.Handler)
	defer srv2.Close()

	assertAgentTurnResult(t, srv2, "alice", "repos-for-alice")
}

// buildE2EOAuthRuntimeWithSessionStore builds a Runtime injecting only BuildOptions.SessionStore (no MCPOAuthTokenStore).
func buildE2EOAuthRuntimeWithSessionStore(t *testing.T, upstream *e2eOAuthMCPServer, sessStore contract.SessionStore) *Runtime {
	t.Helper()
	mcpURL := upstream.server.URL + "/mcp"
	doc := minimalRuntimeTestDoc()
	doc.MCPServers = map[string]agentir.MCPServerSpec{
		"github": {
			Transport: mcp.TransportStreamableHTTP,
			URL:       &mcpURL,
			OAuth:     &agentir.MCPOAuthSpec{Scopes: []string{"repo"}},
		},
	}
	ag := doc.Agents["main"]
	ag.MCP = []string{"github"}
	doc.Agents["main"] = ag

	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{
		HTTPClient:   upstream.server.Client(),
		LLMClient:    repoCallingLLM{},
		SessionStore: sessStore,
		Auth: func(r *http.Request) (contract.Principal, error) {
			uid := strings.TrimSpace(r.Header.Get("X-User-ID"))
			// Require X-User-ID header to mirror authenticated multi-user callers.
			if uid == "" {
				return contract.Principal{}, fmt.Errorf("missing X-User-ID")
			}
			return contract.Principal{UserID: uid}, nil
		},
	})
	if err != nil {
		t.Fatalf("Build with custom SessionStore failed: %v", err)
	}
	return rt
}

// assertOAuthRecordsHiddenFromSessionRoutes confirms /sessions and /sessions/{id} never leak internal OAuth records.
func assertOAuthRecordsHiddenFromSessionRoutes(t *testing.T, appSrv *httptest.Server) {
	t.Helper()
	listReq, _ := http.NewRequest(http.MethodGet, appSrv.URL+"/sessions", nil)
	listReq.Header.Set("X-User-ID", "alice")
	listResp, err := http.DefaultClient.Do(listReq)
	if err != nil || listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sessions failed: err=%v", err)
	}
	listBody, _ := io.ReadAll(listResp.Body)
	_ = listResp.Body.Close()
	// Confirm internal _harnest_mcp_oauth records never appear in user session listings.
	if strings.Contains(string(listBody), "_harnest_mcp_oauth") {
		t.Fatalf("GET /sessions leaked internal OAuth record: %s", string(listBody))
	}
	getReq, _ := http.NewRequest(http.MethodGet, appSrv.URL+"/sessions/_harnest_mcp_oauth:tok:alice:github", nil)
	getReq.Header.Set("X-User-ID", "alice")
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil || getResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 probing internal OAuth session ID, got err=%v", err)
	}
	_ = getResp.Body.Close()
}

// buildE2EOAuthRuntimeWithSQLite builds a full Runtime configured with persistent SQLite spec.storage.mcpOAuth.
func buildE2EOAuthRuntimeWithSQLite(t *testing.T, upstream *e2eOAuthMCPServer, dbPath string) *Runtime {
	t.Helper()
	mcpURL := upstream.server.URL + "/mcp"
	doc := minimalRuntimeTestDoc()
	doc.Runtime.Storage.MCPOAuth = &agentir.StorageBackendSpec{Kind: "sqlite", Path: &dbPath}
	doc.MCPServers = map[string]agentir.MCPServerSpec{
		"github": {
			Transport: mcp.TransportStreamableHTTP,
			URL:       &mcpURL,
			OAuth:     &agentir.MCPOAuthSpec{Scopes: []string{"repo"}},
		},
	}
	ag := doc.Agents["main"]
	ag.MCP = []string{"github"}
	doc.Agents["main"] = ag

	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{
		HTTPClient: upstream.server.Client(),
		LLMClient:  repoCallingLLM{},
		Auth: func(r *http.Request) (contract.Principal, error) {
			uid := strings.TrimSpace(r.Header.Get("X-User-ID"))
			// Require X-User-ID header to mirror authenticated multi-user traffic across replicas.
			if uid == "" {
				return contract.Principal{}, fmt.Errorf("missing X-User-ID")
			}
			return contract.Principal{UserID: uid}, nil
		},
	})
	if err != nil {
		t.Fatalf("Build with SQLite MCP OAuth store failed: %v", err)
	}
	return rt
}

// buildE2EOAuthRuntime builds a full Runtime wired to an OAuth-protected MCP server and header-based user auth.
func buildE2EOAuthRuntime(t *testing.T, upstream *e2eOAuthMCPServer) *Runtime {
	t.Helper()
	mcpURL := upstream.server.URL + "/mcp"
	doc := minimalRuntimeTestDoc()
	doc.Runtime.Server.OpenAPI = true
	doc.MCPServers = map[string]agentir.MCPServerSpec{
		"github": {
			Transport: mcp.TransportStreamableHTTP,
			URL:       &mcpURL,
			OAuth:     &agentir.MCPOAuthSpec{Scopes: []string{"repo"}},
		},
	}
	ag := doc.Agents["main"]
	ag.MCP = []string{"github"}
	doc.Agents["main"] = ag

	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{
		HTTPClient: upstream.server.Client(),
		LLMClient:  repoCallingLLM{},
		Auth: func(r *http.Request) (contract.Principal, error) {
			uid := strings.TrimSpace(r.Header.Get("X-User-ID"))
			// Reject requests without an X-User-ID header to test real authenticated multi-user isolation.
			if uid == "" {
				return contract.Principal{}, fmt.Errorf("missing X-User-ID")
			}
			return contract.Principal{UserID: uid}, nil
		},
	})
	if err != nil {
		t.Fatalf("Build with 401 OAuth MCP server should succeed lazily, got: %v", err)
	}
	return rt
}

// assertOAuthDiscoveryAndInitialStatus confirms /openapi.json and initial status advertise MCP OAuth safely.
func assertOAuthDiscoveryAndInitialStatus(t *testing.T, appSrv *httptest.Server) {
	t.Helper()
	assertOpenAPIDocumentsMCPOAuth(t, appSrv)
	assertInitialMCPOAuthStatus(t, appSrv)
}

// assertOpenAPIDocumentsMCPOAuth verifies /openapi.json lists all mounted MCP OAuth routes.
func assertOpenAPIDocumentsMCPOAuth(t *testing.T, appSrv *httptest.Server) {
	t.Helper()
	specResp, err := http.Get(appSrv.URL + "/openapi.json")
	if err != nil || specResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /openapi.json failed: err=%v", err)
	}
	specBody, _ := io.ReadAll(specResp.Body)
	_ = specResp.Body.Close()
	for _, route := range []string{"/mcp/oauth/status", "/mcp/{server}/oauth/start", "/mcp/{server}/oauth/callback", "/mcp/{server}/oauth"} {
		if !strings.Contains(string(specBody), route) {
			t.Fatalf("expected OpenAPI spec to document %s", route)
		}
	}
}

// assertInitialMCPOAuthStatus confirms GET /mcp/oauth/status reports connected=false with Cache-Control: no-store.
func assertInitialMCPOAuthStatus(t *testing.T, appSrv *httptest.Server) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, appSrv.URL+"/mcp/oauth/status", nil)
	req.Header.Set("X-User-ID", "alice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp/oauth/status failed: err=%v", err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", resp.Header.Get("Cache-Control"))
	}
	var payload struct {
		Servers []struct {
			Server    string `json:"server"`
			Connected bool   `json:"connected"`
			StartPath string `json:"startPath"`
		} `json:"servers"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	if len(payload.Servers) != 1 || payload.Servers[0].Server != "github" || payload.Servers[0].Connected {
		t.Fatalf("unexpected initial status: %+v", payload)
	}
}

// completeHTTPOAuthLogin drives /start with returnUrl and verifies the unauthenticated browser callback redirects 303.
func completeHTTPOAuthLogin(t *testing.T, appSrv *httptest.Server, upstream *e2eOAuthMCPServer, userID, returnURL string) {
	t.Helper()
	start := callOAuthStart(t, appSrv, userID, map[string]any{"returnUrl": returnURL})
	code, state := upstream.approve(t, start.AuthorizationURL, userID)

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	cbURL := fmt.Sprintf("%s/mcp/github/oauth/callback?code=%s&state=%s", appSrv.URL, url.QueryEscape(code), url.QueryEscape(state))
	// Notice: NO X-User-ID header on callback, mirroring an external browser redirect from the OAuth AS.
	resp, err := noRedirect.Get(cbURL)
	if err != nil {
		t.Fatalf("GET callback failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != returnURL {
		t.Fatalf("expected 303 redirect to %q, got %d location=%q", returnURL, resp.StatusCode, resp.Header.Get("Location"))
	}
}

// completeHTTPOAuthLoginJSON drives /start and verifies Accept: application/json on callback returns secret-free JSON.
func completeHTTPOAuthLoginJSON(t *testing.T, appSrv *httptest.Server, upstream *e2eOAuthMCPServer, userID string) {
	t.Helper()
	start := callOAuthStart(t, appSrv, userID, nil)
	code, state := upstream.approve(t, start.AuthorizationURL, userID)

	cbURL := fmt.Sprintf("%s/mcp/github/oauth/callback?code=%s&state=%s", appSrv.URL, url.QueryEscape(code), url.QueryEscape(state))
	req, _ := http.NewRequest(http.MethodGet, cbURL, nil)
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET JSON callback failed: err=%v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	// Confirm tokens never leak in callback JSON bodies.
	if !strings.Contains(string(body), `"connected":true`) || strings.Contains(string(body), "tok-access-") {
		t.Fatalf("unexpected or leaky callback JSON: %s", string(body))
	}
}

// oauthStartWire decodes POST /mcp/{server}/oauth/start responses.
type oauthStartWire struct {
	Server           string `json:"server"`
	AuthorizationURL string `json:"authorizationUrl"`
	State            string `json:"state"`
}

// callOAuthStart invokes POST /mcp/github/oauth/start for userID with an optional JSON body.
func callOAuthStart(t *testing.T, appSrv *httptest.Server, userID string, body map[string]any) oauthStartWire {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(http.MethodPost, appSrv.URL+"/mcp/github/oauth/start", reader)
	req.Header.Set("X-User-ID", userID)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mcp/github/oauth/start failed: err=%v", err)
	}
	defer resp.Body.Close()
	var out oauthStartWire
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

// assertAgentTurnResult calls POST /responses as userID and verifies the output contains wantSub without leaking tokens.
func assertAgentTurnResult(t *testing.T, appSrv *httptest.Server, userID, wantSub string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"input": "list my repos"})
	req, _ := http.NewRequest(http.MethodPost, appSrv.URL+"/responses", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-ID", userID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /responses(%s) failed: err=%v", userID, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	text := string(raw)
	// Confirm expected output arrived and no raw access or refresh token leaked into the response.
	if !strings.Contains(text, wantSub) || strings.Contains(text, "tok-access-") || strings.Contains(text, "tok-refresh-") {
		t.Fatalf("unexpected POST /responses(%s) body (want %q): %s", userID, wantSub, text)
	}
}

// disconnectUser invokes DELETE or POST disconnect for userID and confirms connected: false.
func disconnectUser(t *testing.T, appSrv *httptest.Server, userID, method, path string) {
	t.Helper()
	req, _ := http.NewRequest(method, appSrv.URL+path, nil)
	req.Header.Set("X-User-ID", userID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s failed: err=%v", method, path, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(body), `"connected":false`) {
		t.Fatalf("unexpected disconnect response: %s", string(body))
	}
}

// assertOAuthErrorAndOpenRedirectGuards verifies external returnUrl rejection and OAuth error callback handling.
func assertOAuthErrorAndOpenRedirectGuards(t *testing.T, appSrv *httptest.Server) {
	t.Helper()
	badBody, _ := json.Marshal(map[string]any{"returnUrl": "https://evil.example.com/steal"})
	req, _ := http.NewRequest(http.MethodPost, appSrv.URL+"/mcp/github/oauth/start", bytes.NewReader(badBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-ID", "alice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for external returnUrl, got err=%v", err)
	}
	_ = resp.Body.Close()

	// Verify provider error query parameter on callback returns 400 JSON when requested.
	errReq, _ := http.NewRequest(http.MethodGet, appSrv.URL+"/mcp/github/oauth/callback?error=access_denied&state=nonexistent", nil)
	errReq.Header.Set("Accept", "application/json")
	errResp, err := http.DefaultClient.Do(errReq)
	if err != nil || errResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on provider error callback, got err=%v", err)
	}
	_ = errResp.Body.Close()
}
