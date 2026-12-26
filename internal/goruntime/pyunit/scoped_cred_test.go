// Unit tests verifying scoped credential forwarding and fallback behavior in pyunit.
package pyunit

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

// TestHandleCredentialGetForwardsScopes verifies scopes route to ScopedCredentialCallbacks while unscoped calls fall back cleanly.
func TestHandleCredentialGetForwardsScopes(t *testing.T) {
	cb := &scopedCredCallbacks{}
	exec := &Executor{cfg: Config{Callbacks: cb}}
	entry := pendingCall{ctx: context.Background()}

	reply := exec.dispatchReverseCall(entry, makeCallFrame(1, "credential.get", map[string]any{
		"name":   "oauth",
		"scopes": []any{"read", "write"},
	}))
	okMap := reply["ok"].(map[string]any)
	// Require scoped credentials to route through ScopedCredentialCallbacks and reveal the secret.
	if okMap["value"] != "scoped-secret" || cb.scopedName != "oauth" || len(cb.scopes) != 2 || cb.scopes[0] != "read" || cb.scopes[1] != "write" {
		t.Fatalf("unexpected scoped lookup: reply=%#v name=%q scopes=%#v", reply, cb.scopedName, cb.scopes)
	}

	// Calls without scopes must keep using GetCredential for backward compatibility.
	plainReply := exec.dispatchReverseCall(entry, makeCallFrame(2, "credential.get", map[string]any{"name": "api_key"}))
	// Require unscoped credential lookups to fall back to GetCredential.
	if plainReply["ok"].(map[string]any)["value"] != "plain-secret" || cb.plainName != "api_key" {
		t.Fatalf("unexpected plain lookup: reply=%#v name=%q", plainReply, cb.plainName)
	}
}
