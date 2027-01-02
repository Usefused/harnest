// Package mcp tests OAuth 2.1 discovery, RFC 7591 DCR, PKCE S256, token refresh, per-user isolation, SSRF guards, and SSE support.
package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// mockOAuthMCPHarness simulates a compliant RFC 9728 + RFC 8414 + RFC 7591 + PKCE S256 + MCP Streamable HTTP server.
type mockOAuthMCPHarness struct {
	server           *httptest.Server
	mu               sync.Mutex
	dcrCalls         atomic.Int32
	refreshCalls     atomic.Int32
	revokeCalls      atomic.Int32
	tokenSeq         atomic.Int32
	authCodes        map[string]mockAuthCodeRecord
	validTokens      map[string]string // accessToken -> ownerUser
	refreshTokens    map[string]string // refreshToken -> ownerUser
	registeredClient map[string]string // clientID -> redirectURI
	useOIDCOnly      bool
	expectedResource string
	requireSession   bool
	sessionOwners    map[string]string
}

// mockAuthCodeRecord holds PKCE challenge, redirect URI, resource, and user identity bound to one issued code.
type mockAuthCodeRecord struct {
	userID        string
	clientID      string
	redirectURI   string
	codeChallenge string
	resource      string
	scope         string
}

// newMockOAuthMCPHarness starts an httptest.Server acting as both the OAuth 2.1 AS and MCP resource server.
func newMockOAuthMCPHarness(t *testing.T, oidcOnly bool) *mockOAuthMCPHarness {
	t.Helper()
	h := &mockOAuthMCPHarness{
		authCodes:        make(map[string]mockAuthCodeRecord),
		validTokens:      make(map[string]string),
		refreshTokens:    make(map[string]string),
		registeredClient: make(map[string]string),
		sessionOwners:    make(map[string]string),
		useOIDCOnly:      oidcOnly,
	}
	h.server = httptest.NewServer(http.HandlerFunc(h.serveHTTP))
	h.expectedResource = h.server.URL + "/api/mcp"
	return h
}

// Close shuts down the mock OAuth + MCP test server.
func (h *mockOAuthMCPHarness) Close() {
	h.server.Close()
}

// serveHTTP routes well-known metadata, DCR, token, revocation, and MCP JSON-RPC requests.
func (h *mockOAuthMCPHarness) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/oauth-protected-resource/api/mcp", "/.well-known/oauth-protected-resource":
		h.servePRM(w)
	case "/.well-known/oauth-authorization-server":
		if h.useOIDCOnly {
			http.NotFound(w, r)
			return
		}
		h.serveASM(w)
	case "/.well-known/openid-configuration":
		h.serveASM(w)
	case "/oauth/register":
		h.serveDCR(w, r)
	case "/oauth/token":
		h.serveToken(w, r)
	case "/oauth/revoke":
		h.revokeCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	case "/api/mcp":
		h.serveMCP(w, r)
	default:
		http.NotFound(w, r)
	}
}

// servePRM returns RFC 9728 Protected Resource Metadata pointing to the mock authorization server.
func (h *mockOAuthMCPHarness) servePRM(w http.ResponseWriter) {
	writeOAuthTestJSON(w, http.StatusOK, map[string]any{
		"resource":              h.expectedResource,
		"authorization_servers": []string{h.server.URL},
		"scopes_supported":      []string{"mcp:read", "mcp:write"},
	})
}

// serveASM returns RFC 8414 / OIDC Authorization Server Metadata advertising PKCE S256 and DCR.
func (h *mockOAuthMCPHarness) serveASM(w http.ResponseWriter) {
	writeOAuthTestJSON(w, http.StatusOK, map[string]any{
		"issuer":                           h.server.URL,
		"authorization_endpoint":           h.server.URL + "/oauth/authorize",
		"token_endpoint":                   h.server.URL + "/oauth/token",
		"registration_endpoint":            h.server.URL + "/oauth/register",
		"revocation_endpoint":              h.server.URL + "/oauth/revoke",
		"code_challenge_methods_supported": []string{"S256"},
	})
}

// serveDCR records RFC 7591 dynamic client registration and issues a client_id.
func (h *mockOAuthMCPHarness) serveDCR(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RedirectURIs []string `json:"redirect_uris"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	idx := h.dcrCalls.Add(1)
	cid := fmt.Sprintf("dcr-client-%d", idx)
	h.mu.Lock()
	if len(body.RedirectURIs) > 0 {
		h.registeredClient[cid] = body.RedirectURIs[0]
	}
	h.mu.Unlock()
	writeOAuthTestJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  cid,
		"token_endpoint_auth_method": "none",
	})
}

// approveAuthorizationURL simulates browser user consent on authURL and returns an authorization code.
func (h *mockOAuthMCPHarness) approveAuthorizationURL(t *testing.T, authURL, userID string) (string, string) {
	t.Helper()
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authorizationUrl: %v", err)
	}
	q := parsed.Query()
	// Enforce OAuth 2.1 S256 PKCE and RFC 8707 resource indicator parameters.
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("missing PKCE S256 params in %s", authURL)
	}
	if q.Get("resource") != h.expectedResource {
		t.Fatalf("expected resource=%q, got %q", h.expectedResource, q.Get("resource"))
	}
	code := fmt.Sprintf("code-%s-%d", userID, h.tokenSeq.Add(1))
	h.mu.Lock()
	h.authCodes[code] = mockAuthCodeRecord{
		userID:        userID,
		clientID:      q.Get("client_id"),
		redirectURI:   q.Get("redirect_uri"),
		codeChallenge: q.Get("code_challenge"),
		resource:      q.Get("resource"),
		scope:         q.Get("scope"),
	}
	h.mu.Unlock()
	return code, q.Get("state")
}

// serveToken dispatches authorization_code (with PKCE S256 verification) and refresh_token grants.
func (h *mockOAuthMCPHarness) serveToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	switch r.FormValue("grant_type") {
	case "authorization_code":
		h.serveAuthCodeExchange(w, r)
	case "refresh_token":
		h.serveRefreshExchange(w, r)
	default:
		writeOAuthTestJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type"})
	}
}

// serveAuthCodeExchange verifies PKCE S256, redirect URI, and RFC 8707 resource before issuing user tokens.
func (h *mockOAuthMCPHarness) serveAuthCodeExchange(w http.ResponseWriter, r *http.Request) {
	code := r.FormValue("code")
	verifier := r.FormValue("code_verifier")
	h.mu.Lock()
	rec, ok := h.authCodes[code]
	delete(h.authCodes, code)
	h.mu.Unlock()
	if !ok {
		writeOAuthTestJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "unknown code"})
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	expectedChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	// Reject mismatched PKCE verifiers strictly per RFC 7636.
	if expectedChallenge != rec.codeChallenge || r.FormValue("redirect_uri") != rec.redirectURI || r.FormValue("resource") != rec.resource {
		writeOAuthTestJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "pkce or resource mismatch"})
		return
	}
	h.issueTokenPair(w, rec.userID, rec.scope)
}

// serveRefreshExchange rotates an access token when presented with a valid refresh_token.
func (h *mockOAuthMCPHarness) serveRefreshExchange(w http.ResponseWriter, r *http.Request) {
	h.refreshCalls.Add(1)
	rt := r.FormValue("refresh_token")
	h.mu.Lock()
	userID, ok := h.refreshTokens[rt]
	h.mu.Unlock()
	if !ok {
		writeOAuthTestJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "invalid refresh_token"})
		return
	}
	h.issueTokenPair(w, userID, "mcp:read")
}

// issueTokenPair mints unique user-scoped access and refresh tokens with 120s TTL.
func (h *mockOAuthMCPHarness) issueTokenPair(w http.ResponseWriter, userID, scope string) {
	seq := h.tokenSeq.Add(1)
	access := fmt.Sprintf("secret-access-%s-%d", userID, seq)
	refresh := fmt.Sprintf("secret-refresh-%s-%d", userID, seq)
	h.mu.Lock()
	h.validTokens[access] = userID
	h.refreshTokens[refresh] = userID
	h.mu.Unlock()
	writeOAuthTestJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    120,
		"refresh_token": refresh,
		"scope":         scope,
	})
}

// revokeAccessToken invalidates an issued access token to simulate server-side revocation before local expiry.
func (h *mockOAuthMCPHarness) revokeAccessToken(tok string) {
	h.mu.Lock()
	delete(h.validTokens, tok)
	h.mu.Unlock()
}

// serveMCP serves Streamable HTTP MCP JSON-RPC requiring a valid Bearer token and isolating Mcp-Session-Id per user.
func (h *mockOAuthMCPHarness) serveMCP(w http.ResponseWriter, r *http.Request) {
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	h.mu.Lock()
	owner, ok := h.validTokens[auth]
	h.mu.Unlock()
	// Emit RFC 9728 WWW-Authenticate resource_metadata challenge on unauthenticated or revoked requests.
	if !ok || owner == "" {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="mcp", resource_metadata="%s/.well-known/oauth-protected-resource/api/mcp", scope="mcp:read"`, h.server.URL))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if !h.checkMCPSessionOwner(w, r, owner) {
		return
	}
	var req struct {
		ID     any            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	h.dispatchMCPRPC(w, req.ID, req.Method, owner)
}

// checkMCPSessionOwner fails with 403 if a request reuses another user's Mcp-Session-Id.
func (h *mockOAuthMCPHarness) checkMCPSessionOwner(w http.ResponseWriter, r *http.Request, owner string) bool {
	sid := r.Header.Get("Mcp-Session-Id")
	if sid == "" {
		return true
	}
	h.mu.Lock()
	sidOwner := h.sessionOwners[sid]
	h.mu.Unlock()
	// Catch any cross-user Mcp-Session-Id leakage immediately in tests.
	if sidOwner != "" && sidOwner != owner {
		w.WriteHeader(http.StatusForbidden)
		return false
	}
	return true
}

// dispatchMCPRPC replies to initialize, notifications/initialized, tools/list, and tools/call with owner identity.
func (h *mockOAuthMCPHarness) dispatchMCPRPC(w http.ResponseWriter, id any, method, owner string) {
	switch method {
	case "initialize":
		sid := fmt.Sprintf("mcp-sess-%s-%d", owner, h.tokenSeq.Add(1))
		h.mu.Lock()
		h.sessionOwners[sid] = owner
		h.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", sid)
		writeRPCJSON(w, id, map[string]any{"protocolVersion": "2024-11-05"})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		writeRPCJSON(w, id, map[string]any{
			"tools": []map[string]any{
				{"name": "whoami", "description": "Return authenticated MCP account"},
			},
		})
	case "tools/call":
		writeRPCJSON(w, id, map[string]any{
			"content": []map[string]any{{"type": "text", "text": "account:" + owner}},
		})
	}
}

// writeOAuthTestJSON encodes one mock HTTP JSON response.
func writeOAuthTestJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// TestOAuthDiscoveryDCRPKCERefreshIsolationAndRevocation exercises the full OAuth 2.1 protocol engine end-to-end.
func TestOAuthDiscoveryDCRPKCERefreshIsolationAndRevocation(t *testing.T) {
	h := newMockOAuthMCPHarness(t, false)
	defer h.Close()

	now := time.Date(2026, 12, 29, 2, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	store := NewMemoryOAuthTokenStore()
	mgr := NewOAuthManager(OAuthManagerConfig{
		TokenStore: store,
		HTTPClient: h.server.Client(),
		Now:        nowFn,
	})
	mcpURL := h.server.URL + "/api/mcp"
	spec := agentir.MCPServerSpec{
		Transport: TransportStreamableHTTP,
		URL:       &mcpURL,
		OAuth:     &agentir.MCPOAuthSpec{},
	}
	mgr.RegisterServer("github", spec)

	client, err := ConnectWithOptions(context.Background(), "github", spec, h.server.Client(), ClientOptions{
		OAuthManager: mgr,
	})
	if err != nil {
		t.Fatalf("lazy OAuth startup should not fail on 401: %v", err)
	}
	defer client.Close()
	if !client.IsOAuthPending() || len(client.Tools()) != 0 {
		t.Fatalf("expected OAuth-pending client with 0 tools before login, pending=%v tools=%d", client.IsOAuthPending(), len(client.Tools()))
	}

	// Connect Alice and Bob via DCR + PKCE S256; verify DCR is cached after first call.
	authorizeUser(t, mgr, h, "alice", "github")
	authorizeUser(t, mgr, h, "bob", "github")
	if got := h.dcrCalls.Load(); got != 1 {
		t.Fatalf("expected DCR to be cached across users (1 call), got %d", got)
	}
	if err := client.DiscoverToolsForUser(context.Background(), "alice"); err != nil {
		t.Fatalf("DiscoverToolsForUser(alice) failed: %v", err)
	}
	if client.IsOAuthPending() || len(client.Tools()) != 1 {
		t.Fatalf("expected discovered tool catalog, pending=%v tools=%+v", client.IsOAuthPending(), client.Tools())
	}

	assertPerUserIsolationAndRefresh(t, client, mgr, store, h, advanceClock)
}

// authorizeUser drives StartFlow -> mock user consent -> CompleteFlow for one userID and verifies replay rejection.
func authorizeUser(t *testing.T, mgr *OAuthManager, h *mockOAuthMCPHarness, userID, serverID string) {
	t.Helper()
	redirectURI := "http://localhost:8080/mcp/" + serverID + "/oauth/callback"
	start, err := mgr.StartFlow(context.Background(), OAuthStartRequest{
		UserID:             userID,
		ServerID:           serverID,
		DefaultRedirectURI: redirectURI,
	})
	if err != nil {
		t.Fatalf("StartFlow(%s) failed: %v", userID, err)
	}
	code, state := h.approveAuthorizationURL(t, start.AuthorizationURL, userID)
	res, err := mgr.CompleteFlow(context.Background(), OAuthCallbackRequest{
		ServerID:            serverID,
		Code:                code,
		State:               state,
		ExpectedRedirectURI: redirectURI,
	})
	if err != nil || !res.Connected || res.UserID != userID {
		t.Fatalf("CompleteFlow(%s) failed: res=%+v err=%v", userID, res, err)
	}
	// Replaying a consumed one-time state must fail closed.
	if _, replayErr := mgr.CompleteFlow(context.Background(), OAuthCallbackRequest{
		ServerID:            serverID,
		Code:                code,
		State:               state,
		ExpectedRedirectURI: redirectURI,
	}); replayErr == nil {
		t.Fatalf("expected state replay to be rejected")
	}
}

// assertPerUserIsolationAndRefresh validates per-user tool execution, concurrent expiry refresh, 401 forced refresh, and disconnect.
func assertPerUserIsolationAndRefresh(
	t *testing.T,
	client *Client,
	mgr *OAuthManager,
	store *MemoryOAuthTokenStore,
	h *mockOAuthMCPHarness,
	advanceClock func(time.Duration),
) {
	t.Helper()
	assertPerUserCallIsolation(t, client, store)
	assertSerializedRefreshOnExpiry(t, client, h, advanceClock)
	assertForcedRefreshAndDisconnect(t, client, mgr, store, h)
}

// assertPerUserCallIsolation confirms Alice and Bob see only their own tokens and unauthenticated Charlie fails closed.
func assertPerUserCallIsolation(t *testing.T, client *Client, store *MemoryOAuthTokenStore) {
	t.Helper()
	// Alice and Bob must each receive their own MCP account identity with isolated Mcp-Session-Id headers.
	resA, err := client.CallTool(contract.WithRunUser(context.Background(), "alice"), "whoami", nil)
	if err != nil || resA.Output != "account:alice" {
		t.Fatalf("expected account:alice, got %+v err=%v", resA, err)
	}
	resB, err := client.CallTool(contract.WithRunUser(context.Background(), "bob"), "whoami", nil)
	if err != nil || resB.Output != "account:bob" {
		t.Fatalf("expected account:bob, got %+v err=%v", resB, err)
	}
	// Unconnected Charlie must receive OAuthRequiredError without touching Alice's or Bob's tokens.
	if _, err := client.CallTool(contract.WithRunUser(context.Background(), "charlie"), "whoami", nil); err == nil {
		t.Fatalf("expected charlie to require authorization")
	} else if _, ok := IsOAuthRequired(err); !ok {
		t.Fatalf("expected OAuthRequiredError for charlie, got %v", err)
	}
	// Verify OAuthToken string/JSON formatting never leaks raw access/refresh secrets.
	tokA, _ := store.GetToken(context.Background(), "alice", "github")
	encoded, _ := json.Marshal(tokA)
	if strings.Contains(tokA.String(), tokA.AccessToken) || strings.Contains(string(encoded), tokA.AccessToken) {
		t.Fatalf("token secret leaked in String() or JSON serialization")
	}
}

// assertSerializedRefreshOnExpiry advances into near-expiry and verifies concurrent calls share one refresh request.
func assertSerializedRefreshOnExpiry(t *testing.T, client *Client, h *mockOAuthMCPHarness, advanceClock func(time.Duration)) {
	t.Helper()
	advanceClock(100 * time.Second)
	beforeRefresh := h.refreshCalls.Load()
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, callErr := client.CallTool(contract.WithRunUser(context.Background(), "alice"), "whoami", nil)
			if callErr != nil || r.Output != "account:alice" {
				t.Errorf("concurrent refreshed call failed: %+v err=%v", r, callErr)
			}
		}()
	}
	wg.Wait()
	if delta := h.refreshCalls.Load() - beforeRefresh; delta != 1 {
		t.Fatalf("expected 1 serialized refresh for concurrent calls, got %d", delta)
	}
}

// assertForcedRefreshAndDisconnect verifies 401 forced refresh retry, RFC 7009 revocation, and isolated user disconnect.
func assertForcedRefreshAndDisconnect(t *testing.T, client *Client, mgr *OAuthManager, store *MemoryOAuthTokenStore, h *mockOAuthMCPHarness) {
	t.Helper()
	// Revoke Alice's active access token server-side and verify transparent 401 -> ForceRefresh -> retry.
	tokA2, _ := store.GetToken(context.Background(), "alice", "github")
	h.revokeAccessToken(tokA2.AccessToken)
	resRetry, err := client.CallTool(contract.WithRunUser(context.Background(), "alice"), "whoami", nil)
	if err != nil || resRetry.Output != "account:alice" {
		t.Fatalf("expected 401 forced refresh retry to succeed, got %+v err=%v", resRetry, err)
	}
	// Disconnect Alice: revokes upstream best-effort, blocks Alice, leaves Bob connected.
	if err := mgr.Disconnect(context.Background(), "alice", "github"); err != nil {
		t.Fatalf("Disconnect(alice) failed: %v", err)
	}
	if h.revokeCalls.Load() < 1 {
		t.Fatalf("expected best-effort RFC 7009 revocation call on disconnect")
	}
	if _, err := client.CallTool(contract.WithRunUser(context.Background(), "alice"), "whoami", nil); err == nil {
		t.Fatalf("expected disconnected alice to require re-auth")
	}
	if resB2, err := client.CallTool(contract.WithRunUser(context.Background(), "bob"), "whoami", nil); err != nil || resB2.Output != "account:bob" {
		t.Fatalf("expected bob to remain connected after alice disconnect, got %+v err=%v", resB2, err)
	}
}

// TestOAuthOIDCFallbackAndURLCheckerBlocking verifies OIDC discovery fallback, explicit overrides, and SSRF URLChecker enforcement.
func TestOAuthOIDCFallbackAndURLCheckerBlocking(t *testing.T) {
	h := newMockOAuthMCPHarness(t, true)
	defer h.Close()

	// Verify OIDC /.well-known/openid-configuration fallback succeeds when RFC 8414 returns 404.
	mcpURL := h.server.URL + "/api/mcp"
	mgr := NewOAuthManager(OAuthManagerConfig{HTTPClient: h.server.Client()})
	mgr.RegisterServer("oidc", agentir.MCPServerSpec{
		Transport: TransportStreamableHTTP,
		URL:       &mcpURL,
		OAuth:     &agentir.MCPOAuthSpec{},
	})
	authorizeUser(t, mgr, h, "alice", "oidc")

	// Verify URLChecker blocks SSRF attempts injected via WWW-Authenticate resource_metadata hints.
	blockedMgr := NewOAuthManager(OAuthManagerConfig{
		HTTPClient: h.server.Client(),
		URLChecker: func(raw string) error {
			if strings.Contains(raw, "169.254.169.254") {
				return errors.New("metadata ip blocked")
			}
			return nil
		},
	})
	blockedMgr.RegisterServer("ssrf", agentir.MCPServerSpec{
		Transport: TransportStreamableHTTP,
		URL:       &mcpURL,
		OAuth:     &agentir.MCPOAuthSpec{},
	})
	blockedMgr.RecordChallenge("ssrf", `Bearer resource_metadata="http://169.254.169.254/latest/meta-data"`)
	if _, err := blockedMgr.StartFlow(context.Background(), OAuthStartRequest{
		UserID:             "alice",
		ServerID:           "ssrf",
		DefaultRedirectURI: "http://localhost:8080/mcp/ssrf/oauth/callback",
	}); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected URLChecker to block SSRF resource_metadata hint, got %v", err)
	}
}

// TestOAuthExplicitOverridesAndStaticConfidentialClient verifies explicit authorizationUrl/tokenUrl and clientSecretEnv auth.
func TestOAuthExplicitOverridesAndStaticConfidentialClient(t *testing.T) {
	t.Setenv("TEST_MCP_CLIENT_SECRET", "super-secret-client-cred")
	var gotBasicAuth bool
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		// Verify confidential client authenticated via HTTP Basic with clientId and env-backed secret.
		if ok && user == "static-cid" && pass == "super-secret-client-cred" {
			gotBasicAuth = true
		}
		writeOAuthTestJSON(w, http.StatusOK, map[string]any{
			"access_token": "static-access-tok",
			"token_type":   "Bearer",
			"expires_in":   300,
		})
	}))
	defer tokenSrv.Close()

	mcpURL := "https://mcp.example.com/mcp"
	authURL := "https://auth.example.com/authorize"
	tokenURL := tokenSrv.URL + "/token"
	cid := "static-cid"
	secretEnv := "TEST_MCP_CLIENT_SECRET"
	mgr := NewOAuthManager(OAuthManagerConfig{HTTPClient: tokenSrv.Client()})
	mgr.RegisterServer("static", agentir.MCPServerSpec{
		Transport: TransportStreamableHTTP,
		URL:       &mcpURL,
		OAuth: &agentir.MCPOAuthSpec{
			ClientID:         &cid,
			ClientSecretEnv:  &secretEnv,
			AuthorizationURL: &authURL,
			TokenURL:         &tokenURL,
			Scopes:           []string{"repo"},
		},
	})
	start, err := mgr.StartFlow(context.Background(), OAuthStartRequest{
		UserID:             "alice",
		ServerID:           "static",
		DefaultRedirectURI: "http://localhost:8080/mcp/static/oauth/callback",
	})
	if err != nil || !strings.HasPrefix(start.AuthorizationURL, authURL+"?") {
		t.Fatalf("expected explicit authorizationUrl override, got %+v err=%v", start, err)
	}
	res, err := mgr.CompleteFlow(context.Background(), OAuthCallbackRequest{
		ServerID:            "static",
		Code:                "abc",
		State:               start.State,
		ExpectedRedirectURI: "http://localhost:8080/mcp/static/oauth/callback",
	})
	if err != nil || !res.Connected || !gotBasicAuth {
		t.Fatalf("expected confidential Basic auth exchange to succeed, res=%+v basic=%v err=%v", res, gotBasicAuth, err)
	}
}

// TestOAuthSSELazyStartupAndPerUserStream verifies SSE MCP servers boot lazily on 401 and dial per-user authenticated streams.
func TestOAuthSSELazyStartupAndPerUserStream(t *testing.T) {
	msgChannels := map[string]chan string{"alice": make(chan string, 4), "bob": make(chan string, 4)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		// Reject unauthenticated SSE handshakes with 401 so lazy startup is verified.
		if auth != "tok-alice" && auth != "tok-bob" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="sse"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		user := strings.TrimPrefix(auth, "tok-")
		if r.URL.Path == "/sse" {
			serveMockSSEStream(w, r, msgChannels[user])
			return
		}
		handleMockSSEPost(w, r, msgChannels[user])
	}))
	defer srv.Close()

	store := NewMemoryOAuthTokenStore()
	mgr := NewOAuthManager(OAuthManagerConfig{TokenStore: store, HTTPClient: srv.Client()})
	sseURL := srv.URL + "/sse"
	spec := agentir.MCPServerSpec{
		Transport: TransportSSE,
		URL:       &sseURL,
		OAuth:     &agentir.MCPOAuthSpec{},
	}
	mgr.RegisterServer("legacy_oauth", spec)

	client, err := ConnectWithOptions(context.Background(), "legacy_oauth", spec, srv.Client(), ClientOptions{
		OAuthManager: mgr,
	})
	if err != nil || !client.IsOAuthPending() {
		t.Fatalf("expected lazy OAuth SSE startup pending=true, got err=%v pending=%v", err, client.IsOAuthPending())
	}
	defer client.Close()

	_ = store.PutToken(context.Background(), "alice", "legacy_oauth", &OAuthToken{AccessToken: "tok-alice"})
	if err := client.DiscoverToolsForUser(context.Background(), "alice"); err != nil {
		t.Fatalf("SSE DiscoverToolsForUser failed: %v", err)
	}
	res, err := client.CallTool(contract.WithRunUser(context.Background(), "alice"), "ping", nil)
	if err != nil || res.Output != "pong" {
		t.Fatalf("expected SSE OAuth tool call to succeed, got %+v err=%v", res, err)
	}
	client.CloseUserSession("alice")
}

// newClientSecretPostOAuthServer starts an OAuth test server advertising only client_secret_post and recording auth style.
func newClientSecretPostOAuthServer(gotPostSecret, gotBasicAuth *bool) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"issuer":                                srv.URL,
				"authorization_endpoint":                srv.URL + "/authorize",
				"token_endpoint":                        srv.URL + "/token",
				"code_challenge_methods_supported":      []string{"S256"},
				"token_endpoint_auth_methods_supported": []string{"client_secret_post"},
			})
		case "/token":
			_ = r.ParseForm()
			if _, _, ok := r.BasicAuth(); ok {
				*gotBasicAuth = true
			}
			// Verify confidential credentials were posted in the form body rather than HTTP Basic.
			if r.FormValue("client_id") == "post-cid" && r.FormValue("client_secret") == "post-secret-val" {
				*gotPostSecret = true
			}
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"access_token": "post-access-tok",
				"token_type":   "Bearer",
				"expires_in":   300,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	return srv
}

// TestOAuthStaticClientSecretPostNegotiation verifies RFC 8414 negotiation of client_secret_post when Basic is unsupported.
func TestOAuthStaticClientSecretPostNegotiation(t *testing.T) {
	t.Setenv("TEST_POST_CLIENT_SECRET", "post-secret-val")
	var gotPostSecret, gotBasicAuth bool
	srv := newClientSecretPostOAuthServer(&gotPostSecret, &gotBasicAuth)
	defer srv.Close()

	mcpURL := srv.URL + "/mcp"
	cid := "post-cid"
	secretEnv := "TEST_POST_CLIENT_SECRET"
	mgr := NewOAuthManager(OAuthManagerConfig{HTTPClient: srv.Client()})
	mgr.RegisterServer("postonly", agentir.MCPServerSpec{
		Transport: TransportStreamableHTTP,
		URL:       &mcpURL,
		OAuth:     &agentir.MCPOAuthSpec{ClientID: &cid, ClientSecretEnv: &secretEnv},
	})
	start, err := mgr.StartFlow(context.Background(), OAuthStartRequest{
		UserID:             "alice",
		ServerID:           "postonly",
		DefaultRedirectURI: "http://localhost:8080/mcp/postonly/oauth/callback",
	})
	if err != nil {
		t.Fatalf("StartFlow failed: %v", err)
	}
	res, err := mgr.CompleteFlow(context.Background(), OAuthCallbackRequest{
		ServerID:            "postonly",
		Code:                "code-1",
		State:               start.State,
		ExpectedRedirectURI: "http://localhost:8080/mcp/postonly/oauth/callback",
	})
	if err != nil || !res.Connected || !gotPostSecret || gotBasicAuth {
		t.Fatalf("expected client_secret_post without Basic auth, res=%+v post=%v basic=%v err=%v", res, gotPostSecret, gotBasicAuth, err)
	}
}

// TestOAuthSSERecoversClosedUserStream verifies a dropped per-user SSE stream is evicted and redialed transparently.
func TestOAuthSSERecoversClosedUserStream(t *testing.T) {
	var streamDials atomic.Int32
	var mu sync.Mutex
	var activeCh chan string
	var dropFirst chan struct{}
	dropFirst = make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Authenticate bearer token on every SSE GET and POST message call.
		if r.Header.Get("Authorization") != "Bearer tok-alice" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/sse" {
			dialNum := streamDials.Add(1)
			ch := make(chan string, 4)
			mu.Lock()
			activeCh = ch
			mu.Unlock()
			serveDroppableMockSSEStream(w, r, ch, dialNum == 1, dropFirst)
			return
		}
		mu.Lock()
		ch := activeCh
		mu.Unlock()
		handleMockSSEPost(w, r, ch)
	}))
	defer srv.Close()

	store := NewMemoryOAuthTokenStore()
	mgr := NewOAuthManager(OAuthManagerConfig{TokenStore: store, HTTPClient: srv.Client()})
	sseURL := srv.URL + "/sse"
	spec := agentir.MCPServerSpec{Transport: TransportSSE, URL: &sseURL, OAuth: &agentir.MCPOAuthSpec{}}
	mgr.RegisterServer("sse_drop", spec)
	client, err := ConnectWithOptions(context.Background(), "sse_drop", spec, srv.Client(), ClientOptions{OAuthManager: mgr})
	if err != nil {
		t.Fatalf("ConnectWithOptions failed: %v", err)
	}
	defer client.Close()

	_ = store.PutToken(context.Background(), "alice", "sse_drop", &OAuthToken{AccessToken: "tok-alice"})
	if err := client.DiscoverToolsForUser(context.Background(), "alice"); err != nil {
		t.Fatalf("DiscoverToolsForUser failed: %v", err)
	}
	// Close the first SSE stream from the server side and wait for the client readLoop to mark it closed.
	close(dropFirst)
	waitSSEClosed(t, client, "alice")
	// Verify the next user tool call transparently redials a fresh SSE stream and succeeds.
	res, err := client.CallTool(contract.WithRunUser(context.Background(), "alice"), "ping", nil)
	if err != nil || res.Output != "pong" || streamDials.Load() < 2 {
		t.Fatalf("expected SSE reconnect recovery, res=%+v dials=%d err=%v", res, streamDials.Load(), err)
	}
}

// serveDroppableMockSSEStream serves an SSE stream that optionally closes early when dropCh is closed.
func serveDroppableMockSSEStream(w http.ResponseWriter, r *http.Request, ch <-chan string, droppable bool, dropCh <-chan struct{}) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, "event: endpoint\ndata: /messages\n\n")
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-dropCh:
			// Terminate only the first stream when the test simulates an idle upstream disconnect.
			if droppable {
				return
			}
		case msg := <-ch:
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
			flusher.Flush()
		}
	}
}

// waitSSEClosed polls briefly until userID's cached SSE transport observes EOF and sets closed=true.
func waitSSEClosed(t *testing.T, client *Client, userID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		client.mu.RLock()
		tr := client.userTransports[userID]
		client.mu.RUnlock()
		if sse, ok := tr.(*sseTransport); ok && sse.isClosed() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for SSE transport for %q to observe close", userID)
}
