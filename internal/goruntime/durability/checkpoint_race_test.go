// Checks that writers who work on the same run at the same time never lose each other's changes.
package durability

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

const writers = 16

// forEachRecordStore runs a test on the stores that need no server.
func forEachRecordStore(t *testing.T, run func(t *testing.T, store *RecordCheckpoints)) {
	t.Helper()
	sqlite, err := NewSQLiteDurabilityStore(filepath.Join(t.TempDir(), "runs.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })
	for name, records := range map[string]LeasedDurabilityStore{"memory": NewMemoryDurabilityStore(nil), "sqlite": sqlite} {
		t.Run(name, func(t *testing.T) {
			run(t, newRaceRun(t, records))
		})
	}
}

// newRaceRun starts the run that the writers share.
func newRaceRun(t *testing.T, records LeasedDurabilityStore) *RecordCheckpoints {
	t.Helper()
	store := NewRecordCheckpoints(records)
	if _, err := store.BeginRun(context.Background(), "app", "user", "sess", "run-1", "native"); err != nil {
		t.Fatal(err)
	}
	return store
}

// together starts every writer at once and returns their errors.
func together(work func(writer int) error) []error {
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = work(i) })
	}
	wg.Wait()
	return errs
}

// TestParallelWritesAreAllKept runs checkParallelWrites on every store without a server.
func TestParallelWritesAreAllKept(t *testing.T) {
	forEachRecordStore(t, checkParallelWrites)
}

// checkParallelWrites saves branches of one step at the same time, as parallel tools do.
func checkParallelWrites(t *testing.T, store *RecordCheckpoints) {
	t.Helper()
	ctx, scope := context.Background(), ckptScope("run-1")
	errs := together(func(writer int) error {
		return store.PutWrites(ctx, scope, "c1", []CheckpointWrite{{TaskID: fmt.Sprint(writer), Channel: "out"}})
	})
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	first, err := store.GetWrites(ctx, scope, "c1")
	if err != nil || len(first) != writers {
		t.Fatalf("%d of %d saved writes are left (%v)", len(first), writers, err)
	}
	again, _ := store.GetWrites(ctx, scope, "c1")
	if !slices.EqualFunc(first, again, func(a, b CheckpointWrite) bool { return a.TaskID == b.TaskID }) {
		t.Fatal("two reads returned the writes in a different order")
	}
}

// TestParallelCheckpointsGetTheirOwnRevision runs checkParallelCheckpoints on every store without a server.
func TestParallelCheckpointsGetTheirOwnRevision(t *testing.T) {
	forEachRecordStore(t, checkParallelCheckpoints)
}

// checkParallelCheckpoints saves different checkpoints of one run at the same time.
func checkParallelCheckpoints(t *testing.T, store *RecordCheckpoints) {
	t.Helper()
	ctx, scope := context.Background(), ckptScope("run-1")
	errs := together(func(writer int) error {
		_, err := store.Put(ctx, CheckpointRecord{RunID: "run-1", CheckpointID: fmt.Sprint(writer), Namespace: "steps"}, scope, nil)
		return err
	})
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	saved, err := store.ListCheckpoints(ctx, scope, nil, "", 100)
	if err != nil || len(saved) != writers {
		t.Fatalf("%d of %d saved checkpoints are left (%v)", len(saved), writers, err)
	}
	for i, checkpoint := range saved {
		if want := int64(writers - 1 - i); checkpoint.Revision != want {
			t.Fatalf("checkpoint %d has revision %d, want %d", i, checkpoint.Revision, want)
		}
	}
}

// TestOnlyOneWriterEndsARun runs checkOneEnding on every store without a server.
func TestOnlyOneWriterEndsARun(t *testing.T) {
	forEachRecordStore(t, checkOneEnding)
}

// checkOneEnding lets several servers finish the same run. Only one may believe that it did.
func checkOneEnding(t *testing.T, store *RecordCheckpoints) {
	t.Helper()
	var ended atomic.Int32
	together(func(int) error {
		_, err := store.Transition(context.Background(), ckptScope("run-1"), RunStatusRunning, RunStatusCompleted, nil)
		if err == nil {
			ended.Add(1)
		} else if !errors.Is(err, ErrCheckpointConflict) {
			t.Errorf("unexpected error: %v", err)
		}
		return err
	})
	if ended.Load() != 1 {
		t.Fatalf("%d writers ended the run, want 1", ended.Load())
	}
}
