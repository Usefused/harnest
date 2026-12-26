//go:build harnest_Postgres || harnest_postgres

// Package feedback implements PostgresFeedbackStore supporting durable votes, revisions, expiry, review, and inbox pagination.
package feedback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"harnest.dev/harnest/internal/goruntime/contract"
)

var validFeedbackIdent = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// PostgresFeedbackConfig configures DSN and optional table prefix for PostgresFeedbackStore.
type PostgresFeedbackConfig struct {
	DSN          string
	TablePrefix  string
	CreateSchema bool
}

// postgresFeedbackQueries holds validated, parameterized SQL statements for PostgresFeedbackStore.
type postgresFeedbackQueries struct {
	table      string
	createSQL  string
	register   string
	read       string
	readMany   string
	upsertVote string
	review     string
	deleteRow  string
	saveLegacy string
}

// PostgresFeedbackStore implements DurableFeedbackStore and contract.FeedbackStore backed by PostgreSQL (pgx/v5).
type PostgresFeedbackStore struct {
	dsn     string
	queries postgresFeedbackQueries
}

// buildPostgresFeedbackQueries validates prefix and constructs parameterized PostgreSQL statements.
func buildPostgresFeedbackQueries(prefix string) (postgresFeedbackQueries, error) {
	if prefix == "" {
		prefix = "harnest_"
	}
	if !validFeedbackIdent.MatchString(prefix) {
		return postgresFeedbackQueries{}, fmt.Errorf("invalid postgres feedback table prefix %q", prefix)
	}
	tbl := prefix + "feedback_states"
	createSQL := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s (
	agent TEXT NOT NULL,
	audience TEXT NOT NULL DEFAULT '',
	owner TEXT NOT NULL,
	response_id TEXT NOT NULL,
	vote JSONB,
	revision INTEGER NOT NULL DEFAULT 0,
	expires_at TIMESTAMPTZ NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	reviewed BOOLEAN NOT NULL DEFAULT FALSE,
	PRIMARY KEY (agent, audience, owner, response_id)
);
CREATE INDEX IF NOT EXISTS %s_inbox_idx ON %s (agent, audience, updated_at DESC, response_id ASC) WHERE vote IS NOT NULL;`, tbl, tbl, tbl)

	return postgresFeedbackQueries{
		table:      tbl,
		createSQL:  createSQL,
		register:   fmt.Sprintf(`INSERT INTO %s (agent, audience, owner, response_id, revision, expires_at, updated_at, reviewed) VALUES ($1, $2, $3, $4, 0, $5, NOW(), FALSE) ON CONFLICT DO NOTHING`, tbl),
		read:       fmt.Sprintf(`SELECT agent, audience, owner, response_id, vote, revision, expires_at, updated_at, reviewed FROM %s WHERE agent=$1 AND audience=$2 AND owner=$3 AND response_id=$4 AND expires_at > NOW()`, tbl),
		readMany:   fmt.Sprintf(`SELECT agent, audience, owner, response_id, vote, revision, expires_at, updated_at, reviewed FROM %s WHERE agent=$1 AND owner=$2 AND response_id = ANY($3) AND expires_at > NOW()`, tbl),
		upsertVote: fmt.Sprintf(`UPDATE %s SET vote=$5, revision=revision+1, reviewed=FALSE, updated_at=NOW() WHERE agent=$1 AND audience=$2 AND owner=$3 AND response_id=$4 AND expires_at > NOW() AND ($6::int IS NULL OR revision=$6) RETURNING agent, audience, owner, response_id, vote, revision, expires_at, updated_at, reviewed`, tbl),
		review:     fmt.Sprintf(`UPDATE %s SET reviewed=$5, updated_at=NOW() WHERE agent=$1 AND audience=$2 AND owner=$3 AND response_id=$4 AND expires_at > NOW() AND vote IS NOT NULL AND revision=$6 RETURNING agent, audience, owner, response_id, vote, revision, expires_at, updated_at, reviewed`, tbl),
		deleteRow:  fmt.Sprintf(`DELETE FROM %s WHERE agent=$1 AND audience=$2 AND owner=$3 AND response_id=$4`, tbl),
		saveLegacy: fmt.Sprintf(`INSERT INTO %s (agent, audience, owner, response_id, vote, revision, expires_at, updated_at, reviewed) VALUES ($1, '', $2, $3, $4, 1, $5, $6, FALSE) ON CONFLICT (agent, audience, owner, response_id) DO UPDATE SET vote=EXCLUDED.vote, revision=%s.revision+1, updated_at=EXCLUDED.updated_at`, tbl, tbl),
	}, nil
}

// NewPostgresFeedbackStore constructs a PostgresFeedbackStore and optionally runs idempotent schema migration.
func NewPostgresFeedbackStore(ctx context.Context, cfg PostgresFeedbackConfig) (*PostgresFeedbackStore, error) {
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, fmt.Errorf("postgres feedback DSN must be non-empty")
	}
	queries, err := buildPostgresFeedbackQueries(cfg.TablePrefix)
	if err != nil {
		return nil, err
	}
	store := &PostgresFeedbackStore{dsn: cfg.DSN, queries: queries}
	if cfg.CreateSchema {
		if err := store.EnsureSchema(ctx); err != nil {
			return nil, err
		}
	}
	return store, nil
}

// EnsureSchema executes idempotent PostgreSQL DDL for feedback state storage.
func (s *PostgresFeedbackStore) EnsureSchema(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, s.queries.createSQL)
	return err
}

// Register inserts a never-before-seen feedback slot and returns whether inserted.
func (s *PostgresFeedbackStore) Register(ctx context.Context, key FeedbackKey, expiresAt time.Time) (bool, error) {
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return false, err
	}
	defer conn.Close(ctx)
	tag, err := conn.Exec(ctx, s.queries.register, key.Agent, key.Audience, key.Owner, key.ResponseID, expiresAt.UTC())
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// Read returns the scoped unexpired FeedbackState or ErrFeedbackNotFound.
func (s *PostgresFeedbackStore) Read(ctx context.Context, key FeedbackKey) (FeedbackState, error) {
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return FeedbackState{}, err
	}
	defer conn.Close(ctx)
	st, err := scanPostgresFeedbackRow(conn.QueryRow(ctx, s.queries.read, key.Agent, key.Audience, key.Owner, key.ResponseID))
	if errors.Is(err, pgx.ErrNoRows) {
		return FeedbackState{}, ErrFeedbackNotFound
	}
	return st, err
}

// ReadMany fetches unexpired states for responseIDs belonging to (agent, owner) in one query.
func (s *PostgresFeedbackStore) ReadMany(ctx context.Context, agent, owner string, responseIDs []string) (map[string]FeedbackState, error) {
	out := make(map[string]FeedbackState)
	if len(responseIDs) == 0 {
		return out, nil
	}
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, s.queries.readMany, agent, owner, responseIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		st, err := scanPostgresFeedbackRow(rows)
		if err != nil {
			return nil, err
		}
		out[st.Key.ResponseID] = st
	}
	return out, rows.Err()
}

// Replace atomically updates or withdraws a vote with CAS revision enforcement.
func (s *PostgresFeedbackStore) Replace(ctx context.Context, key FeedbackKey, vote *FeedbackVote, expectedRevision *int) (FeedbackState, error) {
	cur, err := s.Read(ctx, key)
	if err != nil {
		return FeedbackState{}, err
	}
	if expectedRevision != nil && cur.Revision != *expectedRevision {
		return FeedbackState{}, ErrStaleFeedback
	}
	if votesEqual(cur.Vote, vote) {
		return cur, nil
	}
	voteRaw, err := encodeVoteJSON(vote)
	if err != nil {
		return FeedbackState{}, err
	}
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return FeedbackState{}, err
	}
	defer conn.Close(ctx)
	st, err := scanPostgresFeedbackRow(conn.QueryRow(ctx, s.queries.upsertVote, key.Agent, key.Audience, key.Owner, key.ResponseID, voteRaw, expectedRevision))
	if errors.Is(err, pgx.ErrNoRows) {
		return FeedbackState{}, ErrStaleFeedback
	}
	return st, err
}

// Review updates reviewed state with strict CAS revision verification.
func (s *PostgresFeedbackStore) Review(ctx context.Context, key FeedbackKey, reviewed bool, expectedRevision int) (FeedbackState, error) {
	if expectedRevision <= 0 {
		return FeedbackState{}, ErrStaleFeedback
	}
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return FeedbackState{}, err
	}
	defer conn.Close(ctx)
	st, err := scanPostgresFeedbackRow(conn.QueryRow(ctx, s.queries.review, key.Agent, key.Audience, key.Owner, key.ResponseID, reviewed, expectedRevision))
	if errors.Is(err, pgx.ErrNoRows) {
		return FeedbackState{}, ErrStaleFeedback
	}
	return st, err
}

// Inbox returns unexpired voted items matching q with keyset cursor pagination.
func (s *PostgresFeedbackStore) Inbox(ctx context.Context, q InboxQuery) (InboxPage, error) {
	query, args, limit, err := buildPostgresInboxSQL(s.queries.table, q)
	if err != nil {
		return InboxPage{}, err
	}
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return InboxPage{}, err
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return InboxPage{}, err
	}
	defer rows.Close()
	var items []FeedbackState
	for rows.Next() {
		st, err := scanPostgresFeedbackRow(rows)
		if err != nil {
			return InboxPage{}, err
		}
		items = append(items, st)
	}
	if err := rows.Err(); err != nil {
		return InboxPage{}, err
	}
	rows.Close()
	totalsSQL, totalsArgs := buildPostgresInboxTotalsSQL(s.queries.table, q)
	var eligible, positive, negative, pending int
	if err := conn.QueryRow(ctx, totalsSQL, totalsArgs...).Scan(&eligible, &positive, &negative, &pending); err != nil {
		return InboxPage{}, fmt.Errorf("postgres inbox totals: %w", err)
	}
	page := paginateInbox(items, limit)
	page.Eligible, page.Positive, page.Negative, page.Pending = eligible, positive, negative, pending
	return page, nil
}

// buildPostgresInboxTotalsSQL constructs the cohort totals query: unexpired rows in
// scope and window, counted regardless of vote presence or inbox metadata filters.
func buildPostgresInboxTotalsSQL(table string, q InboxQuery) (string, []any) {
	clauses := []string{"expires_at > NOW()"}
	var args []any
	if q.Agent != "" {
		args = append(args, q.Agent)
		clauses = append(clauses, fmt.Sprintf("agent = $%d", len(args)))
	}
	if q.Audience != "" {
		args = append(args, q.Audience)
		clauses = append(clauses, fmt.Sprintf("audience = $%d", len(args)))
	}
	if q.Since != nil {
		args = append(args, q.Since.UTC())
		clauses = append(clauses, fmt.Sprintf("updated_at >= $%d", len(args)))
	}
	if q.Until != nil {
		args = append(args, q.Until.UTC())
		clauses = append(clauses, fmt.Sprintf("updated_at <= $%d", len(args)))
	}
	return fmt.Sprintf(
		`SELECT COUNT(*),
			COUNT(*) FILTER (WHERE vote->>'rating' = 'positive'),
			COUNT(*) FILTER (WHERE vote->>'rating' = 'negative'),
			COUNT(*) FILTER (WHERE vote IS NOT NULL AND reviewed = false)
		 FROM %s WHERE %s`,
		table, strings.Join(clauses, " AND "),
	), args
}

// Delete removes a feedback state row from PostgreSQL.
func (s *PostgresFeedbackStore) Delete(ctx context.Context, key FeedbackKey) error {
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, s.queries.deleteRow, key.Agent, key.Audience, key.Owner, key.ResponseID)
	return err
}

// Save satisfies contract.FeedbackStore for backward-compatible callers by upserting a FeedbackRecord.
func (s *PostgresFeedbackStore) Save(ctx context.Context, rec contract.FeedbackRecord) (*contract.FeedbackRecord, error) {
	prepared, err := prepareFeedbackRecord(rec)
	if err != nil {
		return nil, err
	}
	voteRaw, err := json.Marshal(&FeedbackVote{Rating: prepared.Vote, Reason: prepared.Reason, Comment: prepared.Comment})
	if err != nil {
		return nil, err
	}
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	exp := prepared.CreatedAt.Add(30 * 24 * time.Hour)
	_, err = conn.Exec(ctx, s.queries.saveLegacy, prepared.SessionID, prepared.UserID, prepared.ResponseID, voteRaw, exp, prepared.CreatedAt)
	if err != nil {
		return nil, err
	}
	cp := cloneFeedbackRecord(prepared)
	return &cp, nil
}

// buildPostgresInboxSQL constructs a parameterized PostgreSQL inbox query with cursor and time bounds.
func buildPostgresInboxSQL(table string, q InboxQuery) (string, []any, int, error) {
	cursorTime, cursorID, err := DecodeInboxCursor(q.Cursor)
	if err != nil {
		return "", nil, 0, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 25
	}
	clauses, args := collectPostgresInboxFilters(q, cursorTime, cursorID)
	args = append(args, limit+1)
	sqlText := fmt.Sprintf(
		`SELECT agent, audience, owner, response_id, vote, revision, expires_at, updated_at, reviewed FROM %s WHERE %s ORDER BY updated_at DESC, response_id ASC LIMIT $%d`,
		table, strings.Join(clauses, " AND "), len(args),
	)
	return sqlText, args, limit, nil
}

// collectPostgresInboxFilters builds parameterized WHERE predicates for an inbox query.
func collectPostgresInboxFilters(q InboxQuery, cursorTime time.Time, cursorID string) ([]string, []any) {
	clauses := []string{"vote IS NOT NULL", "expires_at > NOW()"}
	var args []any
	addString := func(expr, val string) {
		if val == "" {
			return
		}
		args = append(args, val)
		clauses = append(clauses, fmt.Sprintf(expr, len(args)))
	}
	addString("agent = $%d", q.Agent)
	addString("audience = $%d", q.Audience)
	addString("vote->>'rating' = $%d", q.Rating)
	addString("vote->>'reason' = $%d", q.Reason)
	if q.Reviewed != nil {
		args = append(args, *q.Reviewed)
		clauses = append(clauses, fmt.Sprintf("reviewed = $%d", len(args)))
	}
	if q.Since != nil {
		args = append(args, q.Since.UTC())
		clauses = append(clauses, fmt.Sprintf("updated_at >= $%d", len(args)))
	}
	if q.Until != nil {
		args = append(args, q.Until.UTC())
		clauses = append(clauses, fmt.Sprintf("updated_at <= $%d", len(args)))
	}
	// Apply composite keyset predicate matching ORDER BY updated_at DESC, response_id ASC.
	if cursorID != "" {
		args = append(args, cursorTime.UTC(), cursorID)
		tsParam := len(args) - 1
		idParam := len(args)
		clauses = append(clauses, fmt.Sprintf("(updated_at < $%d OR (updated_at = $%d AND response_id > $%d))", tsParam, tsParam, idParam))
	}
	return clauses, args
}

// scanPostgresFeedbackRow decodes a single PostgreSQL feedback state row.
func scanPostgresFeedbackRow(row pgx.Row) (FeedbackState, error) {
	var st FeedbackState
	var voteRaw []byte
	err := row.Scan(
		&st.Key.Agent, &st.Key.Audience, &st.Key.Owner, &st.Key.ResponseID,
		&voteRaw, &st.Revision, &st.ExpiresAt, &st.UpdatedAt, &st.Reviewed,
	)
	if err != nil {
		return FeedbackState{}, err
	}
	st.Vote, err = decodeVoteJSON(voteRaw)
	return st, err
}
