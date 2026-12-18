// Package store implements contract.SessionStore backends for memory, PostgreSQL, and Redis.
package store

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time interface assertions for all three store implementations.
var (
	_ contract.SessionStore = (*MemoryStore)(nil)
	_ contract.SessionStore = (*PostgresStore)(nil)
	_ contract.SessionStore = (*RedisStore)(nil)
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

// TestPostgresBuildersAndOptionalLive verifies parameterized SQL builders and optionally tests a live Postgres instance.
func TestPostgresBuildersAndOptionalLive(t *testing.T) {
	q, err := buildPostgresQueries("app_")
	if err != nil {
		t.Fatalf("buildPostgresQueries: %v", err)
	}
	if !strings.Contains(q.getSession, "WHERE id = $1") || !strings.Contains(q.createSQL, "app_sessions") {
		t.Fatalf("unexpected postgres queries: %+v", q)
	}
	if _, err := buildPostgresQueries("bad;drop"); err == nil {
		t.Fatalf("expected invalid prefix rejection")
	}
	cols := &contract.SessionRecord{ID: "s", State: map[string]any{"a": 1}}
	msgs, st, cp, err := encodeSessionColumns(cols)
	if err != nil || string(msgs) != "[]" || string(st) != `{"a":1}` || cp != nil {
		t.Fatalf("unexpected encoded columns: %s %s %v err=%v", msgs, st, cp, err)
	}

	if dsn := os.Getenv("TEST_POSTGRES_URL"); dsn != "" {
		runLivePostgresRoundTrip(t, dsn)
	}
}

// runLivePostgresRoundTrip executes real SQL CRUD against TEST_POSTGRES_URL when provided.
func runLivePostgresRoundTrip(t *testing.T, dsn string) {
	t.Helper()
	ctx := context.Background()
	ps, err := NewPostgresStore(ctx, PostgresConfig{DSN: dsn, CreateSchema: true})
	if err != nil {
		t.Fatalf("NewPostgresStore live: %v", err)
	}
	defer ps.Close()
	_ = ps.PutSession(ctx, &contract.SessionRecord{ID: "pg-test-1", UserID: "u1", State: map[string]any{"ok": true}})
	got, err := ps.GetSession(ctx, "pg-test-1")
	if err != nil || got == nil || got.State["ok"] != true {
		t.Fatalf("live Postgres GetSession failed: %+v err=%v", got, err)
	}
	_ = ps.DeleteSession(ctx, "pg-test-1")
}

// TestRedisHelpersAndFactoryFallback verifies Redis key/JSON helpers, client construction, and factory MemoryStore fallback.
func TestRedisHelpersAndFactoryFallback(t *testing.T) {
	rc := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	rs := NewRedisStoreWithClient(rc, "fused:")
	defer rs.Close()

	assertRedisKeysAndJSON(t, rs)
	assertFactoryFallbacks(t)
}

// assertRedisKeysAndJSON checks Redis key namespacing and JSON round-tripping.
func assertRedisKeysAndJSON(t *testing.T, rs *RedisStore) {
	t.Helper()
	if rs.sessionKey("s1") != "fused:session:s1" || rs.journalKey("s1") != "fused:journal:s1" || rs.indexKey("u1") != "fused:sessions:user:u1" {
		t.Fatalf("unexpected redis keys")
	}
	raw, err := encodeSessionJSON(&contract.SessionRecord{ID: "s1", UserID: "u1"})
	if err != nil {
		t.Fatalf("encodeSessionJSON: %v", err)
	}
	dec, err := decodeSessionJSON(raw)
	if err != nil || dec.ID != "s1" || dec.State == nil {
		t.Fatalf("decodeSessionJSON: %+v err=%v", dec, err)
	}
}

// assertFactoryFallbacks verifies NewSessionStore safely falls back to MemoryStore when DSN is absent.
func assertFactoryFallbacks(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	s1, err := NewSessionStore(ctx, nil)
	if err != nil {
		t.Fatalf("NewSessionStore nil: %v", err)
	}
	if _, ok := s1.(*MemoryStore); !ok {
		t.Fatalf("expected MemoryStore fallback for nil spec")
	}
	envName := "UNSET_STORAGE_DSN"
	s2, err := NewSessionStore(ctx, &agentir.StorageBackendSpec{Kind: "postgres", URLEnv: &envName})
	if err != nil {
		t.Fatalf("NewSessionStore unset env: %v", err)
	}
	if _, ok := s2.(*MemoryStore); !ok {
		t.Fatalf("expected MemoryStore fallback when DSN env is empty")
	}
}
