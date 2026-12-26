// Tests in-process embedded Go Harnest Loop isolation and SSE continuation.
package embedded_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
	"github.com/usefused/harnest/sdk/go/unit"
	"harnest.dev/harnest/embedded"
)

type testSkillSource struct{}

// ListSkills returns one synthetic skill descriptor for embedded SkillSource verification.
func (testSkillSource) ListSkills(_ context.Context, _, _ string, _ int) (harnest.SkillPage, error) {
	return harnest.SkillPage{
		Items: []harnest.SkillDescriptor{{ID: "demo", Name: "Demo", Description: "Demo skill", Version: "1.0.0"}},
	}, nil
}

// LoadSkill returns a synthetic skill document body.
func (testSkillSource) LoadSkill(_ context.Context, id, _ string) (harnest.SkillDocument, error) {
	return harnest.SkillDocument{
		Descriptor: harnest.SkillDescriptor{ID: id, Name: "Demo", Version: "1.0.0"},
		Content:    "Use server tools carefully.",
	}, nil
}

// LoadSkillResource returns a missing-resource error for unused references.
func (testSkillSource) LoadSkillResource(_ context.Context, _, _, _ string) (harnest.SkillResource, error) {
	return harnest.SkillResource{}, errors.New("not found")
}

// newTestEmbeddedRuntime builds an isolated Registry-backed embedded runtime pointing at gatewayURL.
func newTestEmbeddedRuntime(t *testing.T, name, token, gatewayURL string, serverCalls *atomic.Int32) *embedded.Runtime {
	t.Helper()
	reg := harnest.NewRegistry()
	reg.OnAuthenticate(func(_ context.Context, req harnest.AuthRequest) (*harnest.AuthPrincipal, error) {
		// Reject missing or unexpected bearer tokens.
		if req.Header("authorization") != "Bearer "+token {
			return nil, errors.New("unauthorized")
		}
		return &harnest.AuthPrincipal{
			UserID:      "u_" + name,
			Credentials: map[string]string{"bearer": token},
		}, nil
	})
	reg.RegisterScopedCredentialProvider(func(_ context.Context, req harnest.CredentialRequest) (harnest.Credential, error) {
		return harnest.NewCredential(req.Principal.Credentials["bearer"]), nil
	})
	reg.RegisterSkillSource("demo", testSkillSource{})
	reg.BeforeModel(func(_ context.Context, _ harnest.ModelContext, req harnest.ModelCallRequest) (harnest.ModelCallRequest, error) {
		return req.AppendDirective("isolated:" + name), nil
	})

	type echoIn struct {
		Value string `json:"value"`
	}
	serverTool := harnest.Tool("echo_server", "Echoes a value on the server.", func(ctx *unit.Ctx, in echoIn) (any, error) {
		cred, err := ctx.Credentials().ResolveWithScopes(ctx, "demo-api", []string{"read"})
		if err != nil || cred.Reveal() != token {
			return nil, errors.New("missing scoped credential")
		}
		serverCalls.Add(1)
		return map[string]any{"echo": in.Value, "agent": name}, nil
	})
	clientTool := harnest.ClientTool[struct{}]("read_ui", "Reads UI state from the caller.")
	model := harnest.NewModel(harnest.ModelConfig{
		ID:               "default",
		Provider:         "openai",
		Model:            "test-model",
		BaseURL:          gatewayURL + "/v1",
		APIStyle:         harnest.APIStyleChatCompletions,
		AllowEmptyAPIKey: true,
	})
	agent := harnest.NewAgent(harnest.AgentConfig{
		Name:        name,
		History:     harnest.HistorySession,
		Instruction: "Test embedded agent.",
		Model:       model,
		Tools:       []*harnest.ToolDef{serverTool, clientTool},
	})
	rt, err := embedded.Start(context.Background(), agent, embedded.Options{
		Registry: reg,
		Name:     name,
	})
	if err != nil {
		t.Fatalf("embedded.Start(%s): %v", name, err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

// newFakeOpenAIGateway serves deterministic streaming/non-streaming tool-call turns over OpenAI Chat Completions.
func newFakeOpenAIGateway(t *testing.T, modelCalls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := modelCalls.Add(1)
		var msg map[string]any
		finish := "tool_calls"
		// Drive client tool pause -> server tool call -> final response.
		switch n {
		case 1:
			msg = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"index": 0, "id": "c1", "type": "function", "function": map[string]any{"name": "read_ui", "arguments": "{}"}}}}
		case 2:
			msg = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"index": 0, "id": "c2", "type": "function", "function": map[string]any{"name": "echo_server", "arguments": `{"value":"ok"}`}}}}
		default:
			finish = "stop"
			msg = map[string]any{"role": "assistant", "content": "done:" + fmt.Sprint(n)}
		}
		writeFakeChatCompletion(w, body["stream"] == true, msg, finish)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// writeFakeChatCompletion writes either OpenAI SSE chunks or a single JSON completion object.
func writeFakeChatCompletion(w http.ResponseWriter, stream bool, msg map[string]any, finish string) {
	resp := map[string]any{
		"id":      "chat-1",
		"object":  "chat.completion",
		"created": 1,
		"model":   "test-model",
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
		"usage":   map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	}
	// Stream SSE deltas when requested by the Harnest loop client.
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		resp["object"] = "chat.completion.chunk"
		resp["choices"] = []any{map[string]any{"index": 0, "delta": msg, "finish_reason": nil}}
		b1, _ := json.Marshal(resp)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b1)
		resp["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}
		b2, _ := json.Marshal(resp)
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b2)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// TestEmbeddedRuntimeIsolationAndContinuation verifies zero-TCP auth, client-tool SSE continuation, direct Run, and concurrent isolated registries.
func TestEmbeddedRuntimeIsolationAndContinuation(t *testing.T) {
	var callsA, callsB, serverA, serverB atomic.Int32
	gwA := newFakeOpenAIGateway(t, &callsA)
	gwB := newFakeOpenAIGateway(t, &callsB)
	rtA := newTestEmbeddedRuntime(t, "alpha", "tok-a", gwA.URL, &serverA)
	rtB := newTestEmbeddedRuntime(t, "beta", "tok-b", gwB.URL, &serverB)

	// Confirm both runtimes advertise both tools without interfering.
	if !slices.Equal(rtA.ToolNames(), []string{"echo_server", "read_ui"}) || !slices.Equal(rtB.ToolNames(), []string{"echo_server", "read_ui"}) {
		t.Fatalf("unexpected tool inventories: A=%v B=%v", rtA.ToolNames(), rtB.ToolNames())
	}

	clientA := &http.Client{Transport: rtA.RoundTripper()}
	clientB := &http.Client{Transport: rtB.RoundTripper()}
	verifyHealthAndAuth(t, clientA, "tok-a")
	verifyHealthAndAuth(t, clientB, "tok-b")

	// Execute full SSE client-tool suspension and server-tool continuation on rtA with zero TCP ports.
	sessionID := createEmbeddedSession(t, clientA, "tok-a")
	contID := startEmbeddedStreamAndAwaitClientTool(t, clientA, "tok-a", sessionID)
	finalBody := resumeEmbeddedClientTool(t, clientA, "tok-a", contID)
	if !strings.Contains(finalBody, `"status":"completed"`) || serverA.Load() != 1 || serverB.Load() != 0 {
		t.Fatalf("unexpected continuation outcome: body=%s serverA=%d serverB=%d", finalBody, serverA.Load(), serverB.Load())
	}

	// Verify direct in-process Run works on rtB (gateway advances to step 1 -> client tool pause).
	res, err := rtB.Run(context.Background(), embedded.RunRequest{RunID: "direct-1", SessionID: "s-direct", UserID: "u_beta", Input: "hello"}, nil)
	if err != nil || res.Status == "" {
		t.Fatalf("direct Run failed: res=%+v err=%v", res, err)
	}

	// Confirm Close is idempotent on both runtimes.
	if err := rtA.Close(); err != nil {
		t.Fatalf("first Close A: %v", err)
	}
	if err := rtA.Close(); err != nil {
		t.Fatalf("second Close A: %v", err)
	}
}

// verifyHealthAndAuth checks /healthz returns 200 and /agent enforces bearer token authentication.
func verifyHealthAndAuth(t *testing.T, client *http.Client, token string) {
	t.Helper()
	hResp, err := client.Get("http://inproc/healthz")
	if err != nil || hResp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz failed: resp=%v err=%v", hResp, err)
	}
	_ = hResp.Body.Close()

	unauth, err := client.Get("http://inproc/agent")
	if err != nil || unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauth /agent: resp=%v err=%v", unauth, err)
	}
	_ = unauth.Body.Close()

	req, _ := http.NewRequest(http.MethodGet, "http://inproc/agent", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	authResp, err := client.Do(req)
	if err != nil || authResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on authed /agent: resp=%v err=%v", authResp, err)
	}
	_ = authResp.Body.Close()
}

// createEmbeddedSession creates a session via POST /sessions over the in-memory RoundTripper.
func createEmbeddedSession(t *testing.T, client *http.Client, token string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://inproc/sessions", bytes.NewReader([]byte(`{"state":{}}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode >= 300 {
		t.Fatalf("POST /sessions failed: resp=%v err=%v", resp, err)
	}
	defer resp.Body.Close()
	var parsed struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil || parsed.ID == "" {
		t.Fatalf("invalid session payload: %v", err)
	}
	return parsed.ID
}

// startEmbeddedStreamAndAwaitClientTool sends a streaming /responses call and returns the pending client tool continuation ID.
func startEmbeddedStreamAndAwaitClientTool(t *testing.T, client *http.Client, token, sessionID string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"input": "test", "sessionId": sessionID, "stream": true})
	req, _ := http.NewRequest(http.MethodPost, "http://inproc/responses", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode >= 300 {
		t.Fatalf("POST /responses failed: resp=%v err=%v", resp, err)
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &ev) != nil {
			continue
		}
		if ev["type"] == "response.completed" && ev["status"] == "requires_action" {
			action, _ := ev["requiredAction"].(map[string]any)
			if id, ok := action["id"].(string); ok && id != "" {
				return id
			}
		}
	}
	t.Fatal("stream completed without requires_action client tool pause")
	return ""
}

// resumeEmbeddedClientTool posts a client-tool result and returns the JSON completion body.
func resumeEmbeddedClientTool(t *testing.T, client *http.Client, token, contID string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://inproc/client-tools/"+contID, bytes.NewReader([]byte(`{"output":{"route":"/demo"}}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode >= 300 {
		t.Fatalf("POST /client-tools/%s failed: resp=%v err=%v", contID, resp, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return string(raw)
}
