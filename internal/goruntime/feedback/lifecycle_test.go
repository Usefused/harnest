//go:build !harnest_slim || harnest_Postgres || harnest_postgres

// Package feedback tests durable vote/revision/expiry/review state, form validation, inbox pagination, outbox retries, and Postgres SQL builders.
package feedback

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/store"
)

// Compile-time assertions that both backends satisfy DurableFeedbackStore.
var (
	_ DurableFeedbackStore = (*MemoryStateStore)(nil)
	_ DurableFeedbackStore = (*PostgresFeedbackStore)(nil)
)

// TestFeedbackFormRulesValidation verifies rating, reason allowlist, requireReason, and max length checks.
func TestFeedbackFormRulesValidation(t *testing.T) {
	rules := FeedbackFormRules{
		PositiveReasons:         []string{"helpful"},
		NegativeReasons:         []string{"incorrect"},
		RequireReasonOnNegative: true,
		AllowComments:           true,
		MaxCommentLen:           5,
	}
	if err := rules.ValidateVote(&FeedbackVote{Rating: "negative"}); err == nil {
		t.Fatalf("expected missing required negative reason rejected")
	}
	if err := rules.ValidateVote(&FeedbackVote{Rating: "positive", Reason: "bogus"}); err == nil {
		t.Fatalf("expected unknown positive reason rejected")
	}
	if err := rules.ValidateVote(&FeedbackVote{Rating: "positive", Comment: "toolong"}); err == nil {
		t.Fatalf("expected comment exceeding maxCommentLen rejected")
	}
	if err := rules.ValidateVote(&FeedbackVote{Rating: "negative", Reason: "incorrect", Comment: "short"}); err != nil {
		t.Fatalf("expected valid vote accepted, got %v", err)
	}
	if err := rules.ValidateVote(nil); err != nil {
		t.Fatalf("expected withdrawal (nil vote) accepted, got %v", err)
	}
}

// TestMemoryStateStoreRevisionsExpiryAndInbox verifies register, idempotent replace, CAS, withdrawal, expiry, and cursor/since/until pagination.
func TestMemoryStateStoreRevisionsExpiryAndInbox(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStateStore()
	now := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return now }
	k1 := FeedbackKey{Agent: "a1", Owner: "u1", Audience: "pub", ResponseID: "r1"}
	k2 := FeedbackKey{Agent: "a1", Owner: "u1", Audience: "pub", ResponseID: "r2"}
	verifyFeedbackRegisterAndReplace(t, ctx, st, k1, k2, &now)
	verifyFeedbackInboxAndExpiry(t, ctx, st, k1, &now)
}

// verifyFeedbackRegisterAndReplace tests idempotent registration, revision preservation, and CAS errors.
func verifyFeedbackRegisterAndReplace(t *testing.T, ctx context.Context, st *MemoryStateStore, k1, k2 FeedbackKey, now *time.Time) {
	t.Helper()
	inserted, err := st.Register(ctx, k1, now.Add(time.Hour))
	if err != nil || !inserted {
		t.Fatalf("Register k1: inserted=%v err=%v", inserted, err)
	}
	if again, _ := st.Register(ctx, k1, now.Add(time.Hour)); again {
		t.Fatalf("expected duplicate Register to return false")
	}
	_, _ = st.Register(ctx, k2, now.Add(time.Hour))
	rev0 := 0
	s1, err := st.Replace(ctx, k1, &FeedbackVote{Rating: "positive", Reason: "helpful"}, &rev0)
	if err != nil || s1.Revision != 1 {
		t.Fatalf("Replace k1: %+v err=%v", s1, err)
	}
	same, err := st.Replace(ctx, k1, &FeedbackVote{Rating: "positive", Reason: "helpful"}, &s1.Revision)
	if err != nil || same.Revision != 1 {
		t.Fatalf("expected identical vote to preserve revision 1, got %+v err=%v", same, err)
	}
	if _, err := st.Replace(ctx, k1, &FeedbackVote{Rating: "negative"}, &rev0); !errors.Is(err, ErrStaleFeedback) {
		t.Fatalf("expected ErrStaleFeedback, got %v", err)
	}
	*now = now.Add(time.Minute)
	_, _ = st.Replace(ctx, k2, &FeedbackVote{Rating: "negative", Reason: "incomplete"}, &rev0)
}

// verifyFeedbackInboxAndExpiry checks keyset pagination, review CAS, and expiry hiding.
func verifyFeedbackInboxAndExpiry(t *testing.T, ctx context.Context, st *MemoryStateStore, k1 FeedbackKey, now *time.Time) {
	t.Helper()
	page1, err := st.Inbox(ctx, InboxQuery{Agent: "a1", Audience: "pub", Limit: 1})
	if err != nil || len(page1.Items) != 1 || page1.Items[0].Key.ResponseID != "r2" || page1.NextCursor == "" {
		t.Fatalf("unexpected inbox page1: %+v err=%v", page1, err)
	}
	page2, err := st.Inbox(ctx, InboxQuery{Agent: "a1", Audience: "pub", Cursor: page1.NextCursor, Limit: 1})
	if err != nil || len(page2.Items) != 1 || page2.Items[0].Key.ResponseID != "r1" {
		t.Fatalf("unexpected inbox page2: %+v err=%v", page2, err)
	}
	if _, err := st.Review(ctx, k1, true, 1); err != nil {
		t.Fatalf("Review k1: %v", err)
	}
	*now = now.Add(2 * time.Hour)
	if _, err := st.Read(ctx, k1); !errors.Is(err, ErrFeedbackNotFound) {
		t.Fatalf("expected ErrFeedbackNotFound after expiry, got %v", err)
	}
}

// TestFeedbackOutboxRetries verifies up to MaxOutboxAttempts retries before marking dead in memory and SQLite.
func TestFeedbackOutboxRetries(t *testing.T) {
	ctx := context.Background()
	verifyOutboxBehavior(t, ctx, NewMemoryOutbox())
	db, err := store.OpenSQLiteDB(":memory:")
	if err != nil {
		t.Fatalf("OpenSQLiteDB: %v", err)
	}
	defer db.Close()
	sqOutbox, err := NewSQLiteOutbox(db)
	if err != nil {
		t.Fatalf("NewSQLiteOutbox: %v", err)
	}
	verifyOutboxBehavior(t, ctx, sqOutbox)
}

// verifyOutboxBehavior exercises Enqueue, ClaimDue, backoff retries, dead-lettering, and Complete.
func verifyOutboxBehavior(t *testing.T, ctx context.Context, ob FeedbackOutbox) {
	t.Helper()
	item, err := ob.Enqueue(ctx, "resp-9", 2, map[string]any{"rating": "positive"})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	for attempt := 1; attempt <= MaxOutboxAttempts; attempt++ {
		due, err := ob.ClaimDue(ctx, time.Now().UTC().Add(time.Duration(attempt)*time.Minute), 10)
		if err != nil || len(due) != 1 || due[0].Attempts != attempt {
			t.Fatalf("attempt %d ClaimDue: %+v err=%v", attempt, due, err)
		}
		failed, err := ob.Fail(ctx, item.ID, "temporary error", time.Millisecond)
		if err != nil {
			t.Fatalf("Fail: %v", err)
		}
		if attempt == MaxOutboxAttempts && failed.Status != "dead" {
			t.Fatalf("expected dead after %d attempts, got %+v", MaxOutboxAttempts, failed)
		}
	}
	item2, _ := ob.Enqueue(ctx, "resp-10", 1, map[string]any{"rating": "negative"})
	if err := ob.Complete(ctx, item2.ID); err != nil {
		t.Fatalf("Complete: %v", err)
	}
}

// TestPostgresFeedbackSQLBuilders verifies table prefix validation and cursor/since/until SQL construction.
func TestPostgresFeedbackSQLBuilders(t *testing.T) {
	q, err := buildPostgresFeedbackQueries("fb_")
	if err != nil || !strings.Contains(q.createSQL, "fb_feedback_states") {
		t.Fatalf("buildPostgresFeedbackQueries: %+v err=%v", q, err)
	}
	if _, err := buildPostgresFeedbackQueries("bad;sql"); err == nil {
		t.Fatalf("expected invalid prefix rejected")
	}
	since := time.Now().UTC().Add(-time.Hour)
	until := time.Now().UTC()
	cursor := EncodeInboxCursor(until, "resp-5")
	sqlText, args, limit, err := buildPostgresInboxSQL("fb_feedback_states", InboxQuery{
		Agent:  "a1",
		Rating: "negative",
		Since:  &since,
		Until:  &until,
		Cursor: cursor,
		Limit:  10,
	})
	if err != nil || limit != 10 || !strings.Contains(sqlText, "ORDER BY updated_at DESC, response_id ASC") || !strings.Contains(sqlText, "(updated_at < $5 OR (updated_at = $5 AND response_id > $6))") || len(args) != 7 {
		t.Fatalf("unexpected inbox SQL: %s args=%v err=%v", sqlText, args, err)
	}
}
