// OAuth 2.0 authorization-code + PKCE client for Fused Engine authentication.
package connectors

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
	"strings"
)

// pkceAlphabet lists RFC 7636 unreserved characters permitted in PKCE verifiers.
const pkceAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"

// fusedAuthError represents an OAuth 2.0 error envelope returned by the Fused authorization server.
type fusedAuthError struct {
	errCode     string
	description string
	status      int
}

// Error prefers the human-readable OAuth error_description over the machine error code, matching v0.5.1.
func (e *fusedAuthError) Error() string {
	// Surface the detailed provider explanation whenever one was supplied.
	if e.description != "" {
		return e.description
	}
	return e.errCode
}

// fusedAuthConfig holds connection parameters for one registered temporary Fused OAuth client.
type fusedAuthConfig struct {
	issuer       string
	clientID     string
	clientSecret string
	redirectURI  string
	httpClient   *http.Client
}

// authorizeRequest bundles the browser redirect URL with its state and PKCE verifier.
type authorizeRequest struct {
	URL          string
	State        string
	CodeVerifier string
}

// tokenResponse captures a successful OAuth 2.0 token endpoint grant from Fused.
type tokenResponse struct {
	AccessToken  string
	TokenType    string
	ExpiresIn    int
	Scope        string
	RefreshToken string
}

// rawTokenResponse decodes the wire JSON fields returned by POST /oauth/token.
type rawTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
	RefreshToken string `json:"refresh_token"`
}

// rawAuthErrorEnvelope decodes best-effort OAuth 2.0 error responses from non-2xx replies.
type rawAuthErrorEnvelope struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// fusedAuthClient performs OAuth 2.0 authorization, token exchange, refresh, and revocation against Fused.
type fusedAuthClient struct {
	issuer       string
	clientID     string
	clientSecret string
	redirectURI  string
	httpClient   *http.Client
}

// newFusedAuthClient validates the issuer URL and constructs an OAuth 2.0 client.
func newFusedAuthClient(cfg fusedAuthConfig) (*fusedAuthClient, error) {
	// Require an absolute HTTP(S) issuer so endpoint path joins stay unambiguous.
	if !hasHTTPScheme(cfg.issuer) {
		return nil, &validationError{msg: "FusedAuthClient issuer must be an absolute URL"}
	}
	hc := cfg.httpClient
	// Fall back to a default HTTP client when none was injected.
	if hc == nil {
		hc = &http.Client{}
	}
	return &fusedAuthClient{
		issuer:       strings.TrimRight(cfg.issuer, "/"),
		clientID:     cfg.clientID,
		clientSecret: cfg.clientSecret,
		redirectURI:  cfg.redirectURI,
		httpClient:   hc,
	}, nil
}

// hasHTTPScheme reports whether raw begins with http:// or https://.
func hasHTTPScheme(raw string) bool {
	// Permit plain HTTP for loopback test harnesses alongside production HTTPS origins.
	if strings.HasPrefix(raw, "http://") {
		return true
	}
	return strings.HasPrefix(raw, "https://")
}

// authorizeURL generates a fresh PKCE S256 verifier/challenge pair and builds the Fused consent URL.
func (c *fusedAuthClient) authorizeURL(scopes []string, state string) (authorizeRequest, error) {
	// Mint a random state token when the caller did not supply one explicitly.
	if state == "" {
		generatedState, err := randomPKCEString(32)
		// Abort login initiation if cryptographic randomness is unavailable.
		if err != nil {
			return authorizeRequest{}, err
		}
		state = generatedState
	}
	verifier, err := randomPKCEString(64)
	// Never proceed with a predictable PKCE code verifier.
	if err != nil {
		return authorizeRequest{}, err
	}
	params := url.Values{}
	params.Set("response_type", "code")
	params.Set("client_id", c.clientID)
	params.Set("redirect_uri", c.redirectURI)
	params.Set("scope", strings.Join(scopes, " "))
	params.Set("state", state)
	params.Set("code_challenge", pkceChallenge(verifier))
	params.Set("code_challenge_method", "S256")
	return authorizeRequest{
		URL:          c.issuer + "/oauth/authorize?" + params.Encode(),
		State:        state,
		CodeVerifier: verifier,
	}, nil
}

// exchangeCode exchanges an authorization code and PKCE verifier for access and refresh tokens.
func (c *fusedAuthClient) exchangeCode(ctx context.Context, code, codeVerifier string) (tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", c.redirectURI)
	form.Set("code_verifier", codeVerifier)
	return c.requestToken(ctx, form)
}

// refresh rotates an expired access token using a previously issued refresh token.
func (c *fusedAuthClient) refresh(ctx context.Context, refreshToken string) (tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	return c.requestToken(ctx, form)
}

// requestToken posts form-encoded grant parameters to /oauth/token and validates the token payload.
func (c *fusedAuthClient) requestToken(ctx context.Context, form url.Values) (tokenResponse, error) {
	var raw rawTokenResponse
	// Propagate OAuth error envelopes or transport failures directly.
	if err := c.postForm(ctx, "/oauth/token", form, &raw); err != nil {
		return tokenResponse{}, err
	}
	// Reject malformed 2xx responses missing access_token so empty credentials are never stored.
	if raw.AccessToken == "" {
		return tokenResponse{}, &connectorError{msg: "Fused OAuth token response omitted access_token"}
	}
	tokenType := raw.TokenType
	// Default token_type to Bearer matching v0.5.1 TokenResponse.from_dict.
	if tokenType == "" {
		tokenType = "Bearer"
	}
	return tokenResponse{
		AccessToken:  raw.AccessToken,
		TokenType:    tokenType,
		ExpiresIn:    raw.ExpiresIn,
		Scope:        raw.Scope,
		RefreshToken: raw.RefreshToken,
	}, nil
}

// prepareClientAuth configures HTTP Basic credentials for confidential clients or form client_id for public clients.
func (c *fusedAuthClient) prepareClientAuth(form url.Values) string {
	// Confidential dynamic clients authenticate with client_secret_basic without duplicating client_id in form data.
	if c.clientSecret != "" {
		raw := c.clientID + ":" + c.clientSecret
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(raw))
	}
	// Public PKCE clients identify themselves via client_id in the form body when absent.
	if form.Get("client_id") == "" {
		form.Set("client_id", c.clientID)
	}
	return ""
}

// postForm executes a form-urlencoded POST against the Fused OAuth server and decodes any JSON reply.
func (c *fusedAuthClient) postForm(ctx context.Context, path string, form url.Values, out any) error {
	authHeader := c.prepareClientAuth(form)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.issuer+path, strings.NewReader(form.Encode()))
	// Guard against malformed endpoint URLs before dialing.
	if err != nil {
		return &connectorError{msg: fmt.Sprintf("build Fused OAuth request: %v", err)}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Attach HTTP Basic authentication only when confidential client credentials are active.
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := c.httpClient.Do(req)
	// Surface upstream connection failures as 502-mapped connector errors rather than internal panics.
	if err != nil {
		return &connectorError{msg: fmt.Sprintf("Fused OAuth request failed: %v", err)}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	// Fail closed if the upstream response stream terminates mid-read.
	if err != nil {
		return &connectorError{msg: fmt.Sprintf("read Fused OAuth response: %v", err)}
	}
	// Map non-2xx OAuth responses into fusedAuthError envelopes.
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return decodeAuthError(resp.StatusCode, body)
	}
	// Endpoints like token revocation expect no JSON response payload.
	if out == nil {
		return nil
	}
	// Guard against truncated or non-JSON 2xx responses from upstream proxies.
	if err := json.Unmarshal(body, out); err != nil {
		return &connectorError{msg: "Fused OAuth server returned invalid JSON"}
	}
	return nil
}

// decodeAuthError extracts an RFC 6749 error envelope from a non-2xx body with a server_error fallback.
func decodeAuthError(status int, body []byte) error {
	var payload rawAuthErrorEnvelope
	_ = json.Unmarshal(body, &payload)
	code := payload.Error
	// Default non-JSON or unlabeled upstream failures to server_error, matching v0.5.1.
	if code == "" {
		code = "server_error"
	}
	return &fusedAuthError{
		errCode:     code,
		description: payload.ErrorDescription,
		status:      status,
	}
}

// randomPKCEString draws length uniform characters from pkceAlphabet using crypto/rand.
func randomPKCEString(length int) (string, error) {
	maxIdx := big.NewInt(int64(len(pkceAlphabet)))
	out := make([]byte, length)
	for i := range out {
		n, err := rand.Int(rand.Reader, maxIdx)
		// Fail closed if the OS entropy source fails.
		if err != nil {
			return "", &connectorError{msg: fmt.Sprintf("read random bytes: %v", err)}
		}
		out[i] = pkceAlphabet[n.Int64()]
	}
	return string(out), nil
}

// pkceChallenge computes the unpadded base64url SHA-256 S256 challenge for a PKCE code verifier.
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
