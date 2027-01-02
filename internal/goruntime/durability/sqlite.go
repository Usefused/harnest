// Package durability implements a pure-Go SQLite contract.DurabilityStore preserving runs, waits, leases, and A2A tasks.
package durability

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/store"
)

// sqliteDurabilitySchema creates durable tables and owner indexes idempotently.
const sqliteDurabilitySchema = `
CREATE TABLE IF NOT EXISTS run_statuses (
	run_id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	response_blob BLOB NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_run_statuses_user_id ON run_statuses(user_id);

CREATE TABLE IF NOT EXISTS waits (
	continuation_id TEXT PRIMARY KEY,
	run_id TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL,
	message TEXT NOT NULL DEFAULT '',
	payload_blob BLOB NOT NULL,
	state_blob BLOB NOT NULL,
	status TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_waits_user_id ON waits(user_id);

CREATE TABLE IF NOT EXISTS run_leases (
	run_id TEXT PRIMARY KEY,
	owner TEXT NOT NULL,
	expires_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS a2a_tasks (
	id TEXT PRIMARY KEY,
	context_id TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	payload_blob BLOB NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_a2a_tasks_user_id ON a2a_tasks(user_id);
`

// SQLiteStore implements contract.DurabilityStore backed by a pure-Go SQLite database.
type SQLiteStore struct {
	db    *sql.DB
	codec Codec
	owned bool
	now   func() time.Time
}

// NewSQLiteStore opens a WAL-enabled SQLite database at path and applies durability migrations.
func NewSQLiteStore(path string, codec Codec) (*SQLiteStore, error) {
	db, err := store.OpenSQLiteDB(path)
	if err != nil {
		return nil, err
	}
	s, err := NewSQLiteStoreWithDB(db, codec)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s.owned = true
	return s, nil
}

// NewSQLiteStoreWithDB initializes a SQLiteStore on an existing *sql.DB handle.
func NewSQLiteStoreWithDB(db *sql.DB, codec Codec) (*SQLiteStore, error) {
	// Reject nil database handles before running migrations.
	if db == nil {
		return nil, fmt.Errorf("sqlite db must be non-nil")
	}
	if _, err := db.Exec(sqliteDurabilitySchema); err != nil {
		return nil, fmt.Errorf("migrate durability schema: %w", err)
	}
	return &SQLiteStore{
		db:    db,
		codec: normalizeCodec(codec),
		now:   func() time.Time { return time.Now().UTC() },
	}, nil
}

// Close closes the underlying database when opened by NewSQLiteStore.
func (s *SQLiteStore) Close() error {
	// Leave caller-managed DB handles open.
	if s == nil || s.db == nil || !s.owned {
		return nil
	}
	return s.db.Close()
}

// SaveRunStatus inserts or updates a run status record in SQLite.
func (s *SQLiteStore) SaveRunStatus(ctx context.Context, rec contract.RunStatusRecord) error {
	// Require a non-empty run ID primary key.
	if rec.RunID == "" {
		return fmt.Errorf("run_id must be non-empty")
	}
	blob, err := encodeMap(s.codec, rec.Response)
	if err != nil {
		return fmt.Errorf("encode run status %q: %w", rec.RunID, err)
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = s.now()
	}
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO run_statuses (run_id, session_id, user_id, status, response_blob, error, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(run_id) DO UPDATE SET
		   session_id = excluded.session_id,
		   user_id = excluded.user_id,
		   status = excluded.status,
		   response_blob = excluded.response_blob,
		   error = excluded.error,
		   updated_at = excluded.updated_at`,
		rec.RunID, rec.SessionID, rec.UserID, rec.Status, blob, rec.Error, rec.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

// GetRunStatus retrieves a run status record by runID, returning nil, nil when absent.
func (s *SQLiteStore) GetRunStatus(ctx context.Context, runID string) (*contract.RunStatusRecord, error) {
	// Reject blank run IDs.
	if runID == "" {
		return nil, fmt.Errorf("run_id must be non-empty")
	}
	var rec contract.RunStatusRecord
	var blob []byte
	var ts string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT run_id, session_id, user_id, status, response_blob, error, updated_at FROM run_statuses WHERE run_id = ?`,
		runID,
	).Scan(&rec.RunID, &rec.SessionID, &rec.UserID, &rec.Status, &blob, &rec.Error, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.Response, err = decodeMap(s.codec, blob)
	if err != nil {
		return nil, err
	}
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, ts)
	return &rec, nil
}

// ListRunStatuses returns up to limit run statuses optionally filtered by userID.
func (s *SQLiteStore) ListRunStatuses(ctx context.Context, userID string, limit int) ([]contract.RunStatusRecord, error) {
	return s.ListRunStatusesPage(ctx, userID, limit, 0)
}

// ListRunStatusesPage executes owner-filtered SQL pagination on run_statuses.
func (s *SQLiteStore) ListRunStatusesPage(ctx context.Context, userID string, limit, offset int) ([]contract.RunStatusRecord, error) {
	query, args := buildPagedQuery(
		`SELECT run_id, session_id, user_id, status, response_blob, error, updated_at FROM run_statuses`,
		userID,
		`updated_at DESC, run_id ASC`,
		limit,
		offset,
	)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRunStatusRows(s.codec, rows)
}

// scanRunStatusRows decodes run status rows using codec.
func scanRunStatusRows(codec Codec, rows *sql.Rows) ([]contract.RunStatusRecord, error) {
	var out []contract.RunStatusRecord
	for rows.Next() {
		var rec contract.RunStatusRecord
		var blob []byte
		var ts string
		if err := rows.Scan(&rec.RunID, &rec.SessionID, &rec.UserID, &rec.Status, &blob, &rec.Error, &ts); err != nil {
			return nil, err
		}
		var err error
		rec.Response, err = decodeMap(codec, blob)
		if err != nil {
			return nil, err
		}
		rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// SaveWait inserts or replaces a continuation wait record in SQLite.
func (s *SQLiteStore) SaveWait(ctx context.Context, rec contract.WaitRecord) error {
	// Require a non-empty continuation ID primary key.
	if rec.ContinuationID == "" {
		return fmt.Errorf("continuation_id must be non-empty")
	}
	payloadBlob, err := encodeMap(s.codec, rec.Payload)
	if err != nil {
		return err
	}
	stateBlob, err := encodeMap(s.codec, rec.State)
	if err != nil {
		return err
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = s.now()
	}
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO waits (continuation_id, run_id, session_id, user_id, reason, message, payload_blob, state_blob, status, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(continuation_id) DO UPDATE SET
		   run_id = excluded.run_id,
		   session_id = excluded.session_id,
		   user_id = excluded.user_id,
		   reason = excluded.reason,
		   message = excluded.message,
		   payload_blob = excluded.payload_blob,
		   state_blob = excluded.state_blob,
		   status = excluded.status,
		   created_at = excluded.created_at`,
		rec.ContinuationID, rec.RunID, rec.SessionID, rec.UserID, rec.Reason, rec.Message,
		payloadBlob, stateBlob, rec.Status, rec.CreatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

// GetWait retrieves a wait record by continuationID, returning nil, nil when absent.
func (s *SQLiteStore) GetWait(ctx context.Context, continuationID string) (*contract.WaitRecord, error) {
	// Reject blank continuation IDs.
	if continuationID == "" {
		return nil, fmt.Errorf("continuation_id must be non-empty")
	}
	var rec contract.WaitRecord
	var payloadBlob, stateBlob []byte
	var ts string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT continuation_id, run_id, session_id, user_id, reason, message, payload_blob, state_blob, status, created_at
		 FROM waits WHERE continuation_id = ?`,
		continuationID,
	).Scan(&rec.ContinuationID, &rec.RunID, &rec.SessionID, &rec.UserID, &rec.Reason, &rec.Message, &payloadBlob, &stateBlob, &rec.Status, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeWaitRecord(s.codec, rec, payloadBlob, stateBlob, ts)
}

// ListWaits returns all waits optionally filtered by userID.
func (s *SQLiteStore) ListWaits(ctx context.Context, userID string) ([]contract.WaitRecord, error) {
	return s.ListWaitsPage(ctx, userID, 0, 0)
}

// ListWaitsPage executes owner-filtered SQL pagination on waits.
func (s *SQLiteStore) ListWaitsPage(ctx context.Context, userID string, limit, offset int) ([]contract.WaitRecord, error) {
	query, args := buildPagedQuery(
		`SELECT continuation_id, run_id, session_id, user_id, reason, message, payload_blob, state_blob, status, created_at FROM waits`,
		userID,
		`created_at ASC, continuation_id ASC`,
		limit,
		offset,
	)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanWaitRows(s.codec, rows)
}

// scanWaitRows decodes wait rows from SQLite using codec.
func scanWaitRows(codec Codec, rows *sql.Rows) ([]contract.WaitRecord, error) {
	var out []contract.WaitRecord
	for rows.Next() {
		var rec contract.WaitRecord
		var payloadBlob, stateBlob []byte
		var ts string
		if err := rows.Scan(&rec.ContinuationID, &rec.RunID, &rec.SessionID, &rec.UserID, &rec.Reason, &rec.Message, &payloadBlob, &stateBlob, &rec.Status, &ts); err != nil {
			return nil, err
		}
		decoded, err := decodeWaitRecord(codec, rec, payloadBlob, stateBlob, ts)
		if err != nil {
			return nil, err
		}
		out = append(out, *decoded)
	}
	return out, rows.Err()
}

// decodeWaitRecord populates decoded payload, state, and timestamp fields on a WaitRecord.
func decodeWaitRecord(codec Codec, rec contract.WaitRecord, payloadBlob, stateBlob []byte, ts string) (*contract.WaitRecord, error) {
	var err error
	rec.Payload, err = decodeMap(codec, payloadBlob)
	if err != nil {
		return nil, err
	}
	rec.State, err = decodeMap(codec, stateBlob)
	if err != nil {
		return nil, err
	}
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, ts)
	return &rec, nil
}

// DeleteWait removes a persisted wait record by continuationID.
func (s *SQLiteStore) DeleteWait(ctx context.Context, continuationID string) error {
	// Reject blank continuation IDs.
	if continuationID == "" {
		return fmt.Errorf("continuation_id must be non-empty")
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM waits WHERE continuation_id = ?`, continuationID)
	return err
}

// AcquireLease atomically acquires or renews a durable run lease in SQLite.
func (s *SQLiteStore) AcquireLease(ctx context.Context, runID, owner string, ttl time.Duration) (bool, error) {
	// Reject incomplete or non-expiring lease requests.
	if runID == "" || owner == "" || ttl <= 0 {
		return false, fmt.Errorf("run_id, owner, and positive ttl are required")
	}
	now := s.now()
	nowStr := now.Format(time.RFC3339Nano)
	expStr := now.Add(ttl).Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(
		ctx,
		`INSERT INTO run_leases (run_id, owner, expires_at) VALUES (?, ?, ?)
		 ON CONFLICT(run_id) DO UPDATE SET
		   owner = excluded.owner,
		   expires_at = excluded.expires_at
		 WHERE run_leases.expires_at <= ? OR run_leases.owner = excluded.owner`,
		runID, owner, expStr, nowStr,
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// ReleaseLease removes a lease row only if currently owned by owner.
func (s *SQLiteStore) ReleaseLease(ctx context.Context, runID, owner string) error {
	// Require explicit run ID and owner before deleting a lease.
	if runID == "" || owner == "" {
		return fmt.Errorf("run_id and owner must be non-empty")
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM run_leases WHERE run_id = ? AND owner = ?`, runID, owner)
	return err
}

// SaveA2ATask inserts or updates an A2A task record in SQLite.
func (s *SQLiteStore) SaveA2ATask(ctx context.Context, rec contract.A2ATaskRecord) error {
	// Require a non-empty task ID primary key.
	if rec.ID == "" {
		return fmt.Errorf("a2a task id must be non-empty")
	}
	blob, err := encodeMap(s.codec, rec.Payload)
	if err != nil {
		return err
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = s.now()
	}
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO a2a_tasks (id, context_id, user_id, state, payload_blob, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   context_id = excluded.context_id,
		   user_id = excluded.user_id,
		   state = excluded.state,
		   payload_blob = excluded.payload_blob,
		   updated_at = excluded.updated_at`,
		rec.ID, rec.ContextID, rec.UserID, rec.State, blob, rec.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

// GetA2ATask retrieves an A2A task record by ID, returning nil, nil when absent.
func (s *SQLiteStore) GetA2ATask(ctx context.Context, taskID string) (*contract.A2ATaskRecord, error) {
	// Reject blank task IDs.
	if taskID == "" {
		return nil, fmt.Errorf("a2a task id must be non-empty")
	}
	var rec contract.A2ATaskRecord
	var blob []byte
	var ts string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT id, context_id, user_id, state, payload_blob, updated_at FROM a2a_tasks WHERE id = ?`,
		taskID,
	).Scan(&rec.ID, &rec.ContextID, &rec.UserID, &rec.State, &blob, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.Payload, err = decodeMap(s.codec, blob)
	if err != nil {
		return nil, err
	}
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, ts)
	return &rec, nil
}

// ListA2ATasks returns A2A tasks filtered by userID with SQL-side LIMIT and OFFSET.
func (s *SQLiteStore) ListA2ATasks(ctx context.Context, userID string, limit, offset int) ([]contract.A2ATaskRecord, error) {
	query, args := buildPagedQuery(
		`SELECT id, context_id, user_id, state, payload_blob, updated_at FROM a2a_tasks`,
		userID,
		`updated_at DESC, id ASC`,
		limit,
		offset,
	)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanA2ATaskRows(s.codec, rows)
}

// scanA2ATaskRows decodes A2A task rows using codec.
func scanA2ATaskRows(codec Codec, rows *sql.Rows) ([]contract.A2ATaskRecord, error) {
	var out []contract.A2ATaskRecord
	for rows.Next() {
		var rec contract.A2ATaskRecord
		var blob []byte
		var ts string
		if err := rows.Scan(&rec.ID, &rec.ContextID, &rec.UserID, &rec.State, &blob, &ts); err != nil {
			return nil, err
		}
		var err error
		rec.Payload, err = decodeMap(codec, blob)
		if err != nil {
			return nil, err
		}
		rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// DeleteSessionStatuses purges persisted run_statuses and run_leases rows belonging to sessionID upon session deletion.
func (s *SQLiteStore) DeleteSessionStatuses(ctx context.Context, sessionID, userID string) error {
	// Ignore blank session IDs so accidental empty calls never delete unrelated rows.
	if sessionID == "" {
		return nil
	}
	// Scope deletion to userID when provided while still cleaning up anonymous-owner rows for that session.
	if userID != "" {
		_, err := s.db.ExecContext(
			ctx,
			`DELETE FROM run_statuses WHERE session_id = ? AND (user_id = ? OR user_id = '')`,
			sessionID, userID,
		)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM run_statuses WHERE session_id = ?`, sessionID)
	return err
}

// buildPagedQuery appends optional user_id filtering, ORDER BY, LIMIT, and OFFSET clauses.
func buildPagedQuery(selectSQL, userID, orderBy string, limit, offset int) (string, []any) {
	var b strings.Builder
	b.WriteString(selectSQL)
	var args []any
	// Filter owners inside SQLite when userID is supplied.
	if userID != "" {
		b.WriteString(` WHERE user_id = ?`)
		args = append(args, userID)
	}
	b.WriteString(` ORDER BY `)
	b.WriteString(orderBy)
	// SQLite requires LIMIT when OFFSET is specified; use -1 to express unbounded limit.
	if limit > 0 {
		b.WriteString(` LIMIT ?`)
		args = append(args, limit)
	} else if offset > 0 {
		b.WriteString(` LIMIT -1`)
	}
	// Apply non-negative offset inside SQLite.
	if offset > 0 {
		b.WriteString(` OFFSET ?`)
		args = append(args, offset)
	}
	return b.String(), args
}
