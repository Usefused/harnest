// Package store tests protected state prefix stripping and full in-memory long-term memory behavior.
package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Compile-time check that InMemoryLongTermStore implements FullMemoryStore.
var _ FullMemoryStore = (*InMemoryLongTermStore)(nil)

// TestStripProtectedStateKeysMandatoryAndCustomPrefixes verifies _harnest*, exact keys, and custom prefixes are stripped.
func TestStripProtectedStateKeysMandatoryAndCustomPrefixes(t *testing.T) {
	in := map[string]any{
		"_harnest_internal": "drop",
		"_harnest":          "drop",
		"priv_token":        "drop",
		"exact_secret":      "drop",
		"public_field":      "keep",
	}
	out := StripProtectedStateKeys(in, []string{"exact_secret"})
	// Mandatory _harnest* prefix must always be stripped even without explicit configuration.
	if _, ok := out["_harnest_internal"]; ok {
		t.Fatalf("expected _harnest_internal stripped")
	}
	if _, ok := out["exact_secret"]; ok || out["public_field"] != "keep" {
		t.Fatalf("unexpected StripProtectedStateKeys output: %+v", out)
	}
	out2 := StripProtectedStateKeysAndPrefixes(in, []string{"exact_secret"}, []string{"priv_"})
	if _, ok := out2["priv_token"]; ok || out2["public_field"] != "keep" || len(out2) != 1 {
		t.Fatalf("unexpected StripProtectedStateKeysAndPrefixes output: %+v", out2)
	}
	if StripProtectedStateKeys(nil, []string{"a"}) != nil {
		t.Fatalf("expected nil map preserved")
	}
}

// TestFullMemoryStoreLifecycle verifies Put, Get, List, Search, Delete, CAS, expiry, and size caps.
func TestFullMemoryStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	ms := NewInMemoryLongTermStore(128)
	now := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	ms.now = func() time.Time { return now }
	scope := MemoryScope{ApplicationID: "app1", UserID: "u1", Namespace: "notes"}
	verifyMemoryCASAndCap(t, ctx, ms, scope)
	exp := now.Add(time.Minute)
	_, _ = ms.Put(ctx, MemoryRecord{Scope: scope, Key: "pref/theme", Value: "dark", ExpiresAt: &exp}, nil)
	_, _ = ms.Put(ctx, MemoryRecord{Scope: scope, Key: "note/1", Value: "remember coffee"}, nil)
	verifyMemoryListSearchExpiryDelete(t, ctx, ms, scope, &now)
}

// verifyMemoryCASAndCap verifies insert-only CAS conflict and payload byte ceiling rejection.
func verifyMemoryCASAndCap(t *testing.T, ctx context.Context, ms *InMemoryLongTermStore, scope MemoryScope) {
	t.Helper()
	zero := int64(0)
	r1, err := ms.Put(ctx, MemoryRecord{Scope: scope, Key: "pref/color", Value: "blue", Source: "user"}, &MemoryPutOptions{ExpectedRevision: &zero})
	if err != nil || r1.Revision != 1 {
		t.Fatalf("insert pref/color: %+v err=%v", r1, err)
	}
	if _, err := ms.Put(ctx, MemoryRecord{Scope: scope, Key: "pref/color", Value: "red"}, &MemoryPutOptions{ExpectedRevision: &zero}); !errors.Is(err, ErrMemoryRevisionConflict) {
		t.Fatalf("expected CAS conflict on insert-only overwrite, got %v", err)
	}
	if _, err := ms.Put(ctx, MemoryRecord{Scope: scope, Key: "big", Value: strings.Repeat("x", 200)}, nil); err == nil {
		t.Fatalf("expected size cap error")
	}
}

// verifyMemoryListSearchExpiryDelete checks cursor pagination, substring search, expiry hiding, and CAS delete.
func verifyMemoryListSearchExpiryDelete(t *testing.T, ctx context.Context, ms *InMemoryLongTermStore, scope MemoryScope, now *time.Time) {
	t.Helper()
	assertMemoryPagination(t, ctx, ms, scope)
	assertMemorySearchAndExpiry(t, ctx, ms, scope, now)
}

// assertMemoryPagination verifies List returns two deterministic pages with a continuation cursor.
func assertMemoryPagination(t *testing.T, ctx context.Context, ms *InMemoryLongTermStore, scope MemoryScope) {
	t.Helper()
	page1, err := ms.List(ctx, scope, MemoryListOptions{Limit: 2})
	if err != nil || len(page1.Items) != 2 || page1.NextCursor == "" {
		t.Fatalf("unexpected List page1: %+v err=%v", page1, err)
	}
	page2, err := ms.List(ctx, scope, MemoryListOptions{Cursor: page1.NextCursor, Limit: 2})
	if err != nil || len(page2.Items) != 1 || page2.NextCursor != "" {
		t.Fatalf("unexpected List page2: %+v err=%v", page2, err)
	}
}

// assertMemorySearchAndExpiry verifies case-insensitive substring Search, expiry hiding, and CAS Delete.
func assertMemorySearchAndExpiry(t *testing.T, ctx context.Context, ms *InMemoryLongTermStore, scope MemoryScope, now *time.Time) {
	t.Helper()
	found, err := ms.Search(ctx, scope, MemoryListOptions{Query: "COFFEE"})
	if err != nil || len(found.Items) != 1 || found.Items[0].Key != "note/1" {
		t.Fatalf("unexpected Search result: %+v err=%v", found, err)
	}
	*now = now.Add(2 * time.Minute)
	if gone, err := ms.Get(ctx, scope, "pref/theme"); err != nil || gone != nil {
		t.Fatalf("expected expired memory hidden, got %+v err=%v", gone, err)
	}
	rev1 := int64(1)
	if ok, err := ms.Delete(ctx, scope, "pref/color", &rev1); err != nil || !ok {
		t.Fatalf("expected Delete with matching rev1 to succeed, ok=%v err=%v", ok, err)
	}
}
