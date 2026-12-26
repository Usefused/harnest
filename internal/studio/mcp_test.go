// Tests MCP connections: direct addresses, Fused servers, tokens and what happens after a failure.
package studio

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/goruntime/connectors"
)

// fakeFused is a signed-in Engine that counts its changes. failDeploy lets a deployment end unclearly.
type fakeFused struct {
	signedIn, failDeploy bool
	deployed             map[string]any
	deploys, tokens      int
}

func (f *fakeFused) EngineURL() string     { return "https://engine.example" }
func (f *fakeFused) Connected(string) bool { return f.signedIn }
func (f *fakeFused) Disconnect(string)     { f.signedIn = false }

func (f *fakeFused) Authorize(_ context.Context, callback, _ string) (string, error) {
	return "https://engine.example/authorize?redirect_uri=" + callback, nil
}

func (f *fakeFused) Complete(_ context.Context, code, state, _, _ string) error {
	if code != "good" || state != "s1" {
		return errors.New("wrong state")
	}
	f.signedIn = true
	return nil
}

func (f *fakeFused) Servers(context.Context, string, int, int) ([]connectors.Server, int, error) {
	return []connectors.Server{{Name: "crm", Version: "1.0.0", Active: true}}, 1, nil
}

func (f *fakeFused) Services(context.Context, string) ([]connectors.Service, error) {
	return []connectors.Service{{ID: "svc", Slug: "orders", Version: "1.0.0"}}, nil
}

func (f *fakeFused) Operations(context.Context, string, string, string) ([]connectors.Operation, error) {
	return []connectors.Operation{{ID: "list"}}, nil
}

func (f *fakeFused) Endpoint(_ []connectors.Server, name, version string) (string, error) {
	return "https://engine.example/mcp/" + name + "@" + version, nil
}

func (f *fakeFused) Deploy(_ context.Context, _ string, config map[string]any, _ string) (string, error) {
	f.deploys, f.deployed = f.deploys+1, config
	if f.failDeploy {
		return "", errors.New("timeout with token abc")
	}
	return "https://engine.example/mcp/new", nil
}

func (f *fakeFused) IssueToken(context.Context, string, string, string) (string, error) {
	f.tokens++
	return "issued-token", nil
}

// newFusedStudio starts a server with the stand-in for Fused.
func newFusedStudio(t *testing.T, fused *fakeFused) (*Server, string) {
	t.Helper()
	srv, project := newTestStudio(t)
	srv.fused.client = fused
	srv.fused.connect = func(string) fusedClient { return fused }
	return srv, project
}

// TestDirectConnectionKeepsItsTokenOutOfSource stores the token privately, for the root agent and for subagents.
func TestDirectConnectionKeepsItsTokenOutOfSource(t *testing.T) {
	srv, project := newTestStudio(t)
	writeTestProjectFile(t, project, "subagents/billing/instructions.md", "x\n")
	for owner, want := range map[string][2]string{
		"agent.go":                          {"mcp/crm_eu.yaml", "CRM_EU_MCP_TOKEN"},
		"subagents/billing/instructions.md": {"subagents/billing/mcp/crm_eu.yaml", "BILLING_CRM_EU_MCP_TOKEN"},
	} {
		plan := map[string]any{"project": "alpha", "kind": "http", "resource": "crm-eu", "owner": owner, "url": "https://crm.example/mcp", "bearer": "secret-" + owner}
		recorder := doStudioRequest(t, srv, "POST", "/api/mcp/plan", "Bearer "+srv.Token(), plan)
		if recorder.Code != 200 || strings.Contains(recorder.Body.String(), "secret-") {
			t.Fatalf("the review must not repeat the token: %d %s", recorder.Code, recorder.Body.String())
		}
		review := call(t, srv, "POST", "/api/mcp/plan", plan, 200)
		call(t, srv, "POST", "/api/mcp/apply", map[string]any{"review": review["mcp_review"]}, 200)
		source := readTestFile(t, project, want[0])
		if !strings.Contains(source, "Bearer ${"+want[1]+"}") || strings.Contains(source, "secret-") {
			t.Fatalf("unexpected source:\n%s", source)
		}
		if bindings, err := readBindings(project); err != nil || bindings[want[1]] != "secret-"+owner {
			t.Fatalf("the token is missing: %v", err)
		}
	}
}

// TestCredentialsStayPrivate refuses a file that other users of the computer can read.
func TestCredentialsStayPrivate(t *testing.T) {
	_, project := newTestStudio(t)
	if err := saveBinding(project, "CRM_MCP_TOKEN", "secret"); err != nil {
		t.Fatal(err)
	}
	file, err := credentialFile(project)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readBindings(project); err == nil {
		t.Fatal("accepted a credential file that others can read")
	}
}

// TestConnectionWithoutToken returns an empty list of variables, which the review shows.
func TestConnectionWithoutToken(t *testing.T) {
	srv, _ := newTestStudio(t)
	plan := map[string]any{"project": "alpha", "kind": "http", "resource": "open", "url": "https://open.example/mcp"}
	connection := call(t, srv, "POST", "/api/mcp/plan", plan, 200)["connection"].(map[string]any)
	if variables, ok := connection["credential_variables"].([]any); !ok || len(variables) != 0 {
		t.Fatalf("unexpected variables: %v", connection["credential_variables"])
	}
	for _, address := range []string{"", "ftp://x", "https://user:pw@x", "https://x?token=1", "https://x/a b", "https://x\ny: 1"} {
		plan["url"] = address
		call(t, srv, "POST", "/api/mcp/plan", plan, 422)
	}
}

// createPlan describes a new Fused server with one operation.
func createPlan(operation string) map[string]any {
	return map[string]any{
		"project": "alpha", "kind": "create", "resource": "orders", "name": "orders", "owner": "agent.go",
		"services": []map[string]any{{"slug": "orders", "version": "1.0.0", "operations": []string{operation}}},
	}
}

// TestNewFusedServerIsCreatedOnce validates the selection first and deploys only after approval.
func TestNewFusedServerIsCreatedOnce(t *testing.T) {
	fused := &fakeFused{signedIn: true}
	srv, project := newFusedStudio(t, fused)
	call(t, srv, "POST", "/api/mcp/plan", createPlan("made-up"), 422)
	review := call(t, srv, "POST", "/api/mcp/plan", createPlan("list"), 200)
	if fused.deploys != 0 {
		t.Fatal("a review must not create a server")
	}
	apply := map[string]any{"review": review["mcp_review"]}
	call(t, srv, "POST", "/api/mcp/apply", apply, 200)
	call(t, srv, "POST", "/api/mcp/apply", apply, 409)
	if fused.deploys != 1 || fused.tokens != 1 || fused.deployed["bucket"] != "default" {
		t.Fatalf("unexpected changes: %+v", fused)
	}
	if source := readTestFile(t, project, "mcp/orders.yaml"); !strings.Contains(source, "url: https://engine.example/mcp/new\n") {
		t.Fatalf("unexpected source:\n%s", source)
	}
}

// TestUnclearFusedResultIsNotRepeated stops after a failed deployment and hides the original error.
func TestUnclearFusedResultIsNotRepeated(t *testing.T) {
	fused := &fakeFused{signedIn: true, failDeploy: true}
	srv, project := newFusedStudio(t, fused)
	apply := map[string]any{"review": call(t, srv, "POST", "/api/mcp/plan", createPlan("list"), 200)["mcp_review"]}
	if failure := call(t, srv, "POST", "/api/mcp/apply", apply, 502); strings.Contains(failure["detail"].(string), "abc") {
		t.Fatalf("the error repeats a secret: %v", failure)
	}
	call(t, srv, "POST", "/api/mcp/apply", apply, 409)
	if fused.deploys != 1 || readTestFile(t, project, "mcp/orders.yaml") != "" {
		t.Fatalf("unexpected changes: %+v", fused)
	}
}

// TestChangedFileStopsBeforeFused checks the project before anything is created remotely.
func TestChangedFileStopsBeforeFused(t *testing.T) {
	fused := &fakeFused{signedIn: true}
	srv, project := newFusedStudio(t, fused)
	review := call(t, srv, "POST", "/api/mcp/plan", createPlan("list"), 200)
	writeTestProjectFile(t, project, "mcp/orders.yaml", "mine: true\n")
	call(t, srv, "POST", "/api/mcp/apply", map[string]any{"review": review["mcp_review"]}, 409)
	if fused.deploys != 0 {
		t.Fatal("a server was created for a change that cannot be saved")
	}
}

// TestFusedSignIn accepts the return from another site, but only with the state of this sign-in.
func TestFusedSignIn(t *testing.T) {
	srv, _ := newFusedStudio(t, &fakeFused{})
	call(t, srv, "GET", "/api/mcp/discover?action=servers", nil, 409)
	for _, engine := range []string{"http://engine.example", "https://engine.example/path", "engine"} {
		call(t, srv, "POST", "/api/mcp/connect", map[string]any{"engine_url": engine}, 422)
	}
	page := call(t, srv, "POST", "/api/mcp/connect", map[string]any{"engine_url": "https://engine.example"}, 200)["url"].(string)
	if !strings.HasSuffix(page, "http://127.0.0.1:1940"+fusedCallbackPath) {
		t.Fatalf("unexpected sign-in page: %s", page)
	}
	for query, status := range map[string]int{"?code=good&state=other": 400, "?error=denied": 400, "?code=good&state=s1": 200} {
		request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:1940"+fusedCallbackPath+query, nil)
		request.Header.Set("Sec-Fetch-Site", "cross-site")
		recorder := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recorder, request)
		if recorder.Code != status {
			t.Errorf("%s: got %d, want %d", query, recorder.Code, status)
		}
	}
}
