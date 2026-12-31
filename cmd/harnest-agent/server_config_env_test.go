// Regression tests for --server-config YAML environment reference expansion in harnest-agent.
package main

import (
	"testing"
)

// assertExpandedHTTPServerFields checks the HTTP host, port, and allowRemote fields decoded from quoted env refs.
func assertExpandedHTTPServerFields(t *testing.T, httpCfg *nativeHTTPSettings) {
	t.Helper()
	if httpCfg == nil || httpCfg.Host != "127.0.0.1" || httpCfg.Port != 19512 {
		t.Fatalf("unexpected HTTP config: %+v", httpCfg)
	}
	if httpCfg.AllowRemote == nil || !*httpCfg.AllowRemote {
		t.Fatalf("expected AllowRemote=true, got %+v", httpCfg.AllowRemote)
	}
}

// TestParseNativeServerConfigYAMLQuotedEnvRefs verifies quoted and unquoted ${VAR} placeholders decode into typed fields.
func TestParseNativeServerConfigYAMLQuotedEnvRefs(t *testing.T) {
	t.Setenv("TEST_SRV_HOST", "127.0.0.1")
	t.Setenv("TEST_SRV_PORT", "19512")
	t.Setenv("TEST_SRV_REMOTE", "true")
	t.Setenv("TEST_SRV_MAX_REQ", "2097152")
	t.Setenv("TEST_CERT_DIR", "prod")

	raw := []byte(`
http:
  host: "${TEST_SRV_HOST}"
  port: "${TEST_SRV_PORT}"
  allowRemote: "${TEST_SRV_REMOTE}"
  requestTimeoutSeconds: 45
limits:
  maxRequestBytes: "${TEST_SRV_MAX_REQ}"
tls:
  certFile: "/etc/certs/${TEST_CERT_DIR}/tls.crt"
protectedStatePrefixes:
  - "_internal"
`)
	var parsed nativeServerFile
	// Decode must accept quoted "${VAR}" references on int, int64, bool, and string fields alike.
	if err := parseNativeServerConfigYAML(raw, &parsed); err != nil {
		t.Fatalf("parseNativeServerConfigYAML failed: %v", err)
	}
	assertExpandedHTTPServerFields(t, parsed.HTTP)
	if parsed.Limits == nil || parsed.Limits.MaxRequestBytes != 2097152 {
		t.Fatalf("unexpected Limits config: %+v", parsed.Limits)
	}
	if parsed.TLS == nil || parsed.TLS.CertFile != "/etc/certs/prod/tls.crt" {
		t.Fatalf("unexpected TLS config: %+v", parsed.TLS)
	}
	if len(parsed.ProtectedStatePrefixes) != 1 || parsed.ProtectedStatePrefixes[0] != "_internal" {
		t.Fatalf("unexpected ProtectedStatePrefixes: %v", parsed.ProtectedStatePrefixes)
	}
}
