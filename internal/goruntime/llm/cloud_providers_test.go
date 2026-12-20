// Package llm tests Wave 9 cloud provider parity: Bedrock headers/creds/extras, Vertex caching/ADC/GCE, and Azure Responses API.
package llm

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
)

// appendEventStreamHeader encodes one typed AWS eventstream header into buf.
func appendEventStreamHeader(buf *bytes.Buffer, name string, typ byte, val []byte) {
	buf.WriteByte(byte(len(name)))
	buf.WriteString(name)
	buf.WriteByte(typ)
	// Prefix byte_array (6) and string (7) headers with a 2-byte big-endian length.
	if typ == 6 || typ == 7 {
		_ = binary.Write(buf, binary.BigEndian, uint16(len(val)))
	}
	buf.Write(val)
}

// TestBedrockMixedEventStreamHeaders verifies extractEventStreamType skips all non-string header types before :event-type.
func TestBedrockMixedEventStreamHeaders(t *testing.T) {
	var hdr bytes.Buffer
	appendEventStreamHeader(&hdr, "b_true", 0, nil)
	appendEventStreamHeader(&hdr, "b_false", 1, nil)
	appendEventStreamHeader(&hdr, "i8", 2, []byte{0x07})
	appendEventStreamHeader(&hdr, "i16", 3, []byte{0x00, 0x09})
	appendEventStreamHeader(&hdr, "i32", 4, []byte{0, 0, 0, 42})
	appendEventStreamHeader(&hdr, "i64", 5, make([]byte, 8))
	appendEventStreamHeader(&hdr, "bytes", 6, []byte{0xde, 0xad, 0xbe})
	appendEventStreamHeader(&hdr, "ts", 8, make([]byte, 8))
	appendEventStreamHeader(&hdr, "uuid", 9, make([]byte, 16))
	appendEventStreamHeader(&hdr, ":event-type", 7, []byte("contentBlockDelta"))

	got := extractEventStreamType(hdr.Bytes())
	if got != "contentBlockDelta" {
		t.Fatalf("expected contentBlockDelta after mixed headers, got %q", got)
	}
	// Truncated unknown or short headers must fail safely with empty string.
	if bad := extractEventStreamType([]byte{1, 'x', 4, 0, 1}); bad != "" {
		t.Fatalf("expected empty string on truncated int32 header, got %q", bad)
	}
}

// TestBedrockCredentialsFallbacks verifies shared INI credentials file and ECS container metadata fallbacks.
func TestBedrockCredentialsFallbacks(t *testing.T) {
	clearAWSEnv(t)
	iniPath := filepath.Join(t.TempDir(), "credentials")
	iniBody := "[default]\naws_access_key_id = AKIA_DEF\naws_secret_access_key = sec_def\n[staging]\naws_access_key_id = AKIA_STG\naws_secret_access_key = sec_stg\naws_session_token = tok_stg\n"
	if err := os.WriteFile(iniPath, []byte(iniBody), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", iniPath)
	t.Setenv("AWS_PROFILE", "staging")
	creds, err := resolveAWSCredentials(ModelConfig{})
	if err != nil || creds.AccessKeyID != "AKIA_STG" || creds.SecretAccessKey != "sec_stg" || creds.SessionToken != "tok_stg" {
		t.Fatalf("unexpected INI fallback creds: %+v err=%v", creds, err)
	}
	assertBedrockECSMetadataFallback(t)
}

// clearAWSEnv clears AWS credential and container env vars for isolated fallback tests.
func clearAWSEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_SHARED_CREDENTIALS_FILE", "AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN"} {
		t.Setenv(k, "")
	}
}

// assertBedrockECSMetadataFallback checks loopback ECS metadata credential loading and non-loopback SSRF rejection.
func assertBedrockECSMetadataFallback(t *testing.T) {
	t.Helper()
	clearAWSEnv(t)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing"))
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"AccessKeyId":"ASIA_ECS","SecretAccessKey":"ecs_sec","Token":"ecs_tok"}`)
	}))
	defer srv.Close()

	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", srv.URL+"/creds")
	t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN", "ecs-auth-secret")
	creds, err := resolveAWSCredentialsWithClient(context.Background(), ModelConfig{}, srv.Client())
	if err != nil || creds.AccessKeyID != "ASIA_ECS" || creds.SessionToken != "ecs_tok" || gotAuth != "ecs-auth-secret" {
		t.Fatalf("unexpected ECS fallback creds: %+v err=%v auth=%q", creds, err, gotAuth)
	}
	if isAllowedECSMetadataURL("https://evil.example.com/creds") {
		t.Fatalf("expected non-loopback ECS metadata URL rejected")
	}
}

// TestBedrockExtrasThinkingEffortAndPromptCache verifies disabled thinking, reasoning effort, and cachePoint insertion.
func TestBedrockExtrasThinkingEffortAndPromptCache(t *testing.T) {
	disabled := false
	req := StreamRequest{
		Model: ModelConfig{
			Model:           "anthropic.claude-sonnet",
			ThinkingEnabled: &disabled,
			ReasoningEffort: "high",
			PromptCache:     true,
		},
		Instructions: "be concise",
	}
	payload := buildBedrockPayload(req)
	extra, _ := payload["additionalModelRequestFields"].(map[string]any)
	thinking, _ := extra["thinking"].(map[string]any)
	if thinking["type"] != "disabled" || extra["reasoning_effort"] != "high" {
		t.Fatalf("unexpected Bedrock additionalModelRequestFields: %+v", extra)
	}
	sysSlice, _ := payload["system"].([]map[string]any)
	if len(sysSlice) != 2 {
		t.Fatalf("expected system block + cachePoint, got %+v", sysSlice)
	}
	cp, _ := sysSlice[1]["cachePoint"].(map[string]any)
	if cp["type"] != "default" {
		t.Fatalf("expected cachePoint type default, got %+v", sysSlice[1])
	}
}

// TestResolveModelConfigCredentialsFile verifies ResolveModelConfig preserves ModelSpec.CredentialsFile.
func TestResolveModelConfigCredentialsFile(t *testing.T) {
	path := "/etc/creds/vertex-adc.json"
	cfg := ResolveModelConfig(agentir.ModelSpec{
		Provider:        "vertex_ai",
		Model:           "gemini-2.5-flash",
		CredentialsFile: &path,
	})
	if cfg.CredentialsFile != path {
		t.Fatalf("expected CredentialsFile %q, got %q", path, cfg.CredentialsFile)
	}
}

// TestVertexTokenCacheAuthorizedUserAndGCE verifies token caching, authorized_user refresh flow, and GCE metadata fallback.
func TestVertexTokenCacheAuthorizedUserAndGCE(t *testing.T) {
	var tokenCalls atomic.Int32
	var gotGrant, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenCalls.Add(1)
			_ = r.ParseForm()
			gotGrant = r.FormValue("grant_type")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"adc-tok-1","expires_in":3600}`)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`)
	}))
	defer srv.Close()

	credPath := filepath.Join(t.TempDir(), "adc.json")
	raw, _ := json.Marshal(map[string]any{
		"type":          "authorized_user",
		"client_id":     "cid",
		"client_secret": "csec",
		"refresh_token": "rtok",
		"token_uri":     srv.URL + "/token",
	})
	_ = os.WriteFile(credPath, raw, 0o600)

	cfg := ModelConfig{Provider: "vertex_ai", Model: "gemini-2.5-flash", BaseURL: srv.URL, VertexProject: "p", VertexLocation: "us-central1", CredentialsFile: credPath, MaxAttempts: 1}
	vc := NewVertexClient(cfg, srv.Client())
	now := time.Date(2026, 12, 20, 5, 0, 0, 0, time.UTC)
	vc.now = func() time.Time { return now }

	if _, err := vc.GenerateContent(context.Background(), StreamRequest{Model: cfg}); err != nil {
		t.Fatalf("first GenerateContent: %v", err)
	}
	if _, err := vc.GenerateContent(context.Background(), StreamRequest{Model: cfg}); err != nil {
		t.Fatalf("second GenerateContent: %v", err)
	}
	if tokenCalls.Load() != 1 || gotGrant != "refresh_token" || gotAuth != "Bearer adc-tok-1" {
		t.Fatalf("expected 1 cached authorized_user exchange, got calls=%d grant=%q auth=%q", tokenCalls.Load(), gotGrant, gotAuth)
	}
	assertVertexGCEMetadataFallback(t)
}

// assertVertexGCEMetadataFallback verifies token lookup via GCE_METADATA_HOST with Metadata-Flavor header.
func assertVertexGCEMetadataFallback(t *testing.T) {
	t.Helper()
	t.Setenv("GOOGLE_OAUTH_ACCESS_TOKEN", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	var gotFlavor string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotFlavor = r.Header.Get("Metadata-Flavor")
		if r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/token" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"gce-tok","expires_in":1800}`)
	}))
	defer srv.Close()

	t.Setenv("GCE_METADATA_HOST", srv.URL)
	tok, err := resolveVertexBearerToken(context.Background(), ModelConfig{}, srv.Client())
	if err != nil || tok != "gce-tok" || gotFlavor != "Google" {
		t.Fatalf("unexpected GCE metadata token: tok=%q flavor=%q err=%v", tok, gotFlavor, err)
	}
}

// TestAzureResponsesAPIAndPromptCacheKey verifies Azure Responses streaming, non-streaming, endpoint selection, and prompt_cache_key.
func TestAzureResponsesAPIAndPromptCacheKey(t *testing.T) {
	var paths []string
	var cacheKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if k, ok := body["prompt_cache_key"].(string); ok {
			cacheKeys = append(cacheKeys, k)
		}
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"az-resp-sse\"}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":6,\"output_tokens\":3}}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"output":[{"type":"message","content":[{"type":"output_text","text":"az-resp-json"}]}],"usage":{"input_tokens":4,"output_tokens":2}}`)
	}))
	defer srv.Close()

	v1Cfg := ModelConfig{Provider: "azure_openai", APIStyle: APIStyleResponses, Model: "gpt-4.1", BaseURL: srv.URL, APIKey: "k", PromptCache: true, MaxAttempts: 1}
	streamRes, err := NewAzureClient(v1Cfg, srv.Client()).Stream(context.Background(), StreamRequest{Model: v1Cfg}, nil)
	if err != nil || streamRes.Text != "az-resp-sse" || streamRes.Usage.InputTokens != 6 {
		t.Fatalf("unexpected azure responses stream result: %+v err=%v", streamRes, err)
	}
	depCfg := v1Cfg
	depCfg.AzureDeployment = "dep-resp"
	depCfg.AzureAPIVersion = "2025-04-01-preview"
	syncRes, err := NewAzureClient(depCfg, srv.Client()).Complete(context.Background(), StreamRequest{Model: depCfg})
	if err != nil || syncRes.Text != "az-resp-json" || syncRes.Usage.OutputTokens != 2 {
		t.Fatalf("unexpected azure responses JSON result: %+v err=%v", syncRes, err)
	}
	assertAzureResponsesRequests(t, paths, cacheKeys)
}

// assertAzureResponsesRequests verifies both v1 and deployment Responses paths and prompt_cache_key values.
func assertAzureResponsesRequests(t *testing.T, paths, cacheKeys []string) {
	t.Helper()
	if len(paths) != 2 || paths[0] != "/openai/v1/responses" || paths[1] != "/openai/deployments/dep-resp/responses?api-version=2025-04-01-preview" {
		t.Fatalf("unexpected azure responses paths: %v", paths)
	}
	if len(cacheKeys) != 2 || cacheKeys[0] != "gpt-4.1" || cacheKeys[1] != "dep-resp" {
		t.Fatalf("unexpected prompt_cache_key values: %v", cacheKeys)
	}
	if !strings.Contains(paths[1], "api-version=2025-04-01-preview") {
		t.Fatalf("expected api-version on deployment responses URL: %s", paths[1])
	}
}
