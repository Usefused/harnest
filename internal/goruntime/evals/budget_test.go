// Tests the daily count of evaluator calls.
package evals

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// assertSharedLimit races two servers for the last calls of a day. Other agents and days have their own count.
func assertSharedLimit(t *testing.T, first, second contract.EvalBudgetStore) {
	t.Helper()
	raceForCalls(t, first, second)
	ctx := context.Background()
	for _, other := range [][2]string{{"shop", "2026-12-25"}, {"help", "2026-12-24"}} {
		if ok, err := second.ReserveEvalCall(ctx, other[0], other[1], 7); !ok || err != nil {
			t.Fatalf("%v shares a count: %v %v", other, ok, err)
		}
	}
	// A higher limit takes effect on the same day.
	if ok, err := first.ReserveEvalCall(ctx, "shop", "2026-12-24", 8); !ok || err != nil {
		t.Fatalf("a raised limit: %v %v", ok, err)
	}
}

// raceForCalls asks 20 times at once for 7 calls.
func raceForCalls(t *testing.T, first, second contract.EvalBudgetStore) {
	t.Helper()
	ctx := context.Background()
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := range 20 {
		store := first
		if i%2 == 1 {
			store = second
		}
		wg.Go(func() {
			ok, err := store.ReserveEvalCall(ctx, "shop", "2026-12-24", 7)
			if err != nil {
				t.Error(err)
			}
			if ok {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if got := allowed.Load(); got != 7 {
		t.Fatalf("%d calls allowed with a limit of 7", got)
	}
}

// TestDailyLimitHoldsInEveryStore covers one process in memory and two processes on one SQLite file.
func TestDailyLimitHoldsInEveryStore(t *testing.T) {
	memory := NewMemoryStore()
	assertSharedLimit(t, memory, memory)
	path := filepath.Join(t.TempDir(), "evals.db")
	stores := [2]*SQLiteStore{}
	for i := range stores {
		store, err := NewSQLiteStore(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		stores[i] = store
	}
	assertSharedLimit(t, stores[0], stores[1])
}
