// Tests that hooks in one phase build on earlier rewrites and that the latest rewrite wins.
package contract

import (
	"reflect"
	"testing"
)

// TestThreadHookRewritesPerPhase covers each rewritable phase and the values the loop would ignore.
func TestThreadHookRewritesPerPhase(t *testing.T) {
	short := "short"
	args := map[string]any{"id": 2}
	for _, tc := range []struct {
		name, phase string
		resp        HookResponse
		want        map[string]any
	}{
		{"answer text", PhaseAfterInvoke, HookResponse{RewrittenOutput: "new"}, map[string]any{"text": "new"}},
		{"structured answer", PhaseAfterInvoke, HookResponse{FinishResult: map[string]any{"ok": true}}, map[string]any{"text": `{"ok":true}`}},
		{"model text", PhaseAfterModel, HookResponse{ShortCircuitText: &short}, map[string]any{"text": "short"}},
		{"tool output", PhaseAfterTool, HookResponse{Payload: map[string]any{"rewritten_result": 7}}, map[string]any{"output": 7, "result": 7}},
		{"user input", PhaseBeforeInvoke, HookResponse{RewrittenInput: "asked"}, map[string]any{"input": "asked"}},
		{"tool arguments", PhaseBeforeTool, HookResponse{RewrittenInput: args}, map[string]any{"input": args, "args": args}},
		{"ignored tool input", PhaseBeforeTool, HookResponse{RewrittenInput: "text"}, map[string]any{}},
		{"observer", PhaseAfterInvoke, HookResponse{StateDelta: map[string]any{"a": 1}}, map[string]any{}},
		{"other phase", PhaseBeforeModel, HookResponse{RewrittenOutput: "x"}, map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := map[string]any{"kept": true}
			got := ThreadHookRewrites(tc.phase, original, tc.resp)
			tc.want["kept"] = true
			if !reflect.DeepEqual(got, tc.want) || len(original) != 1 {
				t.Fatalf("got %v, want %v (original now %v)", got, tc.want, original)
			}
		})
	}
}

// TestSupersedeHookRewritesLetsLatestWin checks a later hook replaces any earlier field, and observers replace nothing.
func TestSupersedeHookRewritesLetsLatestWin(t *testing.T) {
	dst := HookResponse{FinishResult: "first", Payload: map[string]any{"keep": 1}}
	SupersedeHookRewrites(PhaseAfterInvoke, &dst, HookResponse{})
	if dst.FinishResult != "first" {
		t.Fatal("an observer removed an earlier rewrite")
	}
	SupersedeHookRewrites(PhaseAfterInvoke, &dst, HookResponse{RewrittenOutput: "second"})
	if dst.FinishResult != nil || dst.Payload["keep"] != 1 {
		t.Fatalf("earlier FinishResult would still win: %+v", dst)
	}
	tool := HookResponse{Payload: map[string]any{"modified_args": map[string]any{"a": 1}, "on_deny": "end_run"}}
	SupersedeHookRewrites(PhaseBeforeTool, &tool, HookResponse{RewrittenInput: map[string]any{"a": 2}})
	if _, stale := tool.Payload["modified_args"]; stale || tool.Payload["on_deny"] != "end_run" {
		t.Fatalf("unexpected payload: %v", tool.Payload)
	}
}
