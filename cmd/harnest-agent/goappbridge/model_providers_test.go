// Tests for Go App bridge ModelProviders manifest round-trip and POST /model/stream routing.
package goappbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// stubFallbackLLM records calls to models not routed through the Go App bridge.
type stubFallbackLLM struct {
	called bool
}

// Stream marks fallback invocation and returns a deterministic text result.
func (s *stubFallbackLLM) Stream(context.Context, llm.StreamRequest, contract.EmitFunc) (llm.StreamResult, error) {
	s.called = true
	return llm.StreamResult{Text: "fallback-ok"}, nil
}

// TestBridgeModelProvidersEndToEnd verifies Capabilities.ModelProviders wiring into llm.ProviderFactory and opts.LLMClient.
func TestBridgeModelProvidersEndToEnd(t *testing.T) {
	const token = "model-provider-token"
	const providerName = "acme_bridge_wave7b"
	var seenProvider string
	srv := newModelProviderTestServer(t, token, &seenProvider)
	defer srv.Close()

	// Confirm ModelProviders persists and reloads cleanly in .harnest/go-app.json.
	dir := t.TempDir()
	wantCaps := Capabilities{ModelProviders: []string{providerName}}
	if err := WriteMetadata(dir, Metadata{Capabilities: wantCaps}); err != nil {
		t.Fatalf("WriteMetadata: %v", err)
	}
	loaded, ok, err := LoadMetadata(dir)
	if err != nil || !ok || !reflect.DeepEqual(loaded.Capabilities.ModelProviders, []string{providerName}) {
		t.Fatalf("unexpected reloaded ModelProviders: ok=%v err=%v got=%+v", ok, err, loaded)
	}

	bridge := &Bridge{baseURL: srv.URL, token: token, httpClient: srv.Client(), streamClient: srv.Client()}
	fallback := &stubFallbackLLM{}
	opts := goruntime.BuildOptions{LLMClient: fallback}
	bridge.populateBuildOptions(&agentir.Document{}, loaded.Capabilities, &opts)

	verifyModelProviderStream(t, opts.LLMClient, fallback, providerName, &seenProvider)
	verifyRegisteredProviderFactory(t, providerName, &seenProvider)
}

// newModelProviderTestServer serves NDJSON responses on POST /model/stream while enforcing Bearer token auth.
func newModelProviderTestServer(t *testing.T, token string, seenProvider *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.URL.Path != "/model/stream" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var body struct {
			Model struct {
				Provider string `json:"provider"`
			} `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		*seenProvider = body.Model.Provider
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintln(w, `{"type":"text.delta","text":"hi "}`)
		_, _ = fmt.Fprintln(w, `{"type":"done","result":{"text":"hi from bridge"}}`)
	}))
}

// verifyModelProviderStream checks opts.LLMClient routes matching provider/package calls to the bridge and unrelated ones to fallback.
func verifyModelProviderStream(t *testing.T, client llm.Client, fallback *stubFallbackLLM, providerName string, seenProvider *string) {
	t.Helper()
	assertDirectProviderStream(t, client, providerName, seenProvider)
	assertProviderPackageAndFallback(t, client, fallback, providerName, seenProvider)
}

// assertDirectProviderStream verifies matching ModelConfig.Provider emits deltas and hits POST /model/stream.
func assertDirectProviderStream(t *testing.T, client llm.Client, providerName string, seenProvider *string) {
	t.Helper()
	var deltas []string
	emit := func(ev contract.StreamEvent) {
		if ev.Type == "text.delta" {
			deltas = append(deltas, fmt.Sprint(ev.Data["text"]))
		}
	}
	res, err := client.Stream(context.Background(), llm.StreamRequest{
		Model: llm.ModelConfig{Provider: providerName, Model: "acme-1"},
	}, emit)
	if err != nil || res.Text != "hi from bridge" || *seenProvider != providerName || len(deltas) != 1 {
		t.Fatalf("unexpected provider stream: res=%+v err=%v seen=%q deltas=%+v", res, err, *seenProvider, deltas)
	}
}

// assertProviderPackageAndFallback checks ProviderPackage forwarding and unrelated provider fallback routing.
func assertProviderPackageAndFallback(t *testing.T, client llm.Client, fallback *stubFallbackLLM, providerName string, seenProvider *string) {
	t.Helper()
	// ProviderPackage-only model config must forward package name as provider to the app bridge.
	*seenProvider = ""
	resPkg, err := client.Stream(context.Background(), llm.StreamRequest{
		Model: llm.ModelConfig{ProviderPackage: providerName, Model: "acme-2"},
	}, nil)
	if err != nil || resPkg.Text != "hi from bridge" || *seenProvider != providerName {
		t.Fatalf("unexpected providerPackage stream: res=%+v err=%v seen=%q", resPkg, err, *seenProvider)
	}
	// Unrelated provider must fall through to fallback client.
	fbRes, err := client.Stream(context.Background(), llm.StreamRequest{
		Model: llm.ModelConfig{Provider: "openai", Model: "gpt-4o"},
	}, nil)
	if err != nil || fbRes.Text != "fallback-ok" || !fallback.called {
		t.Fatalf("expected fallback invocation, got res=%+v err=%v called=%v", fbRes, err, fallback.called)
	}
}

// verifyRegisteredProviderFactory checks llm.ResolveModelProvider returns a working bridge-backed ProviderFactory.
func verifyRegisteredProviderFactory(t *testing.T, providerName string, seenProvider *string) {
	t.Helper()
	factory, ok := llm.ResolveModelProvider(providerName)
	if !ok || factory == nil {
		t.Fatalf("expected llm.ResolveModelProvider(%q) to succeed", providerName)
	}
	cfg := llm.ModelConfig{Provider: providerName, Model: "acme-factory"}
	client, err := factory(cfg, nil)
	if err != nil {
		t.Fatalf("provider factory returned error: %v", err)
	}
	*seenProvider = ""
	res, err := client.Stream(context.Background(), llm.StreamRequest{Model: cfg}, nil)
	if err != nil || res.Text != "hi from bridge" || *seenProvider != providerName {
		t.Fatalf("unexpected factory client stream: res=%+v err=%v seen=%q", res, err, *seenProvider)
	}
}
