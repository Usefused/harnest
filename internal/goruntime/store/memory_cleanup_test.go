// File memory_cleanup_test.go verifies DeleteAll, DeleteUser, and PurgeExpired parity on the in-memory memory store.
package store

import (
	"context"
	"testing"
	"time"
)

// newCleanupTestStore returns a fixed-clock in-memory store plus two distinct scopes.
func newCleanupTestStore(t *testing.T) (context.Context, *InMemoryLongTermStore, time.Time, MemoryScope, MemoryScope) {
	t.Helper()
	ctx := context.Background()
	ms := NewInMemoryLongTermStore(0)
	now := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	ms.now = func() time.Time { return now }
	scope := MemoryScope{ApplicationID: "app1", UserID: "u1", Namespace: "notes"}
	other := MemoryScope{ApplicationID: "app1", UserID: "u2", Namespace: "notes"}
	return ctx, ms, now, scope, other
}

// mustPutMemory stores rec and fails the test on error.
func mustPutMemory(t *testing.T, ctx context.Context, ms *InMemoryLongTermStore, rec MemoryRecord) {
	t.Helper()
	if _, err := ms.Put(ctx, rec, nil); err != nil {
		t.Fatalf("put %s: %v", rec.Key, err)
	}
}

// assertMemoryAbsent fails when key remains present in scope.
func assertMemoryAbsent(t *testing.T, ctx context.Context, ms *InMemoryLongTermStore, scope MemoryScope, key, label string) {
	t.Helper()
	if rec, _ := ms.Get(ctx, scope, key); rec != nil {
		t.Fatalf("expected %s erased", label)
	}
}

// assertMemoryPresent fails when key is missing from scope.
func assertMemoryPresent(t *testing.T, ctx context.Context, ms *InMemoryLongTermStore, scope MemoryScope, key, label string) {
	t.Helper()
	if rec, _ := ms.Get(ctx, scope, key); rec == nil {
		t.Fatalf("expected %s preserved", label)
	}
}

// TestMemoryCleanupDeleteAll verifies DeleteAll erases live and expired records inside one scope only.
func TestMemoryCleanupDeleteAll(t *testing.T) {
	ctx, ms, now, scope, other := newCleanupTestStore(t)
	past := now.Add(-time.Minute)
	mustPutMemory(t, ctx, ms, MemoryRecord{Scope: scope, Key: "a", Value: 1})
	mustPutMemory(t, ctx, ms, MemoryRecord{Scope: scope, Key: "b", Value: 2, ExpiresAt: &past})
	mustPutMemory(t, ctx, ms, MemoryRecord{Scope: other, Key: "c", Value: 3})

	removed, err := ms.DeleteAll(ctx, scope)
	if err != nil || removed != 2 {
		t.Fatalf("DeleteAll = (%d, %v), want (2, nil)", removed, err)
	}
	assertMemoryAbsent(t, ctx, ms, scope, "a", "scope record")
	assertMemoryPresent(t, ctx, ms, other, "c", "other scope record")
	// Deleting an already-empty scope returns zero.
	if removed, err := ms.DeleteAll(ctx, scope); err != nil || removed != 0 {
		t.Fatalf("second DeleteAll = (%d, %v), want (0, nil)", removed, err)
	}
}

// TestMemoryCleanupDeleteUser verifies DeleteUser removes every namespace for one user only.
func TestMemoryCleanupDeleteUser(t *testing.T) {
	ctx, ms, _, notes, otherUser := newCleanupTestStore(t)
	prefs := MemoryScope{ApplicationID: "app1", UserID: "u1", Namespace: "prefs"}
	otherApp := MemoryScope{ApplicationID: "app2", UserID: "u1", Namespace: "notes"}
	for _, scope := range []MemoryScope{notes, prefs, otherUser, otherApp} {
		mustPutMemory(t, ctx, ms, MemoryRecord{Scope: scope, Key: "k", Value: scope.Namespace})
	}

	removed, err := ms.DeleteUser(ctx, "app1", "u1")
	if err != nil || removed != 2 {
		t.Fatalf("DeleteUser = (%d, %v), want (2, nil)", removed, err)
	}
	assertMemoryAbsent(t, ctx, ms, notes, "k", "user's notes")
	assertMemoryAbsent(t, ctx, ms, prefs, "k", "user's prefs")
	assertMemoryPresent(t, ctx, ms, otherUser, "k", "other user's records")
	assertMemoryPresent(t, ctx, ms, otherApp, "k", "other app's records")
}

// seedPurgeRecords stores five keys: a(live), b(expired), c(live), d(expired), e(expired).
func seedPurgeRecords(t *testing.T, ms *InMemoryLongTermStore, scope MemoryScope, past time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, rec := range []MemoryRecord{
		{Scope: scope, Key: "a", Value: "live"},
		{Scope: scope, Key: "b", Value: "old", ExpiresAt: &past},
		{Scope: scope, Key: "c", Value: "live"},
		{Scope: scope, Key: "d", Value: "old", ExpiresAt: &past},
		{Scope: scope, Key: "e", Value: "old", ExpiresAt: &past},
	} {
		mustPutMemory(t, ctx, ms, rec)
	}
}

// assertPurgePage verifies one sweep page's deleted count and continuation cursor.
func assertPurgePage(t *testing.T, ms *InMemoryLongTermStore, scope MemoryScope, after string, wantDeleted int, wantCursor string) string {
	t.Helper()
	page, err := ms.PurgeExpired(context.Background(), scope, 2, after)
	if err != nil {
		t.Fatalf("PurgeExpired(%q): %v", after, err)
	}
	if page.Deleted != wantDeleted || page.NextCursor != wantCursor {
		t.Fatalf("page(%q) = %+v, want Deleted=%d NextCursor=%q", after, page, wantDeleted, wantCursor)
	}
	return page.NextCursor
}

// TestMemoryCleanupPurgeExpired verifies bounded key-ordered sweeps and cursor continuation.
func TestMemoryCleanupPurgeExpired(t *testing.T) {
	ctx, ms, now, scope, _ := newCleanupTestStore(t)
	seedPurgeRecords(t, ms, scope, now.Add(-time.Minute))

	cursor := assertPurgePage(t, ms, scope, "", 1, "b")
	cursor = assertPurgePage(t, ms, scope, cursor, 1, "d")
	assertPurgePage(t, ms, scope, cursor, 1, "")
	assertMemoryPresent(t, ctx, ms, scope, "a", "live key a")
	assertMemoryPresent(t, ctx, ms, scope, "c", "live key c")
	// Bounds are validated.
	if _, err := ms.PurgeExpired(ctx, scope, 101, ""); err == nil {
		t.Fatalf("expected limit validation error")
	}
}
