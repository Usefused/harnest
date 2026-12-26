// Exercises the portable deferred scorer, lease retry and capture export contract.
package evals

import (
	"context"
	"errors"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

type paritySink struct{ events []ExportEvent }

// Export records committed deliveries in order without external requests.
func (s *paritySink) Export(_ context.Context, ev ExportEvent) error {
	s.events = append(s.events, ev)
	return nil
}

// TestSDKParityEvaluationWorker requires transient retry, one durable result and drained export.
func TestSDKParityEvaluationWorker(t *testing.T) {
	store := NewMemoryStore()
	sink := &paritySink{}
	var audits []contract.AuditEvent
	attempts := 0
	worker := NewEvaluationWorker(func(_ context.Context, lease EvaluationLease) (map[string]any, error) {
		attempts++
		// Neither metadata path may send API keys to the scoring callback.
		if lease.Assignment.Event.Observations[0].Metadata["token"] == "secret" {
			t.Error("unredacted metadata")
		}
		// Retry exactly once before returning the score.
		if lease.Assignment.Attempts == 1 {
			return nil, errors.New("unavailable")
		}
		return map[string]any{"good": true}, nil
	}, store, sink, func(event contract.AuditEvent) { audits = append(audits, event) })
	obs := []ToolObservation{{Metadata: map[string]any{"token": "secret"}}}
	worker.Submit(OnlineEvent{EventID: "event", ResponseID: "r", Outcome: "completed", Observations: obs})
	worker.Close()
	worker.Close()
	// Retried scoring must commit exactly one audit and preserve caller-owned metadata.
	if len(audits) != 1 || audits[0].RunID != "r" || obs[0].Metadata["token"] != "secret" {
		t.Fatalf("audit count %d or metadata changed", len(audits))
	}
	assertCommittedEvaluation(t, store, sink, attempts)
}

// assertCommittedEvaluation verifies the retried score is durable and exported once.
func assertCommittedEvaluation(t *testing.T, store contract.EvalCaptureStore, sink *paritySink, attempts int) {
	t.Helper()
	record, err := store.Get(t.Context(), "event")
	// Both shutdown and export must observe the final committed result exactly once.
	if err != nil || record == nil || record.Scores["good"] != true || len(sink.events) != 1 || attempts != 2 {
		t.Fatalf("attempts %d record %+v err %v exports %v", attempts, record, err, sink.events)
	}
}
