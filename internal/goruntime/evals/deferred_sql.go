// Package evals implements a SQL-backed deferred evaluation lease store analogous to
// Python's _eval_jobs.py, alongside the existing in-memory DeferredQueue.
package evals

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/store"
)

// sqlDeferredEvalSchema creates the deferred evaluation lease table idempotently.
// Timestamps are stored as UTC epoch milliseconds, matching Python's epoch-ms convention.
const sqlDeferredEvalSchema = `
CREATE TABLE IF NOT EXISTS deferred_evaluations (
	id TEXT PRIMARY KEY,
	policy_name TEXT NOT NULL,
	policy_version TEXT NOT NULL DEFAULT 'v1',
	event_json TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	attempts INTEGER NOT NULL DEFAULT 0,
	lease_token TEXT NOT NULL DEFAULT '',
	available_at INTEGER NOT NULL DEFAULT 0,
	expires_at INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	scores_json TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_deferred_eval_due ON deferred_evaluations(status, available_at, created_at, id);
`

// SQLDeferredQueue is a SQL-backed deferred evaluation lease store. It mirrors the
// in-memory DeferredQueue API (Enqueue/Claim/Renew/Retry/Complete) but fences
// ownership with a persisted lease token, expiry, and attempt counter so workers
// can coordinate across processes.
type SQLDeferredQueue struct {
	db  *sql.DB
	now func() time.Time
}

// NewSQLDeferredQueue opens a SQLite database at path and applies the deferred lease schema.
func NewSQLDeferredQueue(path string) (*SQLDeferredQueue, error) {
	db, err := store.OpenSQLiteDB(path)
	if err != nil {
		return nil, err
	}
	q, err := NewSQLDeferredQueueWithDB(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return q, nil
}

// NewSQLDeferredQueueWithDB attaches a deferred lease store to an existing *sql.DB connection.
func NewSQLDeferredQueueWithDB(db *sql.DB) (*SQLDeferredQueue, error) {
	if db == nil {
		return nil, fmt.Errorf("deferred queue db must be non-nil")
	}
	if _, err := db.Exec(sqlDeferredEvalSchema); err != nil {
		return nil, fmt.Errorf("migrate deferred_evaluations schema: %w", err)
	}
	return &SQLDeferredQueue{db: db, now: func() time.Time { return time.Now().UTC() }}, nil
}

// Close closes the underlying database when owned by this queue.
func (q *SQLDeferredQueue) Close() error {
	if q == nil || q.db == nil {
		return nil
	}
	return q.db.Close()
}

// Enqueue inserts a new pending deferred evaluation assignment.
func (q *SQLDeferredQueue) Enqueue(ctx context.Context, policyName, policyVersion string, ev OnlineEvent) (EvaluationAssignment, error) {
	now := q.now()
	id := ev.EventID
	if strings.TrimSpace(id) == "" {
		id = newEvalID()
	}
	if strings.TrimSpace(policyVersion) == "" {
		policyVersion = "v1"
	}
	assign := EvaluationAssignment{
		ID:            id,
		PolicyName:    policyName,
		PolicyVersion: policyVersion,
		Event:         ev,
		Status:        "pending",
		CreatedAt:     now,
	}
	eventRaw, err := json.Marshal(ev)
	if err != nil {
		return EvaluationAssignment{}, fmt.Errorf("encode deferred event: %w", err)
	}
	_, err = q.db.ExecContext(ctx,
		`INSERT INTO deferred_evaluations (id, policy_name, policy_version, event_json, status, available_at, created_at)
		 VALUES (?, ?, ?, ?, 'pending', ?, ?)`,
		id, policyName, policyVersion, string(eventRaw), now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return EvaluationAssignment{}, err
	}
	return assign, nil
}

// Claim leases up to limit due assignments to workerID for ttl, reclaiming expired leases.
func (q *SQLDeferredQueue) Claim(ctx context.Context, workerID string, ttl time.Duration, limit int) ([]EvaluationLease, error) {
	if limit <= 0 {
		limit = 10
	}
	now := q.now()
	nowMs := now.UnixMilli()
	expiresMs := now.Add(ttl).UnixMilli()

	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	pending, err := queryDueDeferredRows(ctx, tx, nowMs, limit)
	if err != nil {
		return nil, err
	}
	leases, err := leaseDeferredRows(ctx, tx, pending, workerID, nowMs, expiresMs)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return leases, nil
}

// queryDueDeferredRows loads up to limit due non-completed assignment rows inside tx.
func queryDueDeferredRows(ctx context.Context, tx *sql.Tx, nowMs int64, limit int) ([]sqlDeferredPending, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, policy_name, policy_version, event_json, attempts, last_error, scores_json, created_at
		 FROM deferred_evaluations
		 WHERE status != 'completed' AND available_at <= ?
		 ORDER BY available_at, created_at, id LIMIT ?`, nowMs, limit)
	if err != nil {
		return nil, err
	}
	var pending []sqlDeferredPending
	for rows.Next() {
		var p sqlDeferredPending
		if err := rows.Scan(&p.id, &p.policyName, &p.policyVersion, &p.eventJSON, &p.attempts, &p.lastError, &p.scoresJSON, &p.createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		pending = append(pending, p)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return pending, nil
}

// leaseDeferredRows marks each due row as leased by workerID and builds the lease list.
func leaseDeferredRows(ctx context.Context, tx *sql.Tx, pending []sqlDeferredPending, workerID string, nowMs, expiresMs int64) ([]EvaluationLease, error) {
	leases := make([]EvaluationLease, 0, len(pending))
	for _, p := range pending {
		attempts := p.attempts + 1
		if _, err := tx.ExecContext(ctx,
			`UPDATE deferred_evaluations SET status='leased', lease_token=?, expires_at=?, available_at=?, attempts=?
			 WHERE id=? AND status != 'completed' AND available_at <= ?`,
			workerID, expiresMs, expiresMs, attempts, p.id, nowMs); err != nil {
			return nil, err
		}
		leases = append(leases, EvaluationLease{
			Assignment: p.assignment(attempts),
			WorkerID:   workerID,
			ExpiresAt:  time.UnixMilli(expiresMs),
		})
	}
	return leases, nil
}

// Renew extends an active lease held by workerID for ttl.
func (q *SQLDeferredQueue) Renew(ctx context.Context, id, workerID string, ttl time.Duration) (EvaluationLease, error) {
	now := q.now()
	nowMs := now.UnixMilli()
	expiresMs := now.Add(ttl).UnixMilli()
	res, err := q.db.ExecContext(ctx,
		`UPDATE deferred_evaluations SET expires_at=?, available_at=?
		 WHERE id=? AND status='leased' AND lease_token=? AND expires_at > ?`,
		expiresMs, expiresMs, id, workerID, nowMs)
	if err != nil {
		return EvaluationLease{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return EvaluationLease{}, err
	}
	if n == 0 {
		return EvaluationLease{}, ErrLeaseNotFound
	}
	assign, err := q.getAssignment(ctx, id)
	if err != nil {
		return EvaluationLease{}, err
	}
	return EvaluationLease{Assignment: assign, WorkerID: workerID, ExpiresAt: time.UnixMilli(expiresMs)}, nil
}

// Retry releases an active lease back to pending state with lastErr recorded.
func (q *SQLDeferredQueue) Retry(ctx context.Context, id, workerID, lastErr string) error {
	nowMs := q.now().UnixMilli()
	res, err := q.db.ExecContext(ctx,
		`UPDATE deferred_evaluations SET status='pending', lease_token='', expires_at=0, available_at=?, last_error=?
		 WHERE id=? AND status='leased' AND lease_token=? AND expires_at > ?`,
		nowMs, lastErr, id, workerID, nowMs)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrLeaseNotFound
	}
	return nil
}

// Complete marks a leased assignment finished and records final redacted scores.
func (q *SQLDeferredQueue) Complete(ctx context.Context, id, workerID string, scores map[string]any) error {
	nowMs := q.now().UnixMilli()
	scoresRaw, err := json.Marshal(RedactMap(scores))
	if err != nil {
		return fmt.Errorf("encode deferred scores: %w", err)
	}
	res, err := q.db.ExecContext(ctx,
		`UPDATE deferred_evaluations SET status='completed', lease_token='', scores_json=?
		 WHERE id=? AND status='leased' AND lease_token=? AND expires_at > ?`,
		string(scoresRaw), id, workerID, nowMs)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrLeaseNotFound
	}
	return nil
}

// getAssignment reconstructs an EvaluationAssignment for a stored id.
func (q *SQLDeferredQueue) getAssignment(ctx context.Context, id string) (EvaluationAssignment, error) {
	var assign EvaluationAssignment
	var eventJSON, scoresJSON string
	var createdAt int64
	err := q.db.QueryRowContext(ctx,
		`SELECT policy_name, policy_version, event_json, attempts, status, last_error, scores_json, created_at
		 FROM deferred_evaluations WHERE id=?`, id).
		Scan(&assign.PolicyName, &assign.PolicyVersion, &eventJSON, &assign.Attempts, &assign.Status, &assign.LastError, &scoresJSON, &createdAt)
	if err != nil {
		return EvaluationAssignment{}, err
	}
	assign.ID = id
	assign.CreatedAt = time.UnixMilli(createdAt)
	if err := json.Unmarshal([]byte(eventJSON), &assign.Event); err != nil {
		return EvaluationAssignment{}, err
	}
	if strings.TrimSpace(scoresJSON) != "" {
		if err := json.Unmarshal([]byte(scoresJSON), &assign.Scores); err != nil {
			return EvaluationAssignment{}, err
		}
	}
	return assign, nil
}

// sqlDeferredPending is an intermediate row decoded during Claim before the lease update.
type sqlDeferredPending struct {
	id            string
	policyName    string
	policyVersion string
	eventJSON     string
	attempts      int
	lastError     string
	scoresJSON    string
	createdAt     int64
}

// assignment rebuilds an EvaluationAssignment from the pending row with the given attempt count.
func (p sqlDeferredPending) assignment(attempts int) EvaluationAssignment {
	var ev OnlineEvent
	if err := json.Unmarshal([]byte(p.eventJSON), &ev); err != nil {
		ev = OnlineEvent{}
	}
	var scores map[string]any
	if strings.TrimSpace(p.scoresJSON) != "" {
		_ = json.Unmarshal([]byte(p.scoresJSON), &scores)
	}
	return EvaluationAssignment{
		ID:            p.id,
		PolicyName:    p.policyName,
		PolicyVersion: p.policyVersion,
		Event:         ev,
		Attempts:      attempts,
		Status:        "leased",
		CreatedAt:     time.UnixMilli(p.createdAt),
		LastError:     p.lastError,
		Scores:        scores,
	}
}
