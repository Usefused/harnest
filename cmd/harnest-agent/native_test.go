// Unit tests for harnest-agent native body limits, server config merging, and IR defaults.
package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestWrapNativeHTTPMiddlewareReturns413OnOversizedBody verifies known-length oversized requests return HTTP 413.
func TestWrapNativeHTTPMiddlewareReturns413OnOversizedBody(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	wrapped := wrapNativeHTTPMiddleware(inner, 0, 32)
	body := bytes.NewReader([]byte(strings.Repeat("x", 64)))
	req := httptest.NewRequest(http.MethodPost, "/responses", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	// Require HTTP 413 with a JSON detail message rather than HTTP 400.
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "detail") {
		t.Fatalf("expected 413 JSON detail, got code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestMergeNativeServerConfigAndIRDefaults verifies top-level server settings and IR fields populate launcher flags.
func TestMergeNativeServerConfigAndIRDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yaml")
	content := `server:
  host: 0.0.0.0
  port: 8443
  allowRemote: true
  maxConcurrentRequests: 12
  requestTimeoutSeconds: 9.5
  agentPrincipal: spiffe://fused.dev/agent/demo
  protectedStatePrefixes:
    - auth_
    - tenant_
  limits:
    maxRequestBytes: 4096
  tls:
    certFile: /etc/ssl/cert.pem
    keyFile: /etc/ssl/key.pem
    clientAuth: optional
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write server.yaml: %v", err)
	}
	var cfg nativeServeFlags
	if err := mergeNativeServerConfig(&cfg, path); err != nil {
		t.Fatalf("mergeNativeServerConfig failed: %v", err)
	}
	assertMergedNativeServeConfig(t, cfg)
	irPort := 8090
	doc := &agentir.Document{Runtime: agentir.RuntimeSpec{Server: agentir.ServerRuntimeSpec{Port: &irPort}}}
	prepared, done, err := prepareNativeServeConfig(doc, path, []string{"--host", "127.0.0.1"})
	// Verify --server-config port (8443) overrides packaged IR port (8090) while explicit CLI --host (127.0.0.1) overrides server.yaml.
	if err != nil || done || prepared.port != 8443 || prepared.host != "127.0.0.1" {
		t.Fatalf("prepareNativeServeConfig failed: done=%v port=%d host=%q err=%v", done, prepared.port, prepared.host, err)
	}
	if len(prepared.protectedStatePrefixes) != 2 || len(doc.Runtime.Server.ProtectedStatePrefixes) != 2 {
		t.Fatalf("expected protectedStatePrefixes propagated to IR, got flags=%+v ir=%+v", prepared.protectedStatePrefixes, doc.Runtime.Server.ProtectedStatePrefixes)
	}
	host, port, conc := "127.0.0.1", 9001, 7
	var irCfg nativeServeFlags
	applyIRServerDefaults(&irCfg, agentir.ServerRuntimeSpec{
		Host:                  &host,
		Port:                  &port,
		MaxConcurrentRequests: &conc,
		AllowRemote:           true,
	})
	assertAppliedIRDefaults(t, irCfg, host, port, conc)
}

// assertMergedNativeServeConfig verifies host, port, remote bind, limits, and TLS populated from server.yaml.
func assertMergedNativeServeConfig(t *testing.T, cfg nativeServeFlags) {
	t.Helper()
	if cfg.host != "0.0.0.0" || cfg.port != 8443 || !cfg.allowRemote {
		t.Fatalf("unexpected bind config: %+v", cfg)
	}
	if cfg.maxConcurrency != 12 || cfg.maxRequestBytes != 4096 || cfg.tlsSpec == nil {
		t.Fatalf("unexpected limits/TLS config: %+v", cfg)
	}
	if len(cfg.protectedStatePrefixes) != 2 || cfg.protectedStatePrefixes[0] != "auth_" {
		t.Fatalf("unexpected protectedStatePrefixes: %+v", cfg.protectedStatePrefixes)
	}
}

// assertAppliedIRDefaults verifies IR ServerRuntimeSpec fields filled unset launcher defaults.
func assertAppliedIRDefaults(t *testing.T, cfg nativeServeFlags, host string, port, conc int) {
	t.Helper()
	if cfg.host != host || cfg.port != port || cfg.maxConcurrency != conc || !cfg.allowRemote {
		t.Fatalf("unexpected IR defaults: %+v", cfg)
	}
}
