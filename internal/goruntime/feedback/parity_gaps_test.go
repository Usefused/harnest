// File parity_gaps_test.go verifies the feedback typed-structure additions
// (Reason, FeedbackEvent, FeedbackFailure, FeedbackDelivery) and inbox cohort totals.
package feedback

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestGapFeedbackReasonValidation verifies reason code/label validation and defaults.
func TestGapFeedbackReasonValidation(t *testing.T) {
	valid := []Reason{
		{Code: "helpful", Label: "Helpful"},
		{Code: "resolved_issue-2", Label: "Resolved issue"},
	}
	if err := ValidateReasons(valid); err != nil {
		t.Fatalf("valid reasons rejected: %v", err)
	}
	if err := ValidateReasons(DefaultPositiveReasons()); err != nil {
		t.Fatalf("default positive reasons invalid: %v", err)
	}
	if err := ValidateReasons(DefaultNegativeReasons()); err != nil {
		t.Fatalf("default negative reasons invalid: %v", err)
	}
	if err := (Reason{Code: "Bad Code", Label: "x"}).Validate(); err == nil {
		t.Fatalf("expected invalid code rejection")
	}
	if err := (Reason{Code: "ok", Label: "   "}).Validate(); err == nil {
		t.Fatalf("expected blank label rejection")
	}
	if err := (Reason{Code: "ok", Label: strings.Repeat("x", 201)}).Validate(); err == nil {
		t.Fatalf("expected overlong label rejection")
	}
	if err := ValidateReasons([]Reason{{Code: "dup", Label: "a"}, {Code: "dup", Label: "b"}}); err == nil {
		t.Fatalf("expected duplicate code rejection")
	}
	if len(DefaultPositiveReasons()) == 0 || len(DefaultNegativeReasons()) == 0 {
		t.Fatalf("expected non-empty default reasons")
	}
}

// TestGapFeedbackEventAndFailure verifies typed event/delivery records and sanitized failures.
func TestGapFeedbackEventAndFailure(t *testing.T) {
	ev := FeedbackEvent{Kind: FeedbackEventCreated, Revision: 1, Rating: "positive", Reason: "helpful"}
	if ev.Kind != "created" {
		t.Fatalf("unexpected event kind %q", ev.Kind)
	}
	failure := NewFeedbackFailure(FeedbackFailureStore, errString("sensitive detail"))
	if failure.Phase != FeedbackFailureStore || failure.ErrorType == "" {
		t.Fatalf("unexpected failure: %+v", failure)
	}
	if strings.Contains(failure.ErrorType, "sensitive detail") {
		t.Fatalf("failure must not carry error text: %+v", failure)
	}
	if unknown := NewFeedbackFailure(FeedbackFailureAfter, nil); unknown.ErrorType == "" {
		t.Fatalf("expected placeholder error type for nil error")
	}
	delivery := FeedbackDelivery{
		Context:  FeedbackContext{Agent: "a", ResponseID: "r", EventID: "e", Attempt: 1},
		Event:    ev,
		Listener: "inbox",
		Lease:    "lease-1",
	}
	if delivery.Listener != "inbox" || delivery.Context.ResponseID != "r" {
		t.Fatalf("unexpected delivery: %+v", delivery)
	}
}

// errString is a minimal error type for sanitized failure tests.
type errString string

func (e errString) Error() string { return string(e) }

// seedCohortVotes registers three responses and casts one positive and one negative vote.
func seedCohortVotes(t *testing.T, ctx context.Context, st DurableFeedbackStore, now time.Time) (FeedbackKey, FeedbackKey) {
	t.Helper()
	k1 := FeedbackKey{Agent: "a1", Owner: "u1", Audience: "pub", ResponseID: "r1"}
	k2 := FeedbackKey{Agent: "a1", Owner: "u1", Audience: "pub", ResponseID: "r2"}
	k3 := FeedbackKey{Agent: "a1", Owner: "u1", Audience: "pub", ResponseID: "r3"}
	for _, k := range []FeedbackKey{k1, k2, k3} {
		if _, err := st.Register(ctx, k, now.Add(time.Hour)); err != nil {
			t.Fatalf("Register %s: %v", k.ResponseID, err)
		}
	}
	rev := 0
	if _, err := st.Replace(ctx, k1, &FeedbackVote{Rating: "positive", Reason: "helpful"}, &rev); err != nil {
		t.Fatalf("Replace k1: %v", err)
	}
	if _, err := st.Replace(ctx, k2, &FeedbackVote{Rating: "negative", Reason: "incomplete"}, &rev); err != nil {
		t.Fatalf("Replace k2: %v", err)
	}
	return k1, k2
}

// assertCohortTotals fails when page totals differ from the four expected counters.
func assertCohortTotals(t *testing.T, page InboxPage, eligible, positive, negative, pending int) {
	t.Helper()
	if page.Eligible != eligible || page.Positive != positive || page.Negative != negative || page.Pending != pending {
		t.Fatalf("cohort totals = eligible:%d positive:%d negative:%d pending:%d, want %d/%d/%d/%d",
			page.Eligible, page.Positive, page.Negative, page.Pending, eligible, positive, negative, pending)
	}
}

// assertFilteredCohort verifies rating filtering narrows items without changing cohort totals.
func assertFilteredCohort(t *testing.T, ctx context.Context, st *MemoryStateStore) {
	t.Helper()
	filtered, err := st.Inbox(ctx, InboxQuery{Agent: "a1", Audience: "pub", Rating: "negative", Limit: 25})
	if err != nil {
		t.Fatalf("filtered Inbox: %v", err)
	}
	if len(filtered.Items) != 1 || filtered.Items[0].Key.ResponseID != "r2" {
		t.Fatalf("filtered items = %+v", filtered.Items)
	}
	assertCohortTotals(t, filtered, 3, 1, 1, 1)
}

// assertMemoryReviewedPage verifies the full page after reviewing the positive vote.
func assertMemoryReviewedPage(t *testing.T, ctx context.Context, st *MemoryStateStore) {
	t.Helper()
	page, err := st.Inbox(ctx, InboxQuery{Agent: "a1", Audience: "pub", Limit: 25})
	if err != nil {
		t.Fatalf("Inbox after review: %v", err)
	}
	if page.More || page.NextCursor != "" {
		t.Fatalf("expected single full page without cursor, got %+v", page)
	}
	assertCohortTotals(t, page, 3, 1, 1, 1)
}

// TestGapInboxCohortTotals verifies More/Eligible/Positive/Negative/Pending cohort totals.
func TestGapInboxCohortTotals(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStateStore()
	now := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return now }
	k1, _ := seedCohortVotes(t, ctx, st, now)

	page, err := st.Inbox(ctx, InboxQuery{Agent: "a1", Audience: "pub", Limit: 1})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if len(page.Items) != 1 || !page.More || page.NextCursor == "" {
		t.Fatalf("page = %+v, want 1 item with More and cursor", page)
	}
	assertCohortTotals(t, page, 3, 1, 1, 2)

	// Reviewing a vote lowers pending without changing eligible or rating counts.
	if _, err := st.Review(ctx, k1, true, 1); err != nil {
		t.Fatalf("Review: %v", err)
	}
	assertMemoryReviewedPage(t, ctx, st)
	assertFilteredCohort(t, ctx, st)
}

// assertSQLiteReviewedPage verifies pagination and pending counts after a SQLite review.
func assertSQLiteReviewedPage(t *testing.T, ctx context.Context, st *SQLiteStore) {
	t.Helper()
	page, err := st.Inbox(ctx, InboxQuery{Agent: "a1", Audience: "pub", Limit: 1})
	if err != nil {
		t.Fatalf("Inbox after review: %v", err)
	}
	if !page.More || page.NextCursor == "" || page.Pending != 1 {
		t.Fatalf("sqlite reviewed page = %+v, want More, cursor, pending=1", page)
	}
}

// TestGapSQLiteInboxCohortTotals verifies the SQLite store reports the same inbox cohort totals.
func TestGapSQLiteInboxCohortTotals(t *testing.T) {
	ctx := context.Background()
	st, err := NewSQLiteStore(filepath.Join(t.TempDir(), "feedback.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer st.Close()
	k1, _ := seedCohortVotes(t, ctx, st, time.Now().UTC())

	page, err := st.Inbox(ctx, InboxQuery{Agent: "a1", Audience: "pub", Limit: 25})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if len(page.Items) != 2 || page.More {
		t.Fatalf("sqlite page = %+v, want 2 items without More", page)
	}
	assertCohortTotals(t, page, 3, 1, 1, 2)

	if _, err := st.Review(ctx, k1, true, 1); err != nil {
		t.Fatalf("Review: %v", err)
	}
	assertSQLiteReviewedPage(t, ctx, st)
}
