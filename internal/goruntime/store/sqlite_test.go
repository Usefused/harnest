// Package store tests SQLite session persistence, KV memory backends, and custom store dispatch.
package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestSQLiteSessionStorePersistsAcrossReopen verifies WAL SQLite CRUD, journals, and reopen durability.
func TestSQLiteSessionStorePersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nested", "sessions.db")

	s1, err := NewSessionStore(ctx, &agentir.StorageBackendSpec{Kind: "sqlite", Path: &dbPath})
	if err != nil {
		t.Fatalf("NewSessionStore sqlite: %v", err)
	}
	sqlStore, ok := s1.(*SQLiteStore)
	if !ok {
		t.Fatalf("expected *SQLiteStore, got %T", s1)
	}
	rec := &contract.SessionRecord{
		ID:         "s1",
		UserID:     "alice",
		Messages:   []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hello"}}}},
		State:      map[string]any{"count": float64(3)},
		Checkpoint: &contract.SuspendInfo{Reason: "approval", ContinuationID: "cont-1"},
	}
	if err := sqlStore.PutSession(ctx, rec); err != nil {
		t.Fatalf("PutSession: %v", err)
	}
	if err := sqlStore.PutSession(ctx, &contract.SessionRecord{ID: "s2", UserID: "bob"}); err != nil {
		t.Fatalf("PutSession s2: %v", err)
	}
	if err := sqlStore.PutJournal(ctx, "s1", "step:1", map[string]any{"done": true}); err != nil {
		t.Fatalf("PutJournal: %v", err)
	}
	if err := sqlStore.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("reopen NewSQLiteStore: %v", err)
	}
	defer reopened.Close()
	assertReopenedSQLiteSession(t, ctx, reopened)
}

// assertReopenedSQLiteSession checks that sessions, checkpoints, user filters, and journals survive reopen.
func assertReopenedSQLiteSession(t *testing.T, ctx context.Context, s *SQLiteStore) {
	t.Helper()
	got, err := s.GetSession(ctx, "s1")
	if err != nil || got == nil || got.UserID != "alice" {
		t.Fatalf("unexpected reopened session: %+v err=%v", got, err)
	}
	if got.Checkpoint == nil || got.Checkpoint.ContinuationID != "cont-1" {
		t.Fatalf("unexpected reopened checkpoint: %+v", got.Checkpoint)
	}
	assertReopenedSQLiteFiltersAndJournal(t, ctx, s)
}

// assertReopenedSQLiteFiltersAndJournal verifies user filtering, journal persistence, and delete cascade.
func assertReopenedSQLiteFiltersAndJournal(t *testing.T, ctx context.Context, s *SQLiteStore) {
	t.Helper()
	alice, err := s.ListSessions(ctx, "alice")
	if err != nil || len(alice) != 1 || alice[0].ID != "s1" {
		t.Fatalf("unexpected ListSessions(alice): %+v err=%v", alice, err)
	}
	val, found, err := s.GetJournal(ctx, "s1", "step:1")
	if err != nil || !found || val.(map[string]any)["done"] != true {
		t.Fatalf("unexpected reopened journal: %v found=%v err=%v", val, found, err)
	}
	if err := s.DeleteSession(ctx, "s1"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, found, _ := s.GetJournal(ctx, "s1", "step:1"); found {
		t.Fatalf("expected journal entries deleted with session")
	}
}

// TestMemoryKVBackends verifies in-memory and SQLite KV stores, prefix escaping, limits, and reopen durability.
func TestMemoryKVBackends(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryKVStore()
	runMemoryKVSuite(t, ctx, mem)

	dbPath := filepath.Join(t.TempDir(), "mem.db")
	sq, err := NewSQLiteMemoryKVStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteMemoryKVStore: %v", err)
	}
	runMemoryKVSuite(t, ctx, sq)
	if err := sq.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := NewSQLiteMemoryKVStore(dbPath)
	if err != nil {
		t.Fatalf("reopen NewSQLiteMemoryKVStore: %v", err)
	}
	defer reopened.Close()
	val, ok, err := reopened.Get(ctx, "tenant-a", "pref_100%_exact")
	if err != nil || !ok || val != "yes" {
		t.Fatalf("expected persisted KV entry after reopen, got %v ok=%v err=%v", val, ok, err)
	}
}

// runMemoryKVSuite executes shared CRUD, scope isolation, wildcard prefix escaping, and limit checks.
func runMemoryKVSuite(t *testing.T, ctx context.Context, ms contract.MemoryStore) {
	t.Helper()
	_ = ms.Put(ctx, "tenant-a", "pref:a", 1)
	_ = ms.Put(ctx, "tenant-a", "pref:b", 2)
	_ = ms.Put(ctx, "tenant-a", "pref_100%_exact", "yes")
	_ = ms.Put(ctx, "tenant-a", "prefX100Z_other", "no")
	_ = ms.Put(ctx, "tenant-b", "pref:a", 99)

	res, err := ms.Search(ctx, "tenant-a", "pref:", 1)
	if err != nil || len(res) != 1 || res["pref:a"] == nil {
		t.Fatalf("unexpected prefix+limit search: %+v err=%v", res, err)
	}
	exact, err := ms.Search(ctx, "tenant-a", "pref_100%", 10)
	if err != nil || len(exact) != 1 || exact["pref_100%_exact"] != "yes" {
		t.Fatalf("expected LIKE wildcard escaping to match exact key, got %+v err=%v", exact, err)
	}
	if err := ms.Delete(ctx, "tenant-a", "pref:b"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok, _ := ms.Get(ctx, "tenant-a", "pref:b"); ok {
		t.Fatalf("expected pref:b deleted")
	}
}

// TestCustomStoreRegistry verifies registration, dynamic dispatch, MemoryStore adapter, and error paths.
func TestCustomStoreRegistry(t *testing.T) {
	ctx := context.Background()
	reg := NewCustomStoreRegistry()
	if err := reg.RegisterMemoryStore("facts", NewMemoryKVStore()); err != nil {
		t.Fatalf("RegisterMemoryStore: %v", err)
	}
	if !reg.Has("facts") || len(reg.List()) != 1 {
		t.Fatalf("expected facts registered, got %v", reg.List())
	}
	if _, err := reg.Call(ctx, "facts", "put", map[string]any{"scope": "u1", "key": "city", "value": "NYC"}); err != nil {
		t.Fatalf("Call put: %v", err)
	}
	out, err := reg.Call(ctx, "facts", "get", map[string]any{"scope": "u1", "key": "city"})
	if err != nil {
		t.Fatalf("Call get: %v", err)
	}
	m := out.(map[string]any)
	if m["found"] != true || m["value"] != "NYC" {
		t.Fatalf("unexpected custom get result: %+v", m)
	}
	if _, err := reg.Call(ctx, "missing", "get", nil); err == nil {
		t.Fatalf("expected error calling unregistered store")
	}
	if _, err := reg.Call(ctx, "facts", "unknown", nil); err == nil {
		t.Fatalf("expected error calling unsupported method")
	}
	verifyProgrammaticCustomStore(t, ctx, reg)
}

// echoCustomStore implements contract.CustomStore for testing RegisterCustomStore dispatch.
type echoCustomStore struct{}

// Call echoes method and args back to the caller.
func (echoCustomStore) Call(_ context.Context, method string, args map[string]any) (any, error) {
	return map[string]any{"method": method, "id": args["id"]}, nil
}

// verifyProgrammaticCustomStore verifies RegisterCustomStore dispatches Call to contract.CustomStore.
func verifyProgrammaticCustomStore(t *testing.T, ctx context.Context, reg *CustomStoreRegistry) {
	t.Helper()
	if err := reg.RegisterCustomStore("crm", echoCustomStore{}); err != nil {
		t.Fatalf("RegisterCustomStore: %v", err)
	}
	got, err := reg.Call(ctx, "crm", "lookup_ticket", map[string]any{"id": "T-99"})
	if err != nil {
		t.Fatalf("Call crm: %v", err)
	}
	resMap := got.(map[string]any)
	if resMap["method"] != "lookup_ticket" || resMap["id"] != "T-99" {
		t.Fatalf("unexpected CustomStore result: %+v", resMap)
	}
}

// TestSessionPolicyTTLProtectedKeysAndLegacySQLiteUpgrade verifies ServerState, Hidden, TTL expiry, StripProtectedStateKeys, and SQLite ALTER TABLE upgrade.
func TestSessionPolicyTTLProtectedKeysAndLegacySQLiteUpgrade(t *testing.T) {
	stripped := StripProtectedStateKeys(map[string]any{
		"_verified_surface": "forged",
		"public_key":        "allowed",
	}, []string{"_verified_surface"})
	// Ensure protected keys are removed without mutating allowed keys.
	if _, leaked := stripped["_verified_surface"]; leaked || stripped["public_key"] != "allowed" {
		t.Fatalf("unexpected StripProtectedStateKeys output: %+v", stripped)
	}

	ctx := context.Background()
	verifySessionPolicyBackend(t, ctx, NewMemoryStore())

	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	createLegacySixColumnSQLiteDB(t, dbPath)
	upgraded, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("upgrade legacy SQLite DB: %v", err)
	}
	defer upgraded.Close()
	oldRec, err := upgraded.GetSession(ctx, "legacy_1")
	if err != nil || oldRec == nil || oldRec.State["legacy"] != true {
		t.Fatalf("expected legacy row preserved across schema upgrade, got %+v err=%v", oldRec, err)
	}
	verifySessionPolicyBackend(t, ctx, upgraded)
}

// createLegacySixColumnSQLiteDB seeds a pre-policy 6-column sessions table to test ALTER TABLE migrations.
func createLegacySixColumnSQLiteDB(t *testing.T, dbPath string) {
	t.Helper()
	db, err := OpenSQLiteDB(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLiteDB legacy: %v", err)
	}
	defer db.Close()
	_, err = db.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL DEFAULT '',
			messages_json TEXT NOT NULL,
			state_json TEXT NOT NULL,
			checkpoint_json TEXT,
			updated_at TEXT NOT NULL
		);
		INSERT INTO sessions (id, user_id, messages_json, state_json, updated_at)
		VALUES ('legacy_1', 'alice', '[]', '{"legacy":true}', '2026-01-01T00:00:00Z');
	`)
	if err != nil {
		t.Fatalf("seed legacy sessions table: %v", err)
	}
}

// verifySessionPolicyBackend tests ServerState, Hidden, Metadata, CreatedAt/UpdatedAt, and idle TTL expiry on a SessionStore.
func verifySessionPolicyBackend(t *testing.T, ctx context.Context, st contract.SessionStore) {
	t.Helper()
	ttl := 0.05 // 50ms
	rec := &contract.SessionRecord{
		ID:          "pol_1",
		UserID:      "u_pol",
		State:       map[string]any{"pub": "1"},
		ServerState: map[string]any{"secret_surface": "gateway"},
		Metadata:    map[string]any{"env": "prod"},
		Hidden:      true,
		TTLSeconds:  &ttl,
	}
	if err := st.PutSession(ctx, rec); err != nil {
		t.Fatalf("PutSession policy record: %v", err)
	}
	got, err := st.GetSession(ctx, "pol_1")
	if err != nil || got == nil {
		t.Fatalf("GetSession active policy record: %+v err=%v", got, err)
	}
	assertActivePolicyFields(t, got)
	assertExpiredSessionEvicted(t, ctx, st)
}

// assertActivePolicyFields checks round-tripped Hidden, ServerState, Metadata, and stamped timestamps.
func assertActivePolicyFields(t *testing.T, got *contract.SessionRecord) {
	t.Helper()
	if !got.Hidden || got.ServerState["secret_surface"] != "gateway" || got.Metadata["env"] != "prod" {
		t.Fatalf("unexpected round-tripped policy metadata: %+v", got)
	}
	if got.ExpiresAt == nil || got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Fatalf("expected stamped timestamps and expiry, got %+v", got)
	}
}

// assertExpiredSessionEvicted waits past the 50ms TTL and confirms GetSession and ListSessions omit the expired record.
func assertExpiredSessionEvicted(t *testing.T, ctx context.Context, st contract.SessionStore) {
	t.Helper()
	time.Sleep(80 * time.Millisecond)
	expired, err := st.GetSession(ctx, "pol_1")
	if err != nil || expired != nil {
		t.Fatalf("expected nil, nil after idle TTL expiry, got %+v err=%v", expired, err)
	}
	list, err := st.ListSessions(ctx, "u_pol")
	if err != nil || len(list) != 0 {
		t.Fatalf("expected expired session omitted from ListSessions, got %+v err=%v", list, err)
	}
}
