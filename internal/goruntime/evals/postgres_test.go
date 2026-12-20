//go:build !harnest_slim || harnest_Postgres || harnest_postgres

// Package evals tests PostgreSQL SQL query builders, prefix validation, and metadata helpers.
package evals

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time assertion that PostgresEvalStore satisfies contract.EvalCaptureStore.
var _ contract.EvalCaptureStore = (*PostgresEvalStore)(nil)

// TestBuildPostgresEvalQueries verifies default/custom prefixes and SQL injection rejection.
func TestBuildPostgresEvalQueries(t *testing.T) {
	def, err := buildPostgresEvalQueries("")
	if err != nil {
		t.Fatalf("expected default prefix valid, got %v", err)
	}
	if def.table != "harnest_eval_captures" || !strings.Contains(def.createSQL, "CREATE TABLE IF NOT EXISTS harnest_eval_captures") {
		t.Fatalf("unexpected default queries: %+v", def)
	}
	custom, err := buildPostgresEvalQueries("ev_")
	if err != nil {
		t.Fatalf("expected custom prefix valid, got %v", err)
	}
	for _, stmt := range []string{custom.createSQL, custom.save, custom.get, custom.list} {
		if !strings.Contains(stmt, "ev_eval_captures") {
			t.Fatalf("expected custom table name in SQL: %s", stmt)
		}
	}
	// Invalid identifiers must be rejected before interpolating table names into DDL/CRUD SQL.
	for _, bad := range []string{"bad;sql", "1leading", "has-dash", "space here"} {
		if _, err := buildPostgresEvalQueries(bad); err == nil {
			t.Fatalf("expected invalid prefix %q rejected", bad)
		}
	}
}

// TestBuildPostgresEvalListSQL verifies optional filter clauses, composite keyset cursor, ordering, and error wrapping.
func TestBuildPostgresEvalListSQL(t *testing.T) {
	baseSQL, baseArgs, err := buildPostgresEvalListSQL("ev_eval_captures", EvalListFilter{})
	if err != nil || strings.Contains(baseSQL, "WHERE") || strings.Contains(baseSQL, "LIMIT") || len(baseArgs) != 0 {
		t.Fatalf("expected unfiltered SQL without WHERE/LIMIT, got %s args=%v err=%v", baseSQL, baseArgs, err)
	}
	ts := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	cursor := encodeEvalCursor(ts, "cap-10")
	filteredSQL, filteredArgs, err := buildPostgresEvalListSQL("ev_eval_captures", EvalListFilter{
		Configuration: "prod",
		PolicyVersion: "v2",
		Cursor:        cursor,
		Limit:         25,
	})
	if err != nil {
		t.Fatalf("unexpected error building filtered SQL: %v", err)
	}
	wantFrags := []string{
		"configuration = $1",
		"policy_version = $2",
		"(created_at < $3 OR (created_at = $3 AND id > $4))",
		"ORDER BY created_at DESC, id ASC",
		"LIMIT $5",
	}
	for _, frag := range wantFrags {
		if !strings.Contains(filteredSQL, frag) {
			t.Fatalf("missing %q in SQL: %s", frag, filteredSQL)
		}
	}
	assertSliceEqual(t, filteredArgs, []any{"prod", "v2", ts, "cap-10", 25})
	if _, _, err := buildPostgresEvalListSQL("ev_eval_captures", EvalListFilter{Cursor: "bad-cursor"}); !errors.Is(err, contract.ErrInvalidCursor) {
		t.Fatalf("expected contract.ErrInvalidCursor for bad postgres cursor, got %v", err)
	}
}

// assertSliceEqual verifies length and element equality for parameterized SQL argument lists.
func assertSliceEqual(t *testing.T, got, want []any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("unexpected arg count: got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("arg[%d] mismatch: got %v want %v", i, got[i], want[i])
		}
	}
}

// TestNewPostgresEvalStoreValidationAndMetaHelper verifies DSN/prefix checks and metadata fallback parsing.
func TestNewPostgresEvalStoreValidationAndMetaHelper(t *testing.T) {
	if _, err := NewPostgresEvalStore(context.Background(), PostgresEvalConfig{DSN: "   "}); err == nil {
		t.Fatalf("expected empty DSN rejected")
	}
	if _, err := NewPostgresEvalStore(context.Background(), PostgresEvalConfig{DSN: "postgres://localhost/db", TablePrefix: "bad;"}); err == nil {
		t.Fatalf("expected invalid prefix rejected")
	}
	meta := map[string]any{
		"ok":    "  v3  ",
		"blank": "   ",
		"num":   42,
	}
	if got := extractMetaString(meta, "ok", "v1"); got != "v3" {
		t.Fatalf("expected trimmed string v3, got %q", got)
	}
	for _, key := range []string{"blank", "num", "missing"} {
		if got := extractMetaString(meta, key, "v1"); got != "v1" {
			t.Fatalf("expected fallback v1 for key %q, got %q", key, got)
		}
	}
}
