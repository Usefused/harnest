// Package llm implements native streaming HTTP clients for OpenAI, Anthropic, and Gemini model APIs.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// collectEvents records emitted StreamEvents during unit tests.
func collectEvents() (*[]contract.StreamEvent, contract.EmitFunc) {
	var events []contract.StreamEvent
	return &events, func(ev contract.StreamEvent) {
		events = append(events, ev)
	}
}

// TestResolveModelConfig verifies environment overrides and provider base URL defaults.
func TestResolveModelConfig(t *testing.T) {
	t.Setenv("TEST_MODEL", "gpt-4.1-mini")
	t.Setenv("TEST_BASE_URL", "https://proxy.example/v1/")
	t.Setenv("TEST_API_KEY", "sk-secret")

	modelEnv := "TEST_MODEL"
	baseEnv := "TEST_BASE_URL"
	keyEnv := "TEST_API_KEY"
	temp := 0.2
	maxTokens := 512
	attempts := 4
	backoff := 10
	thinking := true

	cfg := ResolveModelConfig(agentir.ModelSpec{
		Provider:   "openai",
		Model:      "fallback-model",
		ModelEnv:   &modelEnv,
		BaseURLEnv: &baseEnv,
		APIKeyEnv:  &keyEnv,
		APIStyle:   APIStyleResponses,
		Thinking:   &thinking,
		Generation: &agentir.GenerationSpec{Temperature: &temp, MaxOutputTokens: &maxTokens},
		Retry:      &agentir.RetrySpec{MaxAttempts: &attempts, InitialBackoffMs: &backoff},
	})

	// Confirm env resolution and trimming worked as expected.
	if cfg.Model != "gpt-4.1-mini" || cfg.BaseURL != "https://proxy.example/v1" || cfg.APIKey != "sk-secret" {
		t.Fatalf("unexpected resolved model config: %+v", cfg)
	}
	if !cfg.Thinking || cfg.MaxAttempts != 4 || cfg.InitialBackoff != 10 {
		t.Fatalf("unexpected generation/retry fields: %+v", cfg)
	}

	anth := ResolveModelConfig(agentir.ModelSpec{Provider: "anthropic", Model: "claude", APIStyle: APIStyleAnthropicMessages})
	if anth.BaseURL != "https://api.anthropic.com" {
		t.Fatalf("unexpected anthropic default base URL: %s", anth.BaseURL)
	}
	gem := ResolveModelConfig(agentir.ModelSpec{Provider: "gemini", Model: "gemini-2.5-flash", APIStyle: APIStyleGemini})
	if gem.BaseURL != "https://generativelanguage.googleapis.com" {
		t.Fatalf("unexpected gemini default base URL: %s", gem.BaseURL)
	}
}

// TestStreamOpenAIResponses verifies SSE parsing for reasoning, text, tool calls, and usage.
func TestStreamOpenAIResponses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("unexpected request path=%s auth=%s", r.URL.Path, r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			`event: response.reasoning_summary_text.delta` + "\n" + `data: {"type":"response.reasoning_summary_text.delta","delta":"thinking..."}` + "\n\n",
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":"Hello "}` + "\n\n",
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":"world"}` + "\n\n",
			`event: response.output_item.added` + "\n" + `data: {"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"lookup"}}` + "\n\n",
			`event: response.function_call_arguments.delta` + "\n" + `data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"id\":"}` + "\n\n",
			`event: response.function_call_arguments.delta` + "\n" + `data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"42}"}` + "\n\n",
			`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":5,"input_tokens_details":{"cached_tokens":4}}}}` + "\n\n",
		}
		for _, f := range frames {
			_, _ = fmt.Fprint(w, f)
		}
	}))
	defer srv.Close()

	events, emit := collectEvents()
	client := NewHTTPClient(srv.Client())
	res, err := client.Stream(context.Background(), StreamRequest{
		Model:        ModelConfig{APIStyle: APIStyleResponses, Model: "gpt-4.1", BaseURL: srv.URL + "/v1", APIKey: "tok", MaxAttempts: 1},
		Instructions: "Be concise",
		Messages:     []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}},
		Tools:        []contract.ToolSchema{{Name: "lookup", Description: "Look up"}},
	}, emit)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	assertResponsesResult(t, res, *events)
}

// assertResponsesResult validates aggregated output and events from TestStreamOpenAIResponses.
func assertResponsesResult(t *testing.T, res StreamResult, events []contract.StreamEvent) {
	t.Helper()
	// Check streamed text and reasoning content.
	if res.Text != "Hello world" || res.Reasoning != "thinking..." {
		t.Fatalf("unexpected text/reasoning: %+v", res)
	}
	// Check assembled function call metadata and decoded JSON arguments.
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].ID != "call_1" || res.ToolCalls[0].Name != "lookup" {
		t.Fatalf("unexpected tool calls: %+v", res.ToolCalls)
	}
	assertUsageAndEvents(t, res, events, 10, 5, 4, 3)
	if res.ToolCalls[0].Arguments["id"] != float64(42) {
		t.Fatalf("unexpected tool arguments: %+v", res.ToolCalls[0].Arguments)
	}
}

// assertUsageAndEvents verifies token accounting and optional emitted stream event count.
func assertUsageAndEvents(t *testing.T, res StreamResult, events []contract.StreamEvent, inTok, outTok, cacheTok, eventCount int) {
	t.Helper()
	if res.Usage.InputTokens != inTok || res.Usage.OutputTokens != outTok || res.Usage.CachedTokens != cacheTok {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}
	if eventCount >= 0 && len(events) != eventCount {
		t.Fatalf("expected %d stream events, got %d", eventCount, len(events))
	}
}

// TestStreamOpenAIChat verifies Chat Completions SSE parsing including multi-part tool calls.
func TestStreamOpenAIChat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"plan\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi!\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc1\",\"function\":{\"name\":\"ping\",\"arguments\":\"{\\\"x\\\":\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"1}\"}}]}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"prompt_tokens_details\":{\"cached_tokens\":2}}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	_, emit := collectEvents()
	res, err := NewHTTPClient(srv.Client()).Stream(context.Background(), StreamRequest{
		Model:    ModelConfig{APIStyle: APIStyleChatCompletions, Model: "gpt-4o", BaseURL: srv.URL, MaxAttempts: 1},
		Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "ping"}}}},
	}, emit)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if res.Text != "Hi!" || res.Reasoning != "plan" || len(res.ToolCalls) != 1 || res.ToolCalls[0].Arguments["x"] != float64(1) {
		t.Fatalf("unexpected chat result: %+v", res)
	}
	if res.Usage.InputTokens != 7 || res.Usage.OutputTokens != 3 || res.Usage.CachedTokens != 2 {
		t.Fatalf("unexpected chat usage: %+v", res.Usage)
	}
}

// TestStreamAnthropicMessages verifies Anthropic headers, thinking, text, tool_use, and usage.
func TestStreamAnthropicMessages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "ant-key" {
			t.Errorf("unexpected anthropic request path=%s key=%s", r.URL.Path, r.Header.Get("x-api-key"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12,\"cache_read_input_tokens\":5}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"step1\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"Answer\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"fetch\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"k\\\":\\\"v\\\"}\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":9}}\n\n")
	}))
	defer srv.Close()

	_, emit := collectEvents()
	res, err := NewHTTPClient(srv.Client()).Stream(context.Background(), StreamRequest{
		Model:        ModelConfig{APIStyle: APIStyleAnthropicMessages, Model: "claude-sonnet", BaseURL: srv.URL, APIKey: "ant-key", Thinking: true, MaxAttempts: 1},
		Instructions: "sys",
		Messages:     []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "go"}}}},
	}, emit)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	assertAnthropicResult(t, res)
}

// assertAnthropicResult checks aggregated text, thinking, tool_use, and usage for Anthropic SSE.
func assertAnthropicResult(t *testing.T, res StreamResult) {
	t.Helper()
	if res.Text != "Answer" || res.Reasoning != "step1" {
		t.Fatalf("unexpected anthropic text/reasoning: %+v", res)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Arguments["k"] != "v" {
		t.Fatalf("unexpected anthropic tool calls: %+v", res.ToolCalls)
	}
	assertUsageAndEvents(t, res, nil, 12, 9, 5, -1)
}

// TestStreamGemini verifies Gemini SSE parsing for thoughts, text, functionCall, and usageMetadata.
func TestStreamGemini(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "gem-key" {
			t.Errorf("missing gemini API key header")
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ponder\",\"thought\":true},{\"text\":\"Done\"},{\"functionCall\":{\"name\":\"act\",\"args\":{\"n\":3}}}]}}],\"usageMetadata\":{\"promptTokenCount\":8,\"candidatesTokenCount\":4,\"cachedContentTokenCount\":1}}\n\n")
	}))
	defer srv.Close()

	_, emit := collectEvents()
	res, err := NewHTTPClient(srv.Client()).Stream(context.Background(), StreamRequest{
		Model:    ModelConfig{APIStyle: APIStyleGemini, Model: "gemini-2.5-flash", BaseURL: srv.URL, APIKey: "gem-key", Thinking: true, MaxAttempts: 1},
		Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}},
	}, emit)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if res.Text != "Done" || res.Reasoning != "ponder" || len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "act" {
		t.Fatalf("unexpected gemini result: %+v", res)
	}
	if res.Usage.InputTokens != 8 || res.Usage.OutputTokens != 4 || res.Usage.CachedTokens != 1 {
		t.Fatalf("unexpected gemini usage: %+v", res.Usage)
	}
}

// TestRetryOn429And503 verifies exponential backoff retry recovery and non-retryable failure handling.
func TestRetryOn429And503(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, "rate limited")
			return
		}
		if n == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, "unavailable")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"recovered\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewHTTPClient(srv.Client())
	res, err := client.Stream(context.Background(), StreamRequest{
		Model:    ModelConfig{APIStyle: APIStyleChatCompletions, Model: "m", BaseURL: srv.URL, MaxAttempts: 3, InitialBackoff: 1},
		Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}},
	}, nil)
	if err != nil {
		t.Fatalf("expected retry recovery, got: %v", err)
	}
	if res.Text != "recovered" || hits.Load() != 3 {
		t.Fatalf("unexpected recovery text=%q hits=%d", res.Text, hits.Load())
	}

	// Verify 400 Bad Request is not retried.
	var badHits atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer badSrv.Close()
	_, err = NewHTTPClient(badSrv.Client()).Stream(context.Background(), StreamRequest{
		Model: ModelConfig{APIStyle: APIStyleChatCompletions, Model: "m", BaseURL: badSrv.URL, MaxAttempts: 3, InitialBackoff: 1},
	}, nil)
	if err == nil || badHits.Load() != 1 {
		t.Fatalf("expected single failed attempt on 400, err=%v hits=%d", err, badHits.Load())
	}
}

// TestProviderCoalescingThinkingAndJSON200Error verifies parallel tool coalescing, thinking constraints, and JSON-on-200 errors.
func TestProviderCoalescingThinkingAndJSON200Error(t *testing.T) {
	msgs := []contract.Message{
		{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "run tools"}}},
		{Role: "assistant", Content: []contract.ContentPart{
			{Type: "tool_call", Data: map[string]any{"id": "c1", "name": "t1", "arguments": map[string]any{}}},
			{Type: "tool_call", Data: map[string]any{"id": "c2", "name": "t2", "arguments": map[string]any{}}},
		}},
		{Role: "tool", Name: "t1", ToolCallID: "c1", Content: []contract.ContentPart{{Type: "text", Text: "r1"}}},
		{Role: "tool", Name: "t2", ToolCallID: "c2", Content: []contract.ContentPart{{Type: "text", Text: "r2"}}},
	}
	anthMsgs := convertAnthropicMessages(msgs)
	if len(anthMsgs) != 3 || len(anthMsgs[2]["content"].([]map[string]any)) != 2 {
		t.Fatalf("expected coalesced Anthropic tool_result turn, got %+v", anthMsgs)
	}
	gemMsgs := convertGeminiContents(msgs)
	if len(gemMsgs) != 3 || len(gemMsgs[2]["parts"].([]map[string]any)) != 2 {
		t.Fatalf("expected coalesced Gemini functionResponse turn, got %+v", gemMsgs)
	}
	// Anthropic extended thinking must omit temperature and top_p.
	temp := 0.7
	topP := 0.9
	payload := map[string]any{}
	applyAnthropicGeneration(payload, ModelConfig{Thinking: true, Temperature: &temp, TopP: &topP}, 2048)
	if _, hasTemp := payload["temperature"]; hasTemp {
		t.Fatalf("expected temperature omitted when thinking enabled")
	}
	// Chat accumulator must not concatenate repeated function names.
	acc := &chatAccumulator{calls: make(map[int]*ToolCall), maxIndex: -1}
	acc.applyToolDelta(chatToolCallDelta{Index: 0, ID: "1", Function: struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{Name: "ping", Arguments: "{"}})
	acc.applyToolDelta(chatToolCallDelta{Index: 0, Function: struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{Name: "ping", Arguments: "}"}})
	if got := acc.result().ToolCalls[0].Name; got != "ping" {
		t.Fatalf("expected non-duplicated tool name ping, got %q", got)
	}
	// HTTP 200 JSON error body must surface as an error rather than silent empty stream.
	jsonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"error":{"message":"bad key"}}`)
	}))
	defer jsonSrv.Close()
	if _, err := NewHTTPClient(jsonSrv.Client()).Stream(context.Background(), StreamRequest{
		Model: ModelConfig{APIStyle: APIStyleChatCompletions, Model: "m", BaseURL: jsonSrv.URL, MaxAttempts: 1},
	}, nil); err == nil {
		t.Fatalf("expected error on HTTP 200 JSON body")
	}
}
