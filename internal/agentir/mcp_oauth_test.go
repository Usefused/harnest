// Package agentir tests declarative MCP OAuth 2.1 YAML/JSON decoding and validation invariants.
package agentir

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMCPOAuthYAMLAndValidation verifies declarative mcp/*.yaml OAuth decoding, defaults, and secret/URL/transport checks.
func TestMCPOAuthYAMLAndValidation(t *testing.T) {
	assertMCPOAuthDiscoveryForms(t)
	assertMCPOAuthRejectsInlineSecret(t)
	assertMCPOAuthValidationErrors(t)
}

// assertMCPOAuthDiscoveryForms confirms oauth: {}, enabled: false, and full OAuth YAML blocks decode and validate cleanly.
func assertMCPOAuthDiscoveryForms(t *testing.T) {
	t.Helper()
	dir := writeTestBundleWithMCP(t, map[string]string{
		"implicit.yaml": "transport: streamable_http\nurl: https://mcp.example.com/mcp\noauth: {}\n",
		"disabled.yaml": "transport: sse\nurl: https://sse.example.com/sse\noauth:\n  enabled: false\n",
		"full.yaml": strings.Join([]string{
			"transport: streamable_http",
			"url: https://api.example.com/mcp",
			"oauth:",
			"  scopes: [\"read\", \"write\"]",
			"  clientId: my-client",
			"  clientSecretEnv: MCP_CLIENT_SECRET",
			"  authorizationUrl: https://auth.example.com/authorize",
			"  tokenUrl: https://auth.example.com/token",
			"  registrationUrl: https://auth.example.com/register",
			"  redirectUrl: https://app.example.com/mcp/full/oauth/callback",
			"  resource: https://api.example.com/mcp",
		}, "\n") + "\n",
	})
	doc, err := LoadDeclarativeBundle(dir, "")
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	if err := doc.ValidateDeep(); err != nil {
		t.Fatalf("ValidateDeep failed: %v", err)
	}
	// Verify implicit oauth: {} defaults to enabled while explicit enabled: false disables it.
	if !doc.MCPServers["implicit"].OAuth.IsEnabled() {
		t.Fatalf("expected implicit oauth: {} to report IsEnabled()=true")
	}
	if doc.MCPServers["disabled"].OAuth.IsEnabled() {
		t.Fatalf("expected oauth.enabled=false to report IsEnabled()=false")
	}
	full := doc.MCPServers["full"].OAuth
	if full == nil || !full.IsEnabled() || derefString(full.ClientSecretEnv) != "MCP_CLIENT_SECRET" || len(full.Scopes) != 2 {
		t.Fatalf("unexpected decoded full MCPOAuthSpec: %+v", full)
	}
}

// assertMCPOAuthRejectsInlineSecret confirms strict YAML decoding rejects inline clientSecret keys.
func assertMCPOAuthRejectsInlineSecret(t *testing.T) {
	t.Helper()
	dir := writeTestBundleWithMCP(t, map[string]string{
		"leaked.yaml": "transport: streamable_http\nurl: https://mcp.example.com/mcp\noauth:\n  clientId: cid\n  clientSecret: raw-secret-value\n",
	})
	_, err := LoadDeclarativeBundle(dir, "")
	// Strict YAML decoding must reject inline secret fields that bypass env var indirection.
	if err == nil || !strings.Contains(err.Error(), "clientSecret") {
		t.Fatalf("expected strict YAML decode error for inline clientSecret, got %v", err)
	}
}

// assertMCPOAuthValidationErrors exercises every invalid transport, secret env, scope, and URL combination.
func assertMCPOAuthValidationErrors(t *testing.T) {
	t.Helper()
	cases := []struct {
		name    string
		spec    MCPServerSpec
		wantSub string
	}{
		{
			name:    "stdio_disallowed",
			spec:    MCPServerSpec{Transport: "stdio", Command: []string{"echo"}, OAuth: &MCPOAuthSpec{}},
			wantSub: "only supported on streamable_http and sse",
		},
		{
			name:    "openapi_disallowed",
			spec:    MCPServerSpec{Transport: "openapi", OpenAPISpec: ptrStr("spec.json"), OAuth: &MCPOAuthSpec{}},
			wantSub: "only supported on streamable_http and sse",
		},
		{
			name: "inline_secret_in_env_field",
			spec: MCPServerSpec{
				Transport: "streamable_http",
				URL:       ptrStr("https://mcp.example.com/mcp"),
				OAuth:     &MCPOAuthSpec{ClientSecretEnv: ptrStr("sk-live-not-an-env-var")},
			},
			wantSub: "uppercase environment variable",
		},
		{
			name: "client_secret_env_without_client_id",
			spec: MCPServerSpec{
				Transport: "streamable_http",
				URL:       ptrStr("https://mcp.example.com/mcp"),
				OAuth:     &MCPOAuthSpec{ClientSecretEnv: ptrStr("GITHUB_OAUTH_SECRET")},
			},
			wantSub: "oauth.clientSecretEnv requires oauth.clientId",
		},
		{
			name: "blank_client_id",
			spec: MCPServerSpec{
				Transport: "streamable_http",
				URL:       ptrStr("https://mcp.example.com/mcp"),
				OAuth:     &MCPOAuthSpec{ClientID: ptrStr("   ")},
			},
			wantSub: "oauth.clientId must be non-empty",
		},
		{
			name: "blank_scope",
			spec: MCPServerSpec{
				Transport: "streamable_http",
				URL:       ptrStr("https://mcp.example.com/mcp"),
				OAuth:     &MCPOAuthSpec{Scopes: []string{"read", " "}},
			},
			wantSub: "cannot contain empty entries",
		},
		{
			name: "invalid_scheme",
			spec: MCPServerSpec{
				Transport: "streamable_http",
				URL:       ptrStr("https://mcp.example.com/mcp"),
				OAuth:     &MCPOAuthSpec{TokenURL: ptrStr("javascript:alert(1)")},
			},
			wantSub: "oauth.tokenUrl must be a valid http:// or https:// URL",
		},
		{
			name: "embedded_userinfo",
			spec: MCPServerSpec{
				Transport: "streamable_http",
				URL:       ptrStr("https://mcp.example.com/mcp"),
				OAuth:     &MCPOAuthSpec{AuthorizationURL: ptrStr("https://user:pass@auth.example.com/authorize")},
			},
			wantSub: "must not contain embedded credentials",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMCPServer(tc.name, tc.spec)
			// Expect each invalid spec to fail validation with a targeted diagnostic.
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got %v", tc.wantSub, err)
			}
		})
	}
}

// writeTestBundleWithMCP creates a minimal valid native bundle directory with the supplied mcp/*.yaml files.
func writeTestBundleWithMCP(t *testing.T, mcpFiles map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	cfg := "apiVersion: harnest.dev/v1\nkind: Agent\nmetadata:\n  name: oauth-agent\nspec:\n  model:\n    provider: openai_compatible\n    model: gpt-4o\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "instructions.md"), []byte("Be helpful.\n"), 0o644); err != nil {
		t.Fatalf("write instructions.md: %v", err)
	}
	mcpDir := filepath.Join(dir, "mcp")
	if err := os.MkdirAll(mcpDir, 0o755); err != nil {
		t.Fatalf("mkdir mcp: %v", err)
	}
	for name, body := range mcpFiles {
		if err := os.WriteFile(filepath.Join(mcpDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

// ptrStr allocates a string pointer for concise test literal construction.
func ptrStr(v string) *string {
	return &v
}
