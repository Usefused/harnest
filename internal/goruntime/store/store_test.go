// Package store tests memory and SQLite session stores and fail-closed factory behavior.
package store

import (
	"context"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time interface assertions for default local store implementations.
var (
	_ contract.SessionStore = (*MemoryStore)(nil)
	_ contract.SessionStore = (*SQLiteStore)(nil)
	_ contract.MemoryStore  = (*MemoryKVStore)(nil)
	_ contract.MemoryStore  = (*SQLiteMemoryKVStore)(nil)
)

// TestMemoryStoreCRUDJournalAndConcurrency verifies session CRUD, journal ops, isolation, and concurrency.
func TestMemoryStoreCRUDJournalAndConcurrency(t *testing.T) {
	ctx := context.Background()
	ms := NewMemoryStore()

	rec := &contract.SessionRecord{
		ID:       "s1",
		UserID:   "u1",
		Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}},
		State:    map[string]any{"k": "v"},
	}
	if err := ms.PutSession(ctx, rec); err != nil {
		t.Fatalf("PutSession: %v", err)
	}
	// Mutating caller map must not affect stored state.
	rec.State["k"] = "mutated"

	got, err := ms.GetSession(ctx, "s1")
	if err != nil || got == nil || got.State["k"] != "v" {
		t.Fatalf("unexpected GetSession result: %+v err=%v", got, err)
	}
	assertMemoryStoreListAndJournal(t, ctx, ms)
	assertMemoryStoreConcurrency(t, ctx, ms)
}

// assertMemoryStoreListAndJournal checks user filtering, journal persistence, and delete cleanup.
func assertMemoryStoreListAndJournal(t *testing.T, ctx context.Context, ms *MemoryStore) {
	t.Helper()
	_ = ms.PutSession(ctx, &contract.SessionRecord{ID: "s2", UserID: "u2", State: map[string]any{}})
	list, err := ms.ListSessions(ctx, "u1")
	if err != nil || len(list) != 1 || list[0].ID != "s1" {
		t.Fatalf("unexpected ListSessions: %+v err=%v", list, err)
	}
	if err := ms.PutJournal(ctx, "s1", "tool:1", map[string]any{"ok": true}); err != nil {
		t.Fatalf("PutJournal: %v", err)
	}
	val, ok, err := ms.GetJournal(ctx, "s1", "tool:1")
	if err != nil || !ok || val.(map[string]any)["ok"] != true {
		t.Fatalf("unexpected GetJournal: %v ok=%v err=%v", val, ok, err)
	}
	if err := ms.DeleteSession(ctx, "s1"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, ok, _ := ms.GetJournal(ctx, "s1", "tool:1"); ok {
		t.Fatalf("expected journal cleared on DeleteSession")
	}
}

// assertMemoryStoreConcurrency exercises parallel reads and writes under -race.
func assertMemoryStoreConcurrency(t *testing.T, ctx context.Context, ms *MemoryStore) {
	t.Helper()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = ms.PutSession(ctx, &contract.SessionRecord{ID: "c1", State: map[string]any{"n": idx}})
			_, _ = ms.GetSession(ctx, "c1")
			_ = ms.PutJournal(ctx, "c1", "k", idx)
			_, _, _ = ms.GetJournal(ctx, "c1", "k")
		}(i)
	}
	wg.Wait()
}

// TestFactoryFallbacksAndOptInBackends verifies NewSessionStore defaults nil to MemoryStore and fails closed on invalid or unlinked backends.
func TestFactoryFallbacksAndOptInBackends(t *testing.T) {
	ctx := context.Background()
	s1, err := NewSessionStore(ctx, nil)
	if err != nil {
		t.Fatalf("NewSessionStore nil: %v", err)
	}
	if _, ok := s1.(*MemoryStore); !ok {
		t.Fatalf("expected MemoryStore for nil spec")
	}
	assertFactoryRejects(t, ctx, "postgres", "UNSET_POSTGRES_DSN")
	assertFactoryRejects(t, ctx, "redis", "UNSET_REDIS_DSN")
	if _, err := NewSessionStore(ctx, &agentir.StorageBackendSpec{Kind: "cassandra"}); err == nil {
		t.Fatalf("expected explicit error for unknown storage kind")
	}
	if _, err := NewSessionStore(ctx, &agentir.StorageBackendSpec{Kind: "postgres"}); err == nil {
		t.Fatalf("expected explicit error when postgres omits urlEnv or is unlinked")
	}
}

// assertFactoryRejects ensures remote storage backends fail closed when unlinked or missing a DSN env var.
func assertFactoryRejects(t *testing.T, ctx context.Context, kind, envName string) {
	t.Helper()
	t.Setenv(envName, "")
	if _, err := NewSessionStore(ctx, &agentir.StorageBackendSpec{Kind: kind, URLEnv: &envName}); err == nil {
		t.Fatalf("expected fail-closed error for %s with unset %s", kind, envName)
	}
}
