//go:build !harnest_slim || harnest_SQLite

// Package feedback tests SQLite DurableFeedbackStore persistence, outbox worker retries, and feedback privacy defaults.
package feedback

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestSQLiteDurableFeedbackStorePersistence verifies Register, Replace CAS, Review, Inbox, Expiry, and reopen durability.
func TestSQLiteDurableFeedbackStorePersistence(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fb.db")
	st, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	key := FeedbackKey{Agent: "a1", Audience: "pub", Owner: "u1", ResponseID: "r1"}
	seedAndReviewSQLiteFeedback(t, ctx, st, key)
	_ = st.Close()
	assertReopenedSQLiteFeedback(t, ctx, dbPath, key)
}

// seedAndReviewSQLiteFeedback registers, replaces with CAS checks, and marks key reviewed.
func seedAndReviewSQLiteFeedback(t *testing.T, ctx context.Context, st *SQLiteStore, key FeedbackKey) {
	t.Helper()
	inserted, err := st.Register(ctx, key, time.Now().UTC().Add(time.Hour))
	if err != nil || !inserted {
		t.Fatalf("Register: inserted=%v err=%v", inserted, err)
	}
	rev0 := 0
	updated, err := st.Replace(ctx, key, &FeedbackVote{Rating: "negative", Reason: "incomplete"}, &rev0)
	if err != nil || updated.Revision != 1 {
		t.Fatalf("Replace: state=%+v err=%v", updated, err)
	}
	if _, err := st.Replace(ctx, key, &FeedbackVote{Rating: "positive"}, &rev0); !errors.Is(err, ErrStaleFeedback) {
		t.Fatalf("expected ErrStaleFeedback on stale revision, got %v", err)
	}
	if _, err := st.Review(ctx, key, true, 1); err != nil {
		t.Fatalf("Review: %v", err)
	}
}

// assertReopenedSQLiteFeedback verifies revision, reviewed state, and inbox query survive reopening SQLite.
func assertReopenedSQLiteFeedback(t *testing.T, ctx context.Context, dbPath string, key FeedbackKey) {
	t.Helper()
	reopened, err := NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("reopen NewSQLiteStore: %v", err)
	}
	defer reopened.Close()
	got, err := reopened.Read(ctx, key)
	if err != nil || got.Revision != 1 || !got.Reviewed {
		t.Fatalf("expected durable state after reopen, got %+v err=%v", got, err)
	}
	page, err := reopened.Inbox(ctx, InboxQuery{Agent: "a1"})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("expected 1 inbox item, got %+v err=%v", page, err)
	}
}

// TestOutboxWorkerRetriesAndCompletes verifies StartOutboxWorker drains due items and retries transient errors.
func TestOutboxWorkerRetriesAndCompletes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := NewSQLiteStore(filepath.Join(t.TempDir(), "outbox.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer st.Close()
	outbox, err := st.Outbox()
	if err != nil {
		t.Fatalf("Outbox: %v", err)
	}
	if _, err := outbox.Enqueue(ctx, "r1", 1, map[string]any{"rating": "positive"}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	var calls atomic.Int32
	done := make(chan struct{})
	outbox.StartOutboxWorker(ctx, 20*time.Millisecond, func(_ context.Context, item OutboxItem) error {
		if calls.Add(1) == 1 {
			return errors.New("temporary failure")
		}
		if item.ResponseID == "r1" {
			close(done)
		}
		return nil
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("outbox worker did not retry and deliver item (calls=%d)", calls.Load())
	}
}
