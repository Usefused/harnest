// Verifies private service references and transport-independent descriptor lowering.
package agentir

import (
	"strings"
	"testing"
)

// TestSDKParityInvalidBindings covers malformed declarations before any provider is used.
func TestSDKParityInvalidBindings(t *testing.T) {
	for _, tc := range []struct{ kind, name, problem string }{
		{"modelProvider", "LOCAL", "more than once"},
		{"sessionStore", "tenant", "requires name default"},
		{"modelLifecycle", "typo", "unknown model"},
		{"tokenCounter", "absent", "unknown agent"},
		{"unknown", "app", "invalid runtime binding"},
		{"resource", " ", "invalid runtime binding"},
	} {
		d := Document{Hooks: map[string]HookUnitSpec{"a": {}, "b": {}}}
		d.Runtime.Bindings = map[string]BindingSpec{"a": {Kind: "modelProvider", Name: "local"}, "b": {Kind: tc.kind, Name: tc.name}}
		// Require an actionable error rather than a silent provider fallback.
		if err := d.validateBindings(); err == nil || !strings.Contains(err.Error(), tc.problem) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

// TestSDKParityDescriptor checks values previously lost during AST or embedded conversion.
func TestSDKParityDescriptor(t *testing.T) {
	d := UnitDescriptor{Name: "review", Options: map[string]any{"max_retries": 0.0, "dynamic": true, "agent_managed": true, "agent_turn": true}}
	spec := d.CronSpec(ToolRuntimeSpec{}, 0)
	// A scheduled prompt cannot silently acquire a worker or a retry policy.
	if spec.Runtime != nil || !spec.Dynamic || !spec.AgentManaged || !spec.AgentTurn || spec.MaxRetries == nil || *spec.MaxRetries != 0 {
		t.Fatalf("cron: %+v", spec)
	}
	d.Options = map[string]any{"private_input": true, "private_input_response": "received", "client_tool": true}
	opts := d.ToolOptions(0)
	// A private client tool needs both the visibility flag and its replacement response.
	if !opts.ClientTool || !opts.PrivateInput || *opts.PrivateInputResponse != "received" {
		t.Fatalf("tool: %+v", opts)
	}
}

// TestSDKParityStrictDecode prevents silent omission of future policy fields.
func TestSDKParityStrictDecode(t *testing.T) {
	for _, payload := range []string{`{"runtime":{"unknownFlag":true}}`, `{"apiVersion":"future"}`, `{} {}`, `{"runtime":{"feedbackConfig":{"mode":"unknown"}}}`} {
		// Compilation and embedding share this exact decoding path.
		if _, err := DecodeApp([]byte(payload), nil); err == nil {
			t.Errorf("accepted %s", payload)
		}
	}
}
