// Tests the client for other Harnest parts against the fake Engine, from sign-in to a new server.
package connectors

import (
	"context"
	"testing"
)

const testCallback = "http://127.0.0.1:1940/fused/oauth/callback"

// signInClient completes the sign-in that a browser would do.
func signInClient(t *testing.T, engine *fakeFusedEngine) *Client {
	t.Helper()
	client := NewClient(engine.server.URL, nil)
	page, err := client.Authorize(context.Background(), testCallback, "session")
	if err != nil {
		t.Fatal(err)
	}
	state, _ := engine.recordAuthorizeURL(t, page)
	if err := client.Complete(context.Background(), "valid-code", "other-state", testCallback, "session"); err == nil {
		t.Fatal("accepted a state that belongs to no sign-in")
	}
	if err := client.Complete(context.Background(), "valid-code", state, testCallback, "session"); err != nil {
		t.Fatal(err)
	}
	return client
}

// TestClientSignsInAndFindsServers covers the read-only operations and the end of a session.
func TestClientSignsInAndFindsServers(t *testing.T) {
	ctx, client := context.Background(), signInClient(t, newFakeFusedEngine(t))
	if !client.Connected("session") || client.Connected("other") {
		t.Fatal("the sign-in belongs to one session")
	}
	page, total, err := client.Servers(ctx, "session", 50, 0)
	if err != nil || total != len(page) {
		t.Fatalf("servers: %d of %d, %v", len(page), total, err)
	}
	if endpoint, err := client.Endpoint(page, "support-agent", "1.1.0"); err != nil || endpoint != "https://engine.fused.test/mcp/support-agent@1.1.0" {
		t.Fatalf("endpoint: %s, %v", endpoint, err)
	}
	if _, err := client.Endpoint(page, "support-agent", "0.9.0"); err == nil {
		t.Fatal("accepted an inactive version")
	}
	client.Disconnect("session")
	if client.Connected("session") {
		t.Fatal("the session is still signed in")
	}
}

// TestClientFindsServices lists the services and operations that a new server can use.
func TestClientFindsServices(t *testing.T) {
	ctx, client := context.Background(), signInClient(t, newFakeFusedEngine(t))
	services, err := client.Services(ctx, "session")
	if err != nil || len(services) == 0 {
		t.Fatalf("services: %v, %v", services, err)
	}
	if operations, err := client.Operations(ctx, "session", services[0].ID, services[0].Version); err != nil || len(operations) == 0 {
		t.Fatalf("operations: %v, %v", operations, err)
	}
}

// TestClientDeploysAndIssuesToken creates a server and reports a refused token instead of an empty one.
func TestClientDeploysAndIssuesToken(t *testing.T) {
	engine := newFakeFusedEngine(t)
	ctx, client := context.Background(), signInClient(t, engine)
	endpoint, err := client.Deploy(ctx, "session", map[string]any{"name": "orders", "version": "1.0.0"}, "team-a")
	if err != nil || endpoint == "" || engine.lastDeployedConfig["name"] != "orders" {
		t.Fatalf("deploy: %q, %v", endpoint, err)
	}
	if token, err := client.IssueToken(ctx, "session", "orders", "studio-1"); err != nil || token != "tok-secret-1" {
		t.Fatalf("token: %v", err)
	}
	engine.mu.Lock()
	engine.tokenConflict = true
	engine.mu.Unlock()
	if _, err := client.IssueToken(ctx, "session", "orders", "studio-1"); err == nil {
		t.Fatal("a token without a value would break the connection later")
	}
}
