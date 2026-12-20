// Package remotea2a tests verify scheme-specific securitySchemes validation (D5-025, D5-027).
package remotea2a

import (
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestSecuritySchemeSpecificValidation verifies bearer and apiKey header schemes reject mismatched headers.
func TestSecuritySchemeSpecificValidation(t *testing.T) {
	t.Setenv("A2A_BAD_HDR", "Basic abc")
	t.Setenv("A2A_GOOD_KEY", "secret-key")
	cardBearer := map[string]any{
		"securitySchemes": map[string]any{"b": map[string]any{"type": "http", "scheme": "bearer"}},
	}
	cBad, _ := NewClientWithOptions(agentir.RemoteAgentSpec{
		Name: "r", URL: "https://remote.example/a2a", HeadersEnv: map[string]string{"Authorization": "A2A_BAD_HDR"},
	}, nil, ClientOptions{})
	if err := cBad.checkCardSecurity(cardBearer); err == nil {
		t.Fatalf("expected Basic header rejected for bearer scheme")
	}

	cardKey := map[string]any{
		"securitySchemes":      map[string]any{"k": map[string]any{"type": "apiKey", "in": "header", "name": "X-Agent-Key"}},
		"securityRequirements": []any{map[string]any{"k": []any{}}},
	}
	cWrongKey, _ := NewClientWithOptions(agentir.RemoteAgentSpec{
		Name: "r", URL: "https://remote.example/a2a", HeadersEnv: map[string]string{"X-Other": "A2A_GOOD_KEY"},
	}, nil, ClientOptions{})
	if err := cWrongKey.checkCardSecurity(cardKey); err == nil {
		t.Fatalf("expected mismatched apiKey header rejected")
	}
	cRightKey, _ := NewClientWithOptions(agentir.RemoteAgentSpec{
		Name: "r", URL: "https://remote.example/a2a", HeadersEnv: map[string]string{"x-agent-key": "A2A_GOOD_KEY"},
	}, nil, ClientOptions{})
	if err := cRightKey.checkCardSecurity(cardKey); err != nil {
		t.Fatalf("expected case-insensitive apiKey header accepted: %v", err)
	}
}
