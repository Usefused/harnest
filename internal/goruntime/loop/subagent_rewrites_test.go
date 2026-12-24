// Tests that a subagent's own hooks build on what inherited parent hooks rewrote.
package loop

import (
	"context"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestSubagentHooksSeeParentRewrites checks payload edits and the final answer across the parent and child chain.
func TestSubagentHooksSeeParentRewrites(t *testing.T) {
	parent := phaseFuncHook(func(context.Context, contract.HookRequest) (contract.HookResponse, error) {
		return contract.HookResponse{RewrittenOutput: "[card]", Payload: map[string]any{"note": "seen"}}, nil
	})
	child := phaseFuncHook(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
		if req.Payload["note"] != "seen" {
			t.Error("child hook did not receive the parent's payload edit")
		}
		return contract.HookResponse{FinishResult: req.Payload["text"].(string) + "!"}, nil
	})
	resp, err := mergedHookExecutor{parent: parent, child: child}.RunPhase(context.Background(), contract.HookRequest{Phase: contract.PhaseAfterInvoke, Payload: map[string]any{"text": "4111"}})
	if err != nil || resp.FinishResult != "[card]!" || resp.RewrittenOutput != nil {
		t.Fatalf("unexpected merged answer: %+v err=%v", resp, err)
	}
}
