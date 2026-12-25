// Package evals implements memory and SQLite contract.EvalCaptureStore backends with automatic privacy redaction.
package evals

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/store"
)

// sqliteEvalCaptureSchema creates the tables for scores and for the daily count of evaluator calls.
const sqliteEvalCaptureSchema = `
CREATE TABLE IF NOT EXISTS eval_captures (
	id TEXT PRIMARY KEY,
	response_id TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	outcome TEXT NOT NULL DEFAULT '',
	scores_json TEXT NOT NULL,
	metadata_json TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_eval_captures_created_at ON eval_captures(created_at);
CREATE TABLE IF NOT EXISTS eval_daily_calls (
	agent TEXT NOT NULL,
	day TEXT NOT NULL,
	calls INTEGER NOT NULL,
	PRIMARY KEY (agent, day)
);
`

// MemoryStore is a concurrency-safe in-memory implementation of contract.EvalCaptureStore.
type MemoryStore struct {
	mu      sync.RWMutex
	records map[string]contract.EvalCaptureRecord
	calls   map[string]int
}

// NewMemoryStore initializes an empty in-memory eval capture store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		records: make(map[string]contract.EvalCaptureRecord),
		calls:   make(map[string]int),
	}
}

// Save redacts sensitive fields and stores rec in memory.
func (m *MemoryStore) Save(_ context.Context, rec contract.EvalCaptureRecord) error {
	prepared := prepareEvalRecord(rec)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[prepared.ID] = prepared
	return nil
}

// ReserveEvalCall counts one evaluator call for this process.
func (m *MemoryStore) ReserveEvalCall(_ context.Context, agent, day string, limit int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := agent + "\x00" + day
	if m.calls[key] >= limit {
		return false, nil
	}
	m.calls[key]++
	return true, nil
}

// Get retrieves a stored eval capture by ID, returning nil, nil when absent.
func (m *MemoryStore) Get(_ context.Context, id string) (*contract.EvalCaptureRecord, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("eval capture id must be non-empty")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.records[id]
	if !ok {
		return nil, nil
	}
	cp := rec
	cp.Scores = cloneEvalMap(rec.Scores)
	cp.Metadata = cloneEvalMap(rec.Metadata)
	return &cp, nil
}

// List returns up to limit most recent eval captures sorted newest first.
func (m *MemoryStore) List(_ context.Context, limit int) ([]contract.EvalCaptureRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]contract.EvalCaptureRecord, 0, len(m.records))
	for _, rec := range m.records {
		cp := rec
		cp.Scores = cloneEvalMap(rec.Scores)
		cp.Metadata = cloneEvalMap(rec.Metadata)
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListPage returns one keyset-paginated slice of eval captures ordered newest first plus an opaque next cursor.
func (m *MemoryStore) ListPage(_ context.Context, cursor string, limit int) ([]contract.EvalCaptureRecord, string, error) {
	cTime, cID, hasCursor, err := decodeEvalCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	pageSize := normalizeEvalPageLimit(limit)
	m.mu.RLock()
	out := make([]contract.EvalCaptureRecord, 0, len(m.records))
	for _, rec := range m.records {
		// Skip entries at or before the keyset cursor when resuming pagination.
		if hasCursor && !isAfterEvalCursor(rec.CreatedAt, rec.ID, cTime, cID) {
			continue
		}
		cp := rec
		cp.Scores = cloneEvalMap(rec.Scores)
		cp.Metadata = cloneEvalMap(rec.Metadata)
		out = append(out, cp)
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	page, next := paginateEvalRecords(out, pageSize)
	return page, next, nil
}

// SQLiteStore implements contract.EvalCaptureStore backed by pure-Go SQLite.
type SQLiteStore struct {
	db    *sql.DB
	owned bool
}

// NewSQLiteStore opens a SQLite database at path and applies the eval capture schema migration.
func NewSQLiteStore(path string) (*SQLiteStore, error) {
	db, err := store.OpenSQLiteDB(path)
	if err != nil {
		return nil, err
	}
	s, err := NewSQLiteStoreWithDB(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s.owned = true
	return s, nil
}

// NewSQLiteStoreWithDB attaches an eval capture store to an existing *sql.DB connection.
func NewSQLiteStoreWithDB(db *sql.DB) (*SQLiteStore, error) {
	if db == nil {
		return nil, fmt.Errorf("sqlite db must be non-nil")
	}
	if _, err := db.Exec(sqliteEvalCaptureSchema); err != nil {
		return nil, fmt.Errorf("migrate eval_captures schema: %w", err)
	}
	return &SQLiteStore{db: db}, nil
}

// Close closes the underlying database when owned by this store.
func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil || !s.owned {
		return nil
	}
	return s.db.Close()
}

// Save redacts sensitive values and persists an eval capture row into SQLite.
func (s *SQLiteStore) Save(ctx context.Context, rec contract.EvalCaptureRecord) error {
	prepared := prepareEvalRecord(rec)
	scoresRaw, err := json.Marshal(prepared.Scores)
	if err != nil {
		return fmt.Errorf("encode eval scores: %w", err)
	}
	metaRaw, err := json.Marshal(prepared.Metadata)
	if err != nil {
		return fmt.Errorf("encode eval metadata: %w", err)
	}
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO eval_captures (id, response_id, session_id, user_id, outcome, scores_json, metadata_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   response_id = excluded.response_id,
		   session_id = excluded.session_id,
		   user_id = excluded.user_id,
		   outcome = excluded.outcome,
		   scores_json = excluded.scores_json,
		   metadata_json = excluded.metadata_json,
		   created_at = excluded.created_at`,
		prepared.ID, prepared.ResponseID, prepared.SessionID, prepared.UserID,
		prepared.Outcome, string(scoresRaw), string(metaRaw),
		prepared.CreatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

// ReserveEvalCall counts one evaluator call. The single statement keeps processes from passing the limit together.
func (s *SQLiteStore) ReserveEvalCall(ctx context.Context, agent, day string, limit int) (bool, error) {
	var calls int
	err := s.db.QueryRowContext(ctx, `INSERT INTO eval_daily_calls (agent, day, calls) VALUES (?, ?, 1)
		 ON CONFLICT(agent, day) DO UPDATE SET calls = calls + 1 WHERE calls < ? RETURNING calls`, agent, day, limit).Scan(&calls)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if calls == 1 {
		// A leftover row costs nothing, so failing to remove it must not stop the call.
		_, _ = s.db.ExecContext(ctx, `DELETE FROM eval_daily_calls WHERE day < ?`, dayBefore(day))
	}
	return true, nil
}

// dayBefore returns the day before a YYYY-MM-DD day. Counts older than that are removed when a new day starts.
// Servers whose clocks differ may still be counting yesterday.
func dayBefore(day string) string {
	parsed, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return ""
	}
	return parsed.AddDate(0, 0, -1).Format(time.DateOnly)
}

// Get retrieves an eval capture by ID, returning nil, nil when absent.
func (s *SQLiteStore) Get(ctx context.Context, id string) (*contract.EvalCaptureRecord, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("eval capture id must be non-empty")
	}
	var rec contract.EvalCaptureRecord
	var scoresRaw, metaRaw, ts string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT id, response_id, session_id, user_id, outcome, scores_json, metadata_json, created_at FROM eval_captures WHERE id = ?`,
		id,
	).Scan(&rec.ID, &rec.ResponseID, &rec.SessionID, &rec.UserID, &rec.Outcome, &scoresRaw, &metaRaw, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := decodeEvalFields(&rec, scoresRaw, metaRaw, ts); err != nil {
		return nil, err
	}
	return &rec, nil
}

// List returns up to limit newest eval captures ordered directly by SQLite.
func (s *SQLiteStore) List(ctx context.Context, limit int) ([]contract.EvalCaptureRecord, error) {
	query := `SELECT id, response_id, session_id, user_id, outcome, scores_json, metadata_json, created_at FROM eval_captures ORDER BY created_at DESC, id ASC`
	var args []any
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contract.EvalCaptureRecord
	for rows.Next() {
		var rec contract.EvalCaptureRecord
		var scoresRaw, metaRaw, ts string
		if err := rows.Scan(&rec.ID, &rec.ResponseID, &rec.SessionID, &rec.UserID, &rec.Outcome, &scoresRaw, &metaRaw, &ts); err != nil {
			return nil, err
		}
		if err := decodeEvalFields(&rec, scoresRaw, metaRaw, ts); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ListPage returns one keyset-paginated slice of eval captures ordered by created_at DESC, id ASC.
func (s *SQLiteStore) ListPage(ctx context.Context, cursor string, limit int) ([]contract.EvalCaptureRecord, string, error) {
	cTime, cID, hasCursor, err := decodeEvalCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	pageSize := normalizeEvalPageLimit(limit)
	query := `SELECT id, response_id, session_id, user_id, outcome, scores_json, metadata_json, created_at FROM eval_captures`
	var args []any
	// Apply keyset predicate strictly matching ORDER BY created_at DESC, id ASC.
	if hasCursor {
		cTS := cTime.UTC().Format(time.RFC3339Nano)
		query += ` WHERE created_at < ? OR (created_at = ? AND id > ?)`
		args = append(args, cTS, cTS, cID)
	}
	query += ` ORDER BY created_at DESC, id ASC LIMIT ?`
	args = append(args, pageSize+1)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out, err := scanEvalRows(rows)
	if err != nil {
		return nil, "", err
	}
	page, next := paginateEvalRecords(out, pageSize)
	return page, next, nil
}

// scanEvalRows decodes all eval_captures rows from an open SQL result set.
func scanEvalRows(rows *sql.Rows) ([]contract.EvalCaptureRecord, error) {
	var out []contract.EvalCaptureRecord
	for rows.Next() {
		var rec contract.EvalCaptureRecord
		var scoresRaw, metaRaw, ts string
		if err := rows.Scan(&rec.ID, &rec.ResponseID, &rec.SessionID, &rec.UserID, &rec.Outcome, &scoresRaw, &metaRaw, &ts); err != nil {
			return nil, err
		}
		if err := decodeEvalFields(&rec, scoresRaw, metaRaw, ts); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// normalizeEvalPageLimit defaults non-positive page limits to 25.
func normalizeEvalPageLimit(limit int) int {
	if limit <= 0 {
		return 25
	}
	return limit
}

// encodeEvalCursor encodes a keyset (created_at, id) position as base64url.
func encodeEvalCursor(ts time.Time, id string) string {
	raw := ts.UTC().Format(time.RFC3339Nano) + "|" + id
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeEvalCursor parses an optional opaque keyset cursor into (timestamp, id, present).
func decodeEvalCursor(cursor string) (time.Time, string, bool, error) {
	trimmed := strings.TrimSpace(cursor)
	if trimmed == "" {
		return time.Time{}, "", false, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		return time.Time{}, "", false, fmt.Errorf("%w: invalid eval cursor: %w", contract.ErrInvalidCursor, err)
	}
	tsStr, id, ok := strings.Cut(string(raw), "|")
	// Require both timestamp and record ID separator to prevent partial keyset queries.
	if !ok || strings.TrimSpace(id) == "" {
		return time.Time{}, "", false, fmt.Errorf("%w: invalid eval cursor format", contract.ErrInvalidCursor)
	}
	parsed, err := time.Parse(time.RFC3339Nano, tsStr)
	if err != nil {
		return time.Time{}, "", false, fmt.Errorf("%w: invalid eval cursor timestamp: %w", contract.ErrInvalidCursor, err)
	}
	return parsed, id, true, nil
}

// isAfterEvalCursor reports whether (ts, id) strictly follows (cursorTS, cursorID) under DESC/ASC ordering.
func isAfterEvalCursor(ts time.Time, id string, cursorTS time.Time, cursorID string) bool {
	if ts.Before(cursorTS) {
		return true
	}
	return ts.Equal(cursorTS) && id > cursorID
}

// paginateEvalRecords trims records to pageSize and returns next cursor when an extra lookahead row exists.
func paginateEvalRecords(records []contract.EvalCaptureRecord, pageSize int) ([]contract.EvalCaptureRecord, string) {
	if len(records) <= pageSize {
		return records, ""
	}
	last := records[pageSize-1]
	return records[:pageSize], encodeEvalCursor(last.CreatedAt, last.ID)
}

// prepareEvalRecord assigns defaults and applies privacy redaction prior to persistence.
func prepareEvalRecord(rec contract.EvalCaptureRecord) contract.EvalCaptureRecord {
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = newEvalID()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	rec.Scores = RedactMap(rec.Scores)
	rec.Metadata = RedactMap(rec.Metadata)
	return rec
}

// decodeEvalFields decodes scores JSON, metadata JSON, and RFC3339Nano timestamp.
func decodeEvalFields(rec *contract.EvalCaptureRecord, scoresRaw, metaRaw, ts string) error {
	if err := json.Unmarshal([]byte(scoresRaw), &rec.Scores); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(metaRaw), &rec.Metadata); err != nil {
		return err
	}
	if rec.Scores == nil {
		rec.Scores = map[string]any{}
	}
	if rec.Metadata == nil {
		rec.Metadata = map[string]any{}
	}
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, ts)
	return nil
}

// cloneEvalMap deep-copies an eval map via JSON round-trip.
func cloneEvalMap(in map[string]any) map[string]any {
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

// newEvalID generates a random hex identifier prefixed with "eval_".
func newEvalID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "eval_" + hex.EncodeToString(buf[:])
}
