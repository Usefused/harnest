//go:build harnest_Postgres || harnest_postgres

// Package store tests opt-in PostgreSQL SessionStore DDL, column encoding, and optional live round-trips.
package store

import (
	"context"
	"os"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time check that PostgresStore implements contract.SessionStore when Postgres is linked.
var _ contract.SessionStore = (*PostgresStore)(nil)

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
	assertSessionRevisions(t, ps, ps)
	_ = ps.PutSession(ctx, &contract.SessionRecord{ID: "pg-test-1", UserID: "u1", State: map[string]any{"ok": true}})
	got, err := ps.GetSession(ctx, "pg-test-1")
	if err != nil || got == nil || got.State["ok"] != true {
		t.Fatalf("live Postgres GetSession failed: %+v err=%v", got, err)
	}
	_ = ps.DeleteSession(ctx, "pg-test-1")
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
