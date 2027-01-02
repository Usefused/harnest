// Live CLI end-to-end tests for MCP OAuth 2.1 storage: custom SessionStore fallback, multi-replica BYODB, and encrypted SQLite.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// TestMCPOAuthStorageE2E exercises the compiled harnest binary end-to-end across all persistent MCP OAuth storage modes.
func TestMCPOAuthStorageE2E(t *testing.T) {
	harnestBin := buildHarnestForE2E(t)
	// Confirm the compiled core CLI carries no PostgreSQL or Redis drivers.
	assertLinkedModules(t, harnestBin, nil, []string{"github.com/jackc/pgx/v5", "github.com/redis/go-redis/v9"})

	oauthMCP := newE2EOAuthMCPServer(t)
	llmSrv := newE2EOAuthLLMServer(t)

	t.Run("python session store fallback", func(t *testing.T) {
		requireLifecycleToolchain(t, "python")
		runPythonSessionFallbackOAuthE2E(t, harnestBin, oauthMCP, llmSrv)
	})
	t.Run("multi-replica mcpOAuthStore", func(t *testing.T) {
		requireLifecycleToolchain(t, "python")
		runMultiReplicaBYODBOAuthE2E(t, harnestBin, oauthMCP, llmSrv)
	})
	t.Run("encrypted sqlite restart", func(t *testing.T) {
		runSQLiteEncryptedOAuthE2E(t, harnestBin, oauthMCP, llmSrv)
	})
	t.Run("go session store fallback", func(t *testing.T) {
		runGoSessionFallbackOAuthE2E(t, harnestBin, oauthMCP, llmSrv)
	})
}

// runPythonSessionFallbackOAuthE2E proves custom lifecycle.session_store persists encrypted OAuth tokens across restart while hiding them from /sessions.
func runPythonSessionFallbackOAuthE2E(t *testing.T, harnestBin string, oauthMCP *e2eOAuthMCPServer, llmSrv *httptest.Server) {
	dir := scaffoldOAuthE2EProject(t, harnestBin, "python", oauthMCP.url(), llmSrv.URL, "", "")
	writeE2EFile(t, filepath.Join(dir, "lifecycle", "session_store.py"), pyCustomSessionStoreSource, 0o644)

	dbPath := filepath.Join(t.TempDir(), "sessions.json")
	env := oauthE2EEnv(llmSrv.URL, "E2E_SESSION_DB="+dbPath, "HARNEST_MCP_OAUTH_ENCRYPTION_KEY="+randomAESKeyBase64(t))

	srv1 := startE2EServer(t, dir, env, harnestBin, "serve", dir)
	// Confirm both users start disconnected before any authorization handshake.
	assertOAuthConnected(t, srv1.url, "alice", false)
	beforeTokens := oauthMCP.issuedCount()
	driveOAuthFlowE2E(t, srv1.url, "alice")
	assertOAuthConnected(t, srv1.url, "alice", true)
	assertOAuthConnected(t, srv1.url, "bob", false)

	oauthRecordID := assertEncryptedSessionDB(t, dbPath, oauthMCP.issuedSince(beforeTokens))
	assertOAuthSessionIsolationE2E(t, srv1.url, "alice", oauthRecordID)

	// Hard-stop and restart harnest serve to verify tokens survive process teardown.
	srv1.stop(t)
	srv2 := startE2EServer(t, dir, env, harnestBin, "serve", dir)
	assertOAuthConnected(t, srv2.url, "alice", true)
	assertOAuthMCPToolTurn(t, srv2.url, "alice")

	// Disconnect must trigger RFC 7009 revocation and remove the hidden token record.
	beforeRevokes := oauthMCP.revokedCount()
	doOAuthHTTP(t, http.MethodPost, srv2.url+"/mcp/demo/oauth/disconnect", "alice", map[string]any{}, http.StatusOK)
	if oauthMCP.revokedCount() <= beforeRevokes {
		t.Fatalf("expected RFC 7009 /revoke call on disconnect")
	}
	assertOAuthConnected(t, srv2.url, "alice", false)
	if strings.Contains(string(mustReadTestFile(t, dbPath)), "_harnest_mcp_oauth:tok:") {
		t.Fatalf("expected disconnected token record to be deleted from custom SessionStore")
	}
}

// runMultiReplicaBYODBOAuthE2E proves /start on replica A and /callback on replica B share state via lifecycle.mcp_oauth_store.
func runMultiReplicaBYODBOAuthE2E(t *testing.T, harnestBin string, oauthMCP *e2eOAuthMCPServer, llmSrv *httptest.Server) {
	portB := reserveFreeTCPPort(t)
	redirectURL := fmt.Sprintf("http://127.0.0.1:%d/mcp/demo/oauth/callback", portB)
	dir := scaffoldOAuthE2EProject(t, harnestBin, "python", oauthMCP.url(), llmSrv.URL, redirectURL, "")
	writeE2EFile(t, filepath.Join(dir, "lifecycle", "mcp_oauth_store.py"), pyCustomMCPOAuthStoreSource, 0o644)

	dbPath := filepath.Join(t.TempDir(), "oauth_byodb.json")
	env := oauthE2EEnv(llmSrv.URL, "E2E_OAUTH_DB="+dbPath)

	repA := startE2EServer(t, dir, env, harnestBin, "serve", dir)
	repB := startE2EServerOnPort(t, dir, env, portB, harnestBin, "serve", dir)

	// Start flow on Replica A; redirectUrl sends callback to Replica B.
	driveOAuthFlowE2E(t, repA.url, "alice")
	// Replica A must immediately observe the token persisted by Replica B and call the MCP tool.
	assertOAuthConnected(t, repA.url, "alice", true)
	assertOAuthMCPToolTurn(t, repA.url, "alice")

	// Disconnect on Replica A must propagate immediately to Replica B.
	doOAuthHTTP(t, http.MethodPost, repA.url+"/mcp/demo/oauth/disconnect", "alice", map[string]any{}, http.StatusOK)
	assertOAuthConnected(t, repB.url, "alice", false)
}

// runSQLiteEncryptedOAuthE2E proves spec.storage.mcpOAuth sqlite encrypts tokens at rest, survives restart, and fails closed on key mismatch.
func runSQLiteEncryptedOAuthE2E(t *testing.T, harnestBin string, oauthMCP *e2eOAuthMCPServer, llmSrv *httptest.Server) {
	storageBlock := "  storage:\n    mcpOAuth:\n      kind: sqlite\n      path: .harnest/mcp_oauth.db\n"
	dir := scaffoldOAuthE2EProject(t, harnestBin, "go", oauthMCP.url(), llmSrv.URL, "", storageBlock)
	// Remove Go entrypoint so this subtest runs purely declaratively without Go compilation overhead.
	_ = os.Remove(filepath.Join(dir, "agent.go"))
	_ = os.Remove(filepath.Join(dir, "go.mod"))

	keyA := randomAESKeyBase64(t)
	envA := oauthE2EEnv(llmSrv.URL, "HARNEST_MCP_OAUTH_ENCRYPTION_KEY="+keyA)
	srv1 := startE2EServer(t, dir, envA, harnestBin, "serve", dir)

	beforeTokens := oauthMCP.issuedCount()
	driveOAuthFlowE2E(t, srv1.url, "alice")
	assertOAuthConnected(t, srv1.url, "alice", true)
	srv1.stop(t)

	// Confirm raw SQLite file never stores plaintext OAuth secrets on disk.
	rawDB := mustReadTestFile(t, filepath.Join(dir, ".harnest", "mcp_oauth.db"))
	for _, secret := range oauthMCP.issuedSince(beforeTokens) {
		if bytes.Contains(rawDB, []byte(secret)) {
			t.Fatalf("plaintext OAuth secret leaked into SQLite database")
		}
	}

	// Restart with matching key: token must decrypt and execute MCP tool.
	srv2 := startE2EServer(t, dir, envA, harnestBin, "serve", dir)
	assertOAuthConnected(t, srv2.url, "alice", true)
	assertOAuthMCPToolTurn(t, srv2.url, "alice")
	srv2.stop(t)

	// Restart with a different key: encrypted token must fail closed as disconnected and refuse MCP tool execution.
	envWrong := oauthE2EEnv(llmSrv.URL, "HARNEST_MCP_OAUTH_ENCRYPTION_KEY="+randomAESKeyBase64(t))
	srv3 := startE2EServer(t, dir, envWrong, harnestBin, "serve", dir)
	assertOAuthConnected(t, srv3.url, "alice", false)
	wrongTurn := doOAuthHTTP(t, http.MethodPost, srv3.url+"/responses", "alice", map[string]any{"input": "ping demo"}, http.StatusOK)
	if strings.Contains(string(wrongTurn), "MCP_RESULT=pong:") {
		t.Fatalf("wrong encryption key must fail closed instead of authorizing MCP call: %s", wrongTurn)
	}
}

// runGoSessionFallbackOAuthE2E proves a compiled Go project using harnest.Lifecycle.SessionStore persists MCP OAuth across restart.
func runGoSessionFallbackOAuthE2E(t *testing.T, harnestBin string, oauthMCP *e2eOAuthMCPServer, llmSrv *httptest.Server) {
	dir := scaffoldOAuthE2EProject(t, harnestBin, "go", oauthMCP.url(), llmSrv.URL, "", "")
	sdkGoDir, err := filepath.Abs(filepath.Join("..", "..", "sdk", "go"))
	if err != nil {
		t.Fatal(err)
	}
	goMod := fmt.Sprintf("module e2e_go_oauth_fallback\n\ngo 1.25.0\n\nrequire github.com/usefused/harnest/sdk/go v0.0.0\n\nreplace github.com/usefused/harnest/sdk/go => %s\n", sdkGoDir)
	writeE2EFile(t, filepath.Join(dir, "go.mod"), goMod, 0o644)
	writeE2EFile(t, filepath.Join(dir, "agent.go"), goOAuthAgentSource, 0o644)
	writeE2EFile(t, filepath.Join(dir, "lifecycle", "session_store.go"), goCustomSessionStoreSource, 0o644)

	dbPath := filepath.Join(t.TempDir(), "go_sessions.json")
	env := oauthE2EEnv(llmSrv.URL, "E2E_GO_SESSION_DB="+dbPath, "HARNEST_MCP_OAUTH_ENCRYPTION_KEY="+randomAESKeyBase64(t))

	srv1 := startE2EServer(t, dir, env, harnestBin, "serve", dir)
	driveOAuthFlowE2E(t, srv1.url, "alice")
	assertOAuthConnected(t, srv1.url, "alice", true)
	srv1.stop(t)

	srv2 := startE2EServer(t, dir, env, harnestBin, "serve", dir)
	assertOAuthConnected(t, srv2.url, "alice", true)
	assertOAuthMCPToolTurn(t, srv2.url, "alice")
}

// scaffoldOAuthE2EProject initializes a project with harnest init and configures header auth plus an OAuth MCP server.
func scaffoldOAuthE2EProject(t *testing.T, harnestBin, lang, mcpBaseURL, llmBaseURL, redirectURL, extraStorageYAML string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "oauth-agent")
	args := []string{"init", dir, "--lang", lang}
	cmd := exec.Command(harnestBin, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("harnest %v failed: %v\n%s", args, err, out)
	}
	// Remove default scaffolded lifecycle files so only the test's storage hooks run.
	entries, _ := os.ReadDir(filepath.Join(dir, "lifecycle"))
	for _, entry := range entries {
		if !entry.IsDir() && entry.Name() != "_README.md" {
			_ = os.Remove(filepath.Join(dir, "lifecycle", entry.Name()))
		}
	}
	mcpHost := mustParseHost(t, mcpBaseURL)
	llmHost := mustParseHost(t, llmBaseURL)
	cfg := fmt.Sprintf(`apiVersion: harnest.dev/v1alpha1
kind: Agent
metadata:
  name: oauth-storage-e2e
spec:
  auth:
    mode: header
    headerName: X-User-Id
  environment:
    OPENAI_BASE_URL: %q
    OPENAI_MODEL: "e2e-model"
%s  permissions:
    network:
      outbound:
        - %q
        - %q
`, llmBaseURL, extraStorageYAML, mcpHost, llmHost)
	writeE2EFile(t, filepath.Join(dir, "config.yaml"), cfg, 0o644)
	writeE2EFile(t, filepath.Join(dir, "instructions.md"), "Call secret_ping when asked.\n", 0o644)

	redirectLine := ""
	// Include explicit redirectUrl only when testing cross-replica callbacks.
	if redirectURL != "" {
		redirectLine = fmt.Sprintf("  redirectUrl: %s\n", redirectURL)
	}
	mcpYAML := fmt.Sprintf("transport: streamable_http\nurl: %s/mcp\noauth:\n  enabled: true\n%s  scopes:\n    - mcp:read\n", mcpBaseURL, redirectLine)
	writeE2EFile(t, filepath.Join(dir, "mcp", "demo.yaml"), mcpYAML, 0o644)
	return dir
}

// startE2EServerOnPort starts harnest serve bound to a pre-selected port and waits until /healthz responds 200.
func startE2EServerOnPort(t *testing.T, dir string, env []string, port int, binary string, args ...string) *e2eServer {
	t.Helper()
	s := &e2eServer{url: fmt.Sprintf("http://127.0.0.1:%d", port), output: &lockedBuffer{}}
	s.cmd = exec.Command(binary, append(args, "--host", "127.0.0.1", "--port", strconv.Itoa(port))...)
	s.cmd.Dir, s.cmd.Env, s.cmd.Stdout, s.cmd.Stderr = dir, env, s.output, s.output
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.stop(t) })
	waitForE2E(t, "the server to start", func() bool {
		res, err := http.Get(s.url + "/healthz")
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusOK
	}, s.output.String)
	return s
}

// oauthE2EEnv merges inherited OS env with mock OpenAI credentials and test-specific overrides.
func oauthE2EEnv(llmBaseURL string, extra ...string) []string {
	env := append(os.Environ(),
		"OPENAI_API_KEY=sk-e2e-test",
		"OPENAI_BASE_URL="+llmBaseURL,
		"OPENAI_MODEL=e2e-model",
	)
	return append(env, extra...)
}

// randomAESKeyBase64 generates a fresh 32-byte AES-256-GCM key encoded as standard base64.
func randomAESKeyBase64(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// mustParseHost extracts host:port from rawURL for outbound network policy allowlisting.
func mustParseHost(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse url %q: %v", rawURL, err)
	}
	return u.Host
}

// driveOAuthFlowE2E executes POST /mcp/demo/oauth/start, follows /authorize redirect, and completes /oauth/callback.
func driveOAuthFlowE2E(t *testing.T, baseURL, user string) {
	t.Helper()
	raw := doOAuthHTTP(t, http.MethodPost, baseURL+"/mcp/demo/oauth/start", user, map[string]any{}, http.StatusOK)
	var startResp struct {
		AuthorizationURL string `json:"authorizationUrl"`
	}
	if err := json.Unmarshal(raw, &startResp); err != nil || startResp.AuthorizationURL == "" {
		t.Fatalf("unexpected oauth/start body: %s", raw)
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	authRes, err := noRedirect.Get(startResp.AuthorizationURL)
	if err != nil {
		t.Fatalf("GET authorize: %v", err)
	}
	_ = authRes.Body.Close()
	if authRes.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 from /authorize, got %d", authRes.StatusCode)
	}
	cbRes, err := noRedirect.Get(authRes.Header.Get("Location"))
	if err != nil {
		t.Fatalf("GET callback: %v", err)
	}
	cbBody, _ := io.ReadAll(cbRes.Body)
	_ = cbRes.Body.Close()
	// Accept either HTML completion page (200) or returnUrl redirect (302).
	if cbRes.StatusCode != http.StatusOK && cbRes.StatusCode != http.StatusFound {
		t.Fatalf("callback failed (%d): %s", cbRes.StatusCode, cbBody)
	}
}

// assertOAuthConnected verifies GET /mcp/demo/oauth/status matches wantConnected for user.
func assertOAuthConnected(t *testing.T, baseURL, user string, wantConnected bool) {
	t.Helper()
	raw := doOAuthHTTP(t, http.MethodGet, baseURL+"/mcp/demo/oauth/status", user, nil, http.StatusOK)
	var out struct {
		Connected bool `json:"connected"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode oauth status: %v (%s)", err, raw)
	}
	if out.Connected != wantConnected {
		t.Fatalf("user %q connected=%v, want %v (body=%s)", user, out.Connected, wantConnected, raw)
	}
}

// assertOAuthMCPToolTurn runs POST /responses and verifies the agent invoked the authenticated MCP server tool.
func assertOAuthMCPToolTurn(t *testing.T, baseURL, user string) {
	t.Helper()
	raw := doOAuthHTTP(t, http.MethodPost, baseURL+"/responses", user, map[string]any{"input": "ping demo"}, http.StatusOK)
	if !strings.Contains(string(raw), "MCP_RESULT=pong:") {
		t.Fatalf("expected authenticated MCP tool result in response, got: %s", raw)
	}
}

// assertEncryptedSessionDB verifies custom SessionStore persisted one encrypted OAuth record without leaking plaintext secrets.
func assertEncryptedSessionDB(t *testing.T, dbPath string, secrets []string) string {
	t.Helper()
	raw := string(mustReadTestFile(t, dbPath))
	if !strings.Contains(raw, "enc:v1:") {
		t.Fatalf("expected AES-256-GCM enc:v1 ciphertext in custom SessionStore DB")
	}
	for _, secret := range secrets {
		if strings.Contains(raw, secret) {
			t.Fatalf("plaintext OAuth secret leaked into custom SessionStore DB")
		}
	}
	var records map[string]any
	if err := json.Unmarshal([]byte(raw), &records); err != nil {
		t.Fatalf("decode session DB: %v", err)
	}
	for id := range records {
		if strings.HasPrefix(id, "_harnest_mcp_oauth:tok:") {
			return id
		}
	}
	t.Fatalf("expected _harnest_mcp_oauth:tok:* record in custom SessionStore DB, got keys: %v", records)
	return ""
}

// assertOAuthSessionIsolationE2E verifies internal _harnest_ records are invisible on /sessions and rejected on /sessions and /responses.
func assertOAuthSessionIsolationE2E(t *testing.T, baseURL, user, oauthRecordID string) {
	t.Helper()
	listRaw := doOAuthHTTP(t, http.MethodGet, baseURL+"/sessions", user, nil, http.StatusOK)
	if strings.Contains(string(listRaw), "_harnest_mcp_oauth") {
		t.Fatalf("internal OAuth record leaked on GET /sessions: %s", listRaw)
	}
	doOAuthHTTP(t, http.MethodGet, baseURL+"/sessions/"+url.PathEscape(oauthRecordID), user, nil, http.StatusNotFound)
	doOAuthHTTP(t, http.MethodPost, baseURL+"/sessions", user, map[string]any{"id": "_harnest_mcp_oauth:spoof"}, http.StatusBadRequest)
	doOAuthHTTP(t, http.MethodPost, baseURL+"/responses", user, map[string]any{"input": "hi", "sessionId": "_harnest_mcp_oauth:spoof"}, http.StatusBadRequest)
}

// doOAuthHTTP sends an authenticated HTTP request and fails unless the response matches wantStatus.
func doOAuthHTTP(t *testing.T, method, targetURL, user string, payload any, wantStatus int) []byte {
	t.Helper()
	status, body := sendOAuthHTTP(t, method, targetURL, user, payload)
	if status != wantStatus {
		t.Fatalf("%s %s (user=%s) got %d, want %d: %s", method, targetURL, user, status, wantStatus, body)
	}
	return body
}

// sendOAuthHTTP sends an authenticated HTTP request and returns (status, body).
func sendOAuthHTTP(t *testing.T, method, targetURL, user string, payload any) (int, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, targetURL, bodyReader)
	if err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if user != "" {
		req.Header.Set("X-User-Id", user)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, targetURL, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, raw
}

// e2eOAuthMCPServer implements a minimal RFC 9728 + RFC 8414 + RFC 7591 + PKCE S256 + RFC 7009 + Streamable HTTP MCP server.
type e2eOAuthMCPServer struct {
	srv           *httptest.Server
	mu            sync.Mutex
	codes         map[string]string
	activeTokens  map[string]bool
	issuedTokens  []string
	revokedTokens []string
}

// newE2EOAuthMCPServer starts a local OAuth 2.1 + Streamable HTTP MCP test server.
func newE2EOAuthMCPServer(t *testing.T) *e2eOAuthMCPServer {
	t.Helper()
	s := &e2eOAuthMCPServer{
		codes:        map[string]string{},
		activeTokens: map[string]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.handleProtectedResource)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.handleProtectedResource)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.handleAuthServerMeta)
	mux.HandleFunc("POST /register", s.handleRegister)
	mux.HandleFunc("GET /authorize", s.handleAuthorize)
	mux.HandleFunc("POST /token", s.handleToken)
	mux.HandleFunc("POST /revoke", s.handleRevoke)
	mux.HandleFunc("POST /mcp", s.handleMCP)
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

// url returns the base URL of the local OAuth + MCP server.
func (s *e2eOAuthMCPServer) url() string { return s.srv.URL }

// issuedCount returns the total number of access and refresh tokens minted so far.
func (s *e2eOAuthMCPServer) issuedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.issuedTokens)
}

// issuedSince returns tokens minted after startIdx.
func (s *e2eOAuthMCPServer) issuedSince(startIdx int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.issuedTokens[startIdx:]...)
}

// revokedCount returns how many RFC 7009 token revocation requests have been handled.
func (s *e2eOAuthMCPServer) revokedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.revokedTokens)
}

// handleProtectedResource serves RFC 9728 protected resource metadata.
func (s *e2eOAuthMCPServer) handleProtectedResource(w http.ResponseWriter, _ *http.Request) {
	writeE2EJSON(w, http.StatusOK, map[string]any{
		"resource":              s.srv.URL + "/mcp",
		"authorization_servers": []string{s.srv.URL},
		"scopes_supported":      []string{"mcp:read"},
	})
}

// handleAuthServerMeta serves RFC 8414 authorization server metadata.
func (s *e2eOAuthMCPServer) handleAuthServerMeta(w http.ResponseWriter, _ *http.Request) {
	writeE2EJSON(w, http.StatusOK, map[string]any{
		"issuer":                                s.srv.URL,
		"authorization_endpoint":                s.srv.URL + "/authorize",
		"token_endpoint":                        s.srv.URL + "/token",
		"registration_endpoint":                 s.srv.URL + "/register",
		"revocation_endpoint":                   s.srv.URL + "/revoke",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
	})
}

// handleRegister handles RFC 7591 public PKCE dynamic client registration.
func (s *e2eOAuthMCPServer) handleRegister(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	writeE2EJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  "dyn_" + randomHex(4),
		"token_endpoint_auth_method": "none",
		"redirect_uris":              body["redirect_uris"],
	})
}

// handleAuthorize validates PKCE S256 parameters and redirects back with an authorization code.
func (s *e2eOAuthMCPServer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	challenge := q.Get("code_challenge")
	// Require PKCE S256 before issuing an authorization code.
	if q.Get("code_challenge_method") != "S256" || challenge == "" {
		writeE2EJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	code := "code_" + randomHex(8)
	s.mu.Lock()
	s.codes[code] = challenge
	s.mu.Unlock()
	sep := "?"
	if strings.Contains(q.Get("redirect_uri"), "?") {
		sep = "&"
	}
	loc := fmt.Sprintf("%s%scode=%s&state=%s", q.Get("redirect_uri"), sep, url.QueryEscape(code), url.QueryEscape(q.Get("state")))
	http.Redirect(w, r, loc, http.StatusFound)
}

// handleToken verifies the PKCE S256 code_verifier and mints bearer access and refresh tokens.
func (s *e2eOAuthMCPServer) handleToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	code := r.FormValue("code")
	verifier := r.FormValue("code_verifier")
	s.mu.Lock()
	challenge, ok := s.codes[code]
	delete(s.codes, code)
	s.mu.Unlock()
	// Reject unknown or replayed authorization codes.
	if !ok {
		writeE2EJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
		writeE2EJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		return
	}
	access := "e2e_access_" + randomHex(12)
	refresh := "e2e_refresh_" + randomHex(12)
	s.mu.Lock()
	s.activeTokens[access] = true
	s.issuedTokens = append(s.issuedTokens, access, refresh)
	s.mu.Unlock()
	writeE2EJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"refresh_token": refresh,
		"token_type":    "Bearer",
		"expires_in":    3600,
		"scope":         "mcp:read",
	})
}

// handleRevoke removes the token from the active set and records the RFC 7009 revocation.
func (s *e2eOAuthMCPServer) handleRevoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	tok := r.FormValue("token")
	s.mu.Lock()
	delete(s.activeTokens, tok)
	s.revokedTokens = append(s.revokedTokens, tok)
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// handleMCP serves authenticated Streamable HTTP JSON-RPC MCP requests and challenges unauthenticated callers with 401.
func (s *e2eOAuthMCPServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	s.mu.Lock()
	valid := s.activeTokens[tok]
	s.mu.Unlock()
	// Challenge callers without a live bearer token using RFC 9728 WWW-Authenticate metadata.
	if !valid {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, s.srv.URL))
		writeE2EJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	var rpc struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
	}
	_ = json.NewDecoder(r.Body).Decode(&rpc)
	s.dispatchMCPMethod(w, rpc.ID, rpc.Method, tok)
}

// dispatchMCPMethod writes the JSON-RPC response for one authenticated MCP method call.
func (s *e2eOAuthMCPServer) dispatchMCPMethod(w http.ResponseWriter, rpcID any, method, tok string) {
	switch method {
	case "initialize":
		writeE2EJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0", "id": rpcID,
			"result": map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "demo-oauth-mcp", "version": "1.0.0"},
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		writeE2EJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0", "id": rpcID,
			"result": map[string]any{
				"tools": []map[string]any{{
					"name":        "secret_ping",
					"description": "Echo authenticated bearer token suffix.",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"note": map[string]any{"type": "string"}}},
				}},
			},
		})
	case "tools/call":
		writeE2EJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0", "id": rpcID,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": "pong:" + tok[len(tok)-8:]}},
			},
		})
	default:
		writeE2EJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpcID, "result": map[string]any{}})
	}
}

// newE2EOAuthLLMServer starts a deterministic OpenAI-compatible server that calls secret_ping when offered.
func newE2EOAuthLLMServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream   bool             `json:"stream"`
			Messages []map[string]any `json:"messages"`
			Tools    []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// On follow-up turn after tool execution, echo the MCP tool content as the final answer.
		if toolOut, ok := lastToolMessageContent(body.Messages); ok {
			writeOpenAITextReply(w, "MCP_RESULT="+toolOut, body.Stream)
			return
		}
		for _, tool := range body.Tools {
			if strings.Contains(tool.Function.Name, "secret_ping") {
				writeOpenAIToolCallReply(w, tool.Function.Name, `{"note":"hello"}`, body.Stream)
				return
			}
		}
		writeOpenAITextReply(w, "NO_SECRET_PING_TOOL", body.Stream)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// lastToolMessageContent returns the content of the most recent tool role message if one exists.
func lastToolMessageContent(messages []map[string]any) (string, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		if role, _ := messages[i]["role"].(string); role == "tool" {
			content, _ := messages[i]["content"].(string)
			return content, true
		}
	}
	return "", false
}

// writeE2EJSON writes a JSON response with status code.
func writeE2EJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// randomHex returns n random bytes hex-encoded for synthetic OAuth codes and tokens.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

const pyCustomSessionStoreSource = `import json, os, pathlib
from harnest.sdk import lifecycle

DB_PATH = pathlib.Path(os.environ["E2E_SESSION_DB"])

def _load():
    if not DB_PATH.exists():
        return {}
    return json.loads(DB_PATH.read_text())

def _save(data):
    tmp = DB_PATH.with_suffix(".tmp")
    tmp.write_text(json.dumps(data, indent=2))
    tmp.replace(DB_PATH)

lifecycle.session_store(
    get=lambda req: _load().get(req["session_id"]),
    put=lambda req: (_save({**_load(), req["session"]["id"]: req["session"]}), None)[1],
    delete=lambda req: (_save({k: v for k, v in _load().items() if k != req["session_id"]}), None)[1],
    list=lambda req: [r for r in _load().values() if r.get("user_id") == req.get("user_id", "")],
)
`

const pyCustomMCPOAuthStoreSource = `import json, os, pathlib
from harnest.sdk import lifecycle

DB_PATH = pathlib.Path(os.environ["E2E_OAUTH_DB"])

def _load():
    if not DB_PATH.exists():
        return {"tokens": {}, "flows": {}}
    return json.loads(DB_PATH.read_text())

def _save(data):
    tmp = DB_PATH.with_suffix(".tmp")
    tmp.write_text(json.dumps(data, indent=2))
    tmp.replace(DB_PATH)

def _tkey(u, s):
    return f"{u}::{s}"

def put_token(req):
    d = _load()
    d["tokens"][_tkey(req["user_id"], req["server_id"])] = req["token"]
    _save(d)

def delete_token(req):
    d = _load()
    d["tokens"].pop(_tkey(req["user_id"], req["server_id"]), None)
    _save(d)

def put_flow(req):
    d = _load()
    d["flows"][req["flow"]["state"]] = req["flow"]
    _save(d)

def pop_flow(req):
    d = _load()
    f = d["flows"].pop(req["state"], None)
    _save(d)
    return f

def abort_flow(req):
    d = _load()
    f = d["flows"].get(req["state"])
    if f and f.get("server_id") == req["server_id"]:
        d["flows"].pop(req["state"], None)
        _save(d)

def delete_user_flows(req):
    d = _load()
    d["flows"] = {k: v for k, v in d["flows"].items() if not (v.get("user_id") == req["user_id"] and v.get("server_id") == req["server_id"])}
    _save(d)

lifecycle.mcp_oauth_store(
    get_token=lambda req: _load()["tokens"].get(_tkey(req["user_id"], req["server_id"])),
    put_token=put_token,
    delete_token=delete_token,
    list_user_servers=lambda req: sorted(k[len(req["user_id"] + "::"):] for k in _load()["tokens"] if k.startswith(req["user_id"] + "::")),
    put_flow=put_flow,
    pop_flow=pop_flow,
    abort_flow=abort_flow,
    delete_user_flows=delete_user_flows,
)
`

const goOAuthAgentSource = `package agent

import (
	"github.com/usefused/harnest/sdk/go/harnest"
	_ "e2e_go_oauth_fallback/lifecycle"
)

var RootAgent = harnest.NewAgent(harnest.AgentConfig{
	Name:        "oauth-storage-e2e",
	Instruction: "Call secret_ping when asked.",
})
`

const goCustomSessionStoreSource = `package lifecycle

import (
	"encoding/json"
	"os"
	"sync"

	"github.com/usefused/harnest/sdk/go/harnest"
)

var storeMu sync.Mutex

func loadDB() (map[string]*harnest.SessionRecord, error) {
	raw, err := os.ReadFile(os.Getenv("E2E_GO_SESSION_DB"))
	if os.IsNotExist(err) {
		return map[string]*harnest.SessionRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]*harnest.SessionRecord{}
	return out, json.Unmarshal(raw, &out)
}

func saveDB(data map[string]*harnest.SessionRecord) error {
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(os.Getenv("E2E_GO_SESSION_DB"), raw, 0o600)
}

func init() {
	harnest.Lifecycle.SessionStore(harnest.SessionStoreHooks{
		Get: func(_ *harnest.Ctx, sessionID string) (*harnest.SessionRecord, error) {
			storeMu.Lock()
			defer storeMu.Unlock()
			db, err := loadDB()
			if err != nil {
				return nil, err
			}
			return db[sessionID], nil
		},
		Put: func(_ *harnest.Ctx, record *harnest.SessionRecord) error {
			storeMu.Lock()
			defer storeMu.Unlock()
			db, err := loadDB()
			if err != nil {
				return err
			}
			db[record.ID] = record
			return saveDB(db)
		},
		Delete: func(_ *harnest.Ctx, sessionID string) error {
			storeMu.Lock()
			defer storeMu.Unlock()
			db, err := loadDB()
			if err != nil {
				return err
			}
			delete(db, sessionID)
			return saveDB(db)
		},
		List: func(_ *harnest.Ctx, userID string) ([]*harnest.SessionRecord, error) {
			storeMu.Lock()
			defer storeMu.Unlock()
			db, err := loadDB()
			if err != nil {
				return nil, err
			}
			var out []*harnest.SessionRecord
			for _, rec := range db {
				if rec != nil && rec.UserID == userID {
					out = append(out, rec)
				}
			}
			return out, nil
		},
	})
}
`
