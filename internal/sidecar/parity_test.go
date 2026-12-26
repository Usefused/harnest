// Checks isolation of embedded callbacks when two sessions run the same lifecycle step.
package sidecar

import (
	"context"
	"testing"

	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestSDKParityCallCorrelation ensures cleanup and identity belong to a single invocation.
func TestSDKParityCallCorrelation(t *testing.T) {
	s := NewServer(Config{})
	one, finish := s.trackToolCall(context.Background(), contract.ToolCallRequest{CallID: "memory_load", Principal: contract.Principal{UserID: "ada"}})
	two, done := s.trackToolCall(context.Background(), contract.ToolCallRequest{CallID: "memory_load", Principal: contract.Principal{UserID: "ben"}})
	defer done()
	a := LoopHostCallRequest{CallID: one["host_call_id"].(string)}
	b := LoopHostCallRequest{CallID: two["host_call_id"].(string)}
	// Both sessions must retain their own identity until their callback ends.
	if s.resolveActiveCall(a).Principal.UserID != "ada" || s.resolveActiveCall(b).Principal.UserID != "ben" {
		t.Fatal("cross-session callback identity")
	}
	finish()
	// Only the completed callback may disappear.
	if s.resolveActiveCall(a).Principal.UserID != "" || s.resolveActiveCall(b).Principal.UserID != "ben" {
		t.Fatal("incorrect callback cleanup")
	}
}

// TestSDKParityRejectsUntrackedCalls denies forged identities even when the underlying runtime exists.
func TestSDKParityRejectsUntrackedCalls(t *testing.T) {
	s := NewServer(Config{})
	s.loopRuntime = &goruntime.WiredRuntime{}
	for _, raw := range []string{`{"op":"session.lease","session_id":"s","principal":{"user_id":"ada"}}`, `{"op":"state.get","call_id":" host_expired"}`} {
		reply, err := s.handleLoopHostCall(t.Context(), []byte(raw))
		// Invalid correlation must fail before access to any runtime service.
		if err != nil || reply.ErrorKind != "invalid_call" {
			t.Fatalf("unexpected reply: %+v %v", reply, err)
		}
	}
}
