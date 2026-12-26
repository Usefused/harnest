// Client gives other Harnest parts, such as Studio, the Fused sign-in and MCP operations without the Playground's routes.
package connectors

import (
	"context"
	"net/http"
	"os"
)

// Server is one deployed version of an MCP server.
type Server = serverWireItem

// Service is one workspace service that a new MCP server can use.
type Service = workspaceServiceItem

// Operation is one operation of a workspace service.
type Operation = serviceOperationItem

// Client signs in to one Fused Engine and keeps the credentials in memory.
type Client struct {
	service *service
}

// NewClient prepares a client. Without a URL it uses the Engine from the environment.
func NewClient(engineURL string, httpClient *http.Client) *Client {
	getenv := func(name string) string {
		if name == "HARNEST_FUSED_ENGINE_URL" && engineURL != "" {
			return engineURL
		}
		return os.Getenv(name)
	}
	return &Client{service: newService(Config{HTTPClient: httpClient, Getenv: getenv})}
}

// EngineURL returns the Engine address, or an empty text when none is configured.
func (c *Client) EngineURL() string { return c.service.engineURL }

// Connected reports whether the session can use the Engine.
func (c *Client) Connected(session string) bool { return c.service.connected(session) }

// Authorize starts a sign-in and returns the page the user must open.
func (c *Client) Authorize(ctx context.Context, callback, session string) (string, error) {
	return c.service.authorizeURL(ctx, callback, session)
}

// Complete finishes a sign-in with the values that the Engine sent to the callback.
func (c *Client) Complete(ctx context.Context, code, state, callback, session string) error {
	return c.service.completeAuthorization(ctx, code, state, callback, session)
}

// Disconnect forgets the credentials of a session.
func (c *Client) Disconnect(session string) { c.service.disconnect(session) }

// Servers returns one page of deployed server versions and their total number.
func (c *Client) Servers(ctx context.Context, session string, limit, offset int) ([]Server, int, error) {
	page, err := c.service.servers(ctx, session, limit, offset)
	return page.Items, page.Total, err
}

// Services returns the workspace services.
func (c *Client) Services(ctx context.Context, session string) ([]Service, error) {
	page, err := c.service.services(ctx, session)
	return page.Items, err
}

// Operations returns the operations of one service version.
func (c *Client) Operations(ctx context.Context, session, serviceID, version string) ([]Operation, error) {
	page, err := c.service.operations(ctx, session, serviceID, version)
	return page.Items, err
}

// Endpoint returns the address of a server version from the listed page that contains it.
func (c *Client) Endpoint(page []Server, name, version string) (string, error) {
	return activeEndpoint(page, name, version)
}

// Deploy creates a server and returns its address. It is never repeated, because a failure may come after the change.
func (c *Client) Deploy(ctx context.Context, session string, config map[string]any, ownerTeam string) (string, error) {
	admin, err := c.service.authenticatedAdmin(ctx, session)
	if err != nil {
		return "", err
	}
	deployed, err := admin.deployServerFor(ctx, config, ownerTeam)
	if err != nil {
		return "", err
	}
	return urlFromServer(deployed)
}

// IssueToken creates an execution token that works for seven days. The label must be new.
func (c *Client) IssueToken(ctx context.Context, session, server, label string) (string, error) {
	admin, err := c.service.authenticatedAdmin(ctx, session)
	if err != nil {
		return "", err
	}
	lifetime := tokenTTLSeconds
	issued, err := admin.generateToken(ctx, server, appTokenPayload{Name: label, ExpiresIn: &lifetime})
	if err != nil {
		return "", err
	}
	if issued.Token == "" {
		return "", &connectorError{msg: "Fused returned no execution token"}
	}
	return issued.Token, nil
}
