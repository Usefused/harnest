// Package store tests protected state prefix stripping, Postgres policy SQL, Redis TTL/leases/CAS/hash-tags, and full long-term memory.
package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"harnest.dev/harnest/internal/goruntime/contract"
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

// TestPostgresPolicySchemaAndEncoding verifies policy columns exist in DDL, queries, and JSONB encoders.
func TestPostgresPolicySchemaAndEncoding(t *testing.T) {
	q, err := buildPostgresQueries("pg_")
	if err != nil {
		t.Fatalf("buildPostgresQueries: %v", err)
	}
	required := []string{"server_state", "metadata", "hidden", "ttl_seconds", "expires_at", "created_at"}
	for _, col := range required {
		if !strings.Contains(q.createSQL, col) || !strings.Contains(q.putSession, col) || !strings.Contains(q.getSession, col) {
			t.Fatalf("expected column %q in postgres DDL/queries", col)
		}
	}
	if !strings.Contains(q.getSession, "expires_at IS NULL OR expires_at > NOW()") {
		t.Fatalf("expected expiry filter in getSession: %s", q.getSession)
	}
	ss, meta, err := encodeSessionPolicyColumns(&contract.SessionRecord{
		ServerState: map[string]any{"role": "admin"},
		Metadata:    map[string]any{"tenant": "t1"},
	})
	if err != nil || string(ss) != `{"role":"admin"}` || string(meta) != `{"tenant":"t1"}` {
		t.Fatalf("unexpected policy column encoding: %s %s err=%v", ss, meta, err)
	}
}

// TestRedisClusterHashTagAndTTL verifies cluster slot tags, lease/expiry keys, and TTL calculation.
func TestRedisClusterHashTagAndTTL(t *testing.T) {
	rc := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	rs := NewRedisStoreWithClient(rc, "fused").WithClusterHashTag("tenant-a")
	defer rs.Close()
	if !strings.Contains(rs.sessionKey("s1"), "{tenant-a}") || !strings.Contains(rs.expiryKey(), "{tenant-a}") || !strings.Contains(rs.leaseKey("s1"), "{tenant-a}") {
		t.Fatalf("expected cluster hash tag in redis keys: %s %s %s", rs.sessionKey("s1"), rs.expiryKey(), rs.leaseKey("s1"))
	}
	if ClusterHashTag("abc") != "{abc}" || ClusterHashTag("") != "" {
		t.Fatalf("unexpected ClusterHashTag outputs")
	}
	now := time.Now().UTC()
	future := now.Add(5 * time.Second)
	past := now.Add(-1 * time.Second)
	if computeRedisTTL(&contract.SessionRecord{}, now) != 0 {
		t.Fatalf("expected zero TTL when ExpiresAt is nil")
	}
	if got := computeRedisTTL(&contract.SessionRecord{ExpiresAt: &future}, now); got < 4*time.Second {
		t.Fatalf("expected positive remaining TTL, got %v", got)
	}
	if got := computeRedisTTL(&contract.SessionRecord{ExpiresAt: &past}, now); got != time.Millisecond {
		t.Fatalf("expected past TTL clamped to 1ms, got %v", got)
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
