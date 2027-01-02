// Executes private SDK evaluators with leased jobs, bounded retries and redacted delivery.
package evals

import (
	"context"
	"slices"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// DeferredScorer accepts a lease, including the attempt count and expiration.
type DeferredScorer func(context.Context, EvaluationLease) (map[string]any, error)

// EvaluationWorker owns a bounded queue and drains admitted turns during shutdown.
type EvaluationWorker struct {
	mu       sync.RWMutex
	closed   bool
	events   chan OnlineEvent
	done     chan struct{}
	score    DeferredScorer
	store    contract.EvalCaptureStore
	exporter EvaluationExporter
	audit    func(contract.AuditEvent)
}

// NewEvaluationWorker starts a serial consumer only when an evaluator and storage are enabled.
func NewEvaluationWorker(score DeferredScorer, store contract.EvalCaptureStore, exporter EvaluationExporter, audit func(contract.AuditEvent)) *EvaluationWorker {
	// A disabled store must prevent collection and export.
	if score == nil || store == nil {
		return nil
	}
	worker := &EvaluationWorker{events: make(chan OnlineEvent, 64), done: make(chan struct{}), score: score, store: store, exporter: exporter, audit: audit}
	go worker.run()
	return worker
}

// Submit applies backpressure and sanitizes metadata before handing ownership to the worker.
func (w *EvaluationWorker) Submit(ev OnlineEvent) {
	// No scoring provider means no additional capture.
	if w == nil {
		return
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	// Stop accepting assignments once the runtime begins draining.
	if w.closed {
		return
	}
	ev.Metadata = RedactMap(ev.Metadata)
	// Do not expose or mutate the original tool metadata used by synchronous policies.
	ev.Observations = slices.Clone(ev.Observations)
	for i, obs := range ev.Observations {
		ev.Observations[i].Metadata = RedactMap(obs.Metadata)
		ev.Observations[i].Labels = slices.Clone(obs.Labels)
	}
	w.events <- ev
}

// Close finishes admitted work before the application workers are disconnected.
func (w *EvaluationWorker) Close() {
	// Most applications have no evaluator.
	if w == nil {
		return
	}
	w.mu.Lock()
	// Close at most once even when startup failed after opening the store.
	if !w.closed {
		w.closed = true
		close(w.events)
	}
	w.mu.Unlock()
	<-w.done
}

// run releases each completed assignment instead of retaining historical prompts in memory.
func (w *EvaluationWorker) run() {
	defer close(w.done)
	for ev := range w.events {
		// Scope lease history to this assignment. Durable records belong to the capture store.
		queue := NewDeferredQueue()
		queue.Enqueue("default", "v1", ev)
		for range 3 {
			leases := queue.Claim("app", time.Minute, 1)
			// A committed score must never run the evaluator again.
			if len(leases) == 0 || w.attempt(queue, leases[0]) {
				break
			}
			_ = queue.Retry(leases[0].Assignment.ID, "app", "evaluation failed")
		}
	}
}

// attempt commits scores before export and never retries a successful write on delivery failure.
func (w *EvaluationWorker) attempt(q *DeferredQueue, lease EvaluationLease) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	scores, err := w.score(ctx, lease)
	// No verdict is equivalent to a temporary scoring failure.
	if err != nil || len(scores) == 0 {
		return false
	}
	ev := lease.Assignment.Event
	scores = RedactMap(scores)
	rec := contract.EvalCaptureRecord{ID: lease.Assignment.ID, ResponseID: ev.ResponseID, SessionID: ev.SessionID, UserID: ev.UserID, Outcome: ev.Outcome, Scores: scores, CreatedAt: time.Now().UTC()}
	// Retry failed storage writes under the same idempotent assignment ID.
	if err = w.store.Save(ctx, rec); err != nil {
		return false
	}
	// Report the committed mutation without retaining prompts, credentials or scores in telemetry.
	if w.audit != nil {
		w.audit(contract.AuditEvent{Operation: "eval.capture", Trigger: "agent", Outcome: "committed", Action: "online_evaluation", SessionID: rec.SessionID, RunID: rec.ResponseID})
	}
	_ = q.Complete(rec.ID, lease.WorkerID, scores)
	// Only deliver sanitized, committed results to the registered sink.
	if w.exporter != nil {
		_ = DeliverExport(ctx, w.exporter, ExportEvent{EventID: rec.ID, Kind: "online_eval_capture", Payload: map[string]any{"scores": scores, "response_id": ev.ResponseID, "outcome": ev.Outcome}, OccurredAt: ev.OccurredAt}, 2, 10*time.Millisecond)
	}
	return true
}
