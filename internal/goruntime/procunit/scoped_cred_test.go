// Unit tests verifying scoped credential forwarding and fallback behavior in procunit.
package procunit

import (
	"context"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// scopedCredCallbacks records both plain and scoped credential resolutions for assertions.
type scopedCredCallbacks struct {
	contract.HarnessCallbacks
	plainName  string
	scopedName string
	scopes     []string
}

// GetCredential records unscoped credential lookups.
func (s *scopedCredCallbacks) GetCredential(_ context.Context, name string, _ contract.Principal) (string, error) {
	s.plainName = name
	return "plain-secret", nil
}

// ResolveCredentialWithScopes records scoped credential lookups and returns a wrapped credential.
func (s *scopedCredCallbacks) ResolveCredentialWithScopes(_ context.Context, name string, scopes []string) (contract.Credential, error) {
	s.scopedName = name
	s.scopes = append([]string(nil), scopes...)
	return contract.NewCredential("scoped-secret"), nil
}

// TestDispatchCredentialGetForwardsScopes verifies scopes route to ScopedCredentialCallbacks while unscoped calls fall back cleanly.
func TestDispatchCredentialGetForwardsScopes(t *testing.T) {
	cb := &scopedCredCallbacks{}
	exec := &Executor{cfg: Config{Callbacks: cb}}
	assertScopedCredLookup(t, exec, cb)
	assertPlainCredLookup(t, exec, cb)
}

// assertScopedCredLookup verifies credential.get with scopes routes through ScopedCredentialCallbacks.
func assertScopedCredLookup(t *testing.T, exec *Executor, cb *scopedCredCallbacks) {
	t.Helper()
	out, kind, msg := exec.dispatchReverseOp(context.Background(), contract.ToolCallRequest{}, "credential.get", map[string]any{
		"name":   "oauth",
		"scopes": []any{"read", "write"},
	})
	if kind != "" || msg != "" {
		t.Fatalf("unexpected error: kind=%s msg=%s", kind, msg)
	}
	reply := out.(map[string]any)
	// Confirm scopes were forwarded verbatim and revealed secret was returned.
	if reply["value"] != "scoped-secret" || cb.scopedName != "oauth" || len(cb.scopes) != 2 {
		t.Fatalf("unexpected scoped lookup: reply=%#v name=%q scopes=%#v", reply, cb.scopedName, cb.scopes)
	}
	if cb.scopes[0] != "read" || cb.scopes[1] != "write" {
		t.Fatalf("unexpected scopes order: %#v", cb.scopes)
	}
}

// assertPlainCredLookup verifies credential.get without scopes preserves legacy GetCredential dispatch.
func assertPlainCredLookup(t *testing.T, exec *Executor, cb *scopedCredCallbacks) {
	t.Helper()
	plainOut, kind, msg := exec.dispatchReverseOp(context.Background(), contract.ToolCallRequest{}, "credential.get", map[string]any{
		"name": "api_key",
	})
	if kind != "" || msg != "" {
		t.Fatalf("unexpected plain error: kind=%s msg=%s", kind, msg)
	}
	if plainOut.(map[string]any)["value"] != "plain-secret" || cb.plainName != "api_key" {
		t.Fatalf("unexpected plain lookup: reply=%#v name=%q", plainOut, cb.plainName)
	}
}
