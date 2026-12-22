// Package llm implements native streaming HTTP clients for OpenAI, Anthropic, and Gemini model APIs.
package llm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// TestResolveModelConfigOllama verifies Ollama defaults to localhost chat_completions without requiring an API key.
func TestResolveModelConfigOllama(t *testing.T) {
	ol := ResolveModelConfig(agentir.ModelSpec{Provider: "ollama", Model: "glm-5.3-flash:cloud", APIStyle: APIStyleChatCompletions})
	if ol.BaseURL != "http://127.0.0.1:11434/v1" || ol.APIKey != "" {
		t.Fatalf("unexpected ollama defaults: %+v", ol)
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

// TestPromptCacheHeadersAndMultimodal verifies PromptCache, resolved HeadersEnv, and multimodal serialization across all 4 providers.
func TestPromptCacheHeadersAndMultimodal(t *testing.T) {
	t.Setenv("TEST_HDR_TENANT", "acme")
	t.Setenv("TEST_HDR_TOKEN", "tok-9")
	pc := true
	cfg := ResolveModelConfig(agentir.ModelSpec{
		Provider:    "anthropic",
		Model:       "claude-sonnet",
		APIStyle:    APIStyleAnthropicMessages,
		PromptCache: &pc,
		HeadersEnv: map[string]string{
			"X-Tenant": "TEST_HDR_TENANT",
			"X-Custom": "Bearer ${TEST_HDR_TOKEN}",
			"X-Drop":   "UNSET_ENV_VAR_ABC",
		},
	})
	if !cfg.PromptCache || cfg.Headers["X-Tenant"] != "acme" || cfg.Headers["X-Custom"] != "Bearer tok-9" {
		t.Fatalf("unexpected resolved headers/cache: %+v", cfg)
	}
	if _, dropped := cfg.Headers["X-Drop"]; dropped {
		t.Fatalf("expected unset header dropped, got %+v", cfg.Headers)
	}
	assertAnthropicCacheAndHeaders(t, cfg.Headers)
	assertMultimodalAllProviders(t)
}

// assertAnthropicCacheAndHeaders checks Anthropic cache_control breakpoints and custom headers on HTTP requests.
func assertAnthropicCacheAndHeaders(t *testing.T, headers map[string]string) {
	t.Helper()
	var gotTenant, gotCustom string
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTenant = r.Header.Get("X-Tenant")
		gotCustom = r.Header.Get("X-Custom")
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	_, err := NewHTTPClient(srv.Client()).Stream(context.Background(), StreamRequest{
		Model:        ModelConfig{APIStyle: APIStyleAnthropicMessages, Model: "claude", BaseURL: srv.URL, PromptCache: true, Headers: headers, MaxAttempts: 1},
		Instructions: "stable system",
		Messages:     []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}},
		Tools:        []contract.ToolSchema{{Name: "t1"}, {Name: "t2"}},
	}, nil)
	if err != nil {
		t.Fatalf("anthropic stream failed: %v", err)
	}
	if gotTenant != "acme" || gotCustom != "Bearer tok-9" {
		t.Fatalf("expected custom headers forwarded, got tenant=%q custom=%q", gotTenant, gotCustom)
	}
	sysArr, ok := gotPayload["system"].([]any)
	if !ok || len(sysArr) != 1 || sysArr[0].(map[string]any)["cache_control"] == nil {
		t.Fatalf("expected anthropic system cache_control breakpoint, got %+v", gotPayload["system"])
	}
	toolsArr := gotPayload["tools"].([]any)
	if toolsArr[1].(map[string]any)["cache_control"] == nil {
		t.Fatalf("expected cache_control on last anthropic tool, got %+v", toolsArr)
	}
}

// assertMultimodalAllProviders checks all ContentPart variants serialize cleanly across all 4 providers.
func assertMultimodalAllProviders(t *testing.T) {
	t.Helper()
	msg := contract.Message{
		Role: "user",
		Content: []contract.ContentPart{
			{Type: "text", Text: "inspect"},
			{Type: "image", MimeType: "image/png", Base64: "aW1n"},
			{Type: "audio", MimeType: "audio/mp3", Base64: "YXVk"},
			{Type: "video", MimeType: "video/mp4", URL: "https://example.com/v.mp4"},
			{Type: "file", Filename: "doc.pdf", MimeType: "application/pdf", Base64: "cGRm"},
			{Type: "data", Data: map[string]any{"k": 1}},
			{Type: "asset_ref", AssetID: "asset_1", MimeType: "image/jpeg", Filename: "a.jpg"},
		},
	}
	respItems := messageToResponsesItems(msg)
	if len(respItems) != 1 || len(respItems[0]["content"].([]map[string]any)) != 7 {
		t.Fatalf("unexpected responses multimodal items: %+v", respItems)
	}
	chatItem := convertSingleChatMessage(msg)
	if len(chatItem["content"].([]map[string]any)) != 7 {
		t.Fatalf("unexpected chat multimodal content: %+v", chatItem)
	}
	_, anthBlocks := convertSingleAnthropicMessage(msg)
	if len(anthBlocks) != 7 {
		t.Fatalf("unexpected anthropic multimodal blocks: %+v", anthBlocks)
	}
	_, gemParts := convertSingleGeminiContent(msg)
	if len(gemParts) != 7 {
		t.Fatalf("unexpected gemini multimodal parts: %+v", gemParts)
	}
	// Verify headers attach onto responses, chat, and gemini requests as well.
	hdrs := map[string]string{"X-Trace": "t-1"}
	r1, _ := newJSONRequest("http://example.com", "", hdrs, nil)
	r2, _ := newGeminiRequest("http://example.com", "", hdrs, nil)
	if r1.Header.Get("X-Trace") != "t-1" || r2.Header.Get("X-Trace") != "t-1" {
		t.Fatalf("expected X-Trace propagated to json and gemini requests")
	}
}

// TestBedrockAttachments checks ordered native media, references and file-only turns.
func TestBedrockAttachments(t *testing.T) {
	pdf := contract.ContentPart{Type: "file", MimeType: "application/pdf", Filename: "untrusted.pdf", Base64: "cGRm"}
	content := []contract.ContentPart{
		{Type: "image", MimeType: "image/png", Base64: "aW1n"},
		{Type: "text", Text: "read"},
		pdf,
		{Type: "asset_ref", AssetID: "file_1", MimeType: "text/csv"},
	}
	_, blocks := convertSingleBedrockMessage(contract.Message{Role: "user", Content: content})
	// Bedrock must preserve native image and document blocks in their original positions.
	if len(blocks) != 4 || blocks[0]["image"] == nil || blocks[1]["text"] != "read" || blocks[2]["document"] == nil {
		t.Fatal("Bedrock dropped or reordered attachments")
	}
	raw, _ := json.Marshal(blocks)
	// Pass only the trusted document name while retaining tool-readable IDs.
	if strings.Contains(string(raw), "untrusted") || !strings.Contains(string(raw), "file_1") {
		t.Fatal("unexpected Bedrock document name or missing file reference")
	}
	_, only := convertSingleBedrockMessage(contract.Message{Role: "user", Content: []contract.ContentPart{pdf}})
	// A PDF-only turn still needs a companion text block.
	if len(only) != 2 || only[1]["text"] == nil {
		t.Fatal("missing companion text")
	}
}

// testGatewayLifecycle implements ModelLifecycle for mTLS transport, header/body mutation, and post-response hooks.
type testGatewayLifecycle struct {
	transportClient *http.Client
	afterSuffix     string
	errorsSeen      atomic.Int32
}

// CreateTransport returns the per-model mTLS HTTP client.
func (g *testGatewayLifecycle) CreateTransport(_ context.Context, _ ModelConfig) (*http.Client, error) {
	return g.transportClient, nil
}

// BeforeRequest removes Authorization, sets X-Installation-ID, and injects a gateway metadata field into body.
func (g *testGatewayLifecycle) BeforeRequest(_ context.Context, req *http.Request, body map[string]any, _ ModelConfig) (map[string]any, error) {
	req.Header.Del("Authorization")
	req.Header.Set("X-Installation-ID", "inst-fused-1")
	body["gateway_tag"] = "mtls-verified"
	return body, nil
}

// AfterResponse appends an optional marker suffix onto the aggregated stream text.
func (g *testGatewayLifecycle) AfterResponse(_ context.Context, res StreamResult, _ ModelConfig) (StreamResult, error) {
	res.Text += g.afterSuffix
	return res, nil
}

// OnError increments the error observer counter whenever streaming or transport fails.
func (g *testGatewayLifecycle) OnError(_ context.Context, _ error, _ ModelConfig) {
	g.errorsSeen.Add(1)
}

// Close satisfies ModelLifecycle teardown.
func (g *testGatewayLifecycle) Close(_ context.Context, _ ModelConfig) error {
	return nil
}

// TestModelLifecycleMTLSAndEmptyAPIKey verifies custom mTLS transport, BeforeRequest, AfterResponse, OnError, and empty API key handling.
func TestModelLifecycleMTLSAndEmptyAPIKey(t *testing.T) {
	serverTLS, clientTLS := generateMTLSTestConfigs(t)
	var sawAuthHeader, sawInstallID, sawGatewayTag string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuthHeader = r.Header.Get("Authorization")
		sawInstallID = r.Header.Get("X-Installation-ID")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		sawGatewayTag, _ = body["gateway_tag"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"mtls-ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	srv.TLS = serverTLS
	srv.StartTLS()
	defer srv.Close()

	lc := &testGatewayLifecycle{
		transportClient: &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}},
		afterSuffix:     ":transformed",
	}
	// Use a default HTTPClient without client certificates so success proves CreateTransport was honored.
	client := NewHTTPClient(&http.Client{Timeout: 5 * time.Second})
	res, err := client.Stream(context.Background(), StreamRequest{
		Model: ModelConfig{
			Provider:         "openai_compatible",
			APIStyle:         APIStyleChatCompletions,
			Model:            "gateway-model",
			BaseURL:          srv.URL,
			APIKey:           "discarded-token",
			AllowEmptyAPIKey: true,
			MaxAttempts:      1,
			Lifecycle:        lc,
		},
		Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hello"}}}},
	}, nil)
	// Confirm mTLS succeeded and AfterResponse transformed the output text.
	if err != nil || res.Text != "mtls-ok:transformed" {
		t.Fatalf("expected mTLS lifecycle success, got res=%+v err=%v", res, err)
	}
	// Confirm BeforeRequest stripped Authorization and added X-Installation-ID plus body mutation.
	if sawAuthHeader != "" || sawInstallID != "inst-fused-1" || sawGatewayTag != "mtls-verified" {
		t.Fatalf("unexpected BeforeRequest wire state: auth=%q inst=%q tag=%q", sawAuthHeader, sawInstallID, sawGatewayTag)
	}
	verifyEmptyAPIKeyAndOnError(t, lc)
}

// verifyEmptyAPIKeyAndOnError checks empty API keys omit Bearer headers and upstream errors trigger ModelLifecycle.OnError.
func verifyEmptyAPIKeyAndOnError(t *testing.T, lc *testGatewayLifecycle) {
	t.Helper()
	var gotAuthValues []string
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthValues = r.Header.Values("Authorization")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer plainSrv.Close()

	errLifecycle := &testGatewayLifecycle{transportClient: plainSrv.Client()}
	_, err := NewHTTPClient(plainSrv.Client()).Stream(context.Background(), StreamRequest{
		Model: ModelConfig{
			Provider:         "ollama",
			APIStyle:         APIStyleChatCompletions,
			Model:            "local-m",
			BaseURL:          plainSrv.URL,
			APIKey:           "   ",
			AllowEmptyAPIKey: true,
			MaxAttempts:      1,
			Lifecycle:        errLifecycle,
		},
	}, nil)
	// Confirm error propagated, OnError fired, and no bogus "Bearer " Authorization header was sent.
	if err == nil || errLifecycle.errorsSeen.Load() != 1 || len(gotAuthValues) != 0 {
		t.Fatalf("expected OnError=1 and zero Authorization headers, err=%v onError=%d auth=%v", err, errLifecycle.errorsSeen.Load(), gotAuthValues)
	}
	_ = lc.Close(context.Background(), ModelConfig{})
}

// generateMTLSTestConfigs generates ephemeral self-signed CA, server, and client certificates for mutual TLS testing.
func generateMTLSTestConfigs(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	caKey, caCert, caPool := mustCreateTestCA(t)
	srvCert := mustSignTestLeafCert(t, caKey, caCert, true)
	cliCert := mustSignTestLeafCert(t, caKey, caCert, false)
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	clientTLS := &tls.Config{
		Certificates: []tls.Certificate{cliCert},
		RootCAs:      caPool,
	}
	return serverTLS, clientTLS
}

// mustCreateTestCA creates an in-memory root certificate authority for mTLS tests.
func mustCreateTestCA(t *testing.T) (*ecdsa.PrivateKey, *x509.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	// Fail immediately if test key generation fails.
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Fused Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return key, cert, pool
}

// mustSignTestLeafCert signs either a localhost server certificate or a client authentication certificate.
func mustSignTestLeafCert(t *testing.T, caKey *ecdsa.PrivateKey, caCert *x509.Certificate, isServer bool) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	serial := int64(2)
	usage := x509.ExtKeyUsageClientAuth
	// Configure SANs and ServerAuth usage for the HTTPS listener certificate.
	if isServer {
		serial = 3
		usage = x509.ExtKeyUsageServerAuth
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("sign leaf cert: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
