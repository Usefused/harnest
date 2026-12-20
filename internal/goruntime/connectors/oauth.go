// In-memory OAuth 2.0 dynamic client registration, PKCE flow state, and token refresh management.
package connectors

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// oauthFlow stores one pending browser authorization handshake until callback consumption or expiry.
type oauthFlow struct {
	clientID     string
	clientSecret string
	codeVerifier string
	sessionID    string
	redirectURI  string
	expiresAt    time.Time
}

// oauthSession stores live OAuth credentials in process memory keyed by an opaque HttpOnly cookie ID.
type oauthSession struct {
	accessToken  string
	refreshToken string
	expiresAt    time.Time
	auth         *fusedAuthClient
}

// connected reports whether sessionID maps to an unexpired or refreshable OAuth session.
func (s *service) connected(sessionID string) bool {
	// Empty cookie values never match an active session.
	if sessionID == "" {
		return false
	}
	now := s.cfg.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[sessionID]
	// Missing sessions are disconnected.
	if sess == nil {
		return false
	}
	// A session remains usable while its access token is fresh or a refresh token can rotate it.
	if sess.expiresAt.After(now) {
		return true
	}
	return sess.refreshToken != ""
}

// redirectURI derives the OAuth callback URL from the served local origin without static configuration.
func (s *service) redirectURI(r *http.Request) string {
	return fmt.Sprintf("%s://%s%s", requestScheme(r), requestNetloc(r), oauthCallbackPath)
}

// authorizeURL dynamically registers a temporary client, builds a PKCE consent URL, and records the flow.
func (s *service) authorizeURL(ctx context.Context, redirectURI, sessionID string) (string, error) {
	clientID, clientSecret, err := s.registerClient(ctx, redirectURI, "Harnest Studio")
	// Abort login startup if dynamic client registration with the Engine fails.
	if err != nil {
		return "", err
	}
	auth, err := s.newAuthClient(redirectURI, clientID, clientSecret)
	// Fail closed if the configured Engine URL is not a valid absolute issuer.
	if err != nil {
		return "", err
	}
	state, err := tokenURLSafe(24)
	// Never initiate an OAuth flow without cryptographic state entropy.
	if err != nil {
		return "", err
	}
	authReq, err := auth.authorizeURL(s.scopes, state)
	// Propagate PKCE verifier generation errors cleanly.
	if err != nil {
		return "", err
	}
	err = s.recordFlow(state, oauthFlow{
		clientID:     clientID,
		clientSecret: clientSecret,
		codeVerifier: authReq.CodeVerifier,
		sessionID:    sessionID,
		redirectURI:  redirectURI,
		expiresAt:    s.cfg.Now().Add(flowTTL),
	})
	// Surface pending-login cap overflows before redirecting the browser.
	if err != nil {
		return "", err
	}
	return authReq.URL, nil
}

// recordFlow prunes stale flows and inserts a new pending flow if below maxPendingFlows.
func (s *service) recordFlow(state string, flow oauthFlow) error {
	now := s.cfg.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, existing := range s.flows {
		// Reclaim expired flows before enforcing the bounded capacity limit.
		if !existing.expiresAt.After(now) {
			delete(s.flows, k)
		}
	}
	// Cap concurrent pending logins at maxPendingFlows so process memory stays bounded.
	if len(s.flows) >= maxPendingFlows {
		return &connectorError{msg: "Too many pending Fused logins"}
	}
	s.flows[state] = flow
	return nil
}

// completeAuthorization consumes a one-time OAuth state, exchanges the code, and binds the session.
func (s *service) completeAuthorization(ctx context.Context, code, state, redirectURI, sessionID string) error {
	flow, ok := s.popFlow(state)
	// Missing state means the callback is forged, stale, or replayed; fail closed.
	if !ok {
		return &connectorError{msg: "OAuth state is missing or already consumed"}
	}
	// Verify expiry, callback URI, and browser session binding before exchanging the authorization code.
	if err := s.validateFlow(flow, redirectURI, sessionID); err != nil {
		return err
	}
	auth, err := s.newAuthClient(redirectURI, flow.clientID, flow.clientSecret)
	// Propagate issuer configuration errors cleanly.
	if err != nil {
		return err
	}
	tokens, err := auth.exchangeCode(ctx, code, flow.codeVerifier)
	// Surface token-exchange rejections without persisting partial session state.
	if err != nil {
		return err
	}
	ttlSeconds := maxInt(tokens.ExpiresIn, 1)
	s.mu.Lock()
	s.sessions[sessionID] = &oauthSession{
		accessToken:  tokens.AccessToken,
		refreshToken: tokens.RefreshToken,
		expiresAt:    s.cfg.Now().Add(time.Duration(ttlSeconds) * time.Second),
		auth:         auth,
	}
	s.mu.Unlock()
	return nil
}

// popFlow atomically retrieves and removes a pending OAuth flow by state token.
func (s *service) popFlow(state string) (oauthFlow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	flow, ok := s.flows[state]
	// Delete unconditionally on hit so a state token can only be redeemed once.
	if ok {
		delete(s.flows, state)
	}
	return flow, ok
}

// validateFlow enforces TTL, exact redirectURI match, and originating browser cookie ownership.
func (s *service) validateFlow(flow oauthFlow, redirectURI, sessionID string) error {
	// Reject flows that outlived the 10-minute consent window.
	if !flow.expiresAt.After(s.cfg.Now()) {
		return &connectorError{msg: "OAuth flow expired or belongs to another browser"}
	}
	// Reject callbacks delivered to a different host or port than registered.
	if flow.redirectURI != redirectURI {
		return &connectorError{msg: "OAuth flow expired or belongs to another browser"}
	}
	// When start bound a browser session cookie, require the callback to carry the same cookie.
	if flow.sessionID != "" && flow.sessionID != sessionID {
		return &connectorError{msg: "OAuth flow expired or belongs to another browser"}
	}
	return nil
}

// disconnect forgets the browser's OAuth session and any pending flows started by that session.
func (s *service) disconnect(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, sessionID)
	for key, flow := range s.flows {
		// Drop pending login handshakes owned by the disconnecting browser session.
		if flow.sessionID == sessionID {
			delete(s.flows, key)
		}
	}
}

// requireToken returns a fresh access token for sessionID, rotating expired grants when refreshable.
func (s *service) requireToken(ctx context.Context, sessionID string) (string, error) {
	now := s.cfg.Now()
	s.mu.Lock()
	sess := s.sessions[sessionID]
	// Reject missing or empty sessions with a reconnect instruction.
	if sess == nil || sess.accessToken == "" {
		s.mu.Unlock()
		return "", &connectorError{msg: "connect your Fused workspace first"}
	}
	tok := sess.accessToken
	expired := !sess.expiresAt.After(now)
	s.mu.Unlock()
	// Fast path: return the live access token without acquiring refreshMu.
	if !expired {
		return tok, nil
	}
	return s.refreshSession(ctx, sess)
}

// refreshSession serializes access-token rotation so concurrent requests refresh an expired grant once.
func (s *service) refreshSession(ctx context.Context, sess *oauthSession) (string, error) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	s.mu.Lock()
	// Return immediately if an earlier waiter already rotated the expired token.
	if sess.expiresAt.After(s.cfg.Now()) {
		tok := sess.accessToken
		s.mu.Unlock()
		return tok, nil
	}
	refreshToken := sess.refreshToken
	auth := sess.auth
	s.mu.Unlock()

	// Cannot rotate without both a refresh token and the bound OAuth client credentials.
	if refreshToken == "" || auth == nil {
		return "", &connectorError{msg: "Fused session expired; reconnect your workspace"}
	}
	tokens, err := auth.refresh(ctx, refreshToken)
	// Map any refresh rejection into a clean workspace-reconnect prompt, matching v0.5.1.
	if err != nil {
		return "", &connectorError{msg: "Fused session expired; reconnect your workspace"}
	}
	return s.storeRefreshedTokens(sess, tokens), nil
}

// storeRefreshedTokens updates sess in place with a freshly rotated token response.
func (s *service) storeRefreshedTokens(sess *oauthSession, tokens tokenResponse) string {
	ttlSeconds := maxInt(tokens.ExpiresIn, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	sess.accessToken = tokens.AccessToken
	// Retain the existing refresh token when the server does not issue a replacement.
	if tokens.RefreshToken != "" {
		sess.refreshToken = tokens.RefreshToken
	}
	sess.expiresAt = s.cfg.Now().Add(time.Duration(ttlSeconds) * time.Second)
	return sess.accessToken
}

// registerClient requests temporary loopback-bound client credentials from POST /oauth/register.
func (s *service) registerClient(ctx context.Context, redirectURI, name string) (string, string, error) {
	regCtx, cancel := context.WithTimeout(ctx, registerTimeout)
	defer cancel()

	payload, err := json.Marshal(map[string]any{
		"name":         name,
		"redirect_uri": redirectURI,
		"scopes":       s.scopes,
	})
	// Guard against unexpected serialization errors.
	if err != nil {
		return "", "", &connectorError{msg: fmt.Sprintf("encode OAuth registration: %v", err)}
	}
	req, err := http.NewRequestWithContext(regCtx, http.MethodPost, s.engineURL+"/oauth/register", bytes.NewReader(payload))
	// Guard against invalid Engine URLs before making network calls.
	if err != nil {
		return "", "", &connectorError{msg: fmt.Sprintf("build OAuth registration request: %v", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	// Surface network or timeout errors as connectorError so callers receive HTTP 502.
	if err != nil {
		return "", "", &connectorError{msg: fmt.Sprintf("Fused OAuth client registration failed: %v", err)}
	}
	defer resp.Body.Close()
	return decodeRegistrationResponse(resp)
}

// decodeRegistrationResponse validates the HTTP status and client_id/client_secret pair from /oauth/register.
func decodeRegistrationResponse(resp *http.Response) (string, string, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	// Fail closed if the registration body cannot be read completely.
	if err != nil {
		return "", "", &connectorError{msg: fmt.Sprintf("read OAuth registration response: %v", err)}
	}
	// Report the exact upstream HTTP status code on registration failures, matching v0.5.1.
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", "", &connectorError{msg: fmt.Sprintf("Fused OAuth client registration failed (%d)", resp.StatusCode)}
	}
	var parsed struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	// Reject non-JSON registration responses before inspecting credentials.
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", "", &connectorError{msg: "Fused OAuth registration returned invalid JSON"}
	}
	// Both client_id and client_secret are required to authenticate the token exchange.
	if parsed.ClientID == "" || parsed.ClientSecret == "" {
		return "", "", &connectorError{msg: "Fused OAuth registration returned incomplete client credentials"}
	}
	return parsed.ClientID, parsed.ClientSecret, nil
}

// newAuthClient constructs a fusedAuthClient sharing the service's configured HTTP client.
func (s *service) newAuthClient(redirectURI, clientID, clientSecret string) (*fusedAuthClient, error) {
	return newFusedAuthClient(fusedAuthConfig{
		issuer:       s.engineURL,
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURI:  redirectURI,
		httpClient:   s.client,
	})
}

// newAdminClient constructs a fusedAdminClient authenticated with accessToken.
func (s *service) newAdminClient(accessToken string) (*fusedAdminClient, error) {
	return newFusedAdminClient(fusedAdminConfig{
		engineURL:   s.engineURL,
		accessToken: accessToken,
		httpClient:  s.client,
	})
}

// tokenURLSafe returns an unpadded base64url token backed by nBytes of cryptographic randomness.
func tokenURLSafe(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	// Abort if the OS CSPRNG cannot supply full entropy.
	if _, err := rand.Read(buf); err != nil {
		return "", &connectorError{msg: fmt.Sprintf("generate random token: %v", err)}
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// maxInt returns the larger of a and b.
func maxInt(a, b int) int {
	// Keep the floor value when a is smaller.
	if a < b {
		return b
	}
	return a
}
