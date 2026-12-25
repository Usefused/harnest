// File records_sqlite_test.go verifies the SQLite durability record store contract and tier detection.
package durability

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/goruntime/store"
)

// newSQLiteRecordTestStore opens a fresh temporary database closed on test cleanup.
func newSQLiteRecordTestStore(t *testing.T, codec Codec) (*SQLiteDurabilityStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "records.db")
	records, err := NewSQLiteDurabilityStore(path, codec)
	if err != nil {
		t.Fatalf("NewSQLiteDurabilityStore: %v", err)
	}
	t.Cleanup(func() { _ = records.Close() })
	return records, path
}

// TestSQLiteDurabilityRecordStore runs the shared tier-three conformance suite against SQLite.
func TestSQLiteDurabilityRecordStore(t *testing.T) {
	runControlledRecordStoreSuite(t, func(t *testing.T) ControlledDurabilityStore {
		records, _ := newSQLiteRecordTestStore(t, nil)
		return records
	})
}

// TestSQLiteDurabilityStorePersistsAcrossReopen verifies records and codec values survive reopening.
func TestSQLiteDurabilityStorePersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "records.db")
	records, err := NewSQLiteDurabilityStore(path, base64JSONCodec{})
	if err != nil {
		t.Fatalf("NewSQLiteDurabilityStore: %v", err)
	}
	value := map[string]any{"text": "héllo ✓", "nested": map[string]any{"ok": true}}
	due := 42.5
	expires := recordTestNow() + 3600
	written, err := records.PutRecord(ctx, "run", "a", value, PutRecordOptions{DueAt: &due, ExpiresAt: &expires})
	if err != nil {
		t.Fatalf("PutRecord: %v", err)
	}
	if written.Version != 1 {
		t.Fatalf("written version = %d, want 1", written.Version)
	}
	if err := records.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	checkReopenedStore(t, ctx, path, value, due, expires, written)
}

// checkReopenedStore opens the file again and updates the record.
func checkReopenedStore(t *testing.T, ctx context.Context, path string, value map[string]any, due float64, expires float64, written *Record) {
	t.Helper()
	reopened, err := NewSQLiteDurabilityStore(path, base64JSONCodec{})
	if err != nil {
		t.Fatalf("reopen NewSQLiteDurabilityStore: %v", err)
	}
	defer reopened.Close()
	read, err := reopened.GetRecord(ctx, "run", "a")
	if err != nil || read == nil {
		t.Fatalf("GetRecord after reopen = %+v err=%v", read, err)
	}
	if read.Version != 1 || read.DueAt == nil || *read.DueAt != due || read.ExpiresAt == nil || *read.ExpiresAt != expires {
		t.Fatalf("reopened metadata = %+v", read)
	}
	if !reflect.DeepEqual(read.Value, value) {
		t.Fatalf("reopened value = %#v, want %#v", read.Value, value)
	}
	checkReopenedUpdate(t, ctx, written, reopened)
}

// checkReopenedUpdate replaces the record in the reopened file.
func checkReopenedUpdate(t *testing.T, ctx context.Context, written *Record, reopened *SQLiteDurabilityStore) {
	t.Helper()
	version := written.Version
	updated, err := reopened.PutRecord(ctx, "run", "a", "v2", PutRecordOptions{ExpectedVersion: &version})
	if err != nil || updated == nil || updated.Version != 2 || updated.DueAt != nil || updated.ExpiresAt != nil {
		t.Fatalf("updated after reopen = %+v err=%v", updated, err)
	}
}

// TestSQLiteDurabilityStoreWALAndSchemaVersion checks WAL mode and rejection of newer schema versions.
func TestSQLiteDurabilityStoreWALAndSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "records.db")
	records, err := NewSQLiteDurabilityStore(path, nil)
	if err != nil {
		t.Fatalf("NewSQLiteDurabilityStore: %v", err)
	}
	if err := records.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db, err := store.OpenSQLiteDB(path)
	if err != nil {
		t.Fatalf("OpenSQLiteDB: %v", err)
	}
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		_ = db.Close()
		t.Fatalf("read journal_mode: %v", err)
	}
	if strings.ToLower(mode) != "wal" {
		_ = db.Close()
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	if _, err := db.Exec("PRAGMA user_version = 99"); err != nil {
		_ = db.Close()
		t.Fatalf("set user_version: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}
	if _, err := NewSQLiteDurabilityStore(path, nil); err == nil || !strings.Contains(err.Error(), "newer Harnest") {
		t.Fatalf("newer schema error = %v, want newer Harnest message", err)
	}
}

// TestSQLiteDurabilityStoreTwoInstancesClaimExclusively verifies independent handles never share a claim.
func TestSQLiteDurabilityStoreTwoInstancesClaimExclusively(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "records.db")
	first, err := NewSQLiteDurabilityStore(path, nil)
	if err != nil {
		t.Fatalf("open first: %v", err)
	}
	defer first.Close()
	second, err := NewSQLiteDurabilityStore(path, nil)
	if err != nil {
		t.Fatalf("open second: %v", err)
	}
	defer second.Close()
	now := recordTestNow()
	for index := 0; index < 4; index++ {
		key := fmt.Sprintf("t%d", index)
		mustPutRecord(t, ctx, first, "task", key, key, PutRecordOptions{DueAt: recordFloatPtr(now - 1)})
	}
	type claimResult struct {
		records []Record
		err     error
	}
	results := make(chan claimResult, 2)
	var wg sync.WaitGroup
	for _, records := range []*SQLiteDurabilityStore{first, second} {
		records := records
		wg.Add(1)
		go func() {
			defer wg.Done()
			claimed, claimErr := records.ClaimDueRecords(ctx, "task", now, 30, 3)
			results <- claimResult{records: claimed, err: claimErr}
		}()
	}
	wg.Wait()
	close(results)
	var keys []string
	for result := range results {
		if result.err != nil {
			t.Fatalf("claim error: %v", result.err)
		}
		for _, record := range result.records {
			keys = append(keys, record.Key)
		}
	}
	sort.Strings(keys)
	want := []string{"t0", "t1", "t2", "t3"}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("claimed keys = %v, want %v", keys, want)
	}
}

// TestSQLiteDurabilityStoreWithDB verifies a caller-owned DB stays open across Close.
func TestSQLiteDurabilityStoreWithDB(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shared.db")
	db, err := store.OpenSQLiteDB(path)
	if err != nil {
		t.Fatalf("OpenSQLiteDB: %v", err)
	}
	records, err := NewSQLiteDurabilityStoreWithDB(db, nil)
	if err != nil {
		_ = db.Close()
		t.Fatalf("NewSQLiteDurabilityStoreWithDB: %v", err)
	}
	written := mustPutRecord(t, ctx, records, "journal", "k", "v", PutRecordOptions{})
	if written.Version != 1 {
		t.Fatalf("written version = %d, want 1", written.Version)
	}
	if err := records.Close(); err != nil {
		t.Fatalf("Close borrowed store: %v", err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		t.Fatalf("borrowed DB was closed: %v", err)
	}
	checkSecondHandle(t, ctx, db)
	if err := db.Close(); err != nil {
		t.Fatalf("close shared db: %v", err)
	}
}

// checkSecondHandle reads the record through another store on the same database.
func checkSecondHandle(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	second, err := NewSQLiteDurabilityStoreWithDB(db, nil)
	if err != nil {
		_ = db.Close()
		t.Fatalf("second NewSQLiteDurabilityStoreWithDB: %v", err)
	}
	read, err := second.GetRecord(ctx, "journal", "k")
	if err != nil || read == nil || read.Value != "v" {
		_ = db.Close()
		t.Fatalf("GetRecord through second handle = %+v err=%v", read, err)
	}
}
