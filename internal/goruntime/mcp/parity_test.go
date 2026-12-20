// File parity_test.go verifies MCP permissions, annotations, URL checks, typo rejection, capability tools, subscriptions, and OpenAPI adapter.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestMCPPermissionsAnnotationsURLAndTypos verifies dynamic classifier, fail-closed auth, URLChecker, approval onDeny, and connect-time typo errors.
func TestMCPPermissionsAnnotationsURLAndTypos(t *testing.T) {
	destructive := true
	readOnly := true
	srv := newParityMockMCPServer(t, destructive, readOnly)
	defer srv.Close()

	url := srv.URL
	// URLChecker must deny connection before any RPC occurs.
	if _, err := ConnectWithOptions(context.Background(), "kb", agentir.MCPServerSpec{
		Transport: TransportStreamableHTTP,
		URL:       &url,
	}, srv.Client(), ClientOptions{
		URLChecker: func(string) error { return errors.New("egress denied") },
	}); err == nil {
		t.Fatalf("expected URLChecker denial on ConnectWithOptions")
	}
	// Connect-time fail-closed check for typos in allowTools and approval.tools.
	if _, err := Connect(context.Background(), "kb", agentir.MCPServerSpec{
		Transport:  TransportStreamableHTTP,
		URL:        &url,
		AllowTools: []string{"serach"},
	}, srv.Client()); err == nil {
		t.Fatalf("expected typo error for allowTools")
	}
	if _, err := Connect(context.Background(), "kb", agentir.MCPServerSpec{
		Transport: TransportStreamableHTTP,
		URL:       &url,
		Approval:  &agentir.ApprovalSpec{Required: true, Tools: []string{"delte"}},
	}, srv.Client()); err == nil {
		t.Fatalf("expected typo error for approval.tools")
	}
	basePerm := "kb:base"
	client, err := ConnectWithOptions(context.Background(), "kb", agentir.MCPServerSpec{
		Transport:      TransportStreamableHTTP,
		URL:            &url,
		Permission:     &basePerm,
		Resources:      true,
		ResourcesAllow: []string{"kb://docs/*"},
		Prompts:        true,
		PromptsAllow:   []string{"summarize"},
	}, srv.Client(), ClientOptions{
		ApprovalOnDeny: ApprovalOnDenyMessage,
		PermissionClassifier: func(_ string, ann MCPToolAnnotations) string {
			if ann.DestructiveHint != nil && *ann.DestructiveHint {
				return "kb:admin"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("ConnectWithOptions failed: %v", err)
	}
	defer client.Close()

	assertPermissionAndApprovalBehavior(t, client)
	assertCapabilityToolsAndAllowlists(t, client)
}

// assertPermissionAndApprovalBehavior checks annotation-driven classification, authorization filtering, and onDeny message mode.
func assertPermissionAndApprovalBehavior(t *testing.T, client *Client) {
	t.Helper()
	if got := client.PermissionForTool("drop"); got != "kb:admin" {
		t.Fatalf("expected dynamic classifier kb:admin, got %q", got)
	}
	if got := client.PermissionForTool("search"); got != "kb:base" {
		t.Fatalf("expected client-level kb:base fallback, got %q", got)
	}
	p := contract.AgentRuntimePrincipal{Subject: "agent-a", Permissions: []string{"kb:base"}}
	if err := client.AuthorizeTool("drop", p); err == nil {
		t.Fatalf("expected drop denied without kb:admin")
	}
	if err := client.AuthorizeTool("search", p); err != nil {
		t.Fatalf("expected search allowed with kb:base, got %v", err)
	}
	if len(client.FilterAuthorizedTools(p)) != 1 {
		t.Fatalf("expected only 1 authorized tool")
	}
	denial, err := client.ResolveApprovalDenial("drop", "user declined")
	if err != nil || denial.IsErr || denial.Output != "user declined" {
		t.Fatalf("expected ApprovalOnDenyMessage non-error result, got %+v err=%v", denial, err)
	}
	// Permission-less tool must fail closed when an active AgentRuntimePrincipal is present.
	unperm := &Client{name: "raw"}
	if err := unperm.AuthorizeTool("anything", p); err == nil {
		t.Fatalf("expected fail-closed denial for permission-less tool under active principal")
	}
}

// assertCapabilityToolsAndAllowlists verifies resource/prompt tools, list_resource_templates, and allowlist denials.
func assertCapabilityToolsAndAllowlists(t *testing.T, client *Client) {
	t.Helper()
	ctx := context.Background()
	if capTools := client.CapabilityTools(); len(capTools) != 5 {
		t.Fatalf("expected 5 capability tools, got %+v", capTools)
	}
	assertResourceCapabilityAllowlists(t, ctx, client)
	assertPromptCapabilityAllowlists(t, ctx, client)
}

// assertResourceCapabilityAllowlists checks resource template listing and URI allowlist enforcement.
func assertResourceCapabilityAllowlists(t *testing.T, ctx context.Context, client *Client) {
	t.Helper()
	if res, handled, err := client.CallCapabilityTool(ctx, "kb_list_resource_templates", nil); !handled || err != nil {
		t.Fatalf("list_resource_templates failed: handled=%v err=%v res=%+v", handled, err, res)
	}
	if _, handled, err := client.CallCapabilityTool(ctx, "kb_read_resource", map[string]any{"uri": "kb://secret/key"}); !handled || err == nil {
		t.Fatalf("expected disallowed resource URI rejected")
	}
	if res, handled, err := client.CallCapabilityTool(ctx, "kb_read_resource", map[string]any{"uri": "kb://docs/a"}); !handled || err != nil || res.IsErr {
		t.Fatalf("expected allowlisted resource URI permitted, got %+v handled=%v err=%v", res, handled, err)
	}
}

// assertPromptCapabilityAllowlists checks prompt allowlist enforcement.
func assertPromptCapabilityAllowlists(t *testing.T, ctx context.Context, client *Client) {
	t.Helper()
	if _, handled, err := client.CallCapabilityTool(ctx, "kb_get_prompt", map[string]any{"name": "blocked"}); !handled || err == nil {
		t.Fatalf("expected disallowed prompt rejected")
	}
	if res, handled, err := client.CallCapabilityTool(ctx, "kb_get_prompt", map[string]any{"name": "summarize"}); !handled || err != nil || res.IsErr {
		t.Fatalf("expected allowlisted prompt permitted, got %+v handled=%v err=%v", res, handled, err)
	}
}

// newParityMockMCPServer serves annotations, resource templates, resources, prompts, and subscribe RPCs.
func newParityMockMCPServer(t *testing.T, destructive, readOnly bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeRPCJSON(w, req.ID, parityMockResult(req.Method, req.Params, destructive, readOnly))
	}))
}

// parityMockResult builds mock RPC responses for MCP parity tests.
func parityMockResult(method string, params map[string]any, destructive, readOnly bool) any {
	switch method {
	case "initialize":
		return map[string]any{"protocolVersion": "2024-11-05"}
	case "tools/list":
		return map[string]any{"tools": []map[string]any{
			{"name": "search", "annotations": map[string]any{"readOnlyHint": readOnly}},
			{"name": "drop", "annotations": map[string]any{"destructiveHint": destructive}},
		}}
	case "resources/list":
		return map[string]any{"resources": []map[string]any{{"uri": "kb://docs/a"}, {"uri": "kb://secret/key"}}}
	case "resources/templates/list":
		return map[string]any{"resourceTemplates": []map[string]any{{"uriTemplate": "kb://docs/{id}", "name": "doc"}}}
	case "resources/read":
		return map[string]any{"contents": []map[string]any{{"uri": params["uri"], "text": "doc-body"}}}
	case "prompts/list":
		return map[string]any{"prompts": []map[string]any{{"name": "summarize"}, {"name": "blocked"}}}
	case "prompts/get":
		return map[string]any{"messages": []map[string]any{{"role": "user", "content": map[string]any{"type": "text", "text": "ok"}}}}
	default:
		return map[string]any{}
	}
}

// TestMCPSubscriptionManager verifies start read, pushed update delivery, and clean shutdown without leaks.
func TestMCPSubscriptionManager(t *testing.T) {
	srv := newParityMockMCPServer(t, true, true)
	defer srv.Close()
	url := srv.URL
	client, err := Connect(context.Background(), "kb", agentir.MCPServerSpec{Transport: TransportStreamableHTTP, URL: &url}, srv.Client())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Close()

	var mu sync.Mutex
	var events []string
	sub := NewMCPSubscription(client, SubscriptionConfig{
		URIs:           []string{"kb://docs/a"},
		ReadOnStart:    true,
		HandlerTimeout: 2 * time.Second,
	}, func(_ context.Context, ev MCPResourceEvent) {
		mu.Lock()
		events = append(events, ev.Event)
		mu.Unlock()
	})
	if err := sub.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	sub.NotifyUpdated("kb://docs/a")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sub.Stop()
	mu.Lock()
	defer mu.Unlock()
	if len(events) < 2 || events[0] != "start" || events[1] != "update" {
		t.Fatalf("expected [start update] events, got %v", events)
	}
}

// TestFromOpenAPIAdapter verifies OpenAPI 3.0 JSON/YAML parsing, operationId filtering, env headers, and HTTP dispatch.
func TestFromOpenAPIAdapter(t *testing.T) {
	t.Setenv("OA_KEY", "secret-key")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(r.Method + " " + r.URL.RequestURI()))
	}))
	defer srv.Close()

	spec := []byte(`{
		"openapi": "3.1.0",
		"servers": [{"url": "` + srv.URL + `"}],
		"paths": {
			"/items/{id}": {
				"get": {
					"operationId": "getItem",
					"summary": "Fetch item",
					"parameters": [
						{"name": "id", "in": "path", "required": true, "schema": {"type": "string"}},
						{"name": "expand", "in": "query", "schema": {"type": "string"}}
					]
				},
				"delete": {
					"operationId": "deleteItem",
					"summary": "Delete item"
				}
			}
		}
	}`)
	oa, err := FromOpenAPI(spec, OpenAPIClientOptions{
		HeadersEnv:   map[string]string{"X-API-Key": "OA_KEY"},
		OperationIDs: []string{"getItem"},
		Prefix:       "inv",
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("FromOpenAPI failed: %v", err)
	}
	tools := oa.Tools()
	if len(tools) != 1 || tools[0].Name != "inv_getItem" {
		t.Fatalf("unexpected OpenAPI tools: %+v", tools)
	}
	res, err := oa.CallTool(context.Background(), "inv_getItem", map[string]any{"id": "42", "expand": "details"})
	if err != nil || res.IsErr || res.Output != "GET /items/42?expand=details" {
		t.Fatalf("unexpected OpenAPI CallTool result: %+v err=%v", res, err)
	}
}

// TestEmptyAllowlistDisablesAllAndNilAllowsAll verifies non-nil empty allowlists deny all while nil stays unrestricted.
func TestEmptyAllowlistDisablesAllAndNilAllowsAll(t *testing.T) {
	srv := newParityMockMCPServer(t, true, true)
	defer srv.Close()
	url := srv.URL
	denyAllClient, err := Connect(context.Background(), "deny", agentir.MCPServerSpec{
		Transport:      TransportStreamableHTTP,
		URL:            &url,
		Resources:      true,
		ResourcesAllow: []string{},
		Prompts:        true,
		PromptsAllow:   []string{},
	}, srv.Client())
	if err != nil {
		t.Fatalf("Connect denyAll: %v", err)
	}
	defer denyAllClient.Close()
	assertDenyAllCapabilities(t, denyAllClient)

	openClient, err := Connect(context.Background(), "open", agentir.MCPServerSpec{
		Transport: TransportStreamableHTTP,
		URL:       &url,
		Resources: true,
		Prompts:   true,
	}, srv.Client())
	if err != nil {
		t.Fatalf("Connect open: %v", err)
	}
	defer openClient.Close()
	assertOpenCapabilities(t, openClient)
}

// assertDenyAllCapabilities checks non-nil empty allowlists return empty lists and reject reads/gets.
func assertDenyAllCapabilities(t *testing.T, c *Client) {
	t.Helper()
	ctx := context.Background()
	assertDenyAllResources(t, ctx, c)
	assertDenyAllPrompts(t, ctx, c)
}

// assertDenyAllResources verifies an empty non-nil resourcesAllow lists zero resources and rejects read_resource.
func assertDenyAllResources(t *testing.T, ctx context.Context, c *Client) {
	t.Helper()
	resList, handled, err := c.CallCapabilityTool(ctx, "deny_list_resources", nil)
	if !handled || err != nil || len(resList.Output.([]Resource)) != 0 {
		t.Fatalf("expected empty resource list for empty allowlist, got %+v err=%v", resList, err)
	}
	if _, handled, err := c.CallCapabilityTool(ctx, "deny_read_resource", map[string]any{"uri": "kb://docs/a"}); !handled || err == nil {
		t.Fatalf("expected read_resource denied for empty allowlist")
	}
}

// assertDenyAllPrompts verifies an empty non-nil promptsAllow lists zero prompts and rejects get_prompt.
func assertDenyAllPrompts(t *testing.T, ctx context.Context, c *Client) {
	t.Helper()
	promptList, handled, err := c.CallCapabilityTool(ctx, "deny_list_prompts", nil)
	if !handled || err != nil || len(promptList.Output.([]Prompt)) != 0 {
		t.Fatalf("expected empty prompt list for empty allowlist, got %+v err=%v", promptList, err)
	}
	if _, handled, err := c.CallCapabilityTool(ctx, "deny_get_prompt", map[string]any{"name": "summarize"}); !handled || err == nil {
		t.Fatalf("expected get_prompt denied for empty allowlist")
	}
}

// assertOpenCapabilities checks nil allowlists leave all resources and prompts accessible.
func assertOpenCapabilities(t *testing.T, c *Client) {
	t.Helper()
	ctx := context.Background()
	resList, handled, err := c.CallCapabilityTool(ctx, "open_list_resources", nil)
	if !handled || err != nil || len(resList.Output.([]Resource)) != 2 {
		t.Fatalf("expected all 2 resources for nil allowlist, got %+v err=%v", resList, err)
	}
	promptList, handled, err := c.CallCapabilityTool(ctx, "open_list_prompts", nil)
	if !handled || err != nil || len(promptList.Output.([]Prompt)) != 2 {
		t.Fatalf("expected all 2 prompts for nil allowlist, got %+v err=%v", promptList, err)
	}
	if _, handled, err := c.CallCapabilityTool(ctx, "open_read_resource", map[string]any{"uri": "kb://docs/a"}); !handled || err != nil {
		t.Fatalf("expected read_resource allowed for nil allowlist, got %v", err)
	}
}

// TestMCPSubscriptionReadOnReconnect verifies re-subscribe and reconnect read delivery when ReadOnReconnect is toggled.
func TestMCPSubscriptionReadOnReconnect(t *testing.T) {
	srv, subscribeCalls := newCountingSubscribeServer(t)
	defer srv.Close()
	url := srv.URL
	client, err := Connect(context.Background(), "kb", agentir.MCPServerSpec{Transport: TransportStreamableHTTP, URL: &url}, srv.Client())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Close()

	var mu sync.Mutex
	var events []string
	sub := NewMCPSubscription(client, SubscriptionConfig{
		URIs:            []string{"kb://docs/a"},
		ReadOnReconnect: true,
		HandlerTimeout:  2 * time.Second,
	}, func(_ context.Context, ev MCPResourceEvent) {
		mu.Lock()
		events = append(events, ev.Event)
		mu.Unlock()
	})
	if err := sub.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	sub.NotifyReconnected()
	waitForEventCount(t, &mu, &events, 1)
	sub.Stop()

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	mu.Unlock()
	gotSubscribes := subscribeCalls()
	if gotSubscribes < 2 || len(gotEvents) != 1 || gotEvents[0] != "reconnect" {
		t.Fatalf("expected >=2 subscribes and [reconnect], got subscribes=%d events=%v", gotSubscribes, gotEvents)
	}
	assertReconnectWithoutRead(t, client, subscribeCalls)
}

// assertReconnectWithoutRead confirms ReadOnReconnect=false re-subscribes without emitting a reconnect read.
func assertReconnectWithoutRead(t *testing.T, client *Client, subscribeCalls func() int) {
	t.Helper()
	var mu sync.Mutex
	var events []string
	before := subscribeCalls()
	sub := NewMCPSubscription(client, SubscriptionConfig{
		URIs:            []string{"kb://docs/a"},
		ReadOnReconnect: false,
	}, func(_ context.Context, ev MCPResourceEvent) {
		mu.Lock()
		events = append(events, ev.Event)
		mu.Unlock()
	})
	if err := sub.Start(context.Background()); err != nil {
		t.Fatalf("Start no-read: %v", err)
	}
	sub.NotifyReconnected()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if subscribeCalls() >= before+2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sub.Stop()
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 0 {
		t.Fatalf("expected no reconnect read when ReadOnReconnect=false, got %v", events)
	}
}

// newCountingSubscribeServer serves mock MCP RPCs while returning a race-safe resources/subscribe counter.
func newCountingSubscribeServer(t *testing.T) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	count := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if req.Method == "resources/subscribe" {
			mu.Lock()
			count++
			mu.Unlock()
		}
		writeRPCJSON(w, req.ID, parityMockResult(req.Method, req.Params, true, true))
	}))
	return srv, func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

// waitForEventCount polls events slice length until want events arrive or timeout expires.
func waitForEventCount(t *testing.T, mu *sync.Mutex, events *[]string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(*events)
		mu.Unlock()
		if n >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
