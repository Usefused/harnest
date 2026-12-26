// Package llm implements a native Google Vertex AI Gemini client with bearer/ADC/service-account authentication.
package llm

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// vertexTokenRefreshBuffer refreshes cached OAuth2 access tokens 60s before reported expiry.
	vertexTokenRefreshBuffer = 60 * time.Second
	// vertexDefaultTokenTTL caches tokens without expires_in for 55 minutes.
	vertexDefaultTokenTTL = 55 * time.Minute
)

func init() {
	factory := func(cfg ModelConfig, hc *http.Client) (Client, error) {
		return NewVertexClient(cfg, hc), nil
	}
	RegisterModelProvider("vertex", factory)
	RegisterModelProvider("vertex_ai", factory)
}

// vertexTokenCache stores a mutex-guarded OAuth2 access token and its refresh deadline.
type vertexTokenCache struct {
	mu          sync.Mutex
	accessToken string
	expiresAt   time.Time
}

// VertexClient invokes Vertex AI generateContent and streamGenerateContent endpoints.
type VertexClient struct {
	cfg        ModelConfig
	httpClient *http.Client
	now        func() time.Time
	tokenCache vertexTokenCache
}

// NewVertexClient constructs a VertexClient using hc or a default streaming HTTP client.
func NewVertexClient(cfg ModelConfig, hc *http.Client) *VertexClient {
	// Default to a generous timeout suited for streaming model completions.
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	return &VertexClient{cfg: cfg, httpClient: hc, now: time.Now}
}

// clock returns the current UTC time via c.now or time.Now when unset.
func (c *VertexClient) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// Stream calls Vertex AI streamGenerateContent (or decodes JSON generateContent) and emits canonical events.
func (c *VertexClient) Stream(ctx context.Context, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	cfg := mergeVertexConfig(c.cfg, req.Model)
	token, err := c.resolveBearerToken(ctx, cfg)
	// Abort early if no bearer token or Google credentials could be resolved.
	if err != nil {
		return StreamResult{}, err
	}
	endpoint := buildVertexEndpoint(cfg, true)
	req.Model = cfg
	resp, err := doJSONWithRetry(ctx, c.httpClient, cfg, func() (*http.Request, error) {
		return newVertexRequest(ctx, endpoint, token, req)
	})
	// Propagate terminal HTTP or retry errors cleanly.
	if err != nil {
		return StreamResult{}, err
	}
	defer resp.Body.Close()
	return decodeVertexResponse(resp, emit)
}

// GenerateContent calls the non-streaming Vertex AI generateContent endpoint.
func (c *VertexClient) GenerateContent(ctx context.Context, req StreamRequest) (StreamResult, error) {
	cfg := mergeVertexConfig(c.cfg, req.Model)
	token, err := c.resolveBearerToken(ctx, cfg)
	// Abort early if authentication cannot be established.
	if err != nil {
		return StreamResult{}, err
	}
	endpoint := buildVertexEndpoint(cfg, false)
	req.Model = cfg
	resp, err := doJSONWithRetry(ctx, c.httpClient, cfg, func() (*http.Request, error) {
		return newVertexRequest(ctx, endpoint, token, req)
	})
	if err != nil {
		return StreamResult{}, err
	}
	defer resp.Body.Close()
	return decodeVertexJSON(resp.Body, nil)
}

// newVertexRequest builds an authenticated Vertex AI POST request carrying the Gemini payload map.
func newVertexRequest(ctx context.Context, endpoint, token string, req StreamRequest) (*http.Request, error) {
	httpReq, err := newJSONRequest(endpoint, token, req.Model.Headers, nil)
	if err != nil {
		return nil, err
	}
	return finalizeRequestWithLifecycle(ctx, req.Model, httpReq, buildGeminiPayloadMap(req))
}

// mergeVertexConfig overlays per-request fields onto client defaults for Vertex AI.
func mergeVertexConfig(base, reqCfg ModelConfig) ModelConfig {
	out := reqCfg
	out.BaseURL = firstNonEmpty(reqCfg.BaseURL, base.BaseURL)
	out.Model = firstNonEmpty(reqCfg.Model, base.Model)
	out.APIKey = firstNonEmpty(reqCfg.APIKey, base.APIKey)
	out.VertexProject = firstNonEmpty(reqCfg.VertexProject, base.VertexProject)
	out.VertexLocation = firstNonEmpty(reqCfg.VertexLocation, base.VertexLocation)
	out.CredentialsFile = firstNonEmpty(reqCfg.CredentialsFile, base.CredentialsFile)
	return out
}

// buildVertexEndpoint constructs the regional Vertex AI Gemini generateContent or streamGenerateContent URL.
func buildVertexEndpoint(cfg ModelConfig, stream bool) string {
	location := firstNonEmpty(cfg.VertexLocation, firstNonEmpty(strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_LOCATION")), "us-central1"))
	project := firstNonEmpty(cfg.VertexProject, strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT")))
	base := strings.TrimRight(cfg.BaseURL, "/")
	// Fall back to the canonical regional Vertex AI endpoint when BaseURL is unset.
	if base == "" {
		base = fmt.Sprintf("https://%s-aiplatform.googleapis.com", location)
	}
	model := strings.TrimPrefix(cfg.Model, "models/")
	action := ":generateContent"
	if stream {
		action = ":streamGenerateContent?alt=sse"
	}
	return fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s%s", base, url.PathEscape(project), url.PathEscape(location), url.PathEscape(model), action)
}

// resolveBearerToken resolves and caches a Vertex AI OAuth2 access token across calls on this client.
func (c *VertexClient) resolveBearerToken(ctx context.Context, cfg ModelConfig) (string, error) {
	// Caller-supplied bearer tokens bypass the exchange cache.
	if tok := explicitVertexToken(cfg); tok != "" {
		return tok, nil
	}
	now := c.clock()
	c.tokenCache.mu.Lock()
	defer c.tokenCache.mu.Unlock()
	// Reuse the cached access token while it remains outside the refresh buffer window.
	if c.tokenCache.accessToken != "" && now.Before(c.tokenCache.expiresAt) {
		return c.tokenCache.accessToken, nil
	}
	tok, expiresIn, err := fetchVertexOAuthToken(ctx, cfg, c.httpClient)
	if err != nil {
		return "", err
	}
	ttl := vertexTokenTTL(expiresIn)
	// Cache only tokens that remain valid past the refresh safety margin.
	if ttl > 0 {
		c.tokenCache.accessToken = tok
		c.tokenCache.expiresAt = now.Add(ttl)
	}
	return tok, nil
}

// explicitVertexToken returns a caller-supplied bearer token from ModelConfig or environment override.
func explicitVertexToken(cfg ModelConfig) string {
	if tok := strings.TrimSpace(cfg.APIKey); tok != "" {
		return tok
	}
	return strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_ACCESS_TOKEN"))
}

// vertexTokenTTL converts OAuth2 expires_in seconds into a cache TTL with a 60s refresh buffer.
func vertexTokenTTL(expiresIn int) time.Duration {
	// Default to 55 minutes when the token endpoint omits expires_in.
	if expiresIn <= 0 {
		return vertexDefaultTokenTTL
	}
	ttl := time.Duration(expiresIn)*time.Second - vertexTokenRefreshBuffer
	if ttl < 0 {
		return 0
	}
	return ttl
}

// resolveVertexBearerToken resolves a Bearer token without reusing a persistent client cache.
func resolveVertexBearerToken(ctx context.Context, cfg ModelConfig, hc *http.Client) (string, error) {
	if tok := explicitVertexToken(cfg); tok != "" {
		return tok, nil
	}
	tok, _, err := fetchVertexOAuthToken(ctx, cfg, hc)
	return tok, err
}

// fetchVertexOAuthToken obtains a token from credentials JSON or GCE_METADATA_HOST when explicitly set.
func fetchVertexOAuthToken(ctx context.Context, cfg ModelConfig, hc *http.Client) (string, int, error) {
	credsPath := firstNonEmpty(cfg.CredentialsFile, strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")))
	if credsPath != "" {
		return loadTokenFromCredentialsFile(ctx, credsPath, hc)
	}
	// Query GCE metadata only when GCE_METADATA_HOST is explicitly set so offline tests never stall.
	if metaHost := strings.TrimSpace(os.Getenv("GCE_METADATA_HOST")); metaHost != "" {
		return fetchGCEMetadataToken(ctx, metaHost, hc)
	}
	return "", 0, fmt.Errorf("vertex ai requires APIKey bearer token, GOOGLE_OAUTH_ACCESS_TOKEN, or GOOGLE_APPLICATION_CREDENTIALS")
}

// googleCredsFile models the supported fields of a Google ADC or service-account JSON file.
type googleCredsFile struct {
	Type         string `json:"type"`
	AccessToken  string `json:"access_token"`
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
	TokenURI     string `json:"token_uri"`
}

// loadTokenFromCredentialsFile extracts a static token, exchanges a service-account JWT, or refreshes authorized_user ADC.
func loadTokenFromCredentialsFile(ctx context.Context, path string, hc *http.Client) (string, int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", 0, fmt.Errorf("read google credentials file: %w", err)
	}
	var creds googleCredsFile
	if err := json.Unmarshal(raw, &creds); err != nil {
		return "", 0, fmt.Errorf("parse google credentials file: %w", err)
	}
	// Return pre-issued access_token directly when present in local/test credential files.
	if strings.TrimSpace(creds.AccessToken) != "" {
		return strings.TrimSpace(creds.AccessToken), 0, nil
	}
	switch creds.Type {
	case "service_account":
		return exchangeServiceAccountJWT(ctx, creds, hc)
	case "authorized_user":
		return exchangeAuthorizedUserToken(ctx, creds, hc)
	default:
		return "", 0, fmt.Errorf("unsupported google credentials type %q", creds.Type)
	}
}

// exchangeAuthorizedUserToken exchanges an ADC authorized_user refresh_token for an OAuth2 access token.
func exchangeAuthorizedUserToken(ctx context.Context, creds googleCredsFile, hc *http.Client) (string, int, error) {
	if strings.TrimSpace(creds.ClientID) == "" || strings.TrimSpace(creds.ClientSecret) == "" || strings.TrimSpace(creds.RefreshToken) == "" {
		return "", 0, fmt.Errorf("authorized_user credentials require client_id, client_secret, and refresh_token")
	}
	tokenURI := firstNonEmpty(creds.TokenURI, "https://oauth2.googleapis.com/token")
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {creds.ClientID},
		"client_secret": {creds.ClientSecret},
		"refresh_token": {creds.RefreshToken},
	}
	return postOAuthTokenForm(ctx, tokenURI, form, hc)
}

// exchangeServiceAccountJWT signs an RS256 JWT assertion and exchanges it for a Google OAuth2 bearer token.
func exchangeServiceAccountJWT(ctx context.Context, creds googleCredsFile, hc *http.Client) (string, int, error) {
	tokenURI := firstNonEmpty(creds.TokenURI, "https://oauth2.googleapis.com/token")
	assertion, err := signServiceAccountJWT(creds.ClientEmail, creds.PrivateKey, tokenURI, time.Now())
	if err != nil {
		return "", 0, err
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	return postOAuthTokenForm(ctx, tokenURI, form, hc)
}

// postOAuthTokenForm submits a URL-encoded OAuth2 token request and parses access_token + expires_in.
func postOAuthTokenForm(ctx context.Context, tokenURI string, form url.Values, hc *http.Client) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("exchange vertex oauth token: %w", err)
	}
	defer resp.Body.Close()
	return parseOAuthTokenResponse(resp)
}

// fetchGCEMetadataToken requests an access token from GCE_METADATA_HOST using the required Metadata-Flavor header.
func fetchGCEMetadataToken(ctx context.Context, metaHost string, hc *http.Client) (string, int, error) {
	base := strings.TrimRight(metaHost, "/")
	// Prepend http:// when GCE_METADATA_HOST supplies a bare host:port as in standard GCE environments.
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	endpoint := base + "/computeMetadata/v1/instance/service-accounts/default/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("fetch gce metadata token: %w", err)
	}
	defer resp.Body.Close()
	return parseOAuthTokenResponse(resp)
}

// parseOAuthTokenResponse decodes an OAuth2 token endpoint response body and verifies status 2xx.
func parseOAuthTokenResponse(resp *http.Response) (string, int, error) {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("vertex oauth token exchange failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || strings.TrimSpace(out.AccessToken) == "" {
		return "", 0, fmt.Errorf("vertex oauth response missing access_token")
	}
	return strings.TrimSpace(out.AccessToken), out.ExpiresIn, nil
}

// signServiceAccountJWT signs a short-lived RS256 OAuth2 JWT assertion for Vertex AI scope.
func signServiceAccountJWT(email, pemKey, audience string, now time.Time) (string, error) {
	priv, err := parseRSAPrivateKey(pemKey)
	if err != nil {
		return "", err
	}
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{
		"iss":   email,
		"scope": "https://www.googleapis.com/auth/cloud-platform",
		"aud":   audience,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	unsigned := hdr + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign vertex jwt: %w", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// parseRSAPrivateKey decodes a PKCS#8 or PKCS#1 PEM-encoded RSA private key.
func parseRSAPrivateKey(pemKey string) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode([]byte(pemKey))
	if blk == nil {
		return nil, fmt.Errorf("invalid PEM private key in google credentials")
	}
	if key, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		if rsaKey, ok := key.(*rsa.PrivateKey); ok {
			return rsaKey, nil
		}
		return nil, fmt.Errorf("google credentials private key is not RSA")
	}
	return x509.ParsePKCS1PrivateKey(blk.Bytes)
}

// decodeVertexResponse handles SSE streams and non-streaming JSON generateContent responses.
func decodeVertexResponse(resp *http.Response, emit contract.EmitFunc) (StreamResult, error) {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		return decodeVertexJSON(resp.Body, emit)
	}
	acc := &geminiAccumulator{emit: emit}
	if err := readSSE(resp.Body, acc.handleFrame); err != nil {
		return StreamResult{}, err
	}
	return acc.result(), nil
}

// decodeVertexJSON parses a single non-streaming Vertex AI GenerateContentResponse payload.
func decodeVertexJSON(r io.Reader, emit contract.EmitFunc) (StreamResult, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return StreamResult{}, err
	}
	acc := &geminiAccumulator{emit: emit}
	if err := acc.handleFrame(sseFrame{Data: string(raw)}); err != nil {
		return StreamResult{}, err
	}
	return acc.result(), nil
}
