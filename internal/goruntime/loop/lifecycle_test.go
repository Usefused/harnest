// Checks that slow or broken lifecycle steps cannot hold up an answer beyond their time limit.
package loop

import (
	"context"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/lifecycle"
)

// hangingSummarizer blocks in the chosen step until its time limit ends.
type hangingSummarizer struct {
	hangDue bool
	calls   int
}

// KeepMessages keeps the last message only.
func (h *hangingSummarizer) KeepMessages() int { return 1 }

// Due reports a full context, or hangs.
func (h *hangingSummarizer) Due(ctx context.Context, _ lifecycle.Call, _, characters, limit int) (bool, error) {
	if h.hangDue {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return characters > limit, nil
}

// Saved has no earlier summary.
func (h *hangingSummarizer) Saved(context.Context, string) (lifecycle.SavedSummary, error) {
	return lifecycle.SavedSummary{}, nil
}

// Extend hangs like a model that never answers.
func (h *hangingSummarizer) Extend(ctx context.Context, _ lifecycle.Call, previous lifecycle.SavedSummary, _ []contract.Message, _ int) (lifecycle.SavedSummary, error) {
	h.calls++
	<-ctx.Done()
	return previous, ctx.Err()
}

// Keep is never reached.
func (h *hangingSummarizer) Keep(context.Context, string, lifecycle.SavedSummary) error { return nil }

// TestHangingSummaryHasATimeLimit covers a full context with a hanging model and with a hanging trigger.
func TestHangingSummaryHasATimeLimit(t *testing.T) {
	oldSummary, oldTrigger := summaryWait, triggerWait
	summaryWait, triggerWait = 50*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { summaryWait, triggerWait = oldSummary, oldTrigger })
	var msgs []contract.Message
	for range 6 {
		msgs = append(msgs, contract.Message{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: strings.Repeat("word ", 100)}}})
	}
	for _, hangDue := range []bool{false, true} {
		summarizer := &hangingSummarizer{hangDue: hangDue}
		agent := &Agent{cfg: Config{Agent: agentir.AgentSpec{Name: "demo"}, CompactionChars: 500, Lifecycle: Lifecycle{Summary: summarizer}}}
		st := &turnState{sessionID: "s1"}
		started := time.Now()
		first := agent.compactHistory(context.Background(), st, msgs)
		second := agent.compactHistory(context.Background(), st, msgs)
		if took := time.Since(started); took > time.Second {
			t.Fatalf("waited %s", took)
		}
		// The answer waits once per run, not once per model step.
		if summarizer.calls != 1 {
			t.Fatalf("hanging trigger %v: %d summary calls", hangDue, summarizer.calls)
		}
		for _, view := range [][]contract.Message{first, second} {
			if len(view) != 2 || !strings.Contains(view[0].Content[0].Text, "[Compacted earlier conversation summary]") {
				t.Fatalf("hanging trigger %v: no fallback in %+v", hangDue, view)
			}
		}
	}
}
