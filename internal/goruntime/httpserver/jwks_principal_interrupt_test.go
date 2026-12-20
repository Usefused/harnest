// Package httpserver tests Wave 9C fixes: agent_principal sanitization and uniqueness, A2A JSON-RPC
// auth denials, JWKS HTTP E2E across RS256/ES256/EdDSA, private_input schema validation and AG-UI
// interrupt promotion, and invalid online evaluation cursor HTTP 400 mapping.
package httpserver

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/durability"
	"harnest.dev/harnest/internal/goruntime/security"
	"harnest.dev/harnest/internal/goruntime/store"
)

// countingHookExecutor implements both contract.HookExecutor and hookPhaseCounter for uniqueness tests.
type countingHookExecutor struct {
	counts  map[string]int
	handler func(contract.HookRequest) (contract.HookResponse, error)
}

// RunPhase delegates to the scripted handler when present.
func (c *countingHookExecutor) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	// Return a zero response when tests only care about phase registration counts.
	if c.handler == nil {
		return contract.HookResponse{}, nil
	}
	return c.handler(req)
}

// HookCount reports the configured hook count for phase.
func (c *countingHookExecutor) HookCount(phase string) int {
	return c.counts[phase]
}

// TestAgentPrincipalSanitizationAndUniqueness verifies D4-005, D4-011, and single-hook enforcement.
func TestAgentPrincipalSanitizationAndUniqueness(t *testing.T) {
	verifyAgentPrincipalMasksRawErrors(t)
	verifyAgentPrincipalPreservesAuthErrorPublicMessage(t)
	verifyAgentPrincipalDuplicateHooksFailClosed(t)
}

// verifyAgentPrincipalMasksRawErrors ensures unexpected Go errors never leak raw secrets to HTTP clients.
func verifyAgentPrincipalMasksRawErrors(t *testing.T) {
	t.Helper()
	hooks := &countingHookExecutor{
		counts: map[string]int{contract.PhaseHTTPAgentPrincipal: 1},
		handler: func(req contract.HookRequest) (contract.HookResponse, error) {
			if req.Phase == contract.PhaseHTTPAgentPrincipal {
				return contract.HookResponse{}, errors.New("vault token=sk-ultra-secret-leak")
			}
			return contract.HookResponse{}, nil
		},
	}
	srv, _ := New(Config{Document: newTestDoc(false, false, false), Hooks: hooks, Runnable: &fakeRunnable{}})
	req := httptest.NewRequest(http.MethodGet, "/agent", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	body := rec.Body.String()
	// Confirm raw Go error text is masked behind a generic Forbidden response.
	if rec.Code != http.StatusForbidden || strings.Contains(body, "sk-ultra-secret-leak") || !strings.Contains(body, "Forbidden") {
		t.Fatalf("code=%d body=%s", rec.Code, body)
	}
}

// verifyAgentPrincipalPreservesAuthErrorPublicMessage ensures AuthenticationError surfaces PublicMessage without Cause.
func verifyAgentPrincipalPreservesAuthErrorPublicMessage(t *testing.T) {
	t.Helper()
	hooks := &countingHookExecutor{
		counts: map[string]int{contract.PhaseHTTPAgentPrincipal: 1},
		handler: func(req contract.HookRequest) (contract.HookResponse, error) {
			if req.Phase == contract.PhaseHTTPAgentPrincipal {
				return contract.HookResponse{}, &security.AuthenticationError{
					StatusCode:    http.StatusForbidden,
					PublicMessage: "Agent scope denied",
					Cause:         errors.New("db password=raw-cause-secret"),
				}
			}
			return contract.HookResponse{}, nil
		},
	}
	srv, _ := New(Config{Document: newTestDoc(false, false, false), Hooks: hooks, Runnable: &fakeRunnable{}})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agent", nil))
	body := rec.Body.String()
	// Confirm PublicMessage is returned while Cause remains completely hidden.
	if rec.Code != http.StatusForbidden || !strings.Contains(body, "Agent scope denied") || strings.Contains(body, "raw-cause-secret") {
		t.Fatalf("code=%d body=%s", rec.Code, body)
	}
}

// verifyAgentPrincipalDuplicateHooksFailClosed checks >1 http.agent_principal hooks fail with HTTP 500.
func verifyAgentPrincipalDuplicateHooksFailClosed(t *testing.T) {
	t.Helper()
	hooks := &countingHookExecutor{counts: map[string]int{contract.PhaseHTTPAgentPrincipal: 2}}
	srv, _ := New(Config{Document: newTestDoc(false, false, false), Hooks: hooks, Runnable: &fakeRunnable{}})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agent", nil))
	// Reject ambiguous duplicate principal hooks fail-closed with HTTP 500.
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "Duplicate http.agent_principal hooks configured") {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestA2AAuthAndPrincipalDenialJSONRPC verifies D4-054 JSON-RPC error envelopes on 401/403 denials.
func TestA2AAuthAndPrincipalDenialJSONRPC(t *testing.T) {
	doc := newTestDoc(true, false, false)
	doc.Runtime.AgentCard = map[string]any{
		"supportedInterfaces": []map[string]any{{"protocolBinding": "JSONRPC", "url": "http://localhost/a2a/rpc"}},
	}
	// AuthFunc failure without hooks must return HTTP 401 with JSON-RPC code -32001.
	srvAuth, _ := New(Config{
		Document: doc,
		Runnable: &fakeRunnable{},
		Auth: func(_ *http.Request) (contract.Principal, error) {
			return contract.Principal{}, errors.New("raw secret")
		},
	})
	assertA2ARPCErrorEnvelope(t, srvAuth, "/a2a/rpc", http.StatusUnauthorized, -32001, "Unauthorized")

	// Principal denial with hooks must return HTTP 403 with JSON-RPC code -32003.
	hooks := &countingHookExecutor{
		counts: map[string]int{contract.PhaseHTTPAgentPrincipal: 1},
		handler: func(req contract.HookRequest) (contract.HookResponse, error) {
			if req.Phase == contract.PhaseHTTPAgentPrincipal {
				return contract.HookResponse{}, errors.New("internal-deny-secret")
			}
			return contract.HookResponse{}, nil
		},
	}
	srvHook, _ := New(Config{Document: doc, Hooks: hooks, Runnable: &fakeRunnable{}})
	assertA2ARPCErrorEnvelope(t, srvHook, "/a2a/rpc", http.StatusForbidden, -32003, "Forbidden")
}

// assertA2ARPCErrorEnvelope posts an A2A JSON-RPC call and validates HTTP status and JSON-RPC error payload.
func assertA2ARPCErrorEnvelope(t *testing.T, srv *Server, path string, wantStatus int, wantCode int, wantMsg string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","id":"req-1","method":"message/send"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	// Confirm HTTP status matches the auth/principal rejection code.
	if rec.Code != wantStatus {
		t.Fatalf("status=%d want %d body=%s", rec.Code, wantStatus, rec.Body.String())
	}
	var env map[string]any
	// Decode the JSON-RPC 2.0 error envelope strictly.
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v body=%s", err, rec.Body.String())
	}
	errObj, _ := env["error"].(map[string]any)
	gotCode, _ := errObj["code"].(float64)
	if env["jsonrpc"] != "2.0" || env["id"] != nil || int(gotCode) != wantCode || errObj["message"] != wantMsg {
		t.Fatalf("unexpected envelope: %+v", env)
	}
}

// TestHTTPE2EJWKSAlgorithms verifies accepted and rejected RS256, ES256, and EdDSA JWTs through Server.Handler().
func TestHTTPE2EJWKSAlgorithms(t *testing.T) {
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	edPub, edPriv, _ := ed25519.GenerateKey(rand.Reader)
	jwks := map[string]any{
		"keys": []map[string]any{
			{
				"kty": "RSA", "kid": "rs-e2e", "alg": "RS256",
				"n": base64.RawURLEncoding.EncodeToString(rsaKey.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.E)).Bytes()),
			},
			{
				"kty": "EC", "kid": "es-e2e", "alg": "ES256", "crv": "P-256",
				"x": base64.RawURLEncoding.EncodeToString(ecKey.X.FillBytes(make([]byte, 32))),
				"y": base64.RawURLEncoding.EncodeToString(ecKey.Y.FillBytes(make([]byte, 32))),
			},
			{
				"kty": "OKP", "kid": "ed-e2e", "alg": "EdDSA", "crv": "Ed25519",
				"x": base64.RawURLEncoding.EncodeToString(edPub),
			},
		},
	}
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	defer jwksSrv.Close()

	env := "TEST_HTTP_E2E_JWKS_URL"
	t.Setenv(env, jwksSrv.URL)
	auth, err := security.NewAuthenticator(&agentir.AuthRuntimeSpec{Mode: "jwt_jwks", JWKSURLEnv: &env})
	// Abort if JWKS authenticator initialization fails.
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	srv, _ := New(Config{
		Document: newTestDoc(false, false, false),
		Runnable: &fakeRunnable{},
		Auth:     auth.Authenticate,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	claims := map[string]any{"sub": "jwt-user", "exp": time.Now().Add(time.Hour).Unix()}
	expired := map[string]any{"sub": "jwt-user", "exp": time.Now().Add(-time.Minute).Unix()}
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", signHTTPTestRS256(rsaKey, "rs-e2e", claims), http.StatusOK)
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", signHTTPTestES256(ecKey, "es-e2e", claims), http.StatusOK)
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", signHTTPTestEdDSA(edPriv, "ed-e2e", claims), http.StatusOK)
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", signHTTPTestRS256(rsaKey, "rs-e2e", expired), http.StatusUnauthorized)
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", signHTTPTestES256(ecKey, "es-e2e", expired), http.StatusUnauthorized)
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", signHTTPTestEdDSA(edPriv, "ed-e2e", expired), http.StatusUnauthorized)
}

// assertJWTHTTPStatus sends a GET with a Bearer token and asserts the HTTP status code.
func assertJWTHTTPStatus(t *testing.T, hc *http.Client, url, token string, wantStatus int) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := hc.Do(req)
	// Fail immediately on transport errors.
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("status=%d want %d", resp.StatusCode, wantStatus)
	}
}

// signHTTPTestRS256 signs an RS256 JWT for HTTP E2E tests.
func signHTTPTestRS256(priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	input := buildJWTInput("RS256", kid, claims)
	sum := sha256.Sum256([]byte(input))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// signHTTPTestES256 signs an ES256 JWT with 64-byte R||S encoding for HTTP E2E tests.
func signHTTPTestES256(priv *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	input := buildJWTInput("ES256", kid, claims)
	sum := sha256.Sum256([]byte(input))
	r, s, _ := ecdsa.Sign(rand.Reader, priv, sum[:])
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// signHTTPTestEdDSA signs an EdDSA Ed25519 JWT for HTTP E2E tests.
func signHTTPTestEdDSA(priv ed25519.PrivateKey, kid string, claims map[string]any) string {
	input := buildJWTInput("EdDSA", kid, claims)
	sig := ed25519.Sign(priv, []byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// buildJWTInput encodes a JWT header and payload as base64url segments separated by '.'.
func buildJWTInput(alg, kid string, claims map[string]any) string {
	hdr, _ := json.Marshal(map[string]string{"alg": alg, "typ": "JWT", "kid": kid})
	pay, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pay)
}

// TestPrivateInputSchemaValidationAndAGUIPromotion verifies D5-009 and D2-022 end-to-end.
func TestPrivateInputSchemaValidationAndAGUIPromotion(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		"required":             []string{"pin"},
		"additionalProperties": false,
		"properties": map[string]any{
			"pin": map[string]any{"type": "string"},
		},
	}
	doc := newTestDoc(false, true, false)
	doc.Tools = map[string]agentir.ToolSpec{
		"collect_pin": {
			Name:        "collect_pin",
			InputSchema: schema,
			Options:     &agentir.ToolOptionsSpec{ClientTool: true, PrivateInput: true},
		},
	}
	dur := durability.NewMemoryStore(nil)
	sessStore := store.NewMemoryStore()
	run := &fakeRunnable{
		runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{
				Status: contract.StatusSuspended,
				Suspend: &contract.SuspendInfo{
					ContinuationID: "ct_priv_1",
					Reason:         suspendReasonClientTool,
					Message:        "enter pin",
					Payload:        map[string]any{"tool_name": "collect_pin", "private_input": true},
				},
			}, nil
		},
		resumeFn: func(_ context.Context, _ contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			// Resume completes cleanly once the validated private input arrives.
			return contract.RunResult{Status: contract.StatusDone, Text: "verified"}, nil
		},
	}
	srv, _ := New(Config{
		Document:   doc,
		Runnable:   run,
		Store:      sessStore,
		Durability: dur,
		Auth: func(_ *http.Request) (contract.Principal, error) {
			return contract.Principal{UserID: "alice"}, nil
		},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Step 1: Trigger AG-UI suspend and assert top-level reason="private_input" and responseSchema.
	aguiResp, aguiBody := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/agui", map[string]any{"input": "start"}, nil)
	if aguiResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /agui status=%d body=%s", aguiResp.StatusCode, string(aguiBody))
	}
	assertAGUIPrivateInputPromotion(t, string(aguiBody))

	// Step 2: Reject invalid private_input payloads with HTTP 400 without echoing secret values.
	invalidPayloads := []map[string]any{
		{"output": "raw-secret-1234"},
		{"output": map[string]any{"other": "raw-secret-1234"}},
		{"output": map[string]any{"pin": 999999}},
		{"output": map[string]any{"pin": "raw-secret-1234", "extra": "raw-extra-secret"}},
	}
	for _, payload := range invalidPayloads {
		resp, body := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/client-tools/ct_priv_1", payload, nil)
		bodyStr := string(body)
		// Reject invalid schema output with 400 and never echo submitted secret values.
		if resp.StatusCode != http.StatusBadRequest || strings.Contains(bodyStr, "raw-secret-1234") || strings.Contains(bodyStr, "raw-extra-secret") || strings.Contains(bodyStr, "999999") {
			t.Fatalf("payload=%+v status=%d body=%s", payload, resp.StatusCode, bodyStr)
		}
	}

	// Step 3: Valid payload resumes successfully with HTTP 200.
	okResp, okBody := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/client-tools/ct_priv_1", map[string]any{"output": map[string]any{"pin": "1234"}}, nil)
	if okResp.StatusCode != http.StatusOK || !strings.Contains(string(okBody), "verified") {
		t.Fatalf("valid resume status=%d body=%s", okResp.StatusCode, string(okBody))
	}
}

// TestNonPrivateClientToolAllowsOutputDifferentFromArgSchema ensures regular client tools do not validate output against argument InputSchema.
func TestNonPrivateClientToolAllowsOutputDifferentFromArgSchema(t *testing.T) {
	doc := newTestDoc(false, false, false)
	doc.Tools = map[string]agentir.ToolSpec{
		"pick_color": {
			Name: "pick_color",
			InputSchema: map[string]any{
				"type":       "object",
				"required":   []string{"prompt"},
				"properties": map[string]any{"prompt": map[string]any{"type": "string"}},
			},
			Options: &agentir.ToolOptionsSpec{ClientTool: true},
		},
	}
	dur := durability.NewMemoryStore(nil)
	sessStore := store.NewMemoryStore()
	run := &fakeRunnable{
		runFn: func(_ context.Context, _ contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{
				Status: contract.StatusSuspended,
				Suspend: &contract.SuspendInfo{
					ContinuationID: "ct_regular_1",
					Reason:         suspendReasonClientTool,
					Message:        "pick a color",
					Payload:        map[string]any{"tool_name": "pick_color"},
				},
			}, nil
		},
		resumeFn: func(_ context.Context, _ contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
			return contract.RunResult{Status: contract.StatusDone, Text: "color picked"}, nil
		},
	}
	srv, _ := New(Config{
		Document:   doc,
		Runnable:   run,
		Store:      sessStore,
		Durability: dur,
		Auth: func(_ *http.Request) (contract.Principal, error) {
			return contract.Principal{UserID: "alice"}, nil
		},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Trigger suspend to persist the regular client-tool wait record.
	if resp, body := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/responses", map[string]any{"input": "pick"}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /responses status=%d body=%s", resp.StatusCode, string(body))
	}
	// Resume with a plain string output even though pick_color's argument InputSchema is an object.
	resp, body := rawDo(t, ts.Client(), http.MethodPost, ts.URL+"/client-tools/ct_regular_1", map[string]any{"output": "blue"}, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "color picked") {
		t.Fatalf("regular client tool resume status=%d body=%s", resp.StatusCode, string(body))
	}
}

// assertAGUIPrivateInputPromotion checks both CUSTOM frame and RUN_FINISHED interrupt promote private_input fields.
func assertAGUIPrivateInputPromotion(t *testing.T, sseBody string) {
	t.Helper()
	var sawCustom, sawInterrupt bool
	for _, line := range strings.Split(sseBody, "\n") {
		ev, ok := decodeAGUIDataLine(line)
		// Skip non-data SSE lines or malformed JSON chunks.
		if !ok {
			continue
		}
		sawCustom = sawCustom || hasPrivateInputCustomFrame(ev)
		sawInterrupt = sawInterrupt || hasPrivateInputInterrupt(ev)
	}
	// Require promotion on both the CUSTOM frame and the RUN_FINISHED interrupt object.
	if !sawCustom || !sawInterrupt {
		t.Fatalf("expected private_input promotion (custom=%v interrupt=%v) in body:\n%s", sawCustom, sawInterrupt, sseBody)
	}
}

// decodeAGUIDataLine parses an SSE data line into a JSON event map.
func decodeAGUIDataLine(line string) (map[string]any, bool) {
	// Ignore blank lines and non-data SSE headers.
	if !strings.HasPrefix(line, "data: ") {
		return nil, false
	}
	var ev map[string]any
	// Reject chunks that fail JSON decoding.
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
		return nil, false
	}
	return ev, true
}

// hasPrivateInputCustomFrame reports whether ev is a suspend CUSTOM frame with promoted private_input fields.
func hasPrivateInputCustomFrame(ev map[string]any) bool {
	// Match only suspend CUSTOM frames.
	if ev["type"] != "CUSTOM" || ev["name"] != "suspend" {
		return false
	}
	val, _ := ev["value"].(map[string]any)
	return val["reason"] == "private_input" && val["responseSchema"] != nil
}

// hasPrivateInputInterrupt reports whether ev is a RUN_FINISHED frame containing a promoted private_input interrupt.
func hasPrivateInputInterrupt(ev map[string]any) bool {
	// Match only RUN_FINISHED frames with a single interrupt entry.
	if ev["type"] != "RUN_FINISHED" {
		return false
	}
	outcome, _ := ev["outcome"].(map[string]any)
	items, _ := outcome["interrupts"].([]any)
	// Require one interrupt carrying both promoted reason and responseSchema.
	if len(items) != 1 {
		return false
	}
	item, _ := items[0].(map[string]any)
	return item["reason"] == "private_input" && item["responseSchema"] != nil
}

// errCursorEvalStore simulates a native cursor store returning caller-configured ListPage errors.
type errCursorEvalStore struct {
	err error
}

// Save satisfies contract.EvalCaptureStore.
func (e *errCursorEvalStore) Save(context.Context, contract.EvalCaptureRecord) error { return nil }

// Get satisfies contract.EvalCaptureStore.
func (e *errCursorEvalStore) Get(context.Context, string) (*contract.EvalCaptureRecord, error) {
	return nil, nil
}

// List satisfies contract.EvalCaptureStore.
func (e *errCursorEvalStore) List(context.Context, int) ([]contract.EvalCaptureRecord, error) {
	return nil, e.err
}

// ListPage returns the configured error for cursor validation tests.
func (e *errCursorEvalStore) ListPage(context.Context, string, int) ([]contract.EvalCaptureRecord, string, error) {
	return nil, "", e.err
}

// TestOnlineEvalInvalidCursorReturns400 verifies D6-026 maps malformed cursors to HTTP 400 and keeps other errors 503.
func TestOnlineEvalInvalidCursorReturns400(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantSubstr string
	}{
		{"sentinel", fmt.Errorf("bad token: %w", contract.ErrInvalidCursor), http.StatusBadRequest, "Invalid cursor"},
		{"string-fallback", errors.New("Invalid cursor format"), http.StatusBadRequest, "Invalid cursor"},
		{"store-outage", errors.New("database unreachable"), http.StatusServiceUnavailable, "Online evaluation unavailable"},
	}
	for _, tc := range cases {
		srv, _ := New(Config{
			Document: newTestDoc(false, false, false),
			Evals:    &errCursorEvalStore{err: tc.err},
			Auth: func(*http.Request) (contract.Principal, error) {
				return contract.Principal{UserID: "rev", Claims: map[string]any{"harnest:evals:review": true}}, nil
			},
			Runnable: &fakeRunnable{},
		})
		ts := httptest.NewServer(srv.Handler())
		resp, body := rawDo(t, ts.Client(), http.MethodGet, ts.URL+"/evaluations/online?cursor=not-valid", nil, nil)
		ts.Close()
		// Confirm invalid cursors return 400 while backing store failures remain 503.
		if resp.StatusCode != tc.wantStatus || !strings.Contains(string(body), tc.wantSubstr) {
			t.Fatalf("%s: status=%d want %d body=%s", tc.name, resp.StatusCode, tc.wantStatus, string(body))
		}
	}
}
