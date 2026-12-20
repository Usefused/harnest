//go:build !harnest_slim || harnest_SQLite

// Package feedback tests memory and SQLite feedback persistence and datastore-side filtering.
package feedback

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time assertions that both backends satisfy contract.FeedbackStore.
var (
	_ contract.FeedbackStore = (*MemoryStore)(nil)
	_ contract.FeedbackStore = (*SQLiteStore)(nil)
)

// TestFeedbackStoresFilterAndPersist verifies predicates, pagination, and SQLite reopen durability.
func TestFeedbackStoresFilterAndPersist(t *testing.T) {
	runFeedbackSuite(t, NewMemoryStore())

	dbPath := filepath.Join(t.TempDir(), "feedback.db")
	sq, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	runFeedbackSuite(t, sq)
	if err := sq.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("reopen NewSQLiteStore: %v", err)
	}
	defer reopened.Close()
	rows, err := reopened.Query(context.Background(), contract.FeedbackQuery{ResponseID: "resp-1", SessionID: "sess-a", UserID: "alice"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("expected 2 persisted feedback records after reopen, got %+v err=%v", rows, err)
	}
}

// runFeedbackSuite validates Save defaults and ResponseID/SessionID/UserID/Limit/Offset filtering.
func runFeedbackSuite(t *testing.T, fs contract.FeedbackStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	saved, err := fs.Save(ctx, contract.FeedbackRecord{ResponseID: "resp-1", SessionID: "sess-a", UserID: "alice", Vote: "up", CreatedAt: now})
	if err != nil || saved.ID == "" {
		t.Fatalf("Save 1: %+v err=%v", saved, err)
	}
	_, _ = fs.Save(ctx, contract.FeedbackRecord{ResponseID: "resp-1", SessionID: "sess-a", UserID: "alice", Vote: "down", CreatedAt: now.Add(time.Second)})
	_, _ = fs.Save(ctx, contract.FeedbackRecord{ResponseID: "resp-2", SessionID: "sess-b", UserID: "bob", Vote: "up", CreatedAt: now.Add(2 * time.Second)})

	page, err := fs.Query(ctx, contract.FeedbackQuery{SessionID: "sess-a", UserID: "alice", Limit: 1, Offset: 1})
	if err != nil || len(page) != 1 || page[0].Vote != "up" {
		t.Fatalf("unexpected paged query result: %+v err=%v", page, err)
	}
	if _, err := fs.Save(ctx, contract.FeedbackRecord{Vote: "up"}); err == nil {
		t.Fatalf("expected validation error for missing response_id")
	}
}
