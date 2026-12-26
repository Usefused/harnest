// Package feedback implements DurableFeedbackStore persistence (revision, reviewed, expiry, and inbox) on SQLiteStore.
package feedback

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// sqliteFeedbackStateSchema creates the durable feedback state table supporting revisions, review, and expiry.
const sqliteFeedbackStateSchema = `
CREATE TABLE IF NOT EXISTS feedback_state (
	agent TEXT NOT NULL,
	audience TEXT NOT NULL DEFAULT '',
	owner TEXT NOT NULL,
	response_id TEXT NOT NULL,
	vote_json TEXT,
	revision INTEGER NOT NULL DEFAULT 0,
	reviewed INTEGER NOT NULL DEFAULT 0,
	expires_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (agent, audience, owner, response_id)
);
CREATE INDEX IF NOT EXISTS idx_feedback_state_inbox ON feedback_state(agent, audience, updated_at, response_id);
`

// Compile-time assertion that SQLiteStore satisfies DurableFeedbackStore.
var _ DurableFeedbackStore = (*SQLiteStore)(nil)

// nowUTC returns the store clock or current UTC timestamp.
func (s *SQLiteStore) nowUTC() time.Time {
	return time.Now().UTC()
}

// Register inserts a never-before-seen feedback slot in SQLite and returns whether a row was created.
func (s *SQLiteStore) Register(ctx context.Context, key FeedbackKey, expiresAt time.Time) (bool, error) {
	// Require a non-empty response identifier for durable feedback slots.
	if strings.TrimSpace(key.ResponseID) == "" {
		return false, fmt.Errorf("response_id must be non-empty")
	}
	res, err := s.db.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO feedback_state (agent, audience, owner, response_id, vote_json, revision, reviewed, expires_at, updated_at)
		 VALUES (?, ?, ?, ?, NULL, 0, 0, ?, ?)`,
		key.Agent, key.Audience, key.Owner, key.ResponseID,
		expiresAt.UTC().Format(time.RFC3339Nano),
		s.nowUTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return false, fmt.Errorf("sqlite register feedback state: %w", err)
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

// Read returns an unexpired FeedbackState from SQLite or ErrFeedbackNotFound.
func (s *SQLiteStore) Read(ctx context.Context, key FeedbackKey) (FeedbackState, error) {
	row := s.db.QueryRowContext(
		ctx,
		`SELECT agent, audience, owner, response_id, vote_json, revision, reviewed, expires_at, updated_at
		 FROM feedback_state WHERE agent = ? AND audience = ? AND owner = ? AND response_id = ?`,
		key.Agent, key.Audience, key.Owner, key.ResponseID,
	)
	st, err := scanFeedbackStateRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FeedbackState{}, ErrFeedbackNotFound
	}
	if err != nil {
		return FeedbackState{}, err
	}
	// Hide expired slots identically to missing slots.
	if isFeedbackExpired(st, s.nowUTC()) {
		return FeedbackState{}, ErrFeedbackNotFound
	}
	return st, nil
}

// ReadMany fetches unexpired states for the requested responseIDs belonging to (agent, owner).
func (s *SQLiteStore) ReadMany(ctx context.Context, agent, owner string, responseIDs []string) (map[string]FeedbackState, error) {
	out := make(map[string]FeedbackState)
	// Return empty map immediately when no response IDs were requested.
	if len(responseIDs) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(responseIDs)), ",")
	args := make([]any, 0, len(responseIDs)+2)
	args = append(args, agent, owner)
	for _, id := range responseIDs {
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT agent, audience, owner, response_id, vote_json, revision, reviewed, expires_at, updated_at
		 FROM feedback_state WHERE agent = ? AND owner = ? AND response_id IN (`+placeholders+`)`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite readmany feedback state: %w", err)
	}
	defer rows.Close()
	now := s.nowUTC()
	for rows.Next() {
		st, err := scanFeedbackStateRows(rows)
		if err != nil {
			return nil, err
		}
		if !isFeedbackExpired(st, now) {
			out[st.Key.ResponseID] = st
		}
	}
	return out, rows.Err()
}

// Replace atomically replaces or withdraws a vote with CAS revision checks and identical-vote preservation.
func (s *SQLiteStore) Replace(ctx context.Context, key FeedbackKey, vote *FeedbackVote, expectedRevision *int) (FeedbackState, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return FeedbackState{}, err
	}
	defer func() { _ = tx.Rollback() }()
	st, err := loadTxFeedbackState(ctx, tx, key, s.nowUTC())
	if err != nil {
		return FeedbackState{}, err
	}
	// Reject stale writes when caller supplied an outdated expectedRevision.
	if expectedRevision != nil && st.Revision != *expectedRevision {
		return FeedbackState{}, ErrStaleFeedback
	}
	// Preserve revision and reviewed flag when the submitted vote is identical.
	if votesEqual(st.Vote, vote) {
		return st, nil
	}
	return commitTxFeedbackReplace(ctx, tx, st, vote, s.nowUTC())
}

// Review marks a voted feedback item reviewed/unreviewed using strict CAS revision matching.
func (s *SQLiteStore) Review(ctx context.Context, key FeedbackKey, reviewed bool, expectedRevision int) (FeedbackState, error) {
	// Revision 0 represents an unvoted slot and cannot be reviewed.
	if expectedRevision <= 0 {
		return FeedbackState{}, ErrStaleFeedback
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return FeedbackState{}, err
	}
	defer func() { _ = tx.Rollback() }()
	st, err := loadTxFeedbackState(ctx, tx, key, s.nowUTC())
	if err != nil {
		return FeedbackState{}, err
	}
	if st.Vote == nil {
		return FeedbackState{}, ErrFeedbackNotFound
	}
	if st.Revision != expectedRevision {
		return FeedbackState{}, ErrStaleFeedback
	}
	now := s.nowUTC()
	reviewedInt := boolToSQLiteInt(reviewed)
	_, err = tx.ExecContext(
		ctx,
		`UPDATE feedback_state SET reviewed = ?, updated_at = ?
		 WHERE agent = ? AND audience = ? AND owner = ? AND response_id = ?`,
		reviewedInt, now.Format(time.RFC3339Nano),
		key.Agent, key.Audience, key.Owner, key.ResponseID,
	)
	if err != nil {
		return FeedbackState{}, err
	}
	if err := tx.Commit(); err != nil {
		return FeedbackState{}, err
	}
	st.Reviewed = reviewed
	st.UpdatedAt = now
	return st, nil
}

// Inbox returns unexpired voted items matching q ordered newest-first with keyset cursor pagination.
func (s *SQLiteStore) Inbox(ctx context.Context, q InboxQuery) (InboxPage, error) {
	cursorTime, cursorID, err := DecodeInboxCursor(q.Cursor)
	if err != nil {
		return InboxPage{}, err
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT agent, audience, owner, response_id, vote_json, revision, reviewed, expires_at, updated_at
		 FROM feedback_state`,
	)
	if err != nil {
		return InboxPage{}, fmt.Errorf("sqlite inbox query: %w", err)
	}
	defer rows.Close()
	now := s.nowUTC()
	matched := make([]FeedbackState, 0)
	eligible, positive, negative, pending := 0, 0, 0, 0
	for rows.Next() {
		st, err := scanFeedbackStateRows(rows)
		if err != nil {
			return InboxPage{}, err
		}
		// Cohort totals include vote-less registrations; page items still require a vote.
		if matchesInboxCohort(st, q, now) {
			eligible, positive, negative, pending = accumulateInboxCohort(eligible, positive, negative, pending, st)
		}
		if matchesInboxQuery(st, q, now, cursorTime, cursorID) {
			matched = append(matched, st)
		}
	}
	if err := rows.Err(); err != nil {
		return InboxPage{}, err
	}
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].UpdatedAt.Equal(matched[j].UpdatedAt) {
			return matched[i].UpdatedAt.After(matched[j].UpdatedAt)
		}
		return matched[i].Key.ResponseID > matched[j].Key.ResponseID
	})
	page := paginateInbox(matched, q.Limit)
	page.Eligible, page.Positive, page.Negative, page.Pending = eligible, positive, negative, pending
	return page, nil
}

// Delete removes a feedback state entry explicitly from SQLite.
func (s *SQLiteStore) Delete(ctx context.Context, key FeedbackKey) error {
	_, err := s.db.ExecContext(
		ctx,
		`DELETE FROM feedback_state WHERE agent = ? AND audience = ? AND owner = ? AND response_id = ?`,
		key.Agent, key.Audience, key.Owner, key.ResponseID,
	)
	return err
}

// Outbox returns a SQLiteOutbox backed by the same SQLite database handle.
func (s *SQLiteStore) Outbox() (*SQLiteOutbox, error) {
	return NewSQLiteOutbox(s.db)
}

// loadTxFeedbackState fetches and expiry-checks a feedback_state row inside an active transaction.
func loadTxFeedbackState(ctx context.Context, tx *sql.Tx, key FeedbackKey, now time.Time) (FeedbackState, error) {
	row := tx.QueryRowContext(
		ctx,
		`SELECT agent, audience, owner, response_id, vote_json, revision, reviewed, expires_at, updated_at
		 FROM feedback_state WHERE agent = ? AND audience = ? AND owner = ? AND response_id = ?`,
		key.Agent, key.Audience, key.Owner, key.ResponseID,
	)
	st, err := scanFeedbackStateRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FeedbackState{}, ErrFeedbackNotFound
	}
	if err != nil {
		return FeedbackState{}, err
	}
	if isFeedbackExpired(st, now) {
		return FeedbackState{}, ErrFeedbackNotFound
	}
	return st, nil
}

// commitTxFeedbackReplace writes the incremented revision, updated vote JSON, and cleared review flag.
func commitTxFeedbackReplace(ctx context.Context, tx *sql.Tx, st FeedbackState, vote *FeedbackVote, now time.Time) (FeedbackState, error) {
	raw, err := encodeVoteJSON(vote)
	if err != nil {
		return FeedbackState{}, err
	}
	var voteVal any
	if raw != nil {
		voteVal = string(raw)
	}
	nextRev := st.Revision + 1
	_, err = tx.ExecContext(
		ctx,
		`UPDATE feedback_state SET vote_json = ?, revision = ?, reviewed = 0, updated_at = ?
		 WHERE agent = ? AND audience = ? AND owner = ? AND response_id = ?`,
		voteVal, nextRev, now.Format(time.RFC3339Nano),
		st.Key.Agent, st.Key.Audience, st.Key.Owner, st.Key.ResponseID,
	)
	if err != nil {
		return FeedbackState{}, err
	}
	if err := tx.Commit(); err != nil {
		return FeedbackState{}, err
	}
	st.Vote = cloneVote(vote)
	st.Revision = nextRev
	st.Reviewed = false
	st.UpdatedAt = now
	return st, nil
}

// scanFeedbackStateRow decodes one sql.Row into FeedbackState.
func scanFeedbackStateRow(row *sql.Row) (FeedbackState, error) {
	var st FeedbackState
	var voteRaw sql.NullString
	var reviewedInt int
	var expiresStr, updatedStr string
	if err := row.Scan(&st.Key.Agent, &st.Key.Audience, &st.Key.Owner, &st.Key.ResponseID, &voteRaw, &st.Revision, &reviewedInt, &expiresStr, &updatedStr); err != nil {
		return FeedbackState{}, err
	}
	return decodeFeedbackStateFields(st, voteRaw, reviewedInt, expiresStr, updatedStr)
}

// scanFeedbackStateRows decodes the current sql.Rows row into FeedbackState.
func scanFeedbackStateRows(rows *sql.Rows) (FeedbackState, error) {
	var st FeedbackState
	var voteRaw sql.NullString
	var reviewedInt int
	var expiresStr, updatedStr string
	if err := rows.Scan(&st.Key.Agent, &st.Key.Audience, &st.Key.Owner, &st.Key.ResponseID, &voteRaw, &st.Revision, &reviewedInt, &expiresStr, &updatedStr); err != nil {
		return FeedbackState{}, err
	}
	return decodeFeedbackStateFields(st, voteRaw, reviewedInt, expiresStr, updatedStr)
}

// decodeFeedbackStateFields parses nullable vote JSON, integer reviewed flag, and RFC3339Nano timestamps.
func decodeFeedbackStateFields(st FeedbackState, voteRaw sql.NullString, reviewedInt int, expiresStr, updatedStr string) (FeedbackState, error) {
	if voteRaw.Valid && voteRaw.String != "" {
		vote, err := decodeVoteJSON([]byte(voteRaw.String))
		if err != nil {
			return FeedbackState{}, fmt.Errorf("decode feedback vote json: %w", err)
		}
		st.Vote = vote
	}
	st.Reviewed = reviewedInt != 0
	st.ExpiresAt, _ = time.Parse(time.RFC3339Nano, expiresStr)
	st.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
	return st, nil
}

// boolToSQLiteInt converts a Go boolean to SQLite integer storage (0 or 1).
func boolToSQLiteInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
