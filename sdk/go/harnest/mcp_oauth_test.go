// Package harnest_test verifies Go SDK MCPConfig.OAuth lowering into canonical IR.
package harnest_test

import (
	"encoding/json"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
)

// TestMCPOAuthIRLowering confirms MCPOAuthConfig fields serialize onto IRMCPServerSpec.OAuth with canonical JSON keys.
func TestMCPOAuthIRLowering(t *testing.T) {
	reg := harnest.NewRegistry()
	enabled := true
	srv := harnest.NewMCPServer("github", harnest.MCPConfig{
		URL: "https://api.githubcopilot.com/mcp/",
		OAuth: &harnest.MCPOAuthConfig{
			Enabled:          &enabled,
			Scopes:           []string{"repo", "read:user"},
			ClientID:         "cid-123",
			ClientSecretEnv:  "GITHUB_MCP_CLIENT_SECRET",
			AuthorizationURL: "https://github.com/login/oauth/authorize",
			TokenURL:         "https://github.com/login/oauth/access_token",
			RegistrationURL:  "https://github.com/login/oauth/register",
			RedirectURL:      "https://app.example.com/mcp/github/oauth/callback",
			Resource:         "https://api.githubcopilot.com/mcp/",
		},
	})
	model := harnest.NewModel(harnest.ModelConfig{
		ID:       "default",
		Provider: "openai_compatible",
		Model:    "gpt-4o",
	})
	reg.RegisterModel(model)
	reg.RegisterMCPServer(srv)
	ag := harnest.NewAgent(harnest.AgentConfig{
		Name:  "assistant",
		Model: model,
		MCP:   []*harnest.MCPServer{srv},
	})
	manifest, err := reg.BuildManifest(ag)
	if err != nil {
		t.Fatalf("BuildManifest failed: %v", err)
	}
	raw, err := json.Marshal(manifest.IR.MCPServers["github"])
	if err != nil {
		t.Fatalf("marshal IRMCPServerSpec: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal IRMCPServerSpec: %v", err)
	}
	oauth, ok := decoded["oauth"].(map[string]any)
	// Confirm canonical camelCase OAuth keys survive Go SDK lowering.
	if !ok || oauth["clientId"] != "cid-123" || oauth["clientSecretEnv"] != "GITHUB_MCP_CLIENT_SECRET" {
		t.Fatalf("unexpected lowered oauth IR: %s", string(raw))
	}
}
