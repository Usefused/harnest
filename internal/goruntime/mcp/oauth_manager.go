// Package mcp implements the per-user OAuth 2.1 authorization-code + PKCE (S256) flow and token refresh manager.
package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// oauthFlowTTL bounds how long a pending PKCE authorization state token stays redeemable.
	oauthFlowTTL = 10 * time.Minute
	// oauthMaxPendingFlows caps concurrent pending handshakes so process memory stays bounded.
	oauthMaxPendingFlows = 1024
	// oauthRefreshLeeway proactively rotates tokens expiring within 30 seconds.
	oauthRefreshLeeway = 30 * time.Second
	// maxOAuthTokenResponseBytes caps token endpoint responses against memory exhaustion.
	maxOAuthTokenResponseBytes = 256 * 1024
	// oauthPKCEAlphabet lists RFC 7636 unreserved characters allowed in code_verifier strings.
	oauthPKCEAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"
)

// OAuthManagerConfig configures an OAuthManager instance for a Harnest runtime.
type OAuthManagerConfig struct {
	TokenStore   MCPOAuthTokenStore
	FlowStore    contract.MCPOAuthFlowStore
	HTTPClient   *http.Client
	URLChecker   func(rawURL string) error
	Now          func() time.Time
	OnDisconnect func(userID, serverID string)
}

// OAuthStartRequest carries parameters for initiating a user's OAuth 2.1 PKCE authorization flow.
type OAuthStartRequest struct {
	UserID             string
	ServerID           string
	DefaultRedirectURI string
	ReturnURL          string
	Scopes             []string
}

// OAuthStartResult contains the browser authorization URL and state metadata returned by StartFlow.
type OAuthStartResult struct {
	Server           string    `json:"server"`
	AuthorizationURL string    `json:"authorizationUrl"`
	State            string    `json:"state"`
	ExpiresAt        time.Time `json:"expiresAt"`
}

// OAuthCallbackRequest carries query parameters received on the OAuth callback route.
type OAuthCallbackRequest struct {
	ServerID            string
	Code                string
	State               string
	ExpectedRedirectURI string
}

// OAuthCallbackResult reports the authenticated user and token metadata after completing code exchange.
type OAuthCallbackResult struct {
	Server    string     `json:"server"`
	UserID    string     `json:"-"`
	Connected bool       `json:"connected"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	Scopes    []string   `json:"scopes,omitempty"`
	ReturnURL string     `json:"-"`
}

// oauthServerEntry holds immutable IR config plus cached discovery and DCR state for one OAuth MCP server.
type oauthServerEntry struct {
	serverID    string
	spec        agentir.MCPServerSpec
	resource    string
	wwwAuthHint string
	discovered  *discoveredOAuthMetadata
	dcrClients  map[string]RegisteredClient
}

// pendingOAuthFlow stores one single-use PKCE handshake bound to (userID, serverID, verifier, redirectURI).
type pendingOAuthFlow struct {
	state        string
	userID       string
	serverID     string
	codeVerifier string
	redirectURI  string
	returnURL    string
	resource     string
	client       RegisteredClient
	meta         AuthorizationServerMetadata
	scopes       []string
	expiresAt    time.Time
}

// OAuthManager manages OAuth 2.1 discovery, PKCE flows, per-user token refresh, and disconnect cleanup across MCP servers.
type OAuthManager struct {
	store        MCPOAuthTokenStore
	flowStore    contract.MCPOAuthFlowStore
	httpClient   *http.Client
	urlChecker   func(string) error
	now          func() time.Time
	onDisconnect func(userID, serverID string)

	mu        sync.Mutex
	servers   map[string]*oauthServerEntry
	flows     map[string]pendingOAuthFlow
	refreshMu map[userServerKey]*sync.Mutex
}

// NewOAuthManager constructs a thread-safe OAuthManager defaulting to in-memory token storage.
func NewOAuthManager(cfg OAuthManagerConfig) *OAuthManager {
	store := cfg.TokenStore
	// Default to zero-config in-memory per-user token storage when no custom store was supplied.
	if store == nil {
		store = NewMemoryOAuthTokenStore()
	}
	flowStore := cfg.FlowStore
	// Automatically share persistent flow state across replicas when store implements MCPOAuthFlowStore.
	if flowStore == nil {
		if fs, ok := store.(contract.MCPOAuthFlowStore); ok {
			flowStore = fs
		}
	}
	nowFn := cfg.Now
	// Use wall-clock UTC time unless tests inject a deterministic clock.
	if nowFn == nil {
		nowFn = time.Now
	}
	return &OAuthManager{
		store:        store,
		flowStore:    flowStore,
		httpClient:   newCheckedOAuthHTTPClient(cfg.HTTPClient, cfg.URLChecker),
		urlChecker:   cfg.URLChecker,
		now:          nowFn,
		onDisconnect: cfg.OnDisconnect,
		servers:      make(map[string]*oauthServerEntry),
		flows:        make(map[string]pendingOAuthFlow),
		refreshMu:    make(map[userServerKey]*sync.Mutex),
	}
}

// RegisterServer adds an OAuth-enabled MCPServerSpec to the manager.
func (m *OAuthManager) RegisterServer(serverID string, spec agentir.MCPServerSpec) {
	// Skip servers that do not enable OAuth 2.1.
	if m == nil || strings.TrimSpace(serverID) == "" || !spec.OAuth.IsEnabled() {
		return
	}
	resource := derefTrimmed(spec.OAuth.Resource)
	// Default the RFC 8707 resource indicator to the MCP server URL when omitted.
	if resource == "" {
		resource = derefTrimmed(spec.URL)
	}
	m.mu.Lock()
	m.servers[serverID] = &oauthServerEntry{
		serverID:   serverID,
		spec:       spec,
		resource:   resource,
		dcrClients: make(map[string]RegisteredClient),
	}
	m.mu.Unlock()
}

// HasServers reports whether at least one OAuth-enabled MCP server is registered.
func (m *OAuthManager) HasServers() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.servers) > 0
}

// HasServer reports whether serverID is registered as an OAuth-enabled MCP server.
func (m *OAuthManager) HasServer(serverID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	_, ok := m.servers[serverID]
	m.mu.Unlock()
	return ok
}

// ServerIDs returns all registered OAuth-enabled MCP server IDs in deterministic sorted order.
func (m *OAuthManager) ServerIDs() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	ids := make([]string, 0, len(m.servers))
	for id := range m.servers {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	sort.Strings(ids)
	return ids
}

// RecordChallenge saves a WWW-Authenticate header observed on a 401 response to seed RFC 9728 discovery.
func (m *OAuthManager) RecordChallenge(serverID, wwwAuth string) {
	trimmed := strings.TrimSpace(wwwAuth)
	// Ignore empty challenges or nil managers cleanly.
	if m == nil || trimmed == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.servers[serverID]
	if !ok {
		return
	}
	// Reset cached discovery when the server advertises a newer WWW-Authenticate challenge header.
	if entry.wwwAuthHint != trimmed {
		entry.wwwAuthHint = trimmed
		entry.discovered = nil
	}
}

// StartFlow discovers metadata, resolves client credentials, records a PKCE S256 state, and returns the authorize URL.
func (m *OAuthManager) StartFlow(ctx context.Context, req OAuthStartRequest) (OAuthStartResult, error) {
	userID := strings.TrimSpace(req.UserID)
	// Require a non-empty user identity so pending flows and tokens are strictly user-scoped.
	if userID == "" {
		return OAuthStartResult{}, &OAuthValidationError{Message: "authenticated user identity is required to start OAuth"}
	}
	entry, err := m.lookupServer(req.ServerID)
	if err != nil {
		return OAuthStartResult{}, err
	}
	redirectURI, err := resolveFlowRedirectURI(entry.spec.OAuth, req.DefaultRedirectURI)
	if err != nil {
		return OAuthStartResult{}, err
	}
	discovered, err := m.ensureMetadata(ctx, entry)
	if err != nil {
		return OAuthStartResult{}, err
	}
	client, err := m.resolveOAuthClient(ctx, entry, discovered.AuthServer, redirectURI)
	if err != nil {
		return OAuthStartResult{}, err
	}
	return m.createPendingFlow(ctx, entry, userID, redirectURI, req.ReturnURL, req.Scopes, discovered, client)
}

// createPendingFlow mints PKCE/state entropy, stores the bounded flow record, and formats the authorization URL.
func (m *OAuthManager) createPendingFlow(
	ctx context.Context,
	entry *oauthServerEntry,
	userID, redirectURI, returnURL string,
	reqScopes []string,
	discovered discoveredOAuthMetadata,
	client RegisteredClient,
) (OAuthStartResult, error) {
	state, err := randomURLSafeToken(32)
	if err != nil {
		return OAuthStartResult{}, err
	}
	verifier, err := randomPKCEVerifier(64)
	if err != nil {
		return OAuthStartResult{}, err
	}
	scopes := resolveFlowScopes(reqScopes, entry.spec.OAuth, entry.wwwAuthHint, discovered.Resource)
	authURL, err := buildAuthorizationURL(discovered.AuthServer.AuthorizationEndpoint, client.ClientID, redirectURI, state, verifier, entry.resource, scopes)
	if err != nil {
		return OAuthStartResult{}, &OAuthUpstreamError{Message: fmt.Sprintf("build oauth authorization url: %v", err)}
	}
	expiresAt := m.now().UTC().Add(oauthFlowTTL)
	err = m.recordPendingFlow(ctx, pendingOAuthFlow{
		state:        state,
		userID:       userID,
		serverID:     entry.serverID,
		codeVerifier: verifier,
		redirectURI:  redirectURI,
		returnURL:    returnURL,
		resource:     entry.resource,
		client:       client,
		meta:         discovered.AuthServer,
		scopes:       scopes,
		expiresAt:    expiresAt,
	})
	if err != nil {
		return OAuthStartResult{}, err
	}
	return OAuthStartResult{
		Server:           entry.serverID,
		AuthorizationURL: authURL,
		State:            state,
		ExpiresAt:        expiresAt,
	}, nil
}

// CompleteFlow validates state, exchanges the authorization code with PKCE verifier, and persists the user's token.
func (m *OAuthManager) CompleteFlow(ctx context.Context, req OAuthCallbackRequest) (OAuthCallbackResult, error) {
	entry, err := m.lookupServer(req.ServerID)
	if err != nil {
		return OAuthCallbackResult{}, err
	}
	// Require non-empty code and state query parameters before consuming flow state.
	if strings.TrimSpace(req.Code) == "" || strings.TrimSpace(req.State) == "" {
		return OAuthCallbackResult{}, &OAuthValidationError{Message: "missing OAuth code or state parameter"}
	}
	flow, ok, err := m.popFlow(ctx, strings.TrimSpace(req.State))
	// Surface storage backend failures separately from invalid or replayed states.
	if err != nil {
		return OAuthCallbackResult{}, err
	}
	// Reject missing, forged, or replayed state tokens immediately.
	if !ok {
		return OAuthCallbackResult{}, &OAuthValidationError{Message: "OAuth state is invalid, expired, or already consumed"}
	}
	if err := m.validatePendingFlow(flow, entry, req); err != nil {
		return OAuthCallbackResult{}, err
	}
	tok, err := m.exchangeAuthorizationCode(ctx, flow, strings.TrimSpace(req.Code))
	if err != nil {
		return OAuthCallbackResult{}, err
	}
	// Persist the user's credentials strictly under (flow.userID, flow.serverID).
	if err := m.store.PutToken(ctx, flow.userID, flow.serverID, tok); err != nil {
		return OAuthCallbackResult{}, &OAuthUpstreamError{Message: fmt.Sprintf("store oauth token: %v", err)}
	}
	return buildCallbackResult(flow, tok), nil
}

// AbortFlow removes a pending flow when the authorization server redirected back with an OAuth error.
func (m *OAuthManager) AbortFlow(serverID, state string) {
	// Skip cleanup when no state parameter was returned with the provider error.
	if m == nil || strings.TrimSpace(state) == "" {
		return
	}
	// Delegate abort cleanup to the shared flow store when persistent multi-replica storage is enabled.
	if m.flowStore != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.flowStore.AbortFlow(ctx, serverID, strings.TrimSpace(state))
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Delete only if the state belongs to the specified server to avoid cross-server state probing.
	if flow, ok := m.flows[state]; ok && flow.serverID == serverID {
		delete(m.flows, state)
	}
}

// GetValidToken returns a fresh access token for (userID, serverID), transparently refreshing near-expiry tokens.
func (m *OAuthManager) GetValidToken(ctx context.Context, userID, serverID string) (string, error) {
	uid := strings.TrimSpace(userID)
	// Fail closed with authorization-required when no authenticated user identity is bound.
	if uid == "" {
		return "", newOAuthRequiredError(serverID, "unauthenticated_user")
	}
	tok, err := m.store.GetToken(ctx, uid, serverID)
	// Treat store misses or empty access tokens as not yet connected.
	if err != nil || tok == nil || tok.AccessToken == "" {
		return "", newOAuthRequiredError(serverID, "not_connected")
	}
	// Fast path: return unexpired token without acquiring the per-(user, server) refresh lock.
	if isTokenFresh(tok, m.now()) {
		return tok.AccessToken, nil
	}
	return m.refreshUserToken(ctx, uid, serverID, "")
}

// ForceRefresh rotates a token after an upstream 401 response, skipping refresh if another goroutine already rotated it.
func (m *OAuthManager) ForceRefresh(ctx context.Context, userID, serverID, failedToken string) (string, error) {
	uid := strings.TrimSpace(userID)
	// Refuse refresh when no user identity is available.
	if uid == "" {
		return "", newOAuthRequiredError(serverID, "unauthenticated_user")
	}
	return m.refreshUserToken(ctx, uid, serverID, failedToken)
}

// Status returns token-free connection summaries for userID across all registered OAuth MCP servers or one named server.
func (m *OAuthManager) Status(ctx context.Context, userID, serverID string) ([]OAuthConnectionStatus, error) {
	// Validate explicit single-server lookups before reading token state.
	if serverID != "" {
		if _, err := m.lookupServer(serverID); err != nil {
			return nil, err
		}
		st := m.singleServerStatus(ctx, userID, serverID)
		return []OAuthConnectionStatus{st}, nil
	}
	ids := m.ServerIDs()
	out := make([]OAuthConnectionStatus, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.singleServerStatus(ctx, userID, id))
	}
	return out, nil
}

// Disconnect deletes userID's stored tokens and pending flows for serverID and performs best-effort RFC 7009 revocation.
func (m *OAuthManager) Disconnect(ctx context.Context, userID, serverID string) error {
	if _, err := m.lookupServer(serverID); err != nil {
		return err
	}
	uid := strings.TrimSpace(userID)
	// Require a non-empty user ID so one caller cannot disconnect another.
	if uid == "" {
		return &OAuthValidationError{Message: "authenticated user identity is required"}
	}
	existing, _ := m.store.GetToken(ctx, uid, serverID)
	// Always clear local token state first so disconnect succeeds even if upstream revocation fails.
	if err := m.store.DeleteToken(ctx, uid, serverID); err != nil {
		return err
	}
	m.clearUserFlows(ctx, uid, serverID)
	// Notify runtime transports to tear down any per-user SSE/HTTP MCP sessions.
	if m.onDisconnect != nil {
		m.onDisconnect(uid, serverID)
	}
	m.bestEffortRevoke(ctx, serverID, existing)
	return nil
}

// singleServerStatus builds one secret-free OAuthConnectionStatus for (userID, serverID).
func (m *OAuthManager) singleServerStatus(ctx context.Context, userID, serverID string) OAuthConnectionStatus {
	status := OAuthConnectionStatus{
		Server:    serverID,
		Connected: false,
		StartPath: fmt.Sprintf("/mcp/%s/oauth/start", serverID),
	}
	tok, err := m.store.GetToken(ctx, userID, serverID)
	// Report disconnected when no stored token exists for this user.
	if err != nil || tok == nil || tok.AccessToken == "" {
		return status
	}
	now := m.now()
	// Consider the connection active while the access token is valid or refreshable.
	if tok.ExpiresAt.IsZero() || tok.ExpiresAt.After(now) || tok.RefreshToken != "" {
		status.Connected = true
		if !tok.ExpiresAt.IsZero() {
			exp := tok.ExpiresAt.UTC()
			status.ExpiresAt = &exp
		}
		status.Scopes = splitScopes(tok.Scope)
	}
	return status
}

// lookupServer returns the registered oauthServerEntry for serverID or OAuthNotFoundError.
func (m *OAuthManager) lookupServer(serverID string) (*oauthServerEntry, error) {
	m.mu.Lock()
	entry, ok := m.servers[serverID]
	m.mu.Unlock()
	// Reject unknown or non-OAuth MCP server IDs cleanly with 404 semantics.
	if !ok || entry == nil {
		return nil, &OAuthNotFoundError{ServerID: serverID}
	}
	return entry, nil
}

// ensureMetadata returns cached discovery metadata or performs RFC 9728 / RFC 8414 discovery.
func (m *OAuthManager) ensureMetadata(ctx context.Context, entry *oauthServerEntry) (discoveredOAuthMetadata, error) {
	m.mu.Lock()
	cached := entry.discovered
	hint := entry.wwwAuthHint
	m.mu.Unlock()
	// Reuse previously discovered metadata to avoid repeated well-known round trips.
	if cached != nil {
		return *cached, nil
	}
	discovered, err := discoverOAuthMetadata(ctx, m.httpClient, m.urlChecker, derefTrimmed(entry.spec.URL), entry.spec.OAuth, hint)
	if err != nil {
		return discoveredOAuthMetadata{}, err
	}
	m.mu.Lock()
	entry.discovered = &discovered
	m.mu.Unlock()
	return discovered, nil
}

// recordPendingFlow persists flow in the shared flow store when available, else prunes and stores in memory.
func (m *OAuthManager) recordPendingFlow(ctx context.Context, flow pendingOAuthFlow) error {
	// Persist pending PKCE state externally so callbacks can complete on any replica.
	if m.flowStore != nil {
		if err := m.flowStore.PutFlow(ctx, toContractPendingFlow(flow)); err != nil {
			return &OAuthUpstreamError{Message: fmt.Sprintf("store pending oauth flow: %v", err)}
		}
		return nil
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, existing := range m.flows {
		// Evict expired pending handshakes before enforcing capacity limits.
		if !existing.expiresAt.After(now) {
			delete(m.flows, k)
		}
	}
	// Cap in-flight OAuth flows so unauthenticated/abandoned handshakes cannot exhaust memory.
	if len(m.flows) >= oauthMaxPendingFlows {
		return &OAuthValidationError{Message: "too many pending MCP OAuth flows; try again shortly"}
	}
	m.flows[flow.state] = flow
	return nil
}

// popFlow atomically fetches and deletes state so each OAuth callback state can only be consumed once.
func (m *OAuthManager) popFlow(ctx context.Context, state string) (pendingOAuthFlow, bool, error) {
	// Atomically pop from the shared multi-replica flow store when configured.
	if m.flowStore != nil {
		rec, err := m.flowStore.PopFlow(ctx, state)
		if err != nil {
			return pendingOAuthFlow{}, false, &OAuthUpstreamError{Message: fmt.Sprintf("load pending oauth flow: %v", err)}
		}
		if rec == nil {
			return pendingOAuthFlow{}, false, nil
		}
		return fromContractPendingFlow(*rec), true, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	flow, ok := m.flows[state]
	// Remove state unconditionally on lookup to prevent replay attacks.
	if ok {
		delete(m.flows, state)
	}
	return flow, ok, nil
}

// toContractPendingFlow converts an internal pendingOAuthFlow into a serializable contract.MCPOAuthPendingFlow.
func toContractPendingFlow(flow pendingOAuthFlow) contract.MCPOAuthPendingFlow {
	return contract.MCPOAuthPendingFlow{
		State:        flow.state,
		UserID:       flow.userID,
		ServerID:     flow.serverID,
		CodeVerifier: flow.codeVerifier,
		RedirectURI:  flow.redirectURI,
		ReturnURL:    flow.returnURL,
		Resource:     flow.resource,
		ClientID:     flow.client.ClientID,
		ClientSecret: flow.client.ClientSecret,
		AuthMethod:   flow.client.TokenEndpointAuthMethod,
		TokenURL:     flow.meta.TokenEndpoint,
		RevokeURL:    flow.meta.RevocationEndpoint,
		Scopes:       append([]string(nil), flow.scopes...),
		ExpiresAt:    flow.expiresAt,
	}
}

// fromContractPendingFlow reconstructs an internal pendingOAuthFlow from a persisted contract.MCPOAuthPendingFlow.
func fromContractPendingFlow(rec contract.MCPOAuthPendingFlow) pendingOAuthFlow {
	return pendingOAuthFlow{
		state:        rec.State,
		userID:       rec.UserID,
		serverID:     rec.ServerID,
		codeVerifier: rec.CodeVerifier,
		redirectURI:  rec.RedirectURI,
		returnURL:    rec.ReturnURL,
		resource:     rec.Resource,
		client: RegisteredClient{
			ClientID:                rec.ClientID,
			ClientSecret:            rec.ClientSecret,
			TokenEndpointAuthMethod: rec.AuthMethod,
			RedirectURI:             rec.RedirectURI,
		},
		meta: AuthorizationServerMetadata{
			TokenEndpoint:      rec.TokenURL,
			RevocationEndpoint: rec.RevokeURL,
		},
		scopes:    append([]string(nil), rec.Scopes...),
		expiresAt: rec.ExpiresAt,
	}
}

// validatePendingFlow enforces expiry, server ID match, and redirect URI match on a consumed flow.
func (m *OAuthManager) validatePendingFlow(flow pendingOAuthFlow, entry *oauthServerEntry, req OAuthCallbackRequest) error {
	// Reject callbacks arriving after the 10-minute PKCE flow TTL.
	if !flow.expiresAt.After(m.now()) {
		return &OAuthValidationError{Message: "OAuth flow expired; restart authorization"}
	}
	// Reject state tokens initiated for a different MCP server.
	if flow.serverID != entry.serverID {
		return &OAuthValidationError{Message: "OAuth state does not match target MCP server"}
	}
	// Enforce exact redirectURI binding when derived from the request origin rather than statically overridden.
	if derefTrimmed(entry.spec.OAuth.RedirectURL) == "" && req.ExpectedRedirectURI != "" && flow.redirectURI != req.ExpectedRedirectURI {
		return &OAuthValidationError{Message: "OAuth redirect URI mismatch"}
	}
	return nil
}

// refreshUserToken serializes refresh per (userID, serverID) and rotates expired or rejected access tokens.
func (m *OAuthManager) refreshUserToken(ctx context.Context, userID, serverID, failedToken string) (string, error) {
	lock := m.getRefreshLock(userID, serverID)
	lock.Lock()
	defer lock.Unlock()

	tok, err := m.store.GetToken(ctx, userID, serverID)
	// Return authorization-required if another call already cleared the token.
	if err != nil || tok == nil || tok.AccessToken == "" {
		return "", newOAuthRequiredError(serverID, "not_connected")
	}
	// Reuse a freshly rotated token when a concurrent waiter already refreshed it.
	if reused, ok := m.tryReuseFreshToken(tok, failedToken); ok {
		return reused, nil
	}
	return m.rotateAndStoreToken(ctx, userID, serverID, tok)
}

// tryReuseFreshToken returns tok.AccessToken when it is fresh and distinct from any known-rejected token.
func (m *OAuthManager) tryReuseFreshToken(tok *OAuthToken, failedToken string) (string, bool) {
	// Skip reuse if the token is still expired or matches the token that just received HTTP 401.
	if !isTokenFresh(tok, m.now()) || (failedToken != "" && tok.AccessToken == failedToken) {
		return "", false
	}
	return tok.AccessToken, true
}

// rotateAndStoreToken executes refresh_token rotation and cleans up stale credentials on failure.
func (m *OAuthManager) rotateAndStoreToken(ctx context.Context, userID, serverID string, tok *OAuthToken) (string, error) {
	// Delete stale unrefreshable tokens so status endpoints accurately reflect disconnection.
	if tok.RefreshToken == "" || tok.TokenURL == "" {
		_ = m.store.DeleteToken(ctx, userID, serverID)
		return "", newOAuthRequiredError(serverID, "token_expired")
	}
	rotated, err := m.performRefreshGrant(ctx, tok)
	// Clear invalid tokens when the authorization server rejects the refresh token.
	if err != nil {
		_ = m.store.DeleteToken(ctx, userID, serverID)
		return "", newOAuthRequiredError(serverID, "refresh_failed")
	}
	if err := m.store.PutToken(ctx, userID, serverID, rotated); err != nil {
		return "", &OAuthUpstreamError{Message: fmt.Sprintf("persist refreshed oauth token: %v", err)}
	}
	return rotated.AccessToken, nil
}

// getRefreshLock returns or allocates the dedicated mutex for one (userID, serverID) pair.
func (m *OAuthManager) getRefreshLock(userID, serverID string) *sync.Mutex {
	key := userServerKey{userID: userID, serverID: serverID}
	m.mu.Lock()
	defer m.mu.Unlock()
	lock, ok := m.refreshMu[key]
	// Allocate lazily so independent users and servers never block each other during token refresh.
	if !ok {
		lock = &sync.Mutex{}
		m.refreshMu[key] = lock
	}
	return lock
}

// exchangeAuthorizationCode performs the OAuth 2.1 authorization_code + PKCE token exchange.
func (m *OAuthManager) exchangeAuthorizationCode(ctx context.Context, flow pendingOAuthFlow, code string) (*OAuthToken, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", flow.redirectURI)
	form.Set("code_verifier", flow.codeVerifier)
	// Include RFC 8707 resource indicator so tokens are audience-bound to the target MCP server.
	if flow.resource != "" {
		form.Set("resource", flow.resource)
	}
	raw, err := m.postTokenForm(ctx, flow.meta.TokenEndpoint, flow.client, form)
	if err != nil {
		return nil, err
	}
	return m.buildStoredToken(raw, flow.client, flow.meta.TokenEndpoint, flow.meta.RevocationEndpoint, flow.resource, strings.Join(flow.scopes, " "), ""), nil
}

// performRefreshGrant executes grant_type=refresh_token against the stored token endpoint.
func (m *OAuthManager) performRefreshGrant(ctx context.Context, current *OAuthToken) (*OAuthToken, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", current.RefreshToken)
	// Preserve the RFC 8707 resource audience on refresh grants.
	if current.Resource != "" {
		form.Set("resource", current.Resource)
	}
	client := RegisteredClient{
		ClientID:                current.ClientID,
		ClientSecret:            current.ClientSecret,
		TokenEndpointAuthMethod: current.AuthMethod,
	}
	raw, err := m.postTokenForm(ctx, current.TokenURL, client, form)
	if err != nil {
		return nil, err
	}
	return m.buildStoredToken(raw, client, current.TokenURL, current.RevokeURL, current.Resource, current.Scope, current.RefreshToken), nil
}

// rawOAuthTokenPayload decodes standard RFC 6749 / OAuth 2.1 token endpoint JSON responses.
type rawOAuthTokenPayload struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
	RefreshToken string `json:"refresh_token"`
}

// postTokenForm posts form-encoded OAuth grant parameters after enforcing URLChecker and client auth.
func (m *OAuthManager) postTokenForm(ctx context.Context, tokenURL string, client RegisteredClient, form url.Values) (rawOAuthTokenPayload, error) {
	// Re-verify token endpoint against URLChecker before sending credentials or codes.
	if err := checkOutboundURL(tokenURL, m.urlChecker); err != nil {
		return rawOAuthTokenPayload{}, &OAuthUpstreamError{Message: fmt.Sprintf("oauth token endpoint blocked: %v", err)}
	}
	authHeader := attachClientAuth(form, client)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return rawOAuthTokenPayload{}, &OAuthUpstreamError{Message: fmt.Sprintf("build oauth token request: %v", err)}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// Attach HTTP Basic client authentication only for client_secret_basic confidential clients.
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return rawOAuthTokenPayload{}, &OAuthUpstreamError{Message: fmt.Sprintf("oauth token request failed: %v", err)}
	}
	defer resp.Body.Close()
	return decodeTokenEndpointResponse(resp)
}

// attachClientAuth applies client_secret_basic, client_secret_post, or public PKCE client_id parameters.
func attachClientAuth(form url.Values, client RegisteredClient) string {
	// Use HTTP Basic auth when a confidential client uses client_secret_basic (or default with secret).
	if client.ClientSecret != "" && client.TokenEndpointAuthMethod != "client_secret_post" && client.TokenEndpointAuthMethod != "none" {
		creds := url.QueryEscape(client.ClientID) + ":" + url.QueryEscape(client.ClientSecret)
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(creds))
	}
	// Include client_id in form body for public PKCE clients and client_secret_post clients.
	if client.ClientID != "" {
		form.Set("client_id", client.ClientID)
	}
	// Include client_secret in form body only when client_secret_post was explicitly negotiated.
	if client.ClientSecret != "" && client.TokenEndpointAuthMethod == "client_secret_post" {
		form.Set("client_secret", client.ClientSecret)
	}
	return ""
}

// decodeTokenEndpointResponse parses an OAuth 2.1 token response while stripping secrets from error messages.
func decodeTokenEndpointResponse(resp *http.Response) (rawOAuthTokenPayload, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthTokenResponseBytes))
	if err != nil {
		return rawOAuthTokenPayload{}, &OAuthUpstreamError{Message: fmt.Sprintf("read oauth token response: %v", err)}
	}
	// Surface OAuth error code cleanly without logging or echoing raw credentials.
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return rawOAuthTokenPayload{}, parseOAuthTokenError(resp.StatusCode, body)
	}
	var payload rawOAuthTokenPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return rawOAuthTokenPayload{}, &OAuthUpstreamError{Message: "oauth token endpoint returned invalid JSON"}
	}
	// Reject malformed 2xx responses missing access_token so empty tokens are never persisted.
	if strings.TrimSpace(payload.AccessToken) == "" {
		return rawOAuthTokenPayload{}, &OAuthUpstreamError{Message: "oauth token response omitted access_token"}
	}
	return payload, nil
}

// parseOAuthTokenError extracts a safe RFC 6749 error summary from a non-2xx token endpoint response.
func parseOAuthTokenError(status int, body []byte) error {
	var env struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &env)
	// Prefer OAuth error_description or error code when supplied by the authorization server.
	if desc := strings.TrimSpace(env.ErrorDescription); desc != "" {
		return &OAuthUpstreamError{Message: fmt.Sprintf("oauth token exchange rejected (%d): %s", status, desc)}
	}
	if code := strings.TrimSpace(env.Error); code != "" {
		return &OAuthUpstreamError{Message: fmt.Sprintf("oauth token exchange rejected (%d): %s", status, code)}
	}
	return &OAuthUpstreamError{Message: fmt.Sprintf("oauth token exchange failed (%d)", status)}
}

// buildStoredToken constructs an OAuthToken record preserving existing scope, revoke URL, and refresh token on rotation.
func (m *OAuthManager) buildStoredToken(
	raw rawOAuthTokenPayload,
	client RegisteredClient,
	tokenURL, revokeURL, resource, fallbackScope, fallbackRefresh string,
) *OAuthToken {
	tokType := strings.TrimSpace(raw.TokenType)
	// Default token_type to Bearer per OAuth 2.1 Section 7.
	if tokType == "" {
		tokType = "Bearer"
	}
	scope := strings.TrimSpace(raw.Scope)
	// Retain previously granted scopes when a refresh response omits scope.
	if scope == "" {
		scope = fallbackScope
	}
	refreshTok := strings.TrimSpace(raw.RefreshToken)
	// Retain the prior refresh token when the authorization server does not rotate it.
	if refreshTok == "" {
		refreshTok = fallbackRefresh
	}
	var expiresAt time.Time
	// Compute absolute expiry only when expires_in is positive.
	if raw.ExpiresIn > 0 {
		expiresAt = m.now().UTC().Add(time.Duration(raw.ExpiresIn) * time.Second)
	}
	return &OAuthToken{
		AccessToken:  raw.AccessToken,
		RefreshToken: refreshTok,
		ClientSecret: client.ClientSecret,
		TokenType:    tokType,
		Scope:        scope,
		ExpiresAt:    expiresAt,
		ClientID:     client.ClientID,
		TokenURL:     tokenURL,
		RevokeURL:    strings.TrimSpace(revokeURL),
		Resource:     resource,
		AuthMethod:   client.TokenEndpointAuthMethod,
	}
}

// clearUserFlows removes all pending PKCE flows owned by (userID, serverID).
func (m *OAuthManager) clearUserFlows(ctx context.Context, userID, serverID string) {
	// Clear shared persistent flows across replicas when an MCPOAuthFlowStore is active.
	if m.flowStore != nil {
		_ = m.flowStore.DeleteUserFlows(ctx, userID, serverID)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, flow := range m.flows {
		// Drop only flows belonging to this disconnecting user and server.
		if flow.userID == userID && flow.serverID == serverID {
			delete(m.flows, k)
		}
	}
}

// bestEffortRevoke attempts RFC 7009 revocation using the token's stored revoke URL or discovered metadata.
func (m *OAuthManager) bestEffortRevoke(ctx context.Context, serverID string, tok *OAuthToken) {
	// Skip revocation when no stored token existed.
	if tok == nil || (tok.RefreshToken == "" && tok.AccessToken == "") {
		return
	}
	revokeURL := strings.TrimSpace(tok.RevokeURL)
	// Fall back to in-memory discovery cache when older stored tokens omitted revoke_url.
	if revokeURL == "" {
		revokeURL = m.lookupRevocationURL(serverID)
	}
	// Skip revocation cleanly when no revocation_endpoint is advertised or outbound policy denies it.
	if revokeURL == "" || checkOutboundURL(revokeURL, m.urlChecker) != nil {
		return
	}
	m.sendRevocationRequest(ctx, revokeURL, tok)
}

// lookupRevocationURL reads a previously discovered RFC 7009 revocation_endpoint for serverID.
func (m *OAuthManager) lookupRevocationURL(serverID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.servers[serverID]
	// Return empty when the server has not completed discovery or lacks a revocation endpoint.
	if entry == nil || entry.discovered == nil {
		return ""
	}
	return strings.TrimSpace(entry.discovered.AuthServer.RevocationEndpoint)
}

// sendRevocationRequest posts a best-effort RFC 7009 token revocation form without failing disconnect on errors.
func (m *OAuthManager) sendRevocationRequest(ctx context.Context, revokeURL string, tok *OAuthToken) {
	form := url.Values{}
	// Prefer revoking refresh_token when present so associated access tokens are invalidated too.
	if tok.RefreshToken != "" {
		form.Set("token", tok.RefreshToken)
		form.Set("token_type_hint", "refresh_token")
	} else {
		form.Set("token", tok.AccessToken)
		form.Set("token_type_hint", "access_token")
	}
	client := RegisteredClient{ClientID: tok.ClientID, ClientSecret: tok.ClientSecret, TokenEndpointAuthMethod: tok.AuthMethod}
	authHeader := attachClientAuth(form, client)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Attach HTTP Basic client auth only for confidential client_secret_basic clients.
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := m.httpClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
}

// isTokenFresh reports whether tok is non-expiring or remains valid beyond oauthRefreshLeeway.
func isTokenFresh(tok *OAuthToken, now time.Time) bool {
	// Treat zero ExpiresAt as a non-expiring access token.
	if tok.ExpiresAt.IsZero() {
		return true
	}
	// Proactively refresh shortly before expiry so in-flight MCP calls do not race expiration.
	return tok.ExpiresAt.After(now.Add(oauthRefreshLeeway))
}

// resolveFlowRedirectURI chooses an explicit oauth.redirectUrl override or falls back to the request-derived callback URI.
func resolveFlowRedirectURI(spec *agentir.MCPOAuthSpec, fallback string) (string, error) {
	chosen := derefTrimmed(spec.RedirectURL)
	// Derive callback URI from the incoming request origin when no static redirectUrl was configured.
	if chosen == "" {
		chosen = strings.TrimSpace(fallback)
	}
	if _, err := validateHTTPURL(chosen); err != nil {
		return "", &OAuthValidationError{Message: fmt.Sprintf("invalid OAuth redirect URI: %v", err)}
	}
	return chosen, nil
}

// resolveFlowScopes selects explicit request scopes, then WWW-Authenticate hint, then YAML config, then PRM scopes.
func resolveFlowScopes(reqScopes []string, spec *agentir.MCPOAuthSpec, wwwAuthHint string, prm *ProtectedResourceMetadata) []string {
	// Prefer per-request scope overrides when supplied on POST /mcp/{server}/oauth/start.
	if cleaned := cleanScopes(reqScopes); len(cleaned) > 0 {
		return cleaned
	}
	// Honor scopes configured declaratively in mcp/<name>.yaml next.
	if spec != nil {
		if cleaned := cleanScopes(spec.Scopes); len(cleaned) > 0 {
			return cleaned
		}
	}
	// Fall back to any scope parameter advertised on a 401 WWW-Authenticate header.
	if challengeScope := ParseWWWAuthenticateScope(wwwAuthHint); challengeScope != "" {
		return splitScopes(challengeScope)
	}
	// Use scopes_supported from RFC 9728 Protected Resource Metadata as a final discovery fallback.
	if prm != nil && len(prm.ScopesSupported) > 0 {
		return cleanScopes(prm.ScopesSupported)
	}
	return nil
}

// buildAuthorizationURL constructs the OAuth 2.1 authorization URL with PKCE S256 and RFC 8707 resource parameters.
func buildAuthorizationURL(endpoint, clientID, redirectURI, state, verifier, resource string, scopes []string) (string, error) {
	u, err := validateHTTPURL(endpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", computePKCES256(verifier))
	q.Set("code_challenge_method", "S256")
	// Include RFC 8707 resource indicator so the authorization server scopes the grant to this MCP server.
	if resource != "" {
		q.Set("resource", resource)
	}
	// Include space-delimited scope parameter only when non-empty.
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// buildCallbackResult formats the secret-free callback summary returned after code exchange.
func buildCallbackResult(flow pendingOAuthFlow, tok *OAuthToken) OAuthCallbackResult {
	var exp *time.Time
	// Populate ExpiresAt only when the token carries a non-zero expiration timestamp.
	if !tok.ExpiresAt.IsZero() {
		t := tok.ExpiresAt.UTC()
		exp = &t
	}
	return OAuthCallbackResult{
		Server:    flow.serverID,
		UserID:    flow.userID,
		Connected: true,
		ExpiresAt: exp,
		Scopes:    splitScopes(tok.Scope),
		ReturnURL: flow.returnURL,
	}
}

// newOAuthRequiredError creates a standardized actionable OAuthRequiredError for serverID.
func newOAuthRequiredError(serverID, reason string) *OAuthRequiredError {
	return &OAuthRequiredError{
		ServerID:   serverID,
		StartPath:  fmt.Sprintf("/mcp/%s/oauth/start", serverID),
		StatusPath: "/mcp/oauth/status",
		Reason:     reason,
	}
}

// cleanScopes trims whitespace and drops blank scope entries while preserving order.
func cleanScopes(raw []string) []string {
	var out []string
	for _, s := range raw {
		// Ignore empty or whitespace-only scope items.
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// splitScopes splits a space-delimited OAuth scope string into a non-empty slice.
func splitScopes(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	return strings.Fields(trimmed)
}

// computePKCES256 returns the RFC 7636 base64url-encoded SHA-256 challenge for verifier.
func computePKCES256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// randomURLSafeToken generates nBytes of cryptographic randomness encoded as unpadded base64url.
func randomURLSafeToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	// Fail closed if the OS CSPRNG cannot supply full entropy.
	if _, err := rand.Read(buf); err != nil {
		return "", &OAuthUpstreamError{Message: fmt.Sprintf("generate random oauth state: %v", err)}
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// randomPKCEVerifier generates length uniform characters from oauthPKCEAlphabet using crypto/rand.
func randomPKCEVerifier(length int) (string, error) {
	maxIdx := big.NewInt(int64(len(oauthPKCEAlphabet)))
	out := make([]byte, length)
	for i := range out {
		n, err := rand.Int(rand.Reader, maxIdx)
		// Abort flow startup if cryptographic randomness is unavailable.
		if err != nil {
			return "", &OAuthUpstreamError{Message: fmt.Sprintf("generate pkce verifier: %v", err)}
		}
		out[i] = oauthPKCEAlphabet[n.Int64()]
	}
	return string(out), nil
}
