// Package store tests atomic session commits, including conflicts across independent SQLite handles.
package store

import (
	"context"
	"path/filepath"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

type revisionStore interface {
	contract.SessionStore
	contract.ConditionalSessionStore
}

// TestSessionRevisionConflicts exercises both the in-memory mutex and durable SQLite revisions.
func TestSessionRevisionConflicts(t *testing.T) {
	mem := NewMemoryStore()
	assertSessionRevisions(t, mem, mem)
	path := filepath.Join(t.TempDir(), "sessions.db")
	a, err := NewSQLiteStore(path)
	// The writers need independent connections to exercise database-side checks.
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := NewSQLiteStore(path)
	// Both handles must refer to the same durable database.
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	assertSessionRevisions(t, a, b)
	testSessionMergeRetry(t, a, b)
}

// assertSessionRevisions rejects duplicate creations, obsolete updates and recreation after deletion.
func assertSessionRevisions(t *testing.T, a, b revisionStore) {
	t.Helper()
	ctx := context.Background()
	row := &contract.SessionRecord{ID: "revision-test", UserID: "owner"}
	assertSessionSwap(t, a, nil, row, true)
	assertSessionSwap(t, b, nil, row, false)
	before, err := a.GetSession(ctx, row.ID)
	// Ensure the snapshot predates the second writer's commit.
	if err != nil || before == nil {
		t.Fatalf("missing initial revision: %v", err)
	}
	next := *before
	next.State = map[string]any{"updated": true}
	assertSessionSwap(t, b, before, &next, true)
	assertSessionSwap(t, a, before, before, false)
	current, err := a.GetSession(ctx, row.ID)
	// A rejected stale write cannot clear the concurrent update.
	if err != nil || current == nil || current.State["updated"] != true {
		t.Fatalf("lost a concurrent update: %v", err)
	}
	// Delete only the synthetic session created above.
	if err := b.DeleteSession(ctx, row.ID); err != nil {
		t.Fatal(err)
	}
	assertSessionSwap(t, a, current, current, false)
}

// assertSessionSwap checks that revision conflicts are distinct from storage failures.
func assertSessionSwap(t *testing.T, store revisionStore, before, next *contract.SessionRecord, want bool) {
	t.Helper()
	got, err := store.CompareAndSwapSession(context.Background(), before, next)
	// A conflict returns false and no error, allowing the caller to merge again.
	if err != nil || got != want {
		t.Fatalf("%T conditional write=%t want=%t err=%v", store, got, want, err)
	}
}

// testSessionMergeRetry simulates an external writer between snapshot and commit.
func testSessionMergeRetry(t *testing.T, a, b revisionStore) {
	t.Helper()
	ctx := context.Background()
	initial := &contract.SessionRecord{ID: "retry", UserID: "owner", State: map[string]any{}}
	assertSessionSwap(t, a, nil, initial, true)
	attempts := 0
	// Only this record transformation may run again after a conflict.
	err := contract.UpdateSession(ctx, a, initial.ID, func(rec *contract.SessionRecord) (*contract.SessionRecord, error) {
		attempts++
		// Commit a disjoint change through the second connection on the first attempt.
		if attempts == 1 {
			other := *rec
			other.State = map[string]any{"other": true}
			assertSessionSwap(t, b, rec, &other, true)
		}
		rec.State["mine"] = true
		return rec, nil
	})
	// Verify that exactly one retry was necessary.
	if err != nil || attempts != 2 {
		t.Fatalf("merge attempts=%d err=%v", attempts, err)
	}
	final, err := b.GetSession(ctx, initial.ID)
	// Both changes must be readable through the other connection.
	if err != nil || final == nil || final.State["mine"] != true || final.State["other"] != true {
		t.Fatalf("lost state during retry: %+v %v", final, err)
	}
}
