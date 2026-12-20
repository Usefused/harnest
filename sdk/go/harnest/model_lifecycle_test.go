// Tests for ModelLifecycle custom TLS/CA HTTP transport, BeforeRequest header/body mutation, empty-API-key Authorization stripping, and SSE parsing.
package harnest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
)

type customTLSLifecycle struct {
	harnest.BaseModelLifecycle
	tlsClient   *http.Client
	transportN  atomic.Int32
	errorN      atomic.Int32
	closedN     atomic.Int32
	customToken string
}

// CreateTransport supplies the custom TLS client trusting the test server's self-signed CA certificate.
func (l *customTLSLifecycle) CreateTransport(_ context.Context, _ harnest.ModelConfig) (*http.Client, error) {
	l.transportN.Add(1)
	return l.tlsClient, nil
}

// BeforeRequest strips any Authorization header, injects X-Gateway-Cert-User, and adds a custom metadata field.
func (l *customTLSLifecycle) BeforeRequest(_ context.Context, req *http.Request, body map[string]any, _ harnest.ModelConfig) (map[string]any, error) {
	req.Header.Del("Authorization")
	req.Header.Set("X-Gateway-Cert-User", l.customToken)
	body["user"] = "mtls-service"
	return body, nil
}

// AfterResponse appends a lifecycle marker so callers can verify post-stream transformation.
func (l *customTLSLifecycle) AfterResponse(_ context.Context, res harnest.ModelStreamResult, _ harnest.ModelConfig) (harnest.ModelStreamResult, error) {
	res.Text += " [verified]"
	return res, nil
}

// OnError counts observed upstream or lifecycle errors.
func (l *customTLSLifecycle) OnError(_ context.Context, _ error, _ harnest.ModelConfig) {
	l.errorN.Add(1)
}

// Close records clean shutdown of the custom model lifecycle.
func (l *customTLSLifecycle) Close(_ context.Context, _ harnest.ModelConfig) error {
	l.closedN.Add(1)
	return nil
}

// TestModelLifecycleTLSAndAuthStripping verifies custom TLS transport, Authorization stripping, Chat Completions SSE, and Responses SSE.
func TestModelLifecycleTLSAndAuthStripping(t *testing.T) {
	harnest.ResetDefaultRegistry()

	tlsSrv := newMockOpenAITLSServer(t)
	defer tlsSrv.Close()

	lc := &customTLSLifecycle{
		tlsClient:   tlsSrv.Client(),
		customToken: "spiffe://fused.internal/agent",
	}
	chatModel := harnest.NewModel(harnest.ModelConfig{
		ID:               "mtls_chat",
		Provider:         "openai",
		Model:            "gpt-4o",
		BaseURL:          tlsSrv.URL + "/v1",
		APIStyle:         harnest.APIStyleChatCompletions,
		AllowEmptyAPIKey: true,
		Lifecycle:        lc,
	})

	verifyChatCompletionsStream(t, chatModel, lc)
	verifyResponsesAPIStream(t, tlsSrv, lc)

	// Verify Close invokes ModelLifecycle.Close.
	if err := chatModel.Close(context.Background()); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	// Confirm Close callback counter incremented once.
	if lc.closedN.Load() != 1 {
		t.Fatalf("expected Close count 1, got %d", lc.closedN.Load())
	}
}

// newMockOpenAITLSServer starts an httptest.NewTLSServer asserting stripped Authorization and custom gateway header.
func newMockOpenAITLSServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Enforce that empty-API-key mode + BeforeRequest sent NO Authorization header.
		if auth := r.Header.Get("Authorization"); auth != "" {
			http.Error(w, "unexpected Authorization header: "+auth, http.StatusUnauthorized)
			return
		}
		// Enforce custom header injected by BeforeRequest.
		if r.Header.Get("X-Gateway-Cert-User") != "spiffe://fused.internal/agent" {
			http.Error(w, "missing X-Gateway-Cert-User", http.StatusForbidden)
			return
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		// Enforce body mutation performed by BeforeRequest.
		if payload["user"] != "mtls-service" {
			http.Error(w, "missing mutated body field", http.StatusBadRequest)
			return
		}
		serveMockSSEByPath(w, r.URL.Path)
	}))
}

// serveMockSSEByPath writes either Chat Completions SSE or Responses SSE frames depending on endpoint path.
func serveMockSSEByPath(w http.ResponseWriter, path string) {
	w.Header().Set("Content-Type", "text/event-stream")
	// Serve OpenAI Responses SSE frames on /v1/responses.
	if path == "/v1/responses" {
		fmt.Fprint(w, "data: {\"type\":\"response.reasoning.delta\",\"delta\":\"plan\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello Responses\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"it_1\",\"type\":\"function_call\",\"call_id\":\"c_9\",\"name\":\"ping\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"it_1\",\"delta\":\"{\\\"ok\\\":true}\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":8,\"output_tokens\":4}}}\n\n")
		return
	}
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"think\"}}]}\n\n")
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello TLS\"}}]}\n\n")
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"id\\\":\\\"42\\\"}\"}}]}}]}\n\n")
	fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6}}\n\n")
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// verifyChatCompletionsStream runs two calls against chatModel to confirm transport caching, SSE events, and AfterResponse.
func verifyChatCompletionsStream(t *testing.T, chatModel *harnest.Model, lc *customTLSLifecycle) {
	t.Helper()
	var eventTypes []string
	res, err := chatModel.Stream(context.Background(), harnest.ModelStreamRequest{
		Instructions: "Be concise.",
		Messages:     []harnest.ModelMessage{{Role: "user", Text: "hi"}},
	}, func(ev harnest.ModelStreamEvent) {
		eventTypes = append(eventTypes, ev.Type)
	})
	// Require clean TLS handshake and SSE stream decoding.
	if err != nil {
		t.Fatalf("chatModel.Stream failed: %v", err)
	}
	assertChatStreamResult(t, res, len(eventTypes))

	// Second call must reuse cached transport without calling CreateTransport again.
	if _, err := chatModel.Stream(context.Background(), harnest.ModelStreamRequest{
		Messages: []harnest.ModelMessage{{Role: "user", Text: "again"}},
	}, nil); err != nil {
		t.Fatalf("second chatModel.Stream failed: %v", err)
	}
	// Confirm CreateTransport was invoked only once across both turns.
	if lc.transportN.Load() != 1 {
		t.Fatalf("expected CreateTransport to be cached (1 call), got %d", lc.transportN.Load())
	}
}

// assertChatStreamResult verifies text, reasoning, tool calls, and token usage on a Chat Completions result.
func assertChatStreamResult(t *testing.T, res harnest.ModelStreamResult, eventCount int) {
	t.Helper()
	// Check AfterResponse-transformed text and streamed reasoning tokens.
	if res.Text != "Hello TLS [verified]" || res.Reasoning != "think" {
		t.Fatalf("unexpected stream text/reasoning: %#v", res)
	}
	// Check parsed tool call name and JSON arguments.
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "lookup" || res.ToolCalls[0].Arguments["id"] != "42" {
		t.Fatalf("unexpected tool calls: %#v", res.ToolCalls)
	}
	// Check token accounting and emitted SSE delta count.
	if res.Usage.InputTokens != 12 || res.Usage.OutputTokens != 6 || eventCount != 4 {
		t.Fatalf("unexpected usage/events: usage=%#v count=%d", res.Usage, eventCount)
	}
}

// verifyResponsesAPIStream verifies OpenAI Responses SSE streaming and OnError notification on upstream HTTP errors.
func verifyResponsesAPIStream(t *testing.T, tlsSrv *httptest.Server, lc *customTLSLifecycle) {
	t.Helper()
	respModel := harnest.NewModel(harnest.ModelConfig{
		ID:               "mtls_responses",
		Provider:         "openai",
		Model:            "gpt-4.1",
		BaseURL:          tlsSrv.URL + "/v1",
		APIStyle:         harnest.APIStyleResponses,
		AllowEmptyAPIKey: true,
		Lifecycle:        lc,
	})
	res, err := respModel.Stream(context.Background(), harnest.ModelStreamRequest{
		Instructions: "Respond cleanly.",
		Messages:     []harnest.ModelMessage{{Role: "user", Text: "test"}},
	}, nil)
	// Require clean Responses SSE parsing.
	if err != nil {
		t.Fatalf("respModel.Stream failed: %v", err)
	}
	// Verify Responses text, reasoning, and function_call arguments.
	if res.Text != "Hello Responses [verified]" || res.Reasoning != "plan" || len(res.ToolCalls) != 1 || res.ToolCalls[0].Arguments["ok"] != true {
		t.Fatalf("unexpected Responses result: %#v", res)
	}

	// Trigger a 403 failure with mismatched header token to confirm OnError is notified.
	badLC := &customTLSLifecycle{tlsClient: tlsSrv.Client(), customToken: "wrong"}
	badModel := harnest.NewModel(harnest.ModelConfig{
		ID:        "bad_auth",
		Model:     "gpt-4o",
		BaseURL:   tlsSrv.URL + "/v1",
		Lifecycle: badLC,
	})
	// Expect non-nil error when upstream rejects X-Gateway-Cert-User.
	if _, err := badModel.Stream(context.Background(), harnest.ModelStreamRequest{}, nil); err == nil {
		t.Fatalf("expected upstream 403 failure")
	}
	// Confirm OnError recorded the failed call.
	if badLC.errorN.Load() != 1 {
		t.Fatalf("expected OnError to be invoked once, got %d", badLC.errorN.Load())
	}
}
