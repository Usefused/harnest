// File checkpoint_test.go verifies the CheckpointStore protocol over the tiered
// durability record store: begin/get/transition, checkpoints, writes, deletion,
// archiving, and durable run results.
package durability

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// ckptScope builds a complete ownership scope for checkpoint protocol tests.
func ckptScope(runID string) RunScope {
	return RunScope{ApplicationID: "app", UserID: "user", SessionID: "sess", RunID: runID}
}

// TestCheckpointStoreLifecycle verifies begin/get, checkpoint puts, listing, and CAS conflicts.
func TestCheckpointStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	store := NewRecordCheckpoints(NewMemoryDurabilityStore(nil))
	scope := ckptScope("run-1")

	checkRunIdentity(t, ctx, store, scope)

	putTwoCheckpoints(t, ctx, store, scope)

	checkCheckpointReads(t, ctx, store, scope)
}

// checkCheckpointReads reads checkpoints by ID, the newest one and the history.
func checkCheckpointReads(t *testing.T, ctx context.Context, store *RecordCheckpoints, scope RunScope) {
	t.Helper()
	id := "c1"
	byID, err := store.GetCheckpoint(ctx, scope, &id, "steps")
	if err != nil || byID == nil || string(byID.Payload) != `{"n":2}` {
		t.Fatalf("GetCheckpoint by id = (%+v, %v)", byID, err)
	}
	latest, err := store.GetCheckpoint(ctx, scope, nil, "steps")
	if err != nil || latest == nil || latest.Revision < byID.Revision {
		t.Fatalf("GetCheckpoint latest = (%+v, %v)", latest, err)
	}
	checkHistory(t, ctx, store, scope)
}

// checkHistory lists the checkpoints, newest first.
func checkHistory(t *testing.T, ctx context.Context, store *RecordCheckpoints, scope RunScope) {
	t.Helper()
	history, err := store.ListCheckpoints(ctx, scope, nil, "", 10)
	if err != nil || len(history) != 2 || history[0].Revision < history[1].Revision {
		t.Fatalf("ListCheckpoints = (%+v, %v)", history, err)
	}
	if _, err := store.ListCheckpoints(ctx, scope, nil, "", 0); err == nil {
		t.Fatalf("expected non-positive limit rejection")
	}
}

// putTwoCheckpoints saves and replaces c1 and adds c2.
func putTwoCheckpoints(t *testing.T, ctx context.Context, store *RecordCheckpoints, scope RunScope) {
	t.Helper()
	ckpt := CheckpointRecord{RunID: "run-1", CheckpointID: "c1", Namespace: "steps", TypeName: "json", Payload: []byte(`{"n":1}`)}
	first, err := store.Put(ctx, ckpt, scope, nil)
	if err != nil || first.Revision != 0 {
		t.Fatalf("Put c1 = (%+v, %v)", first, err)
	}
	// Replacing an existing checkpoint requires its current revision.
	if _, err := store.Put(ctx, ckpt, scope, nil); !errors.Is(err, ErrCheckpointConflict) {
		t.Fatalf("expected conflict when replacing at nil revision, got %v", err)
	}
	rev := first.Revision
	ckpt.Payload = []byte(`{"n":2}`)
	if replaced, err := store.Put(ctx, ckpt, scope, &rev); err != nil || replaced.Revision <= rev {
		t.Fatalf("Put replacement = (%+v, %v)", replaced, err)
	}
	// A second checkpoint id in the same namespace is visible in history.
	if _, err := store.Put(ctx, CheckpointRecord{RunID: "run-1", CheckpointID: "c2", Namespace: "steps", TypeName: "json", Payload: []byte(`{}`)}, scope, nil); err != nil {
		t.Fatalf("Put c2: %v", err)
	}
}

// checkRunIdentity begins a run twice and looks for a foreign one.
func checkRunIdentity(t *testing.T, ctx context.Context, store *RecordCheckpoints, scope RunScope) {
	t.Helper()
	run, err := store.BeginRun(ctx, "app", "user", "sess", "run-1", "native")
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if run.Status != RunStatusRunning || run.Revision != 0 || run.Framework != "native" {
		t.Fatalf("unexpected run: %+v", run)
	}
	// Idempotent BeginRun returns the existing execution.
	if again, err := store.BeginRun(ctx, "app", "user", "sess", "run-1", "native"); err != nil || again.Status != RunStatusRunning {
		t.Fatalf("idempotent BeginRun = (%+v, %v)", again, err)
	}
	checkRunLookup(t, ctx, store, scope)
}

// checkRunLookup finds the run, but not one of another ID.
func checkRunLookup(t *testing.T, ctx context.Context, store *RecordCheckpoints, scope RunScope) {
	t.Helper()
	got, err := store.GetRun(ctx, scope)
	if err != nil || got == nil || got.RunID != "run-1" {
		t.Fatalf("GetRun = (%+v, %v)", got, err)
	}
	// A foreign run id is invisible.
	if foreign, err := store.GetRun(ctx, ckptScope("run-x")); err != nil || foreign != nil {
		t.Fatalf("foreign GetRun = (%+v, %v), want nil", foreign, err)
	}
}

// TestCheckpointStoreWritesAndTransitions verifies write deduplication and the run state machine.
func TestCheckpointStoreWritesAndTransitions(t *testing.T) {
	ctx := context.Background()
	store := NewRecordCheckpoints(NewMemoryDurabilityStore(nil))
	scope := ckptScope("run-2")
	if _, err := store.BeginRun(ctx, "app", "user", "sess", "run-2", "native"); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	_, _ = store.Put(ctx, CheckpointRecord{RunID: "run-2", CheckpointID: "c1", Namespace: "steps", TypeName: "json"}, scope, nil)

	writes := []CheckpointWrite{
		{TaskID: "t1", Channel: "a", TypeName: "json", Payload: []byte("one")},
		{TaskID: "t2", Channel: "a", TypeName: "json", Payload: []byte("two")},
	}
	checkDuplicateWrites(t, ctx, store, scope, writes)

	checkTransitions(t, ctx, store, scope)
	checkEndedRun(t, ctx, store, scope, writes)
}

// checkEndedRun checks that a finished run refuses changes.
func checkEndedRun(t *testing.T, ctx context.Context, store *RecordCheckpoints, scope RunScope, writes []CheckpointWrite) {
	t.Helper()
	// Terminal runs reject further checkpoints and writes.
	if _, err := store.Put(ctx, CheckpointRecord{RunID: "run-2", CheckpointID: "late", Namespace: "steps", TypeName: "json"}, scope, nil); !errors.Is(err, ErrCheckpointConflict) {
		t.Fatalf("expected terminal put conflict, got %v", err)
	}
	if err := store.PutWrites(ctx, scope, "c1", writes); !errors.Is(err, ErrCheckpointConflict) {
		t.Fatalf("expected terminal writes conflict, got %v", err)
	}
	// Invalid transitions are rejected before mutation.
	if _, err := store.Transition(ctx, scope, RunStatusCompleted, RunStatusRunning, nil); err == nil {
		t.Fatalf("expected invalid transition rejection")
	}
	if _, err := store.Transition(ctx, scope, RunStatusRunning, RunStatusWaiting, nil); err == nil {
		t.Fatalf("expected pending_action requirement error")
	}
}

// checkTransitions walks a run through its states.
func checkTransitions(t *testing.T, ctx context.Context, store *RecordCheckpoints, scope RunScope) {
	t.Helper()
	// Transition requires the exact expected status.
	if _, err := store.Transition(ctx, scope, RunStatusWaiting, RunStatusRunning, nil); !errors.Is(err, ErrCheckpointConflict) {
		t.Fatalf("expected status conflict, got %v", err)
	}
	pending := &PendingAction{Type: "human_approval", ActionID: "a1", Capability: "approve"}
	waited, err := store.Transition(ctx, scope, RunStatusRunning, RunStatusWaiting, pending)
	if err != nil || waited.Status != RunStatusWaiting || waited.PendingAction == nil || waited.Revision != 1 {
		t.Fatalf("Transition to waiting = (%+v, %v)", waited, err)
	}
	if _, err := store.Transition(ctx, scope, RunStatusRunning, RunStatusWaiting, pending); !errors.Is(err, ErrCheckpointConflict) {
		t.Fatalf("expected conflict for stale expected status, got %v", err)
	}
	if _, err := store.Transition(ctx, scope, RunStatusWaiting, RunStatusRunning, nil); err != nil {
		t.Fatalf("Transition back to running: %v", err)
	}
	completed, err := store.Transition(ctx, scope, RunStatusRunning, RunStatusCompleted, nil)
	if err != nil || completed.Status != RunStatusCompleted {
		t.Fatalf("Transition to completed = (%+v, %v)", completed, err)
	}
}

// checkDuplicateWrites saves the same writes twice and reads them once.
func checkDuplicateWrites(t *testing.T, ctx context.Context, store *RecordCheckpoints, scope RunScope, writes []CheckpointWrite) {
	t.Helper()
	if err := store.PutWrites(ctx, scope, "c1", writes); err != nil {
		t.Fatalf("PutWrites: %v", err)
	}
	// Re-publishing an existing task/channel pair is a no-op (no duplicate).
	if err := store.PutWrites(ctx, scope, "c1", writes[:1]); err != nil {
		t.Fatalf("duplicate PutWrites: %v", err)
	}
	gotWrites, err := store.GetWrites(ctx, scope, "c1")
	if err != nil || len(gotWrites) != 2 {
		t.Fatalf("GetWrites = (%+v, %v)", gotWrites, err)
	}
	batch, err := store.GetWritesBatch(ctx, scope, []string{"c1", "missing"})
	if err != nil || len(batch["c1"]) != 2 || len(batch["missing"]) != 0 {
		t.Fatalf("GetWritesBatch = (%+v, %v)", batch, err)
	}
}

// TestCheckpointStoreDurableRunResult verifies the reserved final-result checkpoint round-trip.
func TestCheckpointStoreDurableRunResult(t *testing.T) {
	ctx := context.Background()
	store := NewRecordCheckpoints(NewMemoryDurabilityStore(nil))
	scope := ckptScope("run-3")
	if _, err := store.BeginRun(ctx, "app", "user", "sess", "run-3", "native"); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if missing, err := GetDurableRunResult(ctx, store, scope); err != nil || missing != nil {
		t.Fatalf("GetDurableRunResult before write = (%+v, %v), want nil", missing, err)
	}
	result := DurableRunResult{
		Text:     "final answer",
		Result:   map[string]any{"ok": true},
		Metadata: map[string]any{"k": "v"},
		Usage:    map[string]any{"tokens": 12.0},
	}
	if _, err := PutDurableRunResult(ctx, store, scope, result); err != nil {
		t.Fatalf("PutDurableRunResult: %v", err)
	}
	checkStoredResult(t, ctx, store, scope)
	// Writing to a missing run fails closed.
	if _, err := PutDurableRunResult(ctx, store, ckptScope("missing"), result); err == nil {
		t.Fatalf("expected missing-run error")
	}
	checkResultLimits(t)
}

// checkResultLimits checks that malformed and oversized results are refused.
func checkResultLimits(t *testing.T) {
	t.Helper()
	// Malformed and oversized payloads are rejected.
	if _, err := DecodeDurableRunResult([]byte("not json")); err == nil {
		t.Fatalf("expected invalid JSON rejection")
	}
	if _, err := DecodeDurableRunResult([]byte(`[]`)); err == nil {
		t.Fatalf("expected non-object rejection")
	}
	oversized := []byte(`{"text":"` + strings.Repeat("x", MaxDurableRunResultBytes) + `"}`)
	if _, err := DecodeDurableRunResult(oversized); err == nil {
		t.Fatalf("expected oversized result rejection")
	}
	if _, err := EncodeDurableRunResult(DurableRunResult{Text: strings.Repeat("x", MaxDurableRunResultBytes)}); err == nil {
		t.Fatalf("expected encoded size cap error")
	}
}

// checkStoredResult reads the result through both APIs.
func checkStoredResult(t *testing.T, ctx context.Context, store *RecordCheckpoints, scope RunScope) {
	t.Helper()
	got, err := GetDurableRunResult(ctx, store, scope)
	if err != nil || got == nil || got.Text != "final answer" {
		t.Fatalf("GetDurableRunResult = (%+v, %v)", got, err)
	}
	// The reserved checkpoint is retrievable through the normal checkpoint API too.
	id := DurableRunResultCheckpointID
	ckpt, err := store.GetCheckpoint(ctx, scope, &id, DurableRunResultNamespace)
	if err != nil || ckpt == nil || ckpt.TypeName != "json" {
		t.Fatalf("reserved checkpoint = (%+v, %v)", ckpt, err)
	}
	if !strings.Contains(string(ckpt.Metadata), "harnest.invocation-result/v1") {
		t.Fatalf("expected schema metadata, got %s", ckpt.Metadata)
	}
}

// TestCheckpointStoreDeleteAndArchive verifies DeleteRun cleanup and terminal-run archiving.
func TestCheckpointStoreDeleteAndArchive(t *testing.T) {
	ctx := context.Background()
	store := NewRecordCheckpoints(NewMemoryDurabilityStore(nil))
	scope := ckptScope("run-4")
	if _, err := store.BeginRun(ctx, "app", "user", "sess", "run-4", "native"); err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	_, _ = store.Put(ctx, CheckpointRecord{RunID: "run-4", CheckpointID: "c1", Namespace: "steps", TypeName: "json"}, scope, nil)
	if err := store.DeleteRun(ctx, scope); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if run, err := store.GetRun(ctx, scope); err != nil || run != nil {
		t.Fatalf("GetRun after delete = (%+v, %v), want nil", run, err)
	}
	// A new run can occupy the session after deletion.
	if _, err := store.BeginRun(ctx, "app", "user", "sess", "run-5", "native"); err != nil {
		t.Fatalf("BeginRun after delete: %v", err)
	}
	checkArchivedRun(t, ctx, store)
	if _, err := store.BeginRun(ctx, "app", "user", "sess", "run-7", "native"); !errors.Is(err, ErrCheckpointConflict) {
		t.Fatalf("expected active-run conflict, got %v", err)
	}
	if err := store.DeleteRun(ctx, ckptScope("never-existed")); err != nil {
		t.Fatalf("DeleteRun missing should be nil error, got %v", err)
	}
}

// checkArchivedRun ends run-5 and checks that it stays readable next to run-6.
func checkArchivedRun(t *testing.T, ctx context.Context, store *RecordCheckpoints) {
	t.Helper()
	// Completing run-5 archives it; a new run in the same session replaces the slot.
	scope5 := ckptScope("run-5")
	if _, err := store.Transition(ctx, scope5, RunStatusRunning, RunStatusCompleted, nil); err != nil {
		t.Fatalf("complete run-5: %v", err)
	}
	if _, err := store.BeginRun(ctx, "app", "user", "sess", "run-6", "native"); err != nil {
		t.Fatalf("BeginRun run-6: %v", err)
	}
	if run6, err := store.GetRun(ctx, ckptScope("run-6")); err != nil || run6 == nil || run6.RunID != "run-6" {
		t.Fatalf("GetRun run-6 = (%+v, %v)", run6, err)
	}
	if run5, err := store.GetRun(ctx, scope5); err != nil || run5 == nil || run5.Status != RunStatusCompleted {
		t.Fatalf("archived GetRun run-5 = (%+v, %v)", run5, err)
	}
}
