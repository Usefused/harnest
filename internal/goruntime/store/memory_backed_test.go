// Verifies that long-term memory and its persistent store always agree.
package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// openBackedStore opens the same SQLite file the way a restarted server does.
func openBackedStore(t *testing.T, path string) (*BackedLongTermStore, *SQLiteMemoryKVStore) {
	t.Helper()
	kv, err := NewSQLiteMemoryKVStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kv.Close() })
	return NewBackedLongTermStore(kv, 0), kv
}

// searchKeys returns the values visible in one namespace.
func searchKeys(t *testing.T, s *BackedLongTermStore, scope MemoryScope) map[string]any {
	t.Helper()
	page, err := s.Search(context.Background(), scope, MemoryListOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	for _, item := range page.Items {
		out[item.Key] = item.Value
	}
	return out
}

// putValue saves one entry and fails the test when the store refuses it.
func putValue(t *testing.T, s *BackedLongTermStore, scope MemoryScope, key, value string) {
	t.Helper()
	if _, err := s.Put(context.Background(), MemoryRecord{Scope: scope, Key: key, Value: value}, nil); err != nil {
		t.Fatal(err)
	}
}

// TestBackedMemorySurvivesRestart verifies a write after a restart does not hide older entries.
func TestBackedMemorySurvivesRestart(t *testing.T) {
	ctx, scope := context.Background(), MemoryScope{Namespace: "user-1"}
	path := filepath.Join(t.TempDir(), "memory.db")
	first, kv := openBackedStore(t, path)
	for _, key := range []string{"a", "b"} {
		putValue(t, first, scope, key, "old "+key)
	}
	_ = kv.Close()
	second, _ := openBackedStore(t, path)
	putValue(t, second, scope, "c", "new")
	if got := searchKeys(t, second, scope); len(got) != 3 || got["a"] != "old a" || got["c"] != "new" {
		t.Fatalf("expected old and new entries, got %v", got)
	}
	// An entry that predates the restart can still be replaced and deleted.
	putValue(t, second, scope, "a", "changed")
	if removed, err := second.Delete(ctx, scope, "b", nil); err != nil || !removed {
		t.Fatalf("delete b: removed=%v err=%v", removed, err)
	}
	if got := searchKeys(t, second, scope); len(got) != 2 || got["a"] != "changed" {
		t.Fatalf("unexpected entries after update and delete: %v", got)
	}
}

// TestBackedMemoryFollowsDirectWrites verifies changes made straight in the store are never shadowed.
func TestBackedMemoryFollowsDirectWrites(t *testing.T) {
	ctx, scope := context.Background(), MemoryScope{Namespace: "user-1"}
	s, kv := openBackedStore(t, filepath.Join(t.TempDir(), "memory.db"))
	for _, key := range []string{"kept", "gone"} {
		putValue(t, s, scope, key, "v1")
	}
	if err := kv.Put(ctx, "user-1", "kept", "v2"); err != nil {
		t.Fatal(err)
	}
	if err := kv.Delete(ctx, "user-1", "gone"); err != nil {
		t.Fatal(err)
	}
	if got := searchKeys(t, s, scope); len(got) != 1 || got["kept"] != "v2" {
		t.Fatalf("expected the direct changes, got %v", got)
	}
	stale := int64(1)
	_, err := s.Put(ctx, MemoryRecord{Scope: scope, Key: "kept", Value: "v3"}, &MemoryPutOptions{ExpectedRevision: &stale})
	if !errors.Is(err, ErrMemoryRevisionConflict) {
		t.Fatalf("expected a conflict with the newer value, got %v", err)
	}
}

// TestBackedMemoryExpiry verifies an expired record leaves both layers.
func TestBackedMemoryExpiry(t *testing.T) {
	ctx, scope := context.Background(), MemoryScope{UserID: "u", Namespace: "n"}
	s, kv := openBackedStore(t, filepath.Join(t.TempDir(), "memory.db"))
	past := time.Now().Add(-time.Second)
	if _, err := s.Put(ctx, MemoryRecord{Scope: scope, Key: "k", Value: "v", ExpiresAt: &past}, nil); err != nil {
		t.Fatal(err)
	}
	if got := searchKeys(t, s, scope); len(got) != 0 {
		t.Fatalf("expired record is still visible: %v", got)
	}
	if _, found, err := kv.Get(ctx, scope.StorageKey(), "k"); err != nil || found {
		t.Fatalf("expired record is still stored: found=%v err=%v", found, err)
	}
}
