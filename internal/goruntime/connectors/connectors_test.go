// End-to-end httptest verification of Fused connector routes, OAuth PKCE, security guards, and MCP persistence.
package connectors

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// testClock provides a race-safe manually advanceable clock for flow and token TTL tests.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

// newTestClock initializes a deterministic clock at a fixed UTC timestamp.
func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC)}
}

// Now returns the current synthetic timestamp.
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the synthetic clock forward by d.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// testHarness bundles a mounted connector HTTP server, its fake Fused Engine, clock, env map, and writer.
type testHarness struct {
	server *httptest.Server
	mux    *http.ServeMux
	engine *fakeFusedEngine
	writer *fakeProjectWriter
	clock  *testClock
	envMu  sync.Mutex
	env    map[string]string
}

// newTestHarness mounts Routes(cfg) onto a Go 1.22 http.ServeMux and starts a loopback httptest.Server.
func newTestHarness(t *testing.T, editable bool, withEngine bool) *testHarness {
	t.Helper()
	fe := newFakeFusedEngine(t)
	clock := newTestClock()
	writer := &fakeProjectWriter{}
	env := map[string]string{}
	// Populate HARNEST_FUSED_ENGINE_URL only when testing configured connector instances.
	if withEngine {
		env["HARNEST_FUSED_ENGINE_URL"] = fe.server.URL
	}
	h := &testHarness{
		mux:    http.NewServeMux(),
		engine: fe,
		writer: writer,
		clock:  clock,
		env:    env,
	}
	cfg := Config{
		ProjectDir: t.TempDir(),
		Editable:   editable,
		Writer:     writer,
		HTTPClient: fe.server.Client(),
		Getenv:     h.getenv,
		Now:        clock.Now,
	}
	for _, route := range Routes(cfg) {
		h.mux.Handle(route.Pattern, route.Handler)
	}
	h.server = httptest.NewServer(h.mux)
	t.Cleanup(h.server.Close)
	return h
}

// getenv reads a race-safe synthetic environment variable from the test harness.
func (h *testHarness) getenv(key string) string {
	h.envMu.Lock()
	defer h.envMu.Unlock()
	return h.env[key]
}

// setenv updates a synthetic environment variable inside the test harness.
func (h *testHarness) setenv(key, val string) {
	h.envMu.Lock()
	defer h.envMu.Unlock()
	h.env[key] = val
}

// noRedirectClient returns an HTTP client that stops at 3xx responses so tests can inspect 303 Location/Set-Cookie.
func (h *testHarness) noRedirectClient() *http.Client {
	hc := *h.server.Client()
	hc.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &hc
}

// doJSON sends an optional JSON body with an optional session cookie and returns status plus raw bytes.
func (h *testHarness) doJSON(t *testing.T, method, path string, cookie *http.Cookie, body any) (int, []byte, []*http.Cookie) {
	t.Helper()
	var reader io.Reader
	// Encode request payload as JSON when body is non-nil.
	if body != nil {
		encoded, err := json.Marshal(body)
		// Fail test immediately if test fixture serialization fails.
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, h.server.URL+path, reader)
	// Guard against malformed test request paths.
	if err != nil {
		t.Fatalf("build request %s %s: %v", method, path, err)
	}
	// Attach JSON content-type whenever sending a request payload.
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Forward the session cookie when testing authenticated or disconnecting flows.
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := h.noRedirectClient().Do(req)
	// Fail immediately on local loopback transport errors.
	if err != nil {
		t.Fatalf("execute %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	// Fail if reading the test response body fails.
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, path, err)
	}
	return resp.StatusCode, raw, resp.Cookies()
}

// connectSession runs the full OAuth start -> callback dance and returns the authenticated session cookie.
func (h *testHarness) connectSession(t *testing.T) *http.Cookie {
	t.Helper()
	status, raw, cookies := h.doJSON(t, http.MethodPost, "/_harnest/connectors/oauth/start", nil, nil)
	// Require 200 OK from oauth/start before proceeding to callback.
	if status != http.StatusOK {
		t.Fatalf("oauth/start status = %d, body = %s", status, string(raw))
	}
	startCookie := findSessionCookie(t, cookies)
	var payload map[string]string
	decodeJSONBytes(t, raw, &payload)
	state, params := h.engine.recordAuthorizeURL(t, payload["url"])
	// Verify PKCE S256 parameters were included on the consent URL.
	if params.Get("code_challenge_method") != "S256" || params.Get("code_challenge") == "" {
		t.Fatalf("expected S256 PKCE params on authorize URL, got %v", params)
	}
	cbPath := "/_harnest/connectors/oauth/callback?code=valid-code&state=" + state
	cbStatus, cbRaw, cbCookies := h.doJSON(t, http.MethodGet, cbPath, startCookie, nil)
	// Verify callback succeeded with 303 See Other redirect.
	if cbStatus != http.StatusSeeOther {
		t.Fatalf("oauth/callback status = %d, body = %s", cbStatus, string(cbRaw))
	}
	return findSessionCookie(t, cbCookies)
}

// findSessionCookie locates _harnest_fused_session in cookies and verifies HttpOnly + SameSite=Lax.
func findSessionCookie(t *testing.T, cookies []*http.Cookie) *http.Cookie {
	t.Helper()
	for _, c := range cookies {
		// Inspect the Fused session cookie attributes once matched by name.
		if c.Name == sessionCookie {
			// Ensure session identifiers are never readable from document.cookie in JavaScript.
			if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
				t.Fatalf("cookie %s missing HttpOnly or SameSite=Lax: %+v", c.Name, c)
			}
			return c
		}
	}
	t.Fatalf("missing %s cookie in %+v", sessionCookie, cookies)
	return nil
}

// decodeJSONBytes unmarshals raw JSON into dst or fails the test.
func decodeJSONBytes(t *testing.T, raw []byte, dst any) {
	t.Helper()
	// Report raw body text alongside decode failures for clear diagnostics.
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode JSON %q: %v", string(raw), err)
	}
}

// assertStatus fails the test when gotStatus differs from wantStatus.
func assertStatus(t *testing.T, gotStatus, wantStatus int, raw []byte) {
	t.Helper()
	// Surface the response payload whenever an unexpected status code is returned.
	if gotStatus != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", gotStatus, wantStatus, string(raw))
	}
}

// TestConnectorsStatusUnconfiguredDisconnectedConnected verifies GET /_harnest/connectors across all 3 states.
func TestConnectorsStatusUnconfiguredDisconnectedConnected(t *testing.T) {
	unconf := newTestHarness(t, true, false)
	status, raw, _ := unconf.doJSON(t, http.MethodGet, "/_harnest/connectors", nil, nil)
	assertStatus(t, status, http.StatusOK, raw)
	var unconfBody map[string]bool
	decodeJSONBytes(t, raw, &unconfBody)
	// Unconfigured servers must report both available=false and connected=false.
	if unconfBody["available"] || unconfBody["connected"] {
		t.Fatalf("expected available=false connected=false, got %+v", unconfBody)
	}

	startStatus, startRaw, _ := unconf.doJSON(t, http.MethodPost, "/_harnest/connectors/oauth/start", nil, nil)
	assertStatus(t, startStatus, http.StatusNotFound, startRaw)

	h := newTestHarness(t, true, true)
	status, raw, _ = h.doJSON(t, http.MethodGet, "/_harnest/connectors", nil, nil)
	assertStatus(t, status, http.StatusOK, raw)
	var disconnBody map[string]bool
	decodeJSONBytes(t, raw, &disconnBody)
	// Configured servers without a session cookie must report available=true, connected=false.
	if !disconnBody["available"] || disconnBody["connected"] {
		t.Fatalf("expected available=true connected=false, got %+v", disconnBody)
	}

	cookie := h.connectSession(t)
	status, raw, _ = h.doJSON(t, http.MethodGet, "/_harnest/connectors", cookie, nil)
	assertStatus(t, status, http.StatusOK, raw)
	var connBody map[string]bool
	decodeJSONBytes(t, raw, &connBody)
	// Active sessions must report available=true, connected=true.
	if !connBody["available"] || !connBody["connected"] {
		t.Fatalf("expected available=true connected=true, got %+v", connBody)
	}
}

// TestOAuthStartCallbackRedirectAndDisconnect verifies dynamic registration, PKCE callback redirect, and disconnect.
func TestOAuthStartCallbackRedirectAndDisconnect(t *testing.T) {
	h := newTestHarness(t, true, true)
	status, raw, cookies := h.doJSON(t, http.MethodPost, "/_harnest/connectors/oauth/start", nil, nil)
	assertStatus(t, status, http.StatusOK, raw)
	startCookie := findSessionCookie(t, cookies)

	h.engine.mu.Lock()
	hadAuth := h.engine.registerHadAuthHeader
	regName, _ := h.engine.lastRegisterBody["name"].(string)
	h.engine.mu.Unlock()
	// Dynamic registration must be anonymous (no Authorization header) and titled "Harnest Studio".
	if hadAuth || regName != "Harnest Studio" {
		t.Fatalf("unexpected /oauth/register request: hadAuth=%v name=%q", hadAuth, regName)
	}

	var startBody map[string]string
	decodeJSONBytes(t, raw, &startBody)
	state, _ := h.engine.recordAuthorizeURL(t, startBody["url"])

	req, err := http.NewRequest(http.MethodGet, h.server.URL+"/_harnest/connectors/oauth/callback?code=valid-code&state="+state, nil)
	// Fail immediately if constructing the callback request fails.
	if err != nil {
		t.Fatalf("build callback request: %v", err)
	}
	req.AddCookie(startCookie)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := h.noRedirectClient().Do(req)
	// Fail if executing the cross-site top-level callback navigation fails.
	if err != nil {
		t.Fatalf("execute callback: %v", err)
	}
	defer resp.Body.Close()
	// Top-level consent redirect must return 303 See Other to /?view=studio&studioView=connections.
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != mcpViewURL {
		t.Fatalf("callback status=%d location=%q, want 303 %q", resp.StatusCode, resp.Header.Get("Location"), mcpViewURL)
	}

	discStatus, discRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/oauth/disconnect", startCookie, nil)
	assertStatus(t, discStatus, http.StatusOK, discRaw)
	srvStatus, srvRaw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/servers", startCookie, nil)
	assertStatus(t, srvStatus, http.StatusConflict, srvRaw)
}

// TestOAuthCallbackRejectsInvalidExpiredReplayedAndCrossBrowserStates verifies fail-closed HTML error cards.
func TestOAuthCallbackRejectsInvalidExpiredReplayedAndCrossBrowserStates(t *testing.T) {
	h := newTestHarness(t, true, true)

	// Forged state must render the HTML failure card with Studio redirect script.
	status, raw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/oauth/callback?code=valid-code&state=forged", nil, nil)
	assertStatus(t, status, http.StatusOK, raw)
	assertOAuthErrorCard(t, string(raw), "OAuth state is missing or already consumed")

	// Missing code/state and upstream error parameter must render informative HTML cards.
	status, raw, _ = h.doJSON(t, http.MethodGet, "/_harnest/connectors/oauth/callback?code=only", nil, nil)
	assertStatus(t, status, http.StatusOK, raw)
	assertOAuthErrorCard(t, string(raw), "Missing OAuth code or state")

	status, raw, _ = h.doJSON(t, http.MethodGet, "/_harnest/connectors/oauth/callback?error=access_denied", nil, nil)
	assertStatus(t, status, http.StatusOK, raw)
	assertOAuthErrorCard(t, string(raw), "Fused authorization failed: access_denied")

	// Expired flow (past 600s flowTTL) must fail closed.
	expiredState, expiredCookie := startFlowForTest(t, h)
	h.clock.Advance(flowTTL + time.Second)
	status, raw, _ = h.doJSON(t, http.MethodGet, "/_harnest/connectors/oauth/callback?code=valid-code&state="+expiredState, expiredCookie, nil)
	assertStatus(t, status, http.StatusOK, raw)
	assertOAuthErrorCard(t, string(raw), "OAuth flow expired or belongs to another browser")

	// Cross-browser cookie mismatch and replayed state must both fail closed.
	verifyReplayAndBrowserBinding(t, h)
}

// verifyReplayAndBrowserBinding tests cross-browser cookie rejection and state single-use enforcement.
func verifyReplayAndBrowserBinding(t *testing.T, h *testHarness) {
	t.Helper()
	otherBrowserState, _ := startFlowForTest(t, h)
	wrongCookie := &http.Cookie{Name: sessionCookie, Value: "different-browser"}
	status, raw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/oauth/callback?code=valid-code&state="+otherBrowserState, wrongCookie, nil)
	assertStatus(t, status, http.StatusOK, raw)
	assertOAuthErrorCard(t, string(raw), "OAuth flow expired or belongs to another browser")

	validState, validCookie := startFlowForTest(t, h)
	cbURL := "/_harnest/connectors/oauth/callback?code=valid-code&state=" + validState
	firstStatus, firstRaw, _ := h.doJSON(t, http.MethodGet, cbURL, validCookie, nil)
	assertStatus(t, firstStatus, http.StatusSeeOther, firstRaw)
	replayStatus, replayRaw, _ := h.doJSON(t, http.MethodGet, cbURL, validCookie, nil)
	assertStatus(t, replayStatus, http.StatusOK, replayRaw)
	assertOAuthErrorCard(t, string(replayRaw), "OAuth state is missing or already consumed")
}

// startFlowForTest initiates one /oauth/start handshake and returns its state and session cookie.
func startFlowForTest(t *testing.T, h *testHarness) (string, *http.Cookie) {
	t.Helper()
	status, raw, cookies := h.doJSON(t, http.MethodPost, "/_harnest/connectors/oauth/start", nil, nil)
	assertStatus(t, status, http.StatusOK, raw)
	var body map[string]string
	decodeJSONBytes(t, raw, &body)
	state, _ := h.engine.recordAuthorizeURL(t, body["url"])
	return state, findSessionCookie(t, cookies)
}

// assertOAuthErrorCard checks that htmlDoc contains the error message and the Studio return redirect URL.
func assertOAuthErrorCard(t *testing.T, htmlDoc, wantSubstring string) {
	t.Helper()
	// Confirm both the escaped error summary and the return script target appear in the HTML card.
	if !strings.Contains(htmlDoc, wantSubstring) || !strings.Contains(htmlDoc, mcpViewURL) {
		t.Fatalf("HTML card missing %q or %q:\n%s", wantSubstring, mcpViewURL, htmlDoc)
	}
}

// TestPendingFlowsCapAndExpiryPruning verifies maxPendingFlows (32) enforcement and stale flow eviction.
func TestPendingFlowsCapAndExpiryPruning(t *testing.T) {
	h := newTestHarness(t, true, true)
	for i := 0; i < maxPendingFlows; i++ {
		status, raw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/oauth/start", nil, nil)
		assertStatus(t, status, http.StatusOK, raw)
	}
	// The 33rd concurrent pending login must be rejected with HTTP 502 while 32 flows remain unexpired.
	overStatus, overRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/oauth/start", nil, nil)
	assertStatus(t, overStatus, http.StatusBadGateway, overRaw)

	// Advancing past flowTTL must prune expired entries and allow new logins again.
	h.clock.Advance(flowTTL + time.Second)
	afterStatus, afterRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/oauth/start", nil, nil)
	assertStatus(t, afterStatus, http.StatusOK, afterRaw)
}

// TestServersVersionsServicesOperationsCreateAndToken verifies all authenticated Fused management routes.
func TestServersVersionsServicesOperationsCreateAndToken(t *testing.T) {
	h := newTestHarness(t, true, true)
	// Disconnected requests must fail with 409 Conflict.
	disconnStatus, disconnRaw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/servers", nil, nil)
	assertStatus(t, disconnStatus, http.StatusConflict, disconnRaw)

	cookie := h.connectSession(t)
	verifyServersAndVersionsRoutes(t, h, cookie)
	verifyServicesAndOperationsRoutes(t, h, cookie)
	verifyCreateAndTokenRoutes(t, h, cookie)
}

// verifyServersAndVersionsRoutes checks /servers and /servers/{name}/versions wire payloads and pagination.
func verifyServersAndVersionsRoutes(t *testing.T, h *testHarness, cookie *http.Cookie) {
	t.Helper()
	status, raw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/servers?limit=2&offset=0", cookie, nil)
	assertStatus(t, status, http.StatusOK, raw)
	var servers serversResponse
	decodeJSONBytes(t, raw, &servers)
	// Fake engine preloads 4 server versions total; limit=2 returns a 2-item page.
	if servers.Total != 4 || len(servers.Items) != 2 {
		t.Fatalf("unexpected /servers page: %+v", servers)
	}

	badLimitStatus, badLimitRaw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/servers?limit=abc", cookie, nil)
	assertStatus(t, badLimitStatus, http.StatusUnprocessableEntity, badLimitRaw)

	verStatus, verRaw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/servers/support-agent/versions?limit=2&offset=1", cookie, nil)
	assertStatus(t, verStatus, http.StatusOK, verRaw)
	var versions serversResponse
	decodeJSONBytes(t, verRaw, &versions)
	// support-agent has 3 versions in fixture; offset=1 limit=2 returns 2 versions with total=3.
	if versions.Total != 3 || len(versions.Items) != 2 {
		t.Fatalf("unexpected /versions page: %+v", versions)
	}
}

// verifyServicesAndOperationsRoutes checks /services and /services/{service_id}/operations plus 502 error mapping.
func verifyServicesAndOperationsRoutes(t *testing.T, h *testHarness, cookie *http.Cookie) {
	t.Helper()
	svcStatus, svcRaw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/services", cookie, nil)
	assertStatus(t, svcStatus, http.StatusOK, svcRaw)
	var svcs servicesResponse
	decodeJSONBytes(t, svcRaw, &svcs)
	// Second fixture service has empty service_name and must fall back to service_slug.
	if len(svcs.Items) != 2 || svcs.Items[1].Name != "verify-service-b" {
		t.Fatalf("unexpected /services items: %+v", svcs.Items)
	}

	opStatus, opRaw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/services/svc-a/operations?version=svc-a-v1", cookie, nil)
	assertStatus(t, opStatus, http.StatusOK, opRaw)
	var ops operationsResponse
	decodeJSONBytes(t, opRaw, &ops)
	// Verify operations list and forwarded GraphQL variables.
	if len(ops.Items) != 2 || ops.Items[0].Name != "addPet" {
		t.Fatalf("unexpected /operations items: %+v", ops.Items)
	}

	h.engine.mu.Lock()
	h.engine.failOperations = true
	h.engine.mu.Unlock()
	failStatus, failRaw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/services/svc-a/operations?version=1.0", cookie, nil)
	assertStatus(t, failStatus, http.StatusBadGateway, failRaw)
	h.engine.mu.Lock()
	h.engine.failOperations = false
	h.engine.mu.Unlock()
}

// verifyCreateAndTokenRoutes checks /create deployment config generation and /token conflict/env fallbacks.
func verifyCreateAndTokenRoutes(t *testing.T, h *testHarness, cookie *http.Cookie) {
	t.Helper()
	// Empty services list must return 422 Unprocessable Entity matching FastAPI validation.
	emptyStatus, emptyRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/create", cookie, map[string]any{
		"name":     "studio-mcp",
		"services": []any{},
	})
	assertStatus(t, emptyStatus, http.StatusUnprocessableEntity, emptyRaw)

	createBody := map[string]any{
		"name":        "studio-mcp",
		"description": "   ",
		"services": []map[string]any{
			{"slug": "verify-service-a", "version": "1.0.27"},
			{"slug": "verify-service-b", "version": "2.1.0", "selectAll": false, "operations": []string{"addPet"}},
		},
	}
	cStatus, cRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/create", cookie, createBody)
	assertStatus(t, cStatus, http.StatusOK, cRaw)
	var created connectorResult
	decodeJSONBytes(t, cRaw, &created)
	// Verify response wire keys and blank-description fallback on the deployed config.
	if created.Name != "studio-mcp" || created.TokenEnv != "HARNEST_MCP_STUDIO_MCP_TOKEN" || created.Token != "tok-secret-1" {
		t.Fatalf("unexpected /create response: %+v", created)
	}
	assertDeployedConfigShape(t, h)
	verifyTokenEndpointFallbacks(t, h, cookie)
}

// assertDeployedConfigShape verifies the declarative `kind: mcp` payload sent to DeployMcpServer.
func assertDeployedConfigShape(t *testing.T, h *testHarness) {
	t.Helper()
	h.engine.mu.Lock()
	deployed := h.engine.lastDeployedConfig
	h.engine.mu.Unlock()
	// Blank descriptions must fall back to the server name rather than sending an empty string.
	if deployed["description"] != "studio-mcp" || deployed["kind"] != "mcp" || deployed["bucket"] != "default" {
		t.Fatalf("unexpected deployed MCP config header: %+v", deployed)
	}
	svcs, _ := deployed["services"].(map[string]any)
	svcA, _ := svcs["verify-service-a"].(map[string]any)
	svcB, _ := svcs["verify-service-b"].(map[string]any)
	// Omitted selectAll must default to select_all=true; selectAll=false must send operations allowlist.
	if svcA["select_all"] != true || svcB["operations"] == nil {
		t.Fatalf("unexpected deployed service selections: %+v", svcs)
	}
}

// verifyTokenEndpointFallbacks tests /token normal issuance, app_token_name_conflict, and pre-set token env vars.
func verifyTokenEndpointFallbacks(t *testing.T, h *testHarness, cookie *http.Cookie) {
	t.Helper()
	tStatus, tRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/token", cookie, map[string]any{
		"name":      "support-agent",
		"tokenName": "ci",
	})
	assertStatus(t, tStatus, http.StatusOK, tRaw)
	var tokRes tokenResultPayload
	decodeJSONBytes(t, tRaw, &tokRes)
	// Verify minted token plaintext and derived environment variable name.
	if tokRes.Token != "tok-secret-1" || tokRes.TokenEnv != "HARNEST_MCP_SUPPORT_AGENT_TOKEN" {
		t.Fatalf("unexpected /token response: %+v", tokRes)
	}

	// Simulate app_token_name_conflict: must return 200 OK with empty token string, matching v0.5.1.
	h.engine.mu.Lock()
	h.engine.tokenConflict = true
	h.engine.mu.Unlock()
	confStatus, confRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/token", cookie, map[string]any{"name": "support-agent"})
	assertStatus(t, confStatus, http.StatusOK, confRaw)
	decodeJSONBytes(t, confRaw, &tokRes)
	// Existing label conflicts must yield an empty token instead of failing the connect flow.
	if tokRes.Token != "" {
		t.Fatalf("expected empty token on conflict, got %+v", tokRes)
	}
	h.engine.mu.Lock()
	h.engine.tokenConflict = false
	beforeCalls := h.engine.tokenMintCalls
	h.engine.mu.Unlock()

	// Pre-existing HARNEST_MCP_SUPPORT_AGENT_TOKEN in env must skip remote token generation altogether.
	h.setenv("HARNEST_MCP_SUPPORT_AGENT_TOKEN", "already-configured-secret")
	envStatus, envRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/token", cookie, map[string]any{"name": "support-agent"})
	assertStatus(t, envStatus, http.StatusOK, envRaw)
	h.engine.mu.Lock()
	afterCalls := h.engine.tokenMintCalls
	h.engine.mu.Unlock()
	// Confirm POST /workspace/app-tokens was not invoked when the env var was already populated.
	if afterCalls != beforeCalls {
		t.Fatalf("expected zero token mint calls when env var is set, got %d -> %d", beforeCalls, afterCalls)
	}
}

// TestAddPersistsSecretFreeMCPServerSpecAndEnforcesEditability verifies POST /_harnest/connectors/add requirements.
func TestAddPersistsSecretFreeMCPServerSpecAndEnforcesEditability(t *testing.T) {
	// Read-only workspaces (!Editable) must return 403 editingUnavailable without minting tokens.
	readOnly := newTestHarness(t, false, true)
	roCookie := readOnly.connectSession(t)
	roStatus, roRaw, _ := readOnly.doJSON(t, http.MethodPost, "/_harnest/connectors/add", roCookie, map[string]any{
		"name":    "support-agent",
		"version": "1.0.0",
	})
	assertStatus(t, roStatus, http.StatusForbidden, roRaw)
	// Ensure the exact v0.5.1 Builder error detail is returned when editing is unavailable.
	if !strings.Contains(string(roRaw), editingUnavailable) || len(readOnly.writer.recordedCalls()) != 0 {
		t.Fatalf("unexpected !Editable response: %s", string(roRaw))
	}

	verifyNilWriterRejected(t)

	h := newTestHarness(t, true, true)
	cookie := h.connectSession(t)
	verifyInactiveVersionRejectedOnAdd(t, h, cookie)
	verifyValidAddPersistsEnvReferenceOnly(t, h, cookie)
}

// verifyNilWriterRejected confirms Editable=true with a nil ProjectWriter also returns 403 editingUnavailable.
func verifyNilWriterRejected(t *testing.T) {
	t.Helper()
	mux := http.NewServeMux()
	for _, route := range Routes(Config{Editable: true, Writer: nil}) {
		mux.Handle(route.Pattern, route.Handler)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()
	resp, err := srv.Client().Post(srv.URL+"/_harnest/connectors/add", "application/json", strings.NewReader(`{"name":"a","version":"1.0.0"}`))
	// Fail immediately on loopback HTTP error.
	if err != nil {
		t.Fatalf("POST /add against nil writer: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	assertStatus(t, resp.StatusCode, http.StatusForbidden, raw)
}

// verifyInactiveVersionRejectedOnAdd ensures inactive versions return 502 and never touch ProjectWriter.
func verifyInactiveVersionRejectedOnAdd(t *testing.T, h *testHarness, cookie *http.Cookie) {
	t.Helper()
	status, raw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/add", cookie, map[string]any{
		"name":    "support-agent",
		"version": "0.9.0",
	})
	assertStatus(t, status, http.StatusBadGateway, raw)
	// Confirm ProjectWriter was not invoked for an inactive server version.
	if len(h.writer.recordedCalls()) != 0 {
		t.Fatalf("expected 0 writer calls on inactive version, got %d", len(h.writer.recordedCalls()))
	}
}

// verifyValidAddPersistsEnvReferenceOnly checks that MCPServerSpec sent to ProjectWriter has zero literal secrets.
func verifyValidAddPersistsEnvReferenceOnly(t *testing.T, h *testHarness, cookie *http.Cookie) {
	t.Helper()
	status, raw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/add", cookie, map[string]any{
		"name":       "support-agent",
		"version":    "1.1.0",
		"allowTools": []string{"lookupTicket"},
	})
	assertStatus(t, status, http.StatusOK, raw)
	var res connectorResult
	decodeJSONBytes(t, raw, &res)
	// Browser payload returns the one-time token once while referencing HARNEST_MCP_SUPPORT_AGENT_TOKEN.
	if res.Token != "tok-secret-1" || res.URL != "https://engine.fused.test/mcp/support-agent@1.1.0" {
		t.Fatalf("unexpected /add response: %+v", res)
	}
	assertPersistedSpecHasNoSecrets(t, h.writer.recordedCalls(), res.URL)
	verifyDuplicateAddConflict(t, h, cookie)
}

// assertPersistedSpecHasNoSecrets inspects the recorded ProjectWriter call for env-only auth and zero secrets.
func assertPersistedSpecHasNoSecrets(t *testing.T, calls []recordedMCPAdd, wantURL string) {
	t.Helper()
	// Confirm exactly one MCP server spec was persisted through ProjectWriter.
	if len(calls) != 1 || calls[0].Name != "support-agent" {
		t.Fatalf("unexpected ProjectWriter calls: %+v", calls)
	}
	spec := calls[0].Spec
	// Verify streamable_http transport and pinned versioned endpoint URL.
	if spec.Transport != "streamable_http" || spec.URL == nil || *spec.URL != wantURL {
		t.Fatalf("unexpected persisted spec transport/URL: %+v", spec)
	}
	wantHeader := "Bearer ${HARNEST_MCP_SUPPORT_AGENT_TOKEN}"
	// HeadersEnv must reference the env var template, never the literal secret value.
	if spec.HeadersEnv["Authorization"] != wantHeader {
		t.Fatalf("unexpected Authorization header template: %+v", spec.HeadersEnv)
	}
	// Verify optional allowTools filter was copied onto the persisted spec.
	if len(spec.AllowTools) != 1 || spec.AllowTools[0] != "lookupTicket" {
		t.Fatalf("unexpected persisted allowTools: %+v", spec.AllowTools)
	}
	serialized, _ := json.Marshal(spec)
	// Guarantee zero literal secrets appear anywhere in the persisted MCPServerSpec JSON.
	if strings.Contains(string(serialized), "tok-secret-1") {
		t.Fatalf("persisted MCPServerSpec leaked literal token secret: %s", string(serialized))
	}
}

// verifyDuplicateAddConflict confirms ProjectWriter os.ErrExist maps to HTTP 409 Conflict.
func verifyDuplicateAddConflict(t *testing.T, h *testHarness, cookie *http.Cookie) {
	t.Helper()
	h.writer.mu.Lock()
	h.writer.nextErr = os.ErrExist
	h.writer.mu.Unlock()
	dupStatus, dupRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/add", cookie, map[string]any{
		"name":    "support-agent",
		"version": "1.1.0",
	})
	assertStatus(t, dupStatus, http.StatusConflict, dupRaw)
}

// TestCustomScopesAndUpstreamFailureMappings verifies scope env overrides, strict JSON 422, and 502 mappings.
func TestCustomScopesAndUpstreamFailureMappings(t *testing.T) {
	h := newTestHarness(t, true, true)
	h.setenv("HARNEST_FUSED_OAUTH_SCOPES", "app.read,service.read")
	// Rebuild routes so newService reads the custom HARNEST_FUSED_OAUTH_SCOPES value.
	customMux := http.NewServeMux()
	for _, route := range Routes(Config{
		Editable:   true,
		Writer:     h.writer,
		HTTPClient: h.engine.server.Client(),
		Getenv:     h.getenv,
		Now:        h.clock.Now,
	}) {
		customMux.Handle(route.Pattern, route.Handler)
	}
	customSrv := httptest.NewServer(customMux)
	defer customSrv.Close()

	resp, err := customSrv.Client().Post(customSrv.URL+"/_harnest/connectors/oauth/start", "application/json", nil)
	// Fail immediately on loopback HTTP error.
	if err != nil {
		t.Fatalf("custom scope oauth/start failed: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assertStatus(t, resp.StatusCode, http.StatusOK, raw)
	// Verify custom comma-separated scopes appear space-joined in the authorize URL.
	if !strings.Contains(string(raw), "app.read+service.read") && !strings.Contains(string(raw), "app.read%20service.read") {
		t.Fatalf("expected custom scopes in authorize URL, got %s", string(raw))
	}

	verifyUpstreamFailureTranslations(t, h)
}

// verifyUpstreamFailureTranslations tests registration 503, bad OAuth code, GraphQL errors, unknown family, and expired refresh.
func verifyUpstreamFailureTranslations(t *testing.T, h *testHarness) {
	t.Helper()
	// Unconfigured callback must render HTML error card instead of 404 JSON.
	unconf := newTestHarness(t, false, false)
	uStatus, uRaw, _ := unconf.doJSON(t, http.MethodGet, "/_harnest/connectors/oauth/callback?code=x&state=y", nil, nil)
	assertStatus(t, uStatus, http.StatusOK, uRaw)
	assertOAuthErrorCard(t, string(uRaw), "Fused connectors are not configured")

	// Rejected authorization code on callback must render the OAuth error_description on the HTML card.
	badCodeState, badCodeCookie := startFlowForTest(t, h)
	bcStatus, bcRaw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/oauth/callback?code=bad&state="+badCodeState, badCodeCookie, nil)
	assertStatus(t, bcStatus, http.StatusOK, bcRaw)
	assertOAuthErrorCard(t, string(bcRaw), "authorization code rejected")

	// Registration HTTP 503 must map to 502 Bad Gateway.
	h.engine.mu.Lock()
	h.engine.registerStatus = http.StatusServiceUnavailable
	h.engine.mu.Unlock()
	regStatus, regRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/oauth/start", nil, nil)
	assertStatus(t, regStatus, http.StatusBadGateway, regRaw)
	h.engine.mu.Lock()
	h.engine.registerStatus = 0
	h.engine.mu.Unlock()

	verifyAdminAndRefreshErrors(t, h)
}

// verifyAdminAndRefreshErrors checks unknown JSON fields (422), GraphQL errors (502), unknown family (502), and failed refresh (502).
func verifyAdminAndRefreshErrors(t *testing.T, h *testHarness) {
	t.Helper()
	cookie := h.connectSession(t)

	// Unknown JSON keys must be rejected with 422 matching Pydantic extra="forbid".
	unkStatus, unkRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/token", cookie, map[string]any{
		"name":    "support-agent",
		"unknown": true,
	})
	assertStatus(t, unkStatus, http.StatusUnprocessableEntity, unkRaw)

	// Unknown server family reference during token minting must map to 502.
	famStatus, famRaw, _ := h.doJSON(t, http.MethodPost, "/_harnest/connectors/token", cookie, map[string]any{
		"name": "unknown-server",
	})
	assertStatus(t, famStatus, http.StatusBadGateway, famRaw)

	// GraphQL errors array from /engine/graphql must map to 502.
	h.engine.mu.Lock()
	h.engine.failGraphQLMessage = "workspace quota exceeded"
	h.engine.mu.Unlock()
	gqlStatus, gqlRaw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/services", cookie, nil)
	assertStatus(t, gqlStatus, http.StatusBadGateway, gqlRaw)

	// Failed refresh on an expired session must return 502 prompting workspace reconnect.
	h.engine.mu.Lock()
	h.engine.failGraphQLMessage = ""
	h.engine.failRefresh = true
	h.engine.mu.Unlock()
	h.clock.Advance(2 * time.Hour)
	expStatus, expRaw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/services", cookie, nil)
	assertStatus(t, expStatus, http.StatusBadGateway, expRaw)
}

// TestLoopbackDNSRebindingAndCrossOriginGuards verifies 403 rejection across remote and cross-origin requests.
func TestLoopbackDNSRebindingAndCrossOriginGuards(t *testing.T) {
	h := newTestHarness(t, true, true)

	// Non-loopback client IP must be rejected with 403 Forbidden on every protected route.
	remoteReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8000/_harnest/connectors/add", strings.NewReader(`{"name":"a","version":"1.0"}`))
	remoteReq.RemoteAddr = "203.0.113.5:4321"
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, remoteReq)
	assertStatus(t, rec.Code, http.StatusForbidden, rec.Body.Bytes())

	// DNS-rebinding Host header from a loopback socket must also be rejected with 403 Forbidden.
	rebindReq := httptest.NewRequest(http.MethodGet, "http://rebind.attacker.test:8000/_harnest/connectors", nil)
	rebindReq.RemoteAddr = "127.0.0.1:4321"
	rec = httptest.NewRecorder()
	h.mux.ServeHTTP(rec, rebindReq)
	assertStatus(t, rec.Code, http.StatusForbidden, rec.Body.Bytes())

	// Cross-origin Origin header must be rejected with 403 Forbidden.
	originReq := httptest.NewRequest(http.MethodPost, "http://localhost:8000/_harnest/connectors/oauth/start", nil)
	originReq.RemoteAddr = "[::1]:4321"
	originReq.Header.Set("Origin", "http://evil.example.com")
	rec = httptest.NewRecorder()
	h.mux.ServeHTTP(rec, originReq)
	assertStatus(t, rec.Code, http.StatusForbidden, rec.Body.Bytes())

	// Sec-Fetch-Site: cross-site must be rejected with 403 Forbidden on non-callback routes.
	fetchReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8000/_harnest/connectors", nil)
	fetchReq.RemoteAddr = "127.0.0.1:4321"
	fetchReq.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	h.mux.ServeHTTP(rec, fetchReq)
	assertStatus(t, rec.Code, http.StatusForbidden, rec.Body.Bytes())
}

// TestConcurrentTokenRefreshSingleRotation verifies expired OAuth grants refresh once under concurrent load.
func TestConcurrentTokenRefreshSingleRotation(t *testing.T) {
	h := newTestHarness(t, true, true)
	cookie := h.connectSession(t)

	// Expire the initial access token both on the clock and on the fake Engine's active token table.
	h.engine.mu.Lock()
	delete(h.engine.validAccessTokens, "access-initial")
	h.engine.mu.Unlock()
	h.clock.Advance(2 * time.Hour)

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, raw, _ := h.doJSON(t, http.MethodGet, "/_harnest/connectors/servers", cookie, nil)
			// Report any concurrent worker that failed to transparently rotate and list servers.
			if status != http.StatusOK {
				errs <- errors.New(string(raw))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent request during refresh failed: %v", err)
	}
	h.engine.mu.Lock()
	refreshes := h.engine.refreshCalls
	h.engine.mu.Unlock()
	// refreshMu must serialize rotation so all 8 concurrent callers share a single refresh grant.
	if refreshes != 1 {
		t.Fatalf("refreshCalls = %d, want 1", refreshes)
	}
}
