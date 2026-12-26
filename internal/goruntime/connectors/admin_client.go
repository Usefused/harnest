// Fused Admin GraphQL and REST management client for MCP servers, workspace services, and app tokens.
package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// mcpServerSelection is the GraphQL field set shared by list and deploy; execution_token is
// intentionally omitted so delegated OAuth tokens do not trigger sensitive-read audit rejection.
const mcpServerSelection = `
  id
  name
  version
  config_key
  default_transport
  transport_urls {
    streamable_http
    sse
    versioned_streamable_http
    versioned_sse
  }
  stable
  stable_version_id
  active
  deactivated_at
  created_at
`

// fusedAdminError captures GraphQL or HTTP management failures returned by a Fused Engine.
type fusedAdminError struct {
	message string
	status  int
	code    string
	errors  []graphqlErrorItem
}

// Error returns the sanitized Engine management failure summary.
func (e *fusedAdminError) Error() string {
	return e.message
}

// graphqlErrorItem models a single entry inside a GraphQL errors array.
type graphqlErrorItem struct {
	Message string `json:"message"`
}

// fusedAdminConfig holds connection and bearer-token credentials for a Fused Engine.
type fusedAdminConfig struct {
	engineURL   string
	accessToken string
	httpClient  *http.Client
}

// mcpTransportURLs holds the family and immutable versioned endpoints for an Engine-hosted MCP server.
type mcpTransportURLs struct {
	StreamableHTTP          string `json:"streamable_http"`
	SSE                     string `json:"sse"`
	VersionedStreamableHTTP string `json:"versioned_streamable_http"`
	VersionedSSE            string `json:"versioned_sse"`
}

// mcpServer decodes one MCPServer GraphQL object returned by listServers or deployServer.
type mcpServer struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Version          string            `json:"version"`
	ConfigKey        *string           `json:"config_key,omitempty"`
	DefaultTransport *string           `json:"default_transport,omitempty"`
	TransportURLs    *mcpTransportURLs `json:"transport_urls"`
	Stable           *bool             `json:"stable,omitempty"`
	StableVersionID  *string           `json:"stable_version_id,omitempty"`
	Active           *bool             `json:"active,omitempty"`
	DeactivatedAt    *string           `json:"deactivated_at,omitempty"`
	CreatedAt        *string           `json:"created_at,omitempty"`
}

// serverWireItem projects an mcpServer into the exact v0.5.1 browser-facing JSON shape.
type serverWireItem struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Version       string            `json:"version"`
	Active        bool              `json:"active"`
	Stable        bool              `json:"stable"`
	TransportURLs *mcpTransportURLs `json:"transport_urls"`
}

// workspaceServiceItem is the browser-facing wire projection of one workspace service.
type workspaceServiceItem struct {
	ID          string `json:"id"`
	VersionID   string `json:"version_id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version"`
}

// serviceOperationItem is the browser-facing wire projection of one service operation.
type serviceOperationItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Method string `json:"method"`
	Path   string `json:"path"`
}

// appTokenPayload models the JSON body accepted by POST /workspace/app-tokens.
type appTokenPayload struct {
	Name      string `json:"name"`
	ExpiresIn *int   `json:"expires_in,omitempty"`
}

// appToken models the one-time token response returned by POST /workspace/app-tokens.
type appToken struct {
	Token        string   `json:"token"`
	Name         string   `json:"name"`
	Allow        []string `json:"allow"`
	ExpiresAt    string   `json:"expires_at"`
	BindingMode  string   `json:"binding_mode"`
	BindingCount int      `json:"binding_count"`
	CreatedAt    string   `json:"created_at"`
}

// graphqlEnvelope decodes standard GraphQL responses from /engine/graphql and /graphql.
type graphqlEnvelope struct {
	Data   json.RawMessage    `json:"data"`
	Errors []graphqlErrorItem `json:"errors"`
	Error  json.RawMessage    `json:"error"`
}

// fusedAdminClient talks to a Fused Engine's GraphQL and app-token endpoints with an OAuth access token.
type fusedAdminClient struct {
	engineURL   string
	accessToken string
	httpClient  *http.Client
}

// newFusedAdminClient validates the Engine origin and bearer token before constructing a client.
func newFusedAdminClient(cfg fusedAdminConfig) (*fusedAdminClient, error) {
	// Require an absolute HTTP(S) origin so path joins cannot target relative URLs.
	if !hasHTTPScheme(cfg.engineURL) {
		return nil, &validationError{msg: "FusedAdminClient engine_url must be an absolute URL"}
	}
	// Reject unauthenticated Admin client construction up front.
	if cfg.accessToken == "" {
		return nil, &validationError{msg: "FusedAdminClient access_token is required"}
	}
	hc := cfg.httpClient
	// Fall back to a default HTTP client when none was supplied.
	if hc == nil {
		hc = &http.Client{}
	}
	return &fusedAdminClient{
		engineURL:   strings.TrimRight(cfg.engineURL, "/"),
		accessToken: cfg.accessToken,
		httpClient:  hc,
	}, nil
}

// listServers queries deployed MCP server versions with limit/offset pagination.
func (c *fusedAdminClient) listServers(ctx context.Context, limit, offset int) ([]mcpServer, int, error) {
	query := fmt.Sprintf(`
        query ListMcpServers($limit: Int, $offset: Int) {
          mcpServers(limit: $limit, offset: $offset) {
            items { %s }
            total
          }
        }
        `, mcpServerSelection)
	var data struct {
		MCPServers struct {
			Items []mcpServer `json:"items"`
			Total int         `json:"total"`
		} `json:"mcpServers"`
	}
	err := c.graphql(ctx, query, map[string]any{"limit": limit, "offset": offset}, &data)
	// Propagate GraphQL or transport failures directly.
	if err != nil {
		return nil, 0, err
	}
	return data.MCPServers.Items, data.MCPServers.Total, nil
}

// listServices queries workspace services available to bind into a new MCP server.
func (c *fusedAdminClient) listServices(ctx context.Context) ([]workspaceServiceItem, error) {
	const query = `
        query ListWorkspaceServices {
          workspaceServices {
            service_id
            service_slug
            service_name
            description
            version
            service_version_id
          }
        }
        `
	var data struct {
		WorkspaceServices []struct {
			ServiceID        string `json:"service_id"`
			ServiceSlug      string `json:"service_slug"`
			ServiceName      string `json:"service_name"`
			Description      string `json:"description"`
			Version          string `json:"version"`
			ServiceVersionID string `json:"service_version_id"`
		} `json:"workspaceServices"`
	}
	// Propagate GraphQL or transport failures directly.
	if err := c.graphql(ctx, query, map[string]any{}, &data); err != nil {
		return nil, err
	}
	items := make([]workspaceServiceItem, 0, len(data.WorkspaceServices))
	for _, svc := range data.WorkspaceServices {
		displayName := svc.ServiceName
		// Fall back to service_slug when service_name is blank, matching v0.5.1.
		if displayName == "" {
			displayName = svc.ServiceSlug
		}
		items = append(items, workspaceServiceItem{
			ID:          svc.ServiceID,
			VersionID:   svc.ServiceVersionID,
			Slug:        svc.ServiceSlug,
			Name:        displayName,
			Description: svc.Description,
			Version:     svc.Version,
		})
	}
	return items, nil
}

// listServiceOperations queries one workspace service's operations through the Registry proxy (/graphql).
func (c *fusedAdminClient) listServiceOperations(ctx context.Context, serviceID, version string) ([]serviceOperationItem, error) {
	const query = `
        query GetServiceOperations($serviceId: String!, $version: String!) {
          serviceOperations(serviceId: $serviceId, version: $version) {
            id
            name
            method
            path
          }
        }
        `
	var env graphqlEnvelope
	body := map[string]any{
		"query":     query,
		"variables": map[string]any{"serviceId": serviceID, "version": version},
	}
	// Registry operation lookup runs on /graphql rather than /engine/graphql in v0.5.1.
	if err := c.requestJSON(ctx, http.MethodPost, "/graphql", body, &env); err != nil {
		return nil, err
	}
	// The Registry proxy surfaces rejections as either a single `error` field or GraphQL `errors`.
	if hasRawJSONValue(env.Error) || len(env.Errors) > 0 {
		return nil, &fusedAdminError{message: "could not load service operations"}
	}
	return decodeServiceOperationsData(env.Data)
}

// decodeServiceOperationsData unwraps data.serviceOperations into a non-nil slice of operation items.
func decodeServiceOperationsData(raw json.RawMessage) ([]serviceOperationItem, error) {
	// Treat a null or absent data field as an empty operation catalogue, matching `(data.get("data") or {})`.
	if !hasRawJSONValue(raw) {
		return []serviceOperationItem{}, nil
	}
	var payload struct {
		ServiceOperations []serviceOperationItem `json:"serviceOperations"`
	}
	// Fail closed if the upstream proxy returned malformed JSON inside data.
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, &fusedAdminError{message: "could not load service operations"}
	}
	// Normalize nil slices to empty slices so JSON marshals `[]` rather than `null`.
	if payload.ServiceOperations == nil {
		return []serviceOperationItem{}, nil
	}
	return payload.ServiceOperations, nil
}

// hasRawJSONValue reports whether raw is non-empty and not the JSON literal null.
func hasRawJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	// Empty or null raw messages carry no error or payload object.
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	// Also treat an empty JSON string `""` as falsy to match Python's `if data.get("error"):`.
	return !bytes.Equal(trimmed, []byte(`""`))
}

// deployServer deploys a new Engine-hosted MCP server from a declarative `kind: mcp` config map.
func (c *fusedAdminClient) deployServer(ctx context.Context, config map[string]any) (mcpServer, error) {
	return c.deployServerFor(ctx, config, "")
}

// deployServerFor deploys the server for a team. Without a team the Engine chooses the owner.
func (c *fusedAdminClient) deployServerFor(ctx context.Context, config map[string]any, ownerTeam string) (mcpServer, error) {
	query := fmt.Sprintf(`
        mutation DeployMcpServer($config: EngineJSON!, $ownerTeam: String) {
          deployMcpServer(config: $config, owner_team: $ownerTeam) { %s }
        }
        `, mcpServerSelection)
	var data struct {
		DeployMCPServer mcpServer `json:"deployMcpServer"`
	}
	variables := map[string]any{"config": config, "ownerTeam": nil}
	if ownerTeam != "" {
		variables["ownerTeam"] = ownerTeam
	}
	err := c.graphql(ctx, query, variables, &data)
	// Propagate deployment validation or Engine GraphQL errors directly.
	if err != nil {
		return mcpServer{}, err
	}
	return data.DeployMCPServer, nil
}

// resolveMCPFamilyReference resolves an MCP server name or ID to its Engine app family ID.
func (c *fusedAdminClient) resolveMCPFamilyReference(ctx context.Context, reference string) (string, error) {
	const query = `
        query ResolveAppFamilyReference($reference: String!, $kind: String!) {
          appFamilyReference(reference: $reference, kind: $kind) { id kind }
        }
        `
	var data struct {
		AppFamilyReference *struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"appFamilyReference"`
	}
	// Propagate GraphQL or transport failures before inspecting the resolved family.
	if err := c.graphql(ctx, query, map[string]any{"reference": reference, "kind": "mcp"}, &data); err != nil {
		return "", err
	}
	// A missing or empty family ID is never authority to mint an execution credential.
	if data.AppFamilyReference == nil || data.AppFamilyReference.ID == "" {
		return "", &fusedAdminError{message: fmt.Sprintf("No MCP server matches reference %q", reference)}
	}
	return data.AppFamilyReference.ID, nil
}

// generateToken resolves the MCP server family ID and mints a one-time execution token.
func (c *fusedAdminClient) generateToken(ctx context.Context, reference string, payload appTokenPayload) (appToken, error) {
	familyID, err := c.resolveMCPFamilyReference(ctx, reference)
	// Abort token issuance if the server family cannot be resolved.
	if err != nil {
		return appToken{}, err
	}
	params := url.Values{}
	params.Set("app_family_id", familyID)
	var tok appToken
	err = c.requestJSON(ctx, http.MethodPost, "/workspace/app-tokens?"+params.Encode(), payload, &tok)
	// Propagate conflict codes (e.g. app_token_name_conflict) or HTTP errors intact.
	if err != nil {
		return appToken{}, err
	}
	return tok, nil
}

// graphql executes a management GraphQL operation against /engine/graphql and unwraps `data`.
func (c *fusedAdminClient) graphql(ctx context.Context, query string, variables map[string]any, out any) error {
	var env graphqlEnvelope
	body := map[string]any{"query": query, "variables": variables}
	// Propagate HTTP or transport errors before inspecting the GraphQL envelope.
	if err := c.requestJSON(ctx, http.MethodPost, "/engine/graphql", body, &env); err != nil {
		return err
	}
	// Concatenate GraphQL error messages with "; " to match v0.5.1 FusedAdminClient._graphql.
	if len(env.Errors) > 0 {
		msgs := make([]string, 0, len(env.Errors))
		for _, item := range env.Errors {
			msgs = append(msgs, item.Message)
		}
		return &fusedAdminError{message: strings.Join(msgs, "; "), errors: env.Errors}
	}
	// Reject envelopes that omit `data` even without an `errors` list.
	if !hasRawJSONValue(env.Data) {
		return &fusedAdminError{message: "Engine returned no data"}
	}
	// Fail closed if `data` does not match the expected GraphQL projection schema.
	if err := json.Unmarshal(env.Data, out); err != nil {
		return &fusedAdminError{message: "Engine returned malformed GraphQL data"}
	}
	return nil
}

// requestJSON sends one Bearer-authenticated JSON request to the Fused Engine and decodes its JSON body.
func (c *fusedAdminClient) requestJSON(ctx context.Context, method, path string, body any, out any) error {
	encoded, err := json.Marshal(body)
	// Guard against unmarshalable request structures.
	if err != nil {
		return &fusedAdminError{message: fmt.Sprintf("encode Engine request: %v", err)}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.engineURL+path, bytes.NewReader(encoded))
	// Guard against malformed Engine endpoint URLs.
	if err != nil {
		return &fusedAdminError{message: fmt.Sprintf("build Engine request: %v", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.accessToken)
	resp, err := c.httpClient.Do(req)
	// Surface upstream dial or timeout failures as fusedAdminError so routes return 502.
	if err != nil {
		return &fusedAdminError{message: fmt.Sprintf("Engine request failed: %v", err)}
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	// Fail closed on interrupted response reads.
	if err != nil {
		return &fusedAdminError{message: fmt.Sprintf("read Engine response: %v", err)}
	}
	// Decode structured Engine error envelopes on non-2xx HTTP statuses.
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return decodeAdminHTTPError(resp.StatusCode, respBytes)
	}
	// Guard against non-JSON 2xx responses from misconfigured gateways.
	if err := json.Unmarshal(respBytes, out); err != nil {
		return &fusedAdminError{message: "Engine returned invalid JSON"}
	}
	return nil
}

// decodeAdminHTTPError extracts message, error, and code fields from an Engine non-2xx JSON response.
func decodeAdminHTTPError(status int, body []byte) error {
	var payload map[string]any
	_ = json.Unmarshal(body, &payload)
	msg := firstNonEmpty(
		stringField(payload, "message"),
		stringField(payload, "error"),
		fmt.Sprintf("Request failed (%d)", status),
	)
	return &fusedAdminError{
		message: msg,
		status:  status,
		code:    stringField(payload, "code"),
	}
}

// stringField extracts a non-empty string value from a decoded JSON map or returns "".
func stringField(m map[string]any, key string) string {
	// Guard against nil maps from non-JSON error responses.
	if m == nil {
		return ""
	}
	val, ok := m[key].(string)
	// Ignore non-string field shapes (such as nested objects) cleanly.
	if !ok {
		return ""
	}
	return val
}

// firstNonEmpty returns the first non-empty string among values, or "" if all are empty.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		// Return immediately on the highest-priority populated candidate.
		if v != "" {
			return v
		}
	}
	return ""
}
