// Package mcp implements RFC 9728 Protected Resource Metadata and RFC 8414 / OIDC Authorization Server Metadata discovery.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"harnest.dev/harnest/internal/agentir"
)

const maxOAuthMetadataBytes = 256 * 1024

// ProtectedResourceMetadata models the subset of RFC 9728 metadata needed for MCP OAuth discovery.
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource,omitempty"`
	AuthorizationServers   []string `json:"authorization_servers,omitempty"`
	ScopesSupported        []string `json:"scopes_supported,omitempty"`
	BearerMethodsSupported []string `json:"bearer_methods_supported,omitempty"`
}

// AuthorizationServerMetadata models RFC 8414 / OIDC discovery metadata for OAuth 2.1 + PKCE flows.
type AuthorizationServerMetadata struct {
	Issuer                        string   `json:"issuer,omitempty"`
	AuthorizationEndpoint         string   `json:"authorization_endpoint"`
	TokenEndpoint                 string   `json:"token_endpoint"`
	RegistrationEndpoint          string   `json:"registration_endpoint,omitempty"`
	RevocationEndpoint            string   `json:"revocation_endpoint,omitempty"`
	ScopesSupported               []string `json:"scopes_supported,omitempty"`
	CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported,omitempty"`
	TokenEndpointAuthMethods      []string `json:"token_endpoint_auth_methods_supported,omitempty"`
}

// discoveredOAuthMetadata pairs resolved AuthorizationServerMetadata with optional ProtectedResourceMetadata hints.
type discoveredOAuthMetadata struct {
	AuthServer AuthorizationServerMetadata
	Resource   *ProtectedResourceMetadata
}

// ParseWWWAuthenticateResourceMetadata extracts the resource_metadata URL parameter from a Bearer WWW-Authenticate header.
func ParseWWWAuthenticateResourceMetadata(header string) string {
	return parseWWWAuthenticateParam(header, "resource_metadata")
}

// ParseWWWAuthenticateScope extracts the optional scope parameter from a Bearer WWW-Authenticate header.
func ParseWWWAuthenticateScope(header string) string {
	return parseWWWAuthenticateParam(header, "scope")
}

// parseWWWAuthenticateParam scans a WWW-Authenticate Bearer challenge for a named quoted or token parameter.
func parseWWWAuthenticateParam(header, targetKey string) string {
	trimmed := strings.TrimSpace(header)
	// Ignore empty headers or non-Bearer challenges.
	if trimmed == "" || !containsBearerScheme(trimmed) {
		return ""
	}
	lowerTarget := strings.ToLower(targetKey)
	rest := trimmed
	for rest != "" {
		key, val, next, ok := nextAuthChallengeParam(rest)
		// Stop scanning when no further key=value pairs remain.
		if !ok {
			return ""
		}
		// Match parameter names case-insensitively per RFC 9110 auth-param rules.
		if strings.ToLower(key) == lowerTarget {
			return strings.TrimSpace(val)
		}
		rest = next
	}
	return ""
}

// containsBearerScheme reports whether header contains a case-insensitive Bearer challenge token.
func containsBearerScheme(header string) bool {
	lower := strings.ToLower(header)
	return strings.HasPrefix(lower, "bearer ") || strings.Contains(lower, ", bearer ")
}

// nextAuthChallengeParam parses the next key=value (quoted or unquoted) auth parameter from rest.
func nextAuthChallengeParam(rest string) (key, val, next string, ok bool) {
	eq := strings.IndexByte(rest, '=')
	// Abort when no key=value separator exists in the remaining header text.
	if eq < 0 {
		return "", "", "", false
	}
	key = extractParamKey(rest[:eq])
	afterEq := strings.TrimLeft(rest[eq+1:], " \t")
	// Parse quoted-string values supporting escaped characters inside quotes.
	if strings.HasPrefix(afterEq, `"`) {
		val, next = readQuotedParam(afterEq[1:])
		return key, val, next, key != ""
	}
	val, next = readTokenParam(afterEq)
	return key, val, next, key != ""
}

// extractParamKey takes the rightmost token preceding '=' after commas or scheme keywords.
func extractParamKey(prefix string) string {
	cleaned := strings.TrimRight(prefix, " \t")
	idx := strings.LastIndexAny(cleaned, " ,\t")
	// Return the trailing identifier segment after any comma or "Bearer " scheme prefix.
	if idx >= 0 {
		return strings.TrimSpace(cleaned[idx+1:])
	}
	return strings.TrimSpace(cleaned)
}

// readQuotedParam reads characters until the closing unescaped quote and returns the unescaped value plus remainder.
func readQuotedParam(src string) (string, string) {
	var b strings.Builder
	escaped := false
	for i := 0; i < len(src); i++ {
		ch := src[i]
		// Preserve escaped literal characters inside RFC 9110 quoted-strings.
		if escaped {
			b.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		// Terminate on the closing double-quote and skip trailing comma/whitespace.
		if ch == '"' {
			return b.String(), strings.TrimLeft(src[i+1:], " ,\t")
		}
		b.WriteByte(ch)
	}
	return b.String(), ""
}

// readTokenParam reads an unquoted auth-param token up to the next comma or whitespace.
func readTokenParam(src string) (string, string) {
	idx := strings.IndexAny(src, ", \t")
	// Return the full remaining string when this is the final parameter.
	if idx < 0 {
		return src, ""
	}
	return src[:idx], strings.TrimLeft(src[idx+1:], " ,\t")
}

// discoverOAuthMetadata resolves AuthorizationServerMetadata using explicit spec overrides or RFC 9728 + RFC 8414 discovery.
func discoverOAuthMetadata(
	ctx context.Context,
	hc *http.Client,
	checker func(string) error,
	serverURL string,
	oauthSpec *agentir.MCPOAuthSpec,
	wwwAuthHint string,
) (discoveredOAuthMetadata, error) {
	authOverride := derefTrimmed(oauthSpec.AuthorizationURL)
	tokenOverride := derefTrimmed(oauthSpec.TokenURL)
	regOverride := derefTrimmed(oauthSpec.RegistrationURL)

	// Bypass network discovery entirely when both authorizationUrl and tokenUrl are explicitly configured.
	if authOverride != "" && tokenOverride != "" {
		meta := AuthorizationServerMetadata{
			AuthorizationEndpoint: authOverride,
			TokenEndpoint:         tokenOverride,
			RegistrationEndpoint:  regOverride,
		}
		if err := validateDiscoveredAuthMeta(meta, checker); err != nil {
			return discoveredOAuthMetadata{}, err
		}
		return discoveredOAuthMetadata{AuthServer: meta}, nil
	}
	return runFullOAuthDiscovery(ctx, hc, checker, serverURL, authOverride, tokenOverride, regOverride, wwwAuthHint)
}

// runFullOAuthDiscovery executes RFC 9728 PRM discovery followed by RFC 8414 / OIDC ASM discovery and applies overrides.
func runFullOAuthDiscovery(
	ctx context.Context,
	hc *http.Client,
	checker func(string) error,
	serverURL, authOverride, tokenOverride, regOverride, wwwAuthHint string,
) (discoveredOAuthMetadata, error) {
	prm, err := discoverProtectedResourceMetadata(ctx, hc, checker, serverURL, wwwAuthHint)
	// Abort immediately when URLChecker or network policy denies a discovered PRM endpoint.
	if err != nil {
		return discoveredOAuthMetadata{}, err
	}
	issuer, err := resolveIssuerFromPRM(serverURL, prm)
	if err != nil {
		return discoveredOAuthMetadata{}, err
	}
	asm, err := discoverAuthServerMetadata(ctx, hc, checker, issuer)
	// Propagate discovery or URL policy errors when required endpoints could not be located.
	if err != nil {
		return discoveredOAuthMetadata{}, err
	}
	asm = applyAuthMetaOverrides(asm, authOverride, tokenOverride, regOverride)
	if err := validateDiscoveredAuthMeta(asm, checker); err != nil {
		return discoveredOAuthMetadata{}, err
	}
	return discoveredOAuthMetadata{AuthServer: asm, Resource: prm}, nil
}

// discoverProtectedResourceMetadata probes WWW-Authenticate hint, path-scoped RFC 9728, and root RFC 9728 endpoints.
func discoverProtectedResourceMetadata(
	ctx context.Context,
	hc *http.Client,
	checker func(string) error,
	serverURL, wwwAuthHint string,
) (*ProtectedResourceMetadata, error) {
	candidates := buildPRMCandidateURLs(serverURL, wwwAuthHint)
	for _, candidate := range candidates {
		// Enforce URLChecker strictly before fetching any candidate metadata URL (especially WWW-Authenticate hints).
		if err := checkOutboundURL(candidate, checker); err != nil {
			return nil, &OAuthUpstreamError{Message: fmt.Sprintf("oauth protected resource metadata blocked: %v", err)}
		}
		var prm ProtectedResourceMetadata
		found, err := fetchOAuthMetadataJSON(ctx, hc, candidate, &prm)
		// Surface hard transport/JSON errors only if none of the standard candidates succeed? Keep probing on 404/405.
		if err != nil {
			continue
		}
		// Accept the first valid PRM document advertising at least one authorization server or resource.
		if found && (len(prm.AuthorizationServers) > 0 || prm.Resource != "") {
			return &prm, nil
		}
	}
	return nil, nil
}

// buildPRMCandidateURLs returns ordered RFC 9728 candidate URLs: WWW-Authenticate hint, path-scoped, then root.
func buildPRMCandidateURLs(serverURL, wwwAuthHint string) []string {
	var out []string
	// Probe the server-advertised WWW-Authenticate resource_metadata URL first per RFC 9728 / MCP spec.
	if hint := ParseWWWAuthenticateResourceMetadata(wwwAuthHint); hint != "" {
		out = append(out, hint)
	}
	parsed, err := url.Parse(strings.TrimSpace(serverURL))
	// Skip derived well-known URLs if serverURL could not be parsed cleanly.
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return out
	}
	origin := parsed.Scheme + "://" + parsed.Host
	trimmedPath := strings.Trim(parsed.Path, "/")
	// Include RFC 9728 path-scoped well-known URL when the MCP server is mounted under a non-root path.
	if trimmedPath != "" {
		out = appendUniqueURL(out, origin+"/.well-known/oauth-protected-resource/"+trimmedPath)
	}
	out = appendUniqueURL(out, origin+"/.well-known/oauth-protected-resource")
	return out
}

// resolveIssuerFromPRM selects the primary authorization server issuer from PRM or falls back to the MCP server origin.
func resolveIssuerFromPRM(serverURL string, prm *ProtectedResourceMetadata) (string, error) {
	// Prefer the first authorization server advertised in RFC 9728 Protected Resource Metadata.
	if prm != nil && len(prm.AuthorizationServers) > 0 {
		first := strings.TrimSpace(prm.AuthorizationServers[0])
		if first != "" {
			return first, nil
		}
	}
	parsed, err := validateHTTPURL(serverURL)
	if err != nil {
		return "", &OAuthUpstreamError{Message: fmt.Sprintf("derive oauth issuer from mcp url: %v", err)}
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

// discoverAuthServerMetadata probes RFC 8414 and OIDC discovery endpoints for issuer.
func discoverAuthServerMetadata(
	ctx context.Context,
	hc *http.Client,
	checker func(string) error,
	issuer string,
) (AuthorizationServerMetadata, error) {
	candidates, err := buildASMCandidateURLs(issuer)
	if err != nil {
		return AuthorizationServerMetadata{}, &OAuthUpstreamError{Message: fmt.Sprintf("invalid oauth issuer %q: %v", issuer, err)}
	}
	for _, candidate := range candidates {
		// Enforce URLChecker before contacting any authorization server metadata endpoint.
		if err := checkOutboundURL(candidate, checker); err != nil {
			return AuthorizationServerMetadata{}, &OAuthUpstreamError{Message: fmt.Sprintf("oauth authorization server metadata blocked: %v", err)}
		}
		var asm AuthorizationServerMetadata
		found, fetchErr := fetchOAuthMetadataJSON(ctx, hc, candidate, &asm)
		// Keep trying OIDC fallbacks when a candidate returns 404 or non-JSON.
		if fetchErr != nil || !found {
			continue
		}
		// Accept the first metadata document supplying both authorization and token endpoints.
		if strings.TrimSpace(asm.AuthorizationEndpoint) != "" && strings.TrimSpace(asm.TokenEndpoint) != "" {
			return asm, nil
		}
	}
	return AuthorizationServerMetadata{}, &OAuthUpstreamError{Message: fmt.Sprintf("could not discover OAuth 2.1 authorization server metadata for %s", issuer)}
}

// buildASMCandidateURLs returns RFC 8414 path-insertion and OIDC fallback discovery URLs for issuer.
func buildASMCandidateURLs(issuer string) ([]string, error) {
	parsed, err := validateHTTPURL(issuer)
	if err != nil {
		return nil, err
	}
	origin := parsed.Scheme + "://" + parsed.Host
	trimmedPath := strings.Trim(parsed.Path, "/")
	// Include path-scoped RFC 8414 and OIDC variants first when the issuer contains a tenant path.
	if trimmedPath != "" {
		return []string{
			origin + "/.well-known/oauth-authorization-server/" + trimmedPath,
			origin + "/.well-known/openid-configuration/" + trimmedPath,
			origin + "/" + trimmedPath + "/.well-known/openid-configuration",
			origin + "/.well-known/oauth-authorization-server",
			origin + "/.well-known/openid-configuration",
		}, nil
	}
	return []string{
		origin + "/.well-known/oauth-authorization-server",
		origin + "/.well-known/openid-configuration",
	}, nil
}

// applyAuthMetaOverrides overlays any explicit authorizationUrl, tokenUrl, or registrationUrl from YAML onto discovered metadata.
func applyAuthMetaOverrides(meta AuthorizationServerMetadata, authURL, tokenURL, regURL string) AuthorizationServerMetadata {
	// Honor explicit authorizationUrl override when supplied.
	if authURL != "" {
		meta.AuthorizationEndpoint = authURL
	}
	// Honor explicit tokenUrl override when supplied.
	if tokenURL != "" {
		meta.TokenEndpoint = tokenURL
	}
	// Honor explicit registrationUrl override when supplied.
	if regURL != "" {
		meta.RegistrationEndpoint = regURL
	}
	return meta
}

// validateDiscoveredAuthMeta enforces valid HTTP(S) endpoints, URLChecker policy, and PKCE S256 support.
func validateDiscoveredAuthMeta(meta AuthorizationServerMetadata, checker func(string) error) error {
	// Validate authorization endpoint syntax (browser-visited URL; still must be http/https without userinfo).
	if _, err := validateHTTPURL(meta.AuthorizationEndpoint); err != nil {
		return &OAuthUpstreamError{Message: fmt.Sprintf("invalid oauth authorization_endpoint: %v", err)}
	}
	// Enforce URLChecker on server-dialed token_endpoint.
	if err := checkOutboundURL(meta.TokenEndpoint, checker); err != nil {
		return &OAuthUpstreamError{Message: fmt.Sprintf("oauth token_endpoint rejected: %v", err)}
	}
	// Enforce URLChecker on optional registration_endpoint when present.
	if strings.TrimSpace(meta.RegistrationEndpoint) != "" {
		if err := checkOutboundURL(meta.RegistrationEndpoint, checker); err != nil {
			return &OAuthUpstreamError{Message: fmt.Sprintf("oauth registration_endpoint rejected: %v", err)}
		}
	}
	// Enforce OAuth 2.1 PKCE S256 support whenever the server advertises supported challenge methods.
	if len(meta.CodeChallengeMethodsSupported) > 0 && !slices.Contains(meta.CodeChallengeMethodsSupported, "S256") {
		return &OAuthUpstreamError{Message: "authorization server does not support required PKCE S256 code challenge method"}
	}
	return nil
}

// fetchOAuthMetadataJSON performs a bounded HTTP GET for one well-known metadata JSON document.
func fetchOAuthMetadataJSON(ctx context.Context, hc *http.Client, targetURL string, out any) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	// Treat 404/405/400 as a clean discovery miss so fallback well-known URLs are tried.
	if resp.StatusCode != http.StatusOK {
		return false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthMetadataBytes))
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return false, err
	}
	return true, nil
}

// appendUniqueURL appends candidate to list only when non-empty and not already present.
func appendUniqueURL(list []string, candidate string) []string {
	// Avoid redundant HTTP probes against duplicate candidate URLs.
	if candidate == "" || slices.Contains(list, candidate) {
		return list
	}
	return append(list, candidate)
}
