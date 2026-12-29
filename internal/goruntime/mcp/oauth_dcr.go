// Package mcp implements RFC 7591 Dynamic Client Registration and static OAuth client credential resolution.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	"harnest.dev/harnest/internal/agentir"
)

const maxOAuthDCRResponseBytes = 256 * 1024

// RegisteredClient holds resolved static or dynamically registered OAuth 2.1 client credentials.
type RegisteredClient struct {
	ClientID                string
	ClientSecret            string
	TokenEndpointAuthMethod string
	RedirectURI             string
}

// resolveOAuthClient returns static client credentials from spec or performs cached RFC 7591 dynamic client registration.
func (m *OAuthManager) resolveOAuthClient(
	ctx context.Context,
	entry *oauthServerEntry,
	meta AuthorizationServerMetadata,
	redirectURI string,
) (RegisteredClient, error) {
	// Prefer statically configured clientId (with optional clientSecretEnv) over dynamic registration.
	if entry.spec.OAuth != nil && derefTrimmed(entry.spec.OAuth.ClientID) != "" {
		return resolveStaticOAuthClient(entry.serverID, entry.spec.OAuth, meta, redirectURI)
	}
	// Reuse a previously registered dynamic client for this (serverID, redirectURI) pair.
	if cached, ok := m.getCachedDCR(entry, redirectURI); ok {
		return cached, nil
	}
	regURL := strings.TrimSpace(meta.RegistrationEndpoint)
	// Require a registration endpoint when clientId is omitted from declarative config.
	if regURL == "" {
		return RegisteredClient{}, &OAuthUpstreamError{
			Message: fmt.Sprintf("MCP server %q requires oauth.clientId because authorization server does not advertise registration_endpoint", entry.serverID),
		}
	}
	// Enforce URLChecker on the dynamic client registration endpoint before dialing.
	if err := checkOutboundURL(regURL, m.urlChecker); err != nil {
		return RegisteredClient{}, &OAuthUpstreamError{Message: fmt.Sprintf("oauth dynamic client registration blocked: %v", err)}
	}
	client, err := registerDynamicOAuthClient(ctx, m.httpClient, regURL, entry.serverID, redirectURI)
	if err != nil {
		return RegisteredClient{}, err
	}
	m.putCachedDCR(entry, redirectURI, client)
	return client, nil
}

// resolveStaticOAuthClient builds client credentials from declarative clientId and optional clientSecretEnv.
func resolveStaticOAuthClient(serverID string, spec *agentir.MCPOAuthSpec, meta AuthorizationServerMetadata, redirectURI string) (RegisteredClient, error) {
	clientID := derefTrimmed(spec.ClientID)
	secretEnv := derefTrimmed(spec.ClientSecretEnv)
	// Treat static clients without clientSecretEnv as public PKCE clients.
	if secretEnv == "" {
		return RegisteredClient{
			ClientID:                clientID,
			TokenEndpointAuthMethod: "none",
			RedirectURI:             redirectURI,
		}, nil
	}
	secret := strings.TrimSpace(os.Getenv(secretEnv))
	// Fail clearly when a declared confidential client secret environment variable is unset.
	if secret == "" {
		return RegisteredClient{}, &OAuthValidationError{
			Message: fmt.Sprintf("missing required OAuth client secret environment variable %q for MCP server %q", secretEnv, serverID),
		}
	}
	return RegisteredClient{
		ClientID:                clientID,
		ClientSecret:            secret,
		TokenEndpointAuthMethod: selectStaticSecretAuthMethod(meta.TokenEndpointAuthMethods),
		RedirectURI:             redirectURI,
	}, nil
}

// selectStaticSecretAuthMethod chooses client_secret_post when the AS advertises only form-post secret auth, defaulting to Basic.
func selectStaticSecretAuthMethod(supported []string) string {
	// Honor servers advertising client_secret_post without client_secret_basic per RFC 8414.
	if len(supported) > 0 && !slices.Contains(supported, "client_secret_basic") && slices.Contains(supported, "client_secret_post") {
		return "client_secret_post"
	}
	return "client_secret_basic"
}

// getCachedDCR fetches a cached RFC 7591 client registration for redirectURI under m.mu.
func (m *OAuthManager) getCachedDCR(entry *oauthServerEntry, redirectURI string) (RegisteredClient, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	client, ok := entry.dcrClients[redirectURI]
	return client, ok
}

// putCachedDCR stores a completed RFC 7591 client registration for reuse across subsequent user logins.
func (m *OAuthManager) putCachedDCR(entry *oauthServerEntry, redirectURI string, client RegisteredClient) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Initialize the registration cache lazily per server entry.
	if entry.dcrClients == nil {
		entry.dcrClients = make(map[string]RegisteredClient)
	}
	entry.dcrClients[redirectURI] = client
}

// registerDynamicOAuthClient posts an RFC 7591 client registration payload and parses the returned credentials.
func registerDynamicOAuthClient(ctx context.Context, hc *http.Client, regURL, serverID, redirectURI string) (RegisteredClient, error) {
	body, err := json.Marshal(map[string]any{
		"client_name":                "Harnest MCP Client (" + serverID + ")",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	if err != nil {
		return RegisteredClient{}, &OAuthUpstreamError{Message: fmt.Sprintf("encode oauth registration request: %v", err)}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, regURL, bytes.NewReader(body))
	if err != nil {
		return RegisteredClient{}, &OAuthUpstreamError{Message: fmt.Sprintf("build oauth registration request: %v", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return RegisteredClient{}, &OAuthUpstreamError{Message: fmt.Sprintf("oauth dynamic client registration failed: %v", err)}
	}
	defer resp.Body.Close()
	return decodeDCRResponse(resp, redirectURI)
}

// decodeDCRResponse validates an RFC 7591 registration response and determines its effective token auth method.
func decodeDCRResponse(resp *http.Response, redirectURI string) (RegisteredClient, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthDCRResponseBytes))
	if err != nil {
		return RegisteredClient{}, &OAuthUpstreamError{Message: fmt.Sprintf("read oauth registration response: %v", err)}
	}
	// Reject non-2xx registration replies without echoing raw upstream bodies that may contain details.
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return RegisteredClient{}, &OAuthUpstreamError{Message: fmt.Sprintf("oauth dynamic client registration failed (%d)", resp.StatusCode)}
	}
	var parsed struct {
		ClientID                string `json:"client_id"`
		ClientSecret            string `json:"client_secret"`
		TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return RegisteredClient{}, &OAuthUpstreamError{Message: "oauth dynamic client registration returned invalid JSON"}
	}
	// A registered client cannot start an authorization flow without a non-empty client_id.
	if strings.TrimSpace(parsed.ClientID) == "" {
		return RegisteredClient{}, &OAuthUpstreamError{Message: "oauth dynamic client registration omitted client_id"}
	}
	method := strings.TrimSpace(parsed.TokenEndpointAuthMethod)
	// Infer client_secret_basic when the server issued a client_secret without naming an explicit auth method.
	if method == "" {
		if parsed.ClientSecret != "" {
			method = "client_secret_basic"
		} else {
			method = "none"
		}
	}
	return RegisteredClient{
		ClientID:                strings.TrimSpace(parsed.ClientID),
		ClientSecret:            parsed.ClientSecret,
		TokenEndpointAuthMethod: method,
		RedirectURI:             redirectURI,
	}, nil
}
