// File evaluation_store_test.go verifies the MemoryEvaluationStore and SQLiteEvaluationStore backends.
package evals

import (
	"context"
	"path/filepath"
	"testing"
)

// evalStoreContract runs the shared EvaluationStore behavior against any implementation.
func evalStoreContract(t *testing.T, store EvaluationStore) {
	t.Helper()
	ctx := context.Background()

	unconfigured := EvaluationResult{Agent: "a1", ResponseID: "r1", Outcome: "done"}
	inserted, err := store.SaveEvaluation(ctx, unconfigured)
	if err != nil || !inserted {
		t.Fatalf("first SaveEvaluation = (%v, %v), want (true, nil)", inserted, err)
	}
	again, err := store.SaveEvaluation(ctx, unconfigured)
	if err != nil || again {
		t.Fatalf("duplicate SaveEvaluation = (%v, %v), want (false, nil)", again, err)
	}
	// A configured policy identity gets its own deterministic record id.
	configured := EvaluationResult{Agent: "a1", ResponseID: "r1", Configuration: "cfg", PolicyVersion: "v1", OccurrenceID: "occ"}
	if id, err := store.SaveEvaluation(ctx, configured); err != nil || !id {
		t.Fatalf("configured SaveEvaluation = (%v, %v), want (true, nil)", id, err)
	}
	// Same response id under another agent is a distinct row.
	if ok, err := store.SaveEvaluation(ctx, EvaluationResult{Agent: "a2", ResponseID: "r1"}); err != nil || !ok {
		t.Fatalf("other-agent SaveEvaluation = (%v, %v), want (true, nil)", ok, err)
	}
	// A result without a response id is rejected.
	if _, err := store.SaveEvaluation(ctx, EvaluationResult{Agent: "a1"}); err == nil {
		t.Fatalf("expected missing response id error")
	}

	day := int64(20000)
	if ok, err := store.ReserveCall(ctx, "a1", day, 2); err != nil || !ok {
		t.Fatalf("ReserveCall 1 = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := store.ReserveCall(ctx, "a1", day, 2); err != nil || !ok {
		t.Fatalf("ReserveCall 2 = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := store.ReserveCall(ctx, "a1", day, 2); err != nil || ok {
		t.Fatalf("ReserveCall over limit = (%v, %v), want (false, nil)", ok, err)
	}
	// Another agent and the next day have independent budgets.
	if ok, err := store.ReserveCall(ctx, "a2", day, 1); err != nil || !ok {
		t.Fatalf("other-agent ReserveCall = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := store.ReserveCall(ctx, "a1", day+1, 1); err != nil || !ok {
		t.Fatalf("next-day ReserveCall = (%v, %v), want (true, nil)", ok, err)
	}
	// Non-positive limits never consume a slot.
	if ok, err := store.ReserveCall(ctx, "a1", day+2, 0); err != nil || ok {
		t.Fatalf("zero-limit ReserveCall = (%v, %v), want (false, nil)", ok, err)
	}
}

// TestMemoryEvaluationStore verifies the in-memory EvaluationStore contract.
func TestMemoryEvaluationStore(t *testing.T) {
	var store EvaluationStore = NewMemoryEvaluationStore()
	evalStoreContract(t, store)
}

// TestSQLiteEvaluationStore verifies the SQLite EvaluationStore contract.
func TestSQLiteEvaluationStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eval-store.db")
	st, err := NewSQLiteEvaluationStore(path)
	if err != nil {
		t.Fatalf("NewSQLiteEvaluationStore: %v", err)
	}
	defer st.Close()
	evalStoreContract(t, st)

	// Reopening the file preserves committed rows and budget usage.
	reopened, err := NewSQLiteEvaluationStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	ctx := context.Background()
	if ok, err := reopened.SaveEvaluation(ctx, EvaluationResult{Agent: "a1", ResponseID: "r1", Outcome: "done"}); err != nil || ok {
		t.Fatalf("reopened duplicate SaveEvaluation = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := reopened.ReserveCall(ctx, "a1", 20000, 2); err != nil || ok {
		t.Fatalf("reopened exhausted ReserveCall = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := NewSQLiteEvaluationStoreWithDB(nil); err == nil {
		t.Fatalf("expected nil db rejection")
	}
}
