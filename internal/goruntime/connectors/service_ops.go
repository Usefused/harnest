// Domain operations for listing, deploying, resolving, minting tokens, and building MCP specs.
package connectors

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"harnest.dev/harnest/internal/agentir"
)

// nonAlnumEnvPattern matches runs of characters outside uppercase ASCII letters and digits.
var nonAlnumEnvPattern = regexp.MustCompile(`[^A-Z0-9]+`)

// connectorError signals an upstream Fused Auth/Admin or configuration error without leaking secrets.
type connectorError struct {
	msg string
}

// Error returns the sanitized connector failure description.
func (e *connectorError) Error() string {
	return e.msg
}

// validationError signals a caller input validation error mapped to HTTP 400.
type validationError struct {
	msg string
}

// Error returns the caller validation message.
func (e *validationError) Error() string {
	return e.msg
}

// connectorResult carries a resolved MCP endpoint, env-var reference, and optional one-time token.
type connectorResult struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	TokenEnv string `json:"tokenEnv"`
	Token    string `json:"token"`
}

// serversResponse is the JSON wire envelope for /servers and /servers/{name}/versions.
type serversResponse struct {
	Items []serverWireItem `json:"items"`
	Total int              `json:"total"`
}

// servicesResponse is the JSON wire envelope for /services.
type servicesResponse struct {
	Items []workspaceServiceItem `json:"items"`
}

// operationsResponse is the JSON wire envelope for /services/{service_id}/operations.
type operationsResponse struct {
	Items []serviceOperationItem `json:"items"`
}

// tokenResultPayload is the JSON wire envelope for POST /token.
type tokenResultPayload struct {
	Token    string `json:"token"`
	TokenEnv string `json:"tokenEnv"`
}

// servers lists deployed MCP server versions from the Fused Engine with pagination.
func (s *service) servers(ctx context.Context, sessionID string, limit, offset int) (serversResponse, error) {
	admin, err := s.authenticatedAdmin(ctx, sessionID)
	// Propagate session expiry or configuration failures before querying GraphQL.
	if err != nil {
		return serversResponse{}, err
	}
	listed, total, err := admin.listServers(ctx, limit, offset)
	// Surface upstream GraphQL or HTTP errors directly.
	if err != nil {
		return serversResponse{}, err
	}
	items := make([]serverWireItem, 0, len(listed))
	for _, srv := range listed {
		items = append(items, projectServerWireItem(srv))
	}
	return serversResponse{Items: items, Total: total}, nil
}

// versions lists immutable versions of one named MCP server by filtering the bounded server listing.
func (s *service) versions(ctx context.Context, name, sessionID string, limit, offset int) (serversResponse, error) {
	listed, err := s.servers(ctx, sessionID, serverListLimit, 0)
	// Propagate upstream listing errors directly.
	if err != nil {
		return serversResponse{}, err
	}
	matches := make([]serverWireItem, 0, len(listed.Items))
	for _, item := range listed.Items {
		// Keep only server entries belonging to the requested server family name.
		if item.Name == name {
			matches = append(matches, item)
		}
	}
	return serversResponse{
		Items: sliceServerItems(matches, offset, limit),
		Total: len(matches),
	}, nil
}

// sliceServerItems returns a bounds-safe page slice of items that always encodes as a non-nil JSON array.
func sliceServerItems(items []serverWireItem, offset, limit int) []serverWireItem {
	// Clamp negative offsets to zero so callers cannot trigger slice-bounds panics.
	if offset < 0 {
		offset = 0
	}
	// Return an empty slice when the offset starts past the end or limit requests zero items.
	if offset >= len(items) || limit <= 0 {
		return []serverWireItem{}
	}
	end := offset + limit
	// Clamp the upper slice bound to the available item count.
	if end > len(items) {
		end = len(items)
	}
	return items[offset:end]
}

// services lists workspace services available for binding into a new Engine-hosted MCP server.
func (s *service) services(ctx context.Context, sessionID string) (servicesResponse, error) {
	admin, err := s.authenticatedAdmin(ctx, sessionID)
	// Propagate session or token refresh failures directly.
	if err != nil {
		return servicesResponse{}, err
	}
	items, err := admin.listServices(ctx)
	// Propagate GraphQL failures directly.
	if err != nil {
		return servicesResponse{}, err
	}
	return servicesResponse{Items: items}, nil
}

// operations lists one workspace service's operations for per-operation allowlisting.
func (s *service) operations(ctx context.Context, sessionID, serviceID, version string) (operationsResponse, error) {
	admin, err := s.authenticatedAdmin(ctx, sessionID)
	// Propagate session or token refresh failures directly.
	if err != nil {
		return operationsResponse{}, err
	}
	items, err := admin.listServiceOperations(ctx, serviceID, version)
	// Propagate Registry proxy failures directly.
	if err != nil {
		return operationsResponse{}, err
	}
	return operationsResponse{Items: items}, nil
}

// addExisting resolves a pinned active MCP server version URL and mints an execution token when needed.
func (s *service) addExisting(ctx context.Context, sessionID, name, version, tokenName string) (connectorResult, error) {
	endpoint, err := s.pinnedURL(ctx, sessionID, name, version)
	// Abort before minting an execution token if the version is missing or inactive.
	if err != nil {
		return connectorResult{}, err
	}
	tok, err := s.generateToken(ctx, sessionID, name, tokenName)
	// Surface token issuance errors before persisting any project changes.
	if err != nil {
		return connectorResult{}, err
	}
	return connectorResult{
		Name:     name,
		URL:      endpoint,
		TokenEnv: tokenEnv(name),
		Token:    tok,
	}, nil
}

// create deploys a new Engine-hosted MCP server from structured service selections and mints its token.
func (s *service) create(ctx context.Context, sessionID string, req createRequest) (connectorResult, error) {
	// Reject empty service bindings defensively even if called outside HTTP validation.
	if len(req.Services) == 0 {
		return connectorResult{}, &validationError{msg: "select at least one workspace service"}
	}
	admin, err := s.authenticatedAdmin(ctx, sessionID)
	// Propagate session or refresh failures before attempting deployment.
	if err != nil {
		return connectorResult{}, err
	}
	deployed, err := admin.deployServer(ctx, buildMCPConfig(req.Name, req.Description, req.Services))
	// Surface Engine deployment errors directly.
	if err != nil {
		return connectorResult{}, err
	}
	endpoint, err := urlFromServer(deployed)
	// Fail closed if the deployed server omitted usable transport URLs.
	if err != nil {
		return connectorResult{}, err
	}
	tok, err := s.generateToken(ctx, sessionID, deployed.Name, req.effectiveTokenName())
	// Propagate token-issuance failures cleanly.
	if err != nil {
		return connectorResult{}, err
	}
	return connectorResult{
		Name:     deployed.Name,
		URL:      endpoint,
		TokenEnv: tokenEnv(deployed.Name),
		Token:    tok,
	}, nil
}

// token mints a fresh execution token for an already-deployed MCP server by name.
func (s *service) token(ctx context.Context, sessionID, name, tokenName string) (tokenResultPayload, error) {
	tok, err := s.generateToken(ctx, sessionID, name, tokenName)
	// Propagate upstream Admin or session errors directly.
	if err != nil {
		return tokenResultPayload{}, err
	}
	return tokenResultPayload{
		Token:    tok,
		TokenEnv: tokenEnv(name),
	}, nil
}

// generateToken mints a 7-day execution token unless the server's token env var is already set or conflicted.
func (s *service) generateToken(ctx context.Context, sessionID, name, tokenName string) (string, error) {
	// Skip minting when the developer's environment already defines this server's token variable.
	if envValue(s.cfg.Getenv, tokenEnv(name)) != "" {
		return "", nil
	}
	admin, err := s.authenticatedAdmin(ctx, sessionID)
	// Propagate session or refresh failures before calling app-tokens.
	if err != nil {
		return "", err
	}
	ttl := tokenTTLSeconds
	minted, err := admin.generateToken(ctx, name, appTokenPayload{
		Name:      tokenName,
		ExpiresIn: &ttl,
	})
	// Gracefully fall back to referencing the env var when a live token with this label already exists.
	if err != nil {
		var adminErr *fusedAdminError
		// An unrecoverable existing token conflict is non-fatal in v0.5.1 and yields an empty one-time token.
		if errors.As(err, &adminErr) && adminErr.code == "app_token_name_conflict" {
			return "", nil
		}
		return "", err
	}
	return minted.Token, nil
}

// pinnedURL resolves the exact, active immutable MCP version endpoint from the server listing.
func (s *service) pinnedURL(ctx context.Context, sessionID, name, version string) (string, error) {
	listed, err := s.servers(ctx, sessionID, serverListLimit, 0)
	// Propagate upstream server-listing failures directly.
	if err != nil {
		return "", err
	}
	return activeEndpoint(listed.Items, name, version)
}

// activeEndpoint returns the address of the one active version with this name.
func activeEndpoint(items []serverWireItem, name, version string) (string, error) {
	var active []serverWireItem
	for _, item := range items {
		// Match only active versions carrying both the exact server name and version string.
		if item.Name == name && item.Version == version && item.Active {
			active = append(active, item)
		}
	}
	// Require a unique active version so inactive or ambiguous builds cannot be bound.
	if len(active) != 1 {
		return "", &connectorError{msg: fmt.Sprintf("MCP version %s@%s is missing, ambiguous, or inactive", name, version)}
	}
	return urlFromWireItem(active[0], name, version)
}

// authenticatedAdmin obtains a live access token for sessionID and builds a fusedAdminClient.
func (s *service) authenticatedAdmin(ctx context.Context, sessionID string) (*fusedAdminClient, error) {
	accessToken, err := s.requireToken(ctx, sessionID)
	// Propagate missing or expired session errors directly.
	if err != nil {
		return nil, err
	}
	return s.newAdminClient(accessToken)
}

// projectServerWireItem converts an Admin mcpServer into the exact v0.5.1 browser wire item.
func projectServerWireItem(item mcpServer) serverWireItem {
	var urls *mcpTransportURLs
	// Copy transport URLs when present; preserve nil so JSON emits `"transport_urls": null`.
	if item.TransportURLs != nil {
		copied := *item.TransportURLs
		urls = &copied
	}
	return serverWireItem{
		ID:            item.ID,
		Name:          item.Name,
		Version:       item.Version,
		Active:        derefBool(item.Active),
		Stable:        derefBool(item.Stable),
		TransportURLs: urls,
	}
}

// derefBool returns *v when non-nil or false when nil.
func derefBool(v *bool) bool {
	// Treat omitted nullable GraphQL booleans as false, matching Python `bool(None)`.
	if v == nil {
		return false
	}
	return *v
}

// urlFromWireItem selects versioned_streamable_http over streamable_http for a listed server version.
func urlFromWireItem(item serverWireItem, name, version string) (string, error) {
	// Reject server entries that omitted the transport_urls object.
	if item.TransportURLs == nil {
		return "", &connectorError{msg: fmt.Sprintf("MCP version %s@%s omitted transport_urls", name, version)}
	}
	chosen := firstNonEmpty(item.TransportURLs.VersionedStreamableHTTP, item.TransportURLs.StreamableHTTP)
	// Reject server entries where neither versioned nor family streamable HTTP URLs are populated.
	if chosen == "" {
		return "", &connectorError{msg: fmt.Sprintf("MCP version %s@%s returned no usable endpoint", name, version)}
	}
	return chosen, nil
}

// urlFromServer selects versioned_streamable_http over streamable_http for a newly deployed server.
func urlFromServer(server mcpServer) (string, error) {
	// Reject deployed servers that omitted transport_urls altogether.
	if server.TransportURLs == nil {
		return "", &connectorError{msg: "deployed MCP server omitted transport URLs"}
	}
	chosen := firstNonEmpty(server.TransportURLs.VersionedStreamableHTTP, server.TransportURLs.StreamableHTTP)
	// Reject deployed servers without a streamable HTTP endpoint.
	if chosen == "" {
		return "", &connectorError{msg: "deployed MCP server returned no usable endpoint"}
	}
	return chosen, nil
}

// tokenEnv derives the collision-resistant HARNEST_MCP_<NAME>_TOKEN variable name without storing secrets.
func tokenEnv(name string) string {
	sanitized := strings.Trim(nonAlnumEnvPattern.ReplaceAllString(strings.ToUpper(name), "_"), "_")
	return "HARNEST_MCP_" + sanitized + "_TOKEN"
}

// buildMCPConfig constructs a declarative `kind: mcp` payload matching v0.5.1 _mcp_config.
func buildMCPConfig(name, description string, services []createServiceRef) map[string]any {
	desc := strings.TrimSpace(description)
	// Fall back to the server name because the Fused Engine rejects blank MCP descriptions.
	if desc == "" {
		desc = name
	}
	svcMap := make(map[string]any, len(services))
	for _, svc := range services {
		svcMap[svc.Slug] = buildServiceSelection(svc)
	}
	return map[string]any{
		"apiVersion":  "fused/v1",
		"kind":        "mcp",
		"name":        name,
		"version":     "1.0.0",
		"description": desc,
		"bucket":      "default",
		"services":    svcMap,
	}
}

// buildServiceSelection emits select_all or a narrowed operation list for one bound workspace service.
func buildServiceSelection(svc createServiceRef) map[string]any {
	// Collapse an empty operation allowlist back to select_all, matching v0.5.1 _service_selection.
	if svc.isSelectAll() || len(svc.Operations) == 0 {
		return map[string]any{"version": svc.Version, "select_all": true}
	}
	ops := append([]string(nil), svc.Operations...)
	return map[string]any{"version": svc.Version, "operations": ops}
}

// buildMCPServerSpec constructs a secret-free agentir.MCPServerSpec referencing only result.TokenEnv.
func buildMCPServerSpec(result connectorResult, allowTools []string) agentir.MCPServerSpec {
	endpoint := result.URL
	var tools []string
	// Copy explicit tool filters defensively when supplied so callers cannot mutate the spec slice.
	if len(allowTools) > 0 {
		tools = append([]string(nil), allowTools...)
	}
	return agentir.MCPServerSpec{
		Transport: "streamable_http",
		URL:       &endpoint,
		HeadersEnv: map[string]string{
			"Authorization": "Bearer ${" + result.TokenEnv + "}",
		},
		AllowTools: tools,
	}
}
