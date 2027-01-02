// Package durability tests in-memory and SQLite durability stores, codecs, pagination, leases, and detached runs.
package durability

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time assertions that both backends satisfy contract.DurabilityStore.
var (
	_ contract.DurabilityStore = (*MemoryStore)(nil)
	_ contract.DurabilityStore = (*SQLiteStore)(nil)
)

// base64JSONCodec verifies pluggable Codec encoding/decoding beyond raw JSON.
type base64JSONCodec struct{}

// Encode wraps JSON payloads in standard base64 encoding.
func (base64JSONCodec) Encode(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := make([]byte, base64.StdEncoding.EncodedLen(len(raw)))
	base64.StdEncoding.Encode(out, raw)
	return out, nil
}

// Decode unwraps base64-encoded JSON payloads into out.
func (base64JSONCodec) Decode(data []byte, out any) error {
	raw := make([]byte, base64.StdEncoding.DecodedLen(len(data)))
	n, err := base64.StdEncoding.Decode(raw, data)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw[:n], out)
}

// TestMemoryDurabilityStore verifies CRUD, pagination, owner filtering, and lease contention.
func TestMemoryDurabilityStore(t *testing.T) {
	runDurabilitySuite(t, NewMemoryStore(base64JSONCodec{}))
}

// TestSQLiteDurabilityReopen verifies runs, waits, A2A tasks, and leases survive DB reopen.
func TestSQLiteDurabilityReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "durability.db")
	ds, err := NewSQLiteStore(dbPath, base64JSONCodec{})
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	runDurabilitySuite(t, ds)

	_ = ds.SaveRunStatus(ctx, contract.RunStatusRecord{RunID: "persist-r1", SessionID: "s1", UserID: "u1", Status: "running", Response: map[string]any{"k": "v"}})
	_ = ds.SaveWait(ctx, contract.WaitRecord{ContinuationID: "persist-w1", RunID: "persist-r1", UserID: "u1", Reason: "approval", Status: "pending", State: map[string]any{"s": 1}})
	_ = ds.SaveA2ATask(ctx, contract.A2ATaskRecord{ID: "persist-a1", UserID: "u1", State: "working", Payload: map[string]any{"p": true}})
	ok, err := ds.AcquireLease(ctx, "persist-r1", "worker-1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("AcquireLease: ok=%v err=%v", ok, err)
	}
	if err := ds.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := NewSQLiteStore(dbPath, base64JSONCodec{})
	if err != nil {
		t.Fatalf("reopen NewSQLiteStore: %v", err)
	}
	defer reopened.Close()
	assertReopenedDurabilityState(t, ctx, reopened)
}

// assertReopenedDurabilityState checks all durable record types after reopening SQLite.
func assertReopenedDurabilityState(t *testing.T, ctx context.Context, ds *SQLiteStore) {
	t.Helper()
	assertReopenedRunAndWait(t, ctx, ds)
	task, err := ds.GetA2ATask(ctx, "persist-a1")
	if err != nil || task == nil || task.Payload["p"] != true {
		t.Fatalf("unexpected reopened A2A task: %+v err=%v", task, err)
	}
	ok, err := ds.AcquireLease(ctx, "persist-r1", "worker-2", time.Minute)
	if err != nil || ok {
		t.Fatalf("expected persisted lease to block worker-2, got ok=%v err=%v", ok, err)
	}
}

// assertReopenedRunAndWait checks persisted run status and wait records after SQLite reopen.
func assertReopenedRunAndWait(t *testing.T, ctx context.Context, ds *SQLiteStore) {
	t.Helper()
	rs, err := ds.GetRunStatus(ctx, "persist-r1")
	if err != nil || rs == nil || rs.Response["k"] != "v" {
		t.Fatalf("unexpected reopened run status: %+v err=%v", rs, err)
	}
	wt, err := ds.GetWait(ctx, "persist-w1")
	if err != nil || wt == nil || wt.Reason != "approval" {
		t.Fatalf("unexpected reopened wait: %+v err=%v", wt, err)
	}
	waits, err := ds.ListWaitsPage(ctx, "u1", 1, 0)
	if err != nil || len(waits) != 1 || waits[0].ContinuationID != "persist-w1" {
		t.Fatalf("unexpected ListWaitsPage: %+v err=%v", waits, err)
	}
}

// runDurabilitySuite exercises run status, waits, leases, and A2A task pagination.
func runDurabilitySuite(t *testing.T, ds contract.DurabilityStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	_ = ds.SaveRunStatus(ctx, contract.RunStatusRecord{RunID: "r1", UserID: "alice", Status: "done", UpdatedAt: now})
	_ = ds.SaveRunStatus(ctx, contract.RunStatusRecord{RunID: "r2", UserID: "alice", Status: "done", UpdatedAt: now.Add(time.Second)})
	_ = ds.SaveRunStatus(ctx, contract.RunStatusRecord{RunID: "r3", UserID: "bob", Status: "done", UpdatedAt: now.Add(2 * time.Second)})

	runs, err := ds.ListRunStatuses(ctx, "alice", 1)
	if err != nil || len(runs) != 1 || runs[0].RunID != "r2" {
		t.Fatalf("unexpected ListRunStatuses: %+v err=%v", runs, err)
	}
	assertLeaseBehavior(t, ctx, ds)
	assertA2APagination(t, ctx, ds, now)
}

// assertLeaseBehavior verifies exclusive lease ownership, renewal, and owner-checked release.
func assertLeaseBehavior(t *testing.T, ctx context.Context, ds contract.DurabilityStore) {
	t.Helper()
	ok, err := ds.AcquireLease(ctx, "lease-1", "owner-a", time.Minute)
	if err != nil || !ok {
		t.Fatalf("AcquireLease owner-a: ok=%v err=%v", ok, err)
	}
	ok, err = ds.AcquireLease(ctx, "lease-1", "owner-b", time.Minute)
	if err != nil || ok {
		t.Fatalf("expected owner-b blocked: ok=%v err=%v", ok, err)
	}
	ok, err = ds.AcquireLease(ctx, "lease-1", "owner-a", time.Minute)
	if err != nil || !ok {
		t.Fatalf("expected owner-a renewal allowed: ok=%v err=%v", ok, err)
	}
	_ = ds.ReleaseLease(ctx, "lease-1", "owner-b")
	ok, _ = ds.AcquireLease(ctx, "lease-1", "owner-b", time.Minute)
	if ok {
		t.Fatalf("wrong owner must not release lease")
	}
	_ = ds.ReleaseLease(ctx, "lease-1", "owner-a")
	ok, _ = ds.AcquireLease(ctx, "lease-1", "owner-b", time.Minute)
	if !ok {
		t.Fatalf("expected owner-b to acquire after release")
	}
}

// assertA2APagination checks owner filtering, limit, and offset behavior for A2A tasks.
func assertA2APagination(t *testing.T, ctx context.Context, ds contract.DurabilityStore, now time.Time) {
	t.Helper()
	_ = ds.SaveA2ATask(ctx, contract.A2ATaskRecord{ID: "t1", UserID: "alice", State: "done", UpdatedAt: now})
	_ = ds.SaveA2ATask(ctx, contract.A2ATaskRecord{ID: "t2", UserID: "alice", State: "done", UpdatedAt: now.Add(time.Second)})
	_ = ds.SaveA2ATask(ctx, contract.A2ATaskRecord{ID: "t3", UserID: "alice", State: "done", UpdatedAt: now.Add(2 * time.Second)})
	page, err := ds.ListA2ATasks(ctx, "alice", 1, 1)
	if err != nil || len(page) != 1 || page[0].ID != "t2" {
		t.Fatalf("unexpected ListA2ATasks page: %+v err=%v", page, err)
	}
}

// TestRunCoordinatorDetachedAndCancel verifies background runs outlive caller cancellation and respond to Cancel.
func TestRunCoordinatorDetachedAndCancel(t *testing.T) {
	type ctxKey string
	parent, cancelParent := context.WithCancel(context.WithValue(context.Background(), ctxKey("trace"), "tr-1"))
	coord := NewRunCoordinator()

	started := make(chan string, 1)
	canceled := make(chan struct{})
	err := coord.StartDetached(parent, "run-1", func(runCtx context.Context) {
		val, _ := runCtx.Value(ctxKey("trace")).(string)
		started <- val
		<-runCtx.Done()
		close(canceled)
	})
	if err != nil {
		t.Fatalf("StartDetached: %v", err)
	}
	if err := coord.StartDetached(parent, "run-1", func(context.Context) {}); err == nil {
		t.Fatalf("expected duplicate active run rejection")
	}
	cancelParent()
	traceVal := <-started
	if traceVal != "tr-1" {
		t.Fatalf("expected context value preserved, got %q", traceVal)
	}
	if !coord.Active("run-1") {
		t.Fatalf("expected run-1 to remain active after parent context cancellation")
	}
	if !coord.Cancel("run-1") {
		t.Fatalf("expected Cancel to return true")
	}
	<-canceled
	coord.Wait()
	if coord.Active("run-1") {
		t.Fatalf("expected run-1 cleared after exit")
	}
}
