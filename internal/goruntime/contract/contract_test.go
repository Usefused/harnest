// File contract_test.go verifies shared runtime contract defaults, redaction, principal checks, and validation.
package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// combinedCallbacks embeds both unimplemented helpers to verify ExtendedUnitCallbacks has no ambiguous methods.
type combinedCallbacks struct {
	UnimplementedCallbacks
	UnimplementedExtendedCallbacks
}

var _ ExtendedUnitCallbacks = combinedCallbacks{}

// TestDefaultOutputPolicy verifies the safe default policy hides subagent narration, thinking, and raw agent metadata.
func TestDefaultOutputPolicy(t *testing.T) {
	policy := DefaultOutputPolicy()
	// Confirm reasoning/thinking defaults to false so internal thoughts are never leaked unintentionally.
	if policy.Thinking {
		t.Fatalf("expected Thinking to default to false")
	}
	// Confirm raw metadata persistence and internal diagnostics remain opt-in.
	if policy.DecisionResults || policy.AgentMetadata || policy.PersistRawAgentMetadata {
		t.Fatalf("expected decision/metadata flags to default to false, got %+v", policy)
	}
	// Confirm subagent narration defaults to false to match documented safe defaults.
	if !policy.ToolActivity || policy.SubagentMessages {
		t.Fatalf("expected ToolActivity=true and SubagentMessages=false, got %+v", policy)
	}
	// Confirm effective metadata mode defaults to suppress while leaving AgentMetadataMode unset for bool compatibility.
	if policy.AgentMetadataMode != AgentMetadataModeUnset || policy.EffectiveAgentMetadataMode() != AgentMetadataModeSuppress {
		t.Fatalf("unexpected default AgentMetadataMode: raw=%q eff=%q", policy.AgentMetadataMode, policy.EffectiveAgentMetadataMode())
	}
}

// TestOutputPolicyAgentMetadataMode verifies explicit mode overrides and backward compatibility with AgentMetadata bool.
func TestOutputPolicyAgentMetadataMode(t *testing.T) {
	cases := []struct {
		name   string
		policy OutputPolicy
		want   AgentMetadataMode
	}{
		{"default legacy false", OutputPolicy{}, AgentMetadataModeSuppress},
		{"legacy true", OutputPolicy{AgentMetadata: true}, AgentMetadataModeNormalized},
		{"explicit suppress overrides legacy true", OutputPolicy{AgentMetadata: true, AgentMetadataMode: AgentMetadataModeSuppress}, AgentMetadataModeSuppress},
		{"explicit normalized", OutputPolicy{AgentMetadataMode: AgentMetadataModeNormalized}, AgentMetadataModeNormalized},
		{"explicit raw trimmed case", OutputPolicy{AgentMetadataMode: " RAW "}, AgentMetadataModeRaw},
		{"unknown falls back to legacy bool", OutputPolicy{AgentMetadata: true, AgentMetadataMode: "other"}, AgentMetadataModeNormalized},
	}
	for _, tc := range cases {
		// Check each mode resolution combination against its expected canonical AgentMetadataMode.
		if got := tc.policy.EffectiveAgentMetadataMode(); got != tc.want {
			t.Errorf("%s: EffectiveAgentMetadataMode() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestAgentPrincipalContextHelpers verifies storing, isolating, retrieving, and clearing AgentRuntimePrincipal on context.
func TestAgentPrincipalContextHelpers(t *testing.T) {
	// Missing or nil contexts must report no active principal.
	if got := AgentPrincipalFromContext(context.Background()); got != nil {
		t.Fatalf("expected nil principal on bare context, got %+v", got)
	}
	orig := &AgentRuntimePrincipal{
		Subject:     "agent:alpha",
		Permissions: []string{"tools:read"},
		Scopes:      []string{"s1"},
		Claims:      map[string]any{"tier": "prod"},
	}
	ctx := WithAgentPrincipal(context.Background(), orig)
	// Mutating the caller's original struct must not affect the stored context principal.
	orig.Permissions[0] = "tools:admin"
	orig.Claims["tier"] = "hacked"

	got := AgentPrincipalFromContext(ctx)
	if got == nil || got.Subject != "agent:alpha" || !got.HasPermission("tools:read") || got.HasPermission("tools:admin") || got.Claims["tier"] != "prod" {
		t.Fatalf("unexpected context principal: %+v", got)
	}
	// Passing nil clears an inherited principal on derived contexts.
	cleared := WithAgentPrincipal(ctx, nil)
	if AgentPrincipalFromContext(cleared) != nil {
		t.Fatalf("expected cleared context to return nil principal")
	}
}

// TestCredentialRedaction confirms raw secrets never appear via String, GoString, fmt verbs, or JSON encoding.
func TestCredentialRedaction(t *testing.T) {
	const raw = "sk-super-secret-value-12345"
	cred := NewCredential(raw)

	// Confirm explicit Reveal still returns the original secret for authorized boundaries.
	if got := cred.Reveal(); got != raw {
		t.Fatalf("Reveal() = %q, want %q", got, raw)
	}
	assertCredentialFormatsRedacted(t, cred, raw)
	assertCredentialJSONRedacted(t, cred, raw)
}

// assertCredentialFormatsRedacted checks direct methods and fmt formatting verbs emit "[REDACTED]".
func assertCredentialFormatsRedacted(t *testing.T, cred Credential, raw string) {
	t.Helper()
	cases := []struct {
		name string
		got  string
	}{
		{"String", cred.String()},
		{"GoString", cred.GoString()},
		{"%s", fmt.Sprintf("%s", cred)},
		{"%v", fmt.Sprintf("%v", cred)},
		{"%#v", fmt.Sprintf("%#v", cred)},
		{"pointer %#v", fmt.Sprintf("%#v", &cred)},
	}
	for _, tc := range cases {
		// Reject any output that diverges from "[REDACTED]" or leaks the secret substring.
		if tc.got != RedactedCredentialValue || strings.Contains(tc.got, raw) {
			t.Errorf("%s formatted credential as %q, want %q", tc.name, tc.got, RedactedCredentialValue)
		}
	}
}

// assertCredentialJSONRedacted checks standalone and struct-embedded JSON marshaling omit the raw secret.
func assertCredentialJSONRedacted(t *testing.T, cred Credential, raw string) {
	t.Helper()
	encoded, err := json.Marshal(cred)
	// Fail immediately if custom JSON marshaling unexpectedly errors.
	if err != nil {
		t.Fatalf("json.Marshal(cred) failed: %v", err)
	}
	// Verify JSON encodes the exact redacted literal rather than the secret value.
	if string(encoded) != `"[REDACTED]"` || strings.Contains(string(encoded), raw) {
		t.Fatalf("json.Marshal(cred) = %s, want \"[REDACTED]\"", encoded)
	}
	payload, err := json.Marshal(struct {
		Token Credential `json:"token"`
	}{Token: cred})
	// Fail if marshaling an enclosing struct fails.
	if err != nil {
		t.Fatalf("json.Marshal(struct) failed: %v", err)
	}
	// Confirm the enclosing JSON payload never leaks the secret.
	if strings.Contains(string(payload), raw) || !strings.Contains(string(payload), `"[REDACTED]"`) {
		t.Fatalf("struct JSON = %s, expected redacted token", payload)
	}
}

// TestAgentRuntimePrincipalHasPermission verifies exact trimmed permission matching and blank rejection.
func TestAgentRuntimePrincipalHasPermission(t *testing.T) {
	principal := AgentRuntimePrincipal{
		Subject:     "agent:planner",
		Permissions: []string{"tools:read", " memory:write "},
		Scopes:      []string{"session:local"},
	}
	cases := []struct {
		perm string
		want bool
	}{
		{"tools:read", true},
		{" tools:read ", true},
		{"memory:write", true},
		{"tools:write", false},
		{"*", false},
		{"", false},
		{"   ", false},
	}
	for _, tc := range cases {
		// Compare against the expected exact-match outcome for each permission query.
		if got := principal.HasPermission(tc.perm); got != tc.want {
			t.Errorf("HasPermission(%q) = %v, want %v", tc.perm, got, tc.want)
		}
	}
}

// TestSandboxNetworkPolicyValidate verifies valid policies succeed and misconfigurations are rejected.
func TestSandboxNetworkPolicyValidate(t *testing.T) {
	cases := []struct {
		name    string
		policy  SandboxNetworkPolicy
		wantErr bool
	}{
		{"none valid", SandboxNetworkPolicy{Mode: SandboxNetworkNone}, false},
		{"unrestricted valid", SandboxNetworkPolicy{Mode: SandboxNetworkUnrestricted, BlockPrivateNetworks: true}, false},
		{"allowlist valid", SandboxNetworkPolicy{Mode: SandboxNetworkAllowlist, AllowedHosts: []string{"api.example.com"}, AllowedPorts: []int{443}, BlockPrivateNetworks: true}, false},
		{"empty mode", SandboxNetworkPolicy{}, true},
		{"unknown mode", SandboxNetworkPolicy{Mode: "custom"}, true},
		{"none with hosts", SandboxNetworkPolicy{Mode: SandboxNetworkNone, AllowedHosts: []string{"api.example.com"}}, true},
		{"unrestricted with ports", SandboxNetworkPolicy{Mode: SandboxNetworkUnrestricted, AllowedPorts: []int{443}}, true},
		{"allowlist empty hosts", SandboxNetworkPolicy{Mode: SandboxNetworkAllowlist}, true},
		{"allowlist blank host", SandboxNetworkPolicy{Mode: SandboxNetworkAllowlist, AllowedHosts: []string{"  "}}, true},
		{"allowlist port zero", SandboxNetworkPolicy{Mode: SandboxNetworkAllowlist, AllowedHosts: []string{"api.example.com"}, AllowedPorts: []int{0}}, true},
		{"allowlist port high", SandboxNetworkPolicy{Mode: SandboxNetworkAllowlist, AllowedHosts: []string{"api.example.com"}, AllowedPorts: []int{70000}}, true},
	}
	for _, tc := range cases {
		err := tc.policy.Validate()
		// Report mismatches between expected validation failure and observed result.
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: Validate() err = %v, wantErr = %v", tc.name, err, tc.wantErr)
		}
	}
}

// TestSandboxStatusConstants verifies canonical sandbox terminal status string values.
func TestSandboxStatusConstants(t *testing.T) {
	got := []string{
		SandboxStatusSucceeded,
		SandboxStatusFailed,
		SandboxStatusTimedOut,
		SandboxStatusOutputLimitExceeded,
		SandboxStatusCancelled,
	}
	want := []string{"succeeded", "failed", "timed_out", "output_limit_exceeded", "cancelled"}
	for i := range want {
		// Guard against accidental drift in canonical wire status strings.
		if got[i] != want[i] {
			t.Errorf("status[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestTokenBudgetExceededError verifies nil-safe and descriptive error formatting.
func TestTokenBudgetExceededError(t *testing.T) {
	var nilErr *TokenBudgetExceededError
	// Confirm nil receivers format cleanly without panicking.
	if nilErr.Error() != "token budget exceeded" {
		t.Fatalf("nil error = %q", nilErr.Error())
	}
	withKind := &TokenBudgetExceededError{Kind: "input", Actual: 5000, Limit: 4000}
	// Confirm kind, actual, and limit appear in the rendered error string.
	if msg := withKind.Error(); !strings.Contains(msg, "input") || !strings.Contains(msg, "5000") || !strings.Contains(msg, "4000") {
		t.Fatalf("unexpected error string: %q", msg)
	}
	withoutKind := &TokenBudgetExceededError{Actual: 900, Limit: 500}
	// Confirm omitting kind still produces a readable budget message.
	if msg := withoutKind.Error(); msg != "token budget exceeded: actual=900 limit=500" {
		t.Fatalf("unexpected error string without kind: %q", msg)
	}
}

// TestValidateUIEventSize checks the 64 KiB payload ceiling and unserializable input rejection.
func TestValidateUIEventSize(t *testing.T) {
	// Confirm small well-formed events pass validation.
	if err := ValidateUIEventSize(map[string]any{"type": "progress", "pct": 50}); err != nil {
		t.Fatalf("expected small event to pass, got %v", err)
	}
	oversized := map[string]any{"blob": strings.Repeat("a", MaxUIEventBytes+1)}
	// Confirm events exceeding MaxUIEventBytes are rejected.
	if err := ValidateUIEventSize(oversized); err == nil {
		t.Fatalf("expected oversized event to fail")
	}
	unserializable := map[string]any{"bad": func() {}}
	// Confirm non-JSON-serializable values return an encoding error.
	if err := ValidateUIEventSize(unserializable); err == nil {
		t.Fatalf("expected unserializable event to fail")
	}
}

// TestHookResponseCanonicalFields verifies new HookResponse mutation fields serialize cleanly to JSON.
func TestHookResponseCanonicalFields(t *testing.T) {
	text := "short-circuit"
	resp := HookResponse{
		FinishResult:     map[string]any{"ok": true},
		RewrittenInput:   map[string]any{"prompt": "updated"},
		RewrittenOutput:  "cleaned",
		AgentPrincipal:   &AgentRuntimePrincipal{Subject: "agent:worker", Permissions: []string{"tools:read"}},
		ShortCircuitText: &text,
	}
	data, err := json.Marshal(resp)
	// Fail immediately if the canonical HookResponse fields cannot be JSON-encoded.
	if err != nil {
		t.Fatalf("json.Marshal(HookResponse) failed: %v", err)
	}
	var decoded map[string]any
	// Decode back into a generic map to verify exact JSON key names.
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(HookResponse) failed: %v", err)
	}
	for _, key := range []string{"finish_result", "rewritten_input", "rewritten_output", "agent_principal", "short_circuit_text"} {
		// Ensure each newly added field uses its canonical snake_case wire name.
		if _, ok := decoded[key]; !ok {
			t.Errorf("missing expected JSON key %q in %s", key, data)
		}
	}
}
