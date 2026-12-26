//go:build harnest_Postgres || harnest_postgres

// Tests scores and the daily limit on a real PostgreSQL server.
package evals

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestPostgresHoldsScores needs TEST_POSTGRES_URL, the address of a server for testing.
func TestPostgresHoldsScores(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_URL")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	stores := startPostgresServers(t, dsn)
	assertScoreReplacesReason(t, stores[0], stores[1])
	assertSharedLimit(t, stores[0], stores[1])
}

// assertScoreReplacesReason saves a failure and then the late score of the same run on one server, and reads them on another.
func assertScoreReplacesReason(t *testing.T, first, second *PostgresEvalStore) {
	t.Helper()
	ctx := context.Background()
	missing := contract.EvalCaptureRecord{ID: "eval_r1", ResponseID: "r1", Outcome: "completed", CreatedAt: time.Now().UTC(),
		Metadata: map[string]any{"status": "error", "detail": "the evaluator failed"}}
	scored := missing
	scored.Scores, scored.Metadata = map[string]any{"polite": 1.0}, map[string]any{"status": "scored", "versions": map[string]any{"polite": "v7"}}
	for _, rec := range []contract.EvalCaptureRecord{missing, scored} {
		if err := first.Save(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	records, err := second.List(ctx, 10)
	if err != nil || len(records) != 1 || records[0].Scores["polite"] != 1.0 || records[0].Metadata["status"] != "scored" || records[0].Metadata["detail"] != nil {
		t.Fatalf("records: %+v %v", records, err)
	}
	if rec, err := second.Get(ctx, "eval_none"); rec != nil || err != nil {
		t.Fatalf("a missing record: %+v %v", rec, err)
	}
}

// startPostgresServers opens the store eight times at once on an empty database, and removes its tables afterwards.
func startPostgresServers(t *testing.T, dsn string) []*PostgresEvalStore {
	t.Helper()
	ctx := context.Background()
	prefix := fmt.Sprintf("evt%d_", time.Now().UnixNano())
	t.Cleanup(func() { dropEvalTables(t, dsn, prefix) })
	stores := make([]*PostgresEvalStore, 8)
	var wg sync.WaitGroup
	for i := range stores {
		wg.Go(func() {
			var err error
			if stores[i], err = NewPostgresEvalStore(ctx, PostgresEvalConfig{DSN: dsn, TablePrefix: prefix, CreateSchema: true}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	return stores
}

// dropEvalTables removes the tables of one test.
func dropEvalTables(t *testing.T, dsn, prefix string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "DROP TABLE IF EXISTS "+prefix+"eval_captures, "+prefix+"eval_daily_calls"); err != nil {
		t.Error(err)
	}
}
