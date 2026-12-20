// Package llm tests the pluggable provider registry, cloud providers, OutputSchema wire formats, and tri-state thinking.
package llm

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// stubProviderClient returns a fixed StreamResult for registry dispatch tests.
type stubProviderClient struct {
	text string
}

// Stream emits text.delta and returns the configured stub text.
func (s stubProviderClient) Stream(_ context.Context, _ StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	emitEvent(emit, "text.delta", map[string]any{"text": s.text})
	return StreamResult{Text: s.text}, nil
}

// TestProviderRegistryAndCustomDispatch verifies Register/Resolve/List and HTTPClient dispatch for custom providers.
func TestProviderRegistryAndCustomDispatch(t *testing.T) {
	RegisterModelProvider("Custom_Acme", func(_ ModelConfig, _ *http.Client) (Client, error) {
		return stubProviderClient{text: "from-acme"}, nil
	})
	defer unregisterModelProvider("custom_acme")

	// Registry lookup must be case-insensitive and trimmed.
	if _, ok := ResolveModelProvider("  custom_acme "); !ok {
		t.Fatalf("expected custom_acme registered")
	}
	names := ListModelProviders()
	for _, want := range []string{"azure", "azure_openai", "bedrock", "custom_acme", "vertex", "vertex_ai"} {
		if !containsString(names, want) {
			t.Fatalf("expected provider %q in %v", want, names)
		}
	}
	res, err := NewHTTPClient(nil).Stream(context.Background(), StreamRequest{
		Model: ModelConfig{Provider: "CUSTOM_ACME", Model: "acme-1"},
	}, nil)
	if err != nil || res.Text != "from-acme" {
		t.Fatalf("unexpected custom provider stream result: res=%+v err=%v", res, err)
	}
}

// containsString reports whether target appears inside items.
func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

// buildEventStreamFrame encodes a single AWS eventstream binary frame with an :event-type header.
func buildEventStreamFrame(eventType string, payload []byte) []byte {
	var hdr bytes.Buffer
	name := ":event-type"
	hdr.WriteByte(byte(len(name)))
	hdr.WriteString(name)
	hdr.WriteByte(7)
	_ = binary.Write(&hdr, binary.BigEndian, uint16(len(eventType)))
	hdr.WriteString(eventType)

	totalLen := uint32(12 + hdr.Len() + len(payload) + 4)
	var frame bytes.Buffer
	_ = binary.Write(&frame, binary.BigEndian, totalLen)
	_ = binary.Write(&frame, binary.BigEndian, uint32(hdr.Len()))
	_ = binary.Write(&frame, binary.BigEndian, uint32(0))
	frame.Write(hdr.Bytes())
	frame.Write(payload)
	_ = binary.Write(&frame, binary.BigEndian, uint32(0))
	return frame.Bytes()
}

// TestBedrockSigningStreamAndConverse verifies SigV4 headers, eventstream/SSE decoding, tool calls, and non-streaming Converse.
func TestBedrockSigningStreamAndConverse(t *testing.T) {
	var sawSig, sawDate, sawToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawSig = r.Header.Get("Authorization")
		sawDate = r.Header.Get("X-Amz-Date")
		sawToken = r.Header.Get("X-Amz-Security-Token")
		if strings.HasSuffix(r.URL.Path, "/converse-stream") {
			w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
			_, _ = w.Write(buildEventStreamFrame("contentBlockDelta", []byte(`{"contentBlockIndex":0,"delta":{"text":"hello bedrock"}}`)))
			_, _ = w.Write(buildEventStreamFrame("contentBlockStart", []byte(`{"contentBlockIndex":1,"start":{"toolUse":{"toolUseId":"tu_b1","name":"lookup"}}}`)))
			_, _ = w.Write(buildEventStreamFrame("contentBlockDelta", []byte(`{"contentBlockIndex":1,"delta":{"toolUse":{"input":"{\"id\":7}"}}}`)))
			_, _ = w.Write(buildEventStreamFrame("metadata", []byte(`{"usage":{"inputTokens":11,"outputTokens":4}}`)))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"output":{"message":{"content":[{"text":"sync bedrock"}]}},"usage":{"inputTokens":5,"outputTokens":2}}`)
	}))
	defer srv.Close()

	cfg := ModelConfig{
		Provider: "bedrock", Model: "anthropic.claude-3-5-sonnet", BaseURL: srv.URL,
		BedrockRegion: "us-west-2", AWSAccessKeyID: "AKIAEXAMPLE", AWSSecretKey: "secretkey", AWSSessionToken: "sess-tok", MaxAttempts: 1,
	}
	client := NewBedrockClient(cfg, srv.Client())
	client.now = func() time.Time { return time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC) }
	req := StreamRequest{Model: cfg, Instructions: "sys", Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}}}

	res, err := client.Stream(context.Background(), req, nil)
	assertBedrockStreamOK(t, res, err, sawSig, sawDate, sawToken)
	syncRes, err := client.Converse(context.Background(), req)
	if err != nil || syncRes.Text != "sync bedrock" || syncRes.Usage.OutputTokens != 2 {
		t.Fatalf("unexpected bedrock converse result: res=%+v err=%v", syncRes, err)
	}
}

// assertBedrockStreamOK validates Bedrock eventstream results and SigV4 authentication headers.
func assertBedrockStreamOK(t *testing.T, res StreamResult, err error, sawSig, sawDate, sawToken string) {
	t.Helper()
	if err != nil || res.Text != "hello bedrock" || len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "lookup" || res.Usage.InputTokens != 11 {
		t.Fatalf("unexpected bedrock stream result: res=%+v err=%v", res, err)
	}
	if !strings.HasPrefix(sawSig, "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/20261220/us-west-2/bedrock/aws4_request") || sawDate != "20261220T010203Z" || sawToken != "sess-tok" {
		t.Fatalf("unexpected SigV4 headers auth=%q date=%q token=%q", sawSig, sawDate, sawToken)
	}
}

// TestVertexAuthStreamAndGenerate verifies Vertex AI bearer/ADC/service-account auth and streaming/non-streaming endpoints.
func TestVertexAuthStreamAndGenerate(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))

	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"sa-token"}`)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		if strings.Contains(r.URL.RawQuery, "alt=sse") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"vertex-ok\"}]}}]}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"candidates":[{"content":{"parts":[{"text":"vertex-sync"}]}}]}`)
	}))
	defer srv.Close()

	credPath := filepath.Join(t.TempDir(), "sa.json")
	credJSON, _ := json.Marshal(map[string]any{
		"type": "service_account", "client_email": "bot@proj.iam.gserviceaccount.com",
		"private_key": pemStr, "token_uri": srv.URL + "/token",
	})
	_ = os.WriteFile(credPath, credJSON, 0o600)

	cfg := ModelConfig{
		Provider: "vertex_ai", Model: "gemini-2.5-flash", BaseURL: srv.URL,
		VertexProject: "demo-proj", VertexLocation: "us-central1", CredentialsFile: credPath, MaxAttempts: 1,
	}
	req := StreamRequest{Model: cfg, Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}}}
	res, err := NewHTTPClient(srv.Client()).Stream(context.Background(), req, nil)
	if err != nil || res.Text != "vertex-ok" || gotAuth != "Bearer sa-token" || !strings.Contains(gotPath, "/projects/demo-proj/locations/us-central1/publishers/google/models/gemini-2.5-flash:streamGenerateContent") {
		t.Fatalf("unexpected vertex stream result: res=%+v err=%v auth=%q path=%q", res, err, gotAuth, gotPath)
	}
	syncRes, err := NewVertexClient(cfg, srv.Client()).GenerateContent(context.Background(), req)
	if err != nil || syncRes.Text != "vertex-sync" {
		t.Fatalf("unexpected vertex generateContent result: res=%+v err=%v", syncRes, err)
	}
}

// TestAzureAPIKeyEntraAndURL verifies Azure deployment URL building, api-key vs Bearer auth, and SSE/JSON decoding.
func TestAzureAPIKeyEntraAndURL(t *testing.T) {
	var seenAPIKey, seenAuth, seenPath, seenVer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAPIKey = r.Header.Get("api-key")
		seenAuth = r.Header.Get("Authorization")
		seenPath = r.URL.Path
		seenVer = r.URL.Query().Get("api-version")
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") && r.Header.Get("api-key") != "" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"azure-sse\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"azure-json"}}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	}))
	defer srv.Close()

	keyCfg := ModelConfig{Provider: "azure_openai", Model: "gpt-4o", AzureDeployment: "prod-4o", AzureAPIVersion: "2024-10-21", BaseURL: srv.URL, APIKey: "az-key", MaxAttempts: 1}
	res, err := NewHTTPClient(srv.Client()).Stream(context.Background(), StreamRequest{Model: keyCfg}, nil)
	assertAzureAPIKeyResult(t, res, err, seenAPIKey, seenPath, seenVer)
	entraCfg := keyCfg
	entraCfg.APIKey = ""
	entraCfg.AzureBearerToken = "entra-tok"
	syncRes, err := NewAzureClient(entraCfg, srv.Client()).Complete(context.Background(), StreamRequest{Model: entraCfg})
	if err != nil || syncRes.Text != "azure-json" || seenAuth != "Bearer entra-tok" || seenAPIKey != "" {
		t.Fatalf("unexpected azure entra result: res=%+v err=%v auth=%q", syncRes, err, seenAuth)
	}
}

// assertAzureAPIKeyResult checks Azure api-key header, deployment URL path, and API version query parameter.
func assertAzureAPIKeyResult(t *testing.T, res StreamResult, err error, seenAPIKey, seenPath, seenVer string) {
	t.Helper()
	if err != nil || res.Text != "azure-sse" || seenAPIKey != "az-key" || seenPath != "/openai/deployments/prod-4o/chat/completions" || seenVer != "2024-10-21" {
		t.Fatalf("unexpected azure api-key result: res=%+v err=%v key=%q path=%q ver=%q", res, err, seenAPIKey, seenPath, seenVer)
	}
}

// TestOutputSchemaAndTriStateThinkingAcrossProviders verifies structured output and tri-state thinking payloads on all 4 native protocols.
func TestOutputSchemaAndTriStateThinkingAcrossProviders(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}}
	f := false
	tr := true
	budget := 2048
	req := StreamRequest{
		Model:        ModelConfig{Model: "m", ThinkingEnabled: &f},
		OutputSchema: schema,
	}
	if _, ok := buildResponsesPayloadMap(req)["text"].(map[string]any); !ok {
		t.Fatalf("expected Responses text.format for OutputSchema")
	}
	if _, ok := buildChatPayloadMap(req)["response_format"].(map[string]any); !ok {
		t.Fatalf("expected Chat response_format for OutputSchema")
	}
	assertAnthropicAndGeminiSchemaThinking(t, req, tr, budget)
}

// assertAnthropicAndGeminiSchemaThinking verifies Anthropic/Gemini OutputSchema, ThinkingBudget, conflict error, and IR resolution.
func assertAnthropicAndGeminiSchemaThinking(t *testing.T, req StreamRequest, tr bool, budget int) {
	t.Helper()
	anthOff := buildAnthropicPayloadMap(req)
	if _, ok := anthOff["output_config"].(map[string]any); !ok || anthOff["thinking"].(map[string]any)["type"] != "disabled" {
		t.Fatalf("expected Anthropic output_config and disabled thinking, got %+v", anthOff)
	}
	gemOff := buildGeminiPayloadMap(req)["generationConfig"].(map[string]any)
	if gemOff["responseSchema"] == nil || gemOff["thinkingConfig"].(map[string]any)["includeThoughts"] != false {
		t.Fatalf("expected Gemini responseSchema and disabled thinking, got %+v", gemOff)
	}
	// Verify custom ThinkingBudget is respected rather than hardcoded 1024 on Anthropic and Gemini.
	assertThinkingBudgetsAndConflict(t, tr, budget)
}

// assertThinkingBudgetsAndConflict verifies custom ThinkingBudget, conflict errors, and IR resolution.
func assertThinkingBudgetsAndConflict(t *testing.T, tr bool, budget int) {
	t.Helper()
	reqBudget := StreamRequest{Model: ModelConfig{Model: "m", ThinkingEnabled: &tr, ThinkingBudget: &budget}}
	anthOn := buildAnthropicPayloadMap(reqBudget)
	if anthOn["thinking"].(map[string]any)["budget_tokens"] != 2048 {
		t.Fatalf("expected Anthropic budget_tokens=2048, got %+v", anthOn["thinking"])
	}
	gemOn := buildGeminiPayloadMap(reqBudget)["generationConfig"].(map[string]any)
	if gemOn["thinkingConfig"].(map[string]any)["thinkingBudget"] != 2048 {
		t.Fatalf("expected Gemini thinkingBudget=2048, got %+v", gemOn["thinkingConfig"])
	}
	// Verify conflicting ThinkingEnabled and ReasoningEffort is rejected.
	if err := validateThinkingConfig(ModelConfig{ThinkingEnabled: &tr, ReasoningEffort: "high"}); err == nil {
		t.Fatalf("expected conflict error when both ThinkingEnabled and ReasoningEffort are set")
	}
	// Verify ResolveModelConfig populates tri-state ThinkingEnabled and ThinkingBudget from IR.
	resolved := ResolveModelConfig(agentir.ModelSpec{Provider: "anthropic", Model: "c", APIStyle: APIStyleAnthropicMessages, ThinkingEnabled: &tr, ThinkingBudget: &budget})
	if resolved.ThinkingEnabled == nil || !*resolved.ThinkingEnabled || resolved.ThinkingBudget == nil || *resolved.ThinkingBudget != 2048 {
		t.Fatalf("unexpected resolved thinking config: %+v", resolved)
	}
}

// TestResolveModelConfigToStreamE2E verifies ResolveModelConfig -> NewHTTPClient -> Stream for Bedrock, Vertex, Azure, and custom ProviderPackage.
func TestResolveModelConfigToStreamE2E(t *testing.T) {
	assertBedrockResolveToStream(t)
	assertVertexResolveToStream(t)
	assertAzureResolveToStream(t)
	assertCustomProviderPackageResolveToStream(t)
}

// assertBedrockResolveToStream exercises IR ResolveModelConfig through NewHTTPClient.Stream for AWS Bedrock.
func assertBedrockResolveToStream(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIATEST123")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "testsecret")
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		_, _ = w.Write(buildEventStreamFrame("contentBlockDelta", []byte(`{"contentBlockIndex":0,"delta":{"text":"bedrock-e2e"}}`)))
	}))
	defer srv.Close()

	baseURL, region := srv.URL, "eu-central-1"
	cfg := ResolveModelConfig(agentir.ModelSpec{
		Provider: "bedrock", Model: "anthropic.claude-3-5-sonnet", BaseURL: &baseURL, BedrockRegion: &region,
	})
	cfg.MaxAttempts = 1
	res, err := NewHTTPClient(srv.Client()).Stream(context.Background(), StreamRequest{
		Model: cfg, Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}},
	}, nil)
	if err != nil || res.Text != "bedrock-e2e" || !strings.Contains(gotAuth, "/eu-central-1/bedrock/aws4_request") || !strings.HasSuffix(gotPath, "/converse-stream") {
		t.Fatalf("unexpected bedrock e2e result: res=%+v err=%v auth=%q path=%q", res, err, gotAuth, gotPath)
	}
}

// assertVertexResolveToStream exercises IR ResolveModelConfig through NewHTTPClient.Stream for Vertex AI.
func assertVertexResolveToStream(t *testing.T) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"vertex-e2e-tok"}`)
			return
		}
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"vertex-e2e\"}]}}]}\n\n")
	}))
	defer srv.Close()

	credPath := filepath.Join(t.TempDir(), "sa.json")
	credJSON, _ := json.Marshal(map[string]any{
		"type": "service_account", "client_email": "e2e@proj.iam.gserviceaccount.com",
		"private_key": pemStr, "token_uri": srv.URL + "/token",
	})
	_ = os.WriteFile(credPath, credJSON, 0o600)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

	baseURL, proj, loc := srv.URL, "e2e-proj", "us-east4"
	cfg := ResolveModelConfig(agentir.ModelSpec{
		Provider: "vertex_ai", Model: "gemini-2.5-flash", BaseURL: &baseURL, VertexProject: &proj, VertexLocation: &loc,
	})
	cfg.MaxAttempts = 1
	res, err := NewHTTPClient(srv.Client()).Stream(context.Background(), StreamRequest{
		Model: cfg, Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}},
	}, nil)
	if err != nil || res.Text != "vertex-e2e" || gotAuth != "Bearer vertex-e2e-tok" || !strings.Contains(gotPath, "/projects/e2e-proj/locations/us-east4/") {
		t.Fatalf("unexpected vertex e2e result: res=%+v err=%v auth=%q path=%q", res, err, gotAuth, gotPath)
	}
}

// assertAzureResolveToStream exercises IR ResolveModelConfig through NewHTTPClient.Stream for Azure OpenAI.
func assertAzureResolveToStream(t *testing.T) {
	t.Helper()
	var gotKey, gotPath, gotVer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotPath, gotVer = r.Header.Get("api-key"), r.URL.Path, r.URL.Query().Get("api-version")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"azure-e2e\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	t.Setenv("AZURE_OPENAI_ENDPOINT", srv.URL)
	t.Setenv("AZURE_E2E_KEY", "az-e2e-secret")
	keyEnv, dep, ver := "AZURE_E2E_KEY", "deploy-4o", "2024-12-01-preview"
	cfg := ResolveModelConfig(agentir.ModelSpec{
		Provider: "azure_openai", Model: "gpt-4o", APIKeyEnv: &keyEnv, AzureDeployment: &dep, AzureAPIVersion: &ver,
	})
	cfg.MaxAttempts = 1
	res, err := NewHTTPClient(srv.Client()).Stream(context.Background(), StreamRequest{Model: cfg}, nil)
	if err != nil || res.Text != "azure-e2e" || gotKey != "az-e2e-secret" || gotPath != "/openai/deployments/deploy-4o/chat/completions" || gotVer != "2024-12-01-preview" {
		t.Fatalf("unexpected azure e2e result: res=%+v err=%v key=%q path=%q ver=%q", res, err, gotKey, gotPath, gotVer)
	}
}

// assertCustomProviderPackageResolveToStream verifies ProviderPackage copies from IR, dispatches registered packages, and fails closed when missing.
func assertCustomProviderPackageResolveToStream(t *testing.T) {
	t.Helper()
	RegisterModelProvider("acme_pkg", func(_ ModelConfig, _ *http.Client) (Client, error) {
		return stubProviderClient{text: "pkg-e2e"}, nil
	})
	defer unregisterModelProvider("acme_pkg")

	pkg := "acme_pkg"
	cfg := ResolveModelConfig(agentir.ModelSpec{Provider: "openai", Model: "m1", APIStyle: APIStyleChatCompletions, ProviderPackage: &pkg})
	if cfg.ProviderPackage != "acme_pkg" {
		t.Fatalf("expected ProviderPackage copied by ResolveModelConfig, got %q", cfg.ProviderPackage)
	}
	res, err := NewHTTPClient(nil).Stream(context.Background(), StreamRequest{Model: cfg}, nil)
	if err != nil || res.Text != "pkg-e2e" {
		t.Fatalf("unexpected providerPackage stream result: res=%+v err=%v", res, err)
	}
	missing := "nonexistent_pkg"
	missingCfg := ResolveModelConfig(agentir.ModelSpec{Provider: "openai", Model: "m1", APIStyle: APIStyleChatCompletions, ProviderPackage: &missing})
	if _, err := NewHTTPClient(nil).Stream(context.Background(), StreamRequest{Model: missingCfg}, nil); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("expected explicit unregistered providerPackage error, got %v", err)
	}
}
