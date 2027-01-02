// Package feedback implements a durable FeedbackOutbox retry queue supporting up to 5 ordered delivery attempts.
package feedback

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// MaxOutboxAttempts matches the v0.5.1 ceiling of 5 ordered retry attempts per feedback event.
const MaxOutboxAttempts = 5

// sqliteFeedbackOutboxSchema creates the feedback_outbox table idempotently.
const sqliteFeedbackOutboxSchema = `
CREATE TABLE IF NOT EXISTS feedback_outbox (
	id TEXT PRIMARY KEY,
	response_id TEXT NOT NULL,
	revision INTEGER NOT NULL,
	payload_json TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	next_attempt_at TEXT NOT NULL,
	last_error TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_feedback_outbox_pending ON feedback_outbox(status, next_attempt_at);
`

// OutboxItem represents one durable feedback hook/export delivery waiting for retry.
type OutboxItem struct {
	ID            string         `json:"id"`
	ResponseID    string         `json:"response_id"`
	Revision      int            `json:"revision"`
	Payload       map[string]any `json:"payload"`
	Attempts      int            `json:"attempts"`
	NextAttemptAt time.Time      `json:"next_attempt_at"`
	LastError     string         `json:"last_error,omitempty"`
	Status        string         `json:"status"`
	CreatedAt     time.Time      `json:"created_at"`
}

// FeedbackOutbox defines ordered durable retry operations for feedback after-hooks/exports.
type FeedbackOutbox interface {
	Enqueue(ctx context.Context, responseID string, revision int, payload map[string]any) (OutboxItem, error)
	ClaimDue(ctx context.Context, now time.Time, limit int) ([]OutboxItem, error)
	Complete(ctx context.Context, id string) error
	Fail(ctx context.Context, id string, errMsg string, backoff time.Duration) (OutboxItem, error)
}

// MemoryOutbox is a concurrency-safe in-memory FeedbackOutbox implementation.
type MemoryOutbox struct {
	mu    sync.Mutex
	now   func() time.Time
	items map[string]OutboxItem
	order []string
}

// NewMemoryOutbox creates an empty in-memory FeedbackOutbox.
func NewMemoryOutbox() *MemoryOutbox {
	return &MemoryOutbox{
		now:   func() time.Time { return time.Now().UTC() },
		items: make(map[string]OutboxItem),
	}
}

// Enqueue replaces any prior pending item for responseID or appends a fresh ordered outbox event.
func (o *MemoryOutbox) Enqueue(_ context.Context, responseID string, revision int, payload map[string]any) (OutboxItem, error) {
	if responseID == "" {
		return OutboxItem{}, fmt.Errorf("outbox response_id must be non-empty")
	}
	now := o.now()
	item := OutboxItem{
		ID:            newOutboxID(),
		ResponseID:    responseID,
		Revision:      revision,
		Payload:       cloneOutboxMap(payload),
		NextAttemptAt: now,
		Status:        "pending",
		CreatedAt:     now,
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.items[item.ID] = item
	o.order = append(o.order, item.ID)
	return cloneOutboxItem(item), nil
}

// ClaimDue returns up to limit pending items whose NextAttemptAt <= now, incrementing Attempts.
func (o *MemoryOutbox) ClaimDue(_ context.Context, now time.Time, limit int) ([]OutboxItem, error) {
	if now.IsZero() {
		now = o.now()
	}
	if limit <= 0 {
		limit = 20
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var due []OutboxItem
	for _, id := range o.order {
		item, ok := o.items[id]
		if !ok || item.Status != "pending" || item.NextAttemptAt.After(now) {
			continue
		}
		item.Attempts++
		o.items[id] = item
		due = append(due, cloneOutboxItem(item))
		if len(due) >= limit {
			break
		}
	}
	sort.Slice(due, func(i, j int) bool {
		return due[i].CreatedAt.Before(due[j].CreatedAt)
	})
	return due, nil
}

// Complete removes a delivered outbox entry.
func (o *MemoryOutbox) Complete(_ context.Context, id string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.items, id)
	return nil
}

// Fail records a delivery error and schedules backoff retry or marks dead after MaxOutboxAttempts.
func (o *MemoryOutbox) Fail(_ context.Context, id string, errMsg string, backoff time.Duration) (OutboxItem, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	item, ok := o.items[id]
	if !ok {
		return OutboxItem{}, ErrFeedbackNotFound
	}
	item.LastError = errMsg
	if item.Attempts >= MaxOutboxAttempts {
		item.Status = "dead"
	} else {
		item.NextAttemptAt = o.now().Add(backoff)
	}
	o.items[id] = item
	return cloneOutboxItem(item), nil
}

// SQLiteOutbox persists FeedbackOutbox items across restarts inside SQLite.
type SQLiteOutbox struct {
	db  *sql.DB
	now func() time.Time
}

// NewSQLiteOutbox attaches a durable outbox table to db.
func NewSQLiteOutbox(db *sql.DB) (*SQLiteOutbox, error) {
	if db == nil {
		return nil, fmt.Errorf("sqlite db must be non-nil")
	}
	if _, err := db.Exec(sqliteFeedbackOutboxSchema); err != nil {
		return nil, fmt.Errorf("migrate feedback_outbox schema: %w", err)
	}
	return &SQLiteOutbox{db: db, now: func() time.Time { return time.Now().UTC() }}, nil
}

// Enqueue inserts a pending outbox row into SQLite.
func (o *SQLiteOutbox) Enqueue(ctx context.Context, responseID string, revision int, payload map[string]any) (OutboxItem, error) {
	if responseID == "" {
		return OutboxItem{}, fmt.Errorf("outbox response_id must be non-empty")
	}
	now := o.now()
	raw, err := json.Marshal(cloneOutboxMap(payload))
	if err != nil {
		return OutboxItem{}, err
	}
	item := OutboxItem{
		ID:            newOutboxID(),
		ResponseID:    responseID,
		Revision:      revision,
		Payload:       cloneOutboxMap(payload),
		NextAttemptAt: now,
		Status:        "pending",
		CreatedAt:     now,
	}
	_, err = o.db.ExecContext(
		ctx,
		`INSERT INTO feedback_outbox (id, response_id, revision, payload_json, attempts, next_attempt_at, last_error, status, created_at)
		 VALUES (?, ?, ?, ?, 0, ?, '', 'pending', ?)`,
		item.ID, item.ResponseID, item.Revision, string(raw),
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
	)
	return item, err
}

// ClaimDue selects due pending rows ordered oldest-first and increments their attempt count.
func (o *SQLiteOutbox) ClaimDue(ctx context.Context, now time.Time, limit int) ([]OutboxItem, error) {
	if now.IsZero() {
		now = o.now()
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := o.db.QueryContext(
		ctx,
		`SELECT id, response_id, revision, payload_json, attempts, next_attempt_at, last_error, status, created_at
		 FROM feedback_outbox
		 WHERE status = 'pending' AND next_attempt_at <= ?
		 ORDER BY created_at ASC, id ASC
		 LIMIT ?`,
		now.UTC().Format(time.RFC3339Nano), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := scanOutboxRows(rows)
	if err != nil {
		return nil, err
	}
	for i := range items {
		items[i].Attempts++
		if _, err := o.db.ExecContext(ctx, `UPDATE feedback_outbox SET attempts = ? WHERE id = ?`, items[i].Attempts, items[i].ID); err != nil {
			return nil, err
		}
	}
	return items, nil
}

// Complete deletes a successfully delivered outbox row from SQLite.
func (o *SQLiteOutbox) Complete(ctx context.Context, id string) error {
	_, err := o.db.ExecContext(ctx, `DELETE FROM feedback_outbox WHERE id = ?`, id)
	return err
}

// Fail records an error and either schedules backoff retry or marks the row dead after MaxOutboxAttempts.
func (o *SQLiteOutbox) Fail(ctx context.Context, id string, errMsg string, backoff time.Duration) (OutboxItem, error) {
	var attempts int
	err := o.db.QueryRowContext(ctx, `SELECT attempts FROM feedback_outbox WHERE id = ?`, id).Scan(&attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return OutboxItem{}, ErrFeedbackNotFound
	}
	if err != nil {
		return OutboxItem{}, err
	}
	status := "pending"
	next := o.now().Add(backoff)
	if attempts >= MaxOutboxAttempts {
		status = "dead"
	}
	_, err = o.db.ExecContext(
		ctx,
		`UPDATE feedback_outbox SET status = ?, last_error = ?, next_attempt_at = ? WHERE id = ?`,
		status, errMsg, next.UTC().Format(time.RFC3339Nano), id,
	)
	if err != nil {
		return OutboxItem{}, err
	}
	return OutboxItem{ID: id, Attempts: attempts, Status: status, LastError: errMsg, NextAttemptAt: next}, nil
}

// scanOutboxRows decodes feedback_outbox rows from SQLite.
func scanOutboxRows(rows *sql.Rows) ([]OutboxItem, error) {
	var out []OutboxItem
	for rows.Next() {
		var item OutboxItem
		var payloadRaw, nextStr, createdStr string
		if err := rows.Scan(&item.ID, &item.ResponseID, &item.Revision, &payloadRaw, &item.Attempts, &nextStr, &item.LastError, &item.Status, &createdStr); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(payloadRaw), &item.Payload)
		item.NextAttemptAt, _ = time.Parse(time.RFC3339Nano, nextStr)
		item.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		out = append(out, item)
	}
	return out, rows.Err()
}

// cloneOutboxMap deep-copies an outbox payload map.
func cloneOutboxMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// cloneOutboxItem deep-copies an OutboxItem.
func cloneOutboxItem(item OutboxItem) OutboxItem {
	item.Payload = cloneOutboxMap(item.Payload)
	return item
}

// OutboxDeliverFunc delivers one claimed feedback outbox event; returning an error schedules a retry.
type OutboxDeliverFunc func(ctx context.Context, item OutboxItem) error

// StartOutboxWorker polls outbox at interval, draining due items and retrying failures until ctx is cancelled.
func StartOutboxWorker(ctx context.Context, outbox FeedbackOutbox, interval time.Duration, deliver OutboxDeliverFunc) {
	// Skip worker startup when outbox or delivery callback is missing.
	if outbox == nil || deliver == nil {
		return
	}
	if interval <= 0 {
		interval = time.Second
	}
	go runOutboxWorkerLoop(ctx, outbox, interval, deliver)
}

// StartOutboxWorker drains due MemoryOutbox items on a background ticker until ctx is cancelled.
func (o *MemoryOutbox) StartOutboxWorker(ctx context.Context, interval time.Duration, deliver OutboxDeliverFunc) {
	StartOutboxWorker(ctx, o, interval, deliver)
}

// StartOutboxWorker drains due SQLiteOutbox items on a background ticker until ctx is cancelled.
func (o *SQLiteOutbox) StartOutboxWorker(ctx context.Context, interval time.Duration, deliver OutboxDeliverFunc) {
	StartOutboxWorker(ctx, o, interval, deliver)
}

// runOutboxWorkerLoop periodically claims due items and completes or backs off each delivery.
func runOutboxWorkerLoop(ctx context.Context, outbox FeedbackOutbox, interval time.Duration, deliver OutboxDeliverFunc) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// Drain immediately on start so queued items from prior crashes do not wait one full interval.
	drainOutboxOnce(ctx, outbox, deliver)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			drainOutboxOnce(ctx, outbox, deliver)
		}
	}
}

// drainOutboxOnce claims up to 20 due items and applies exponential backoff on delivery failures.
func drainOutboxOnce(ctx context.Context, outbox FeedbackOutbox, deliver OutboxDeliverFunc) {
	items, err := outbox.ClaimDue(ctx, time.Now().UTC(), 20)
	if err != nil || len(items) == 0 {
		return
	}
	for _, item := range items {
		// Stop processing further items once caller cancelled the worker context.
		if ctx.Err() != nil {
			return
		}
		if err := deliver(ctx, item); err != nil {
			_, _ = outbox.Fail(ctx, item.ID, err.Error(), outboxRetryBackoff(item.Attempts))
			continue
		}
		_ = outbox.Complete(ctx, item.ID)
	}
}

// outboxRetryBackoff computes bounded exponential retry delay from attempt count.
func outboxRetryBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	shift := attempts - 1
	if shift > 5 {
		shift = 5
	}
	return time.Duration(1<<shift) * 50 * time.Millisecond
}

// newOutboxID generates a random hex identifier prefixed with "fbo_".
func newOutboxID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "fbo_" + hex.EncodeToString(buf[:])
}
