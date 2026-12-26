// Checks isolation of embedded callbacks when two sessions run the same lifecycle step.
package sidecar

import (
	"harnest.dev/harnest/internal/goruntime/contract"
	"testing"
)

// TestSDKParityCallCorrelation ensures cleanup and identity belong to a single invocation.
func TestSDKParityCallCorrelation(t *testing.T) {
	s := NewServer(Config{})
	one, finish := s.trackToolCall(contract.ToolCallRequest{CallID: "memory_load", Principal: contract.Principal{UserID: "ada"}})
	two, done := s.trackToolCall(contract.ToolCallRequest{CallID: "memory_load", Principal: contract.Principal{UserID: "ben"}})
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
