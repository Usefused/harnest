// Package feedback implements memory and SQLite contract.FeedbackStore backends with datastore-side filtering.
package feedback

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/store"
)

// sqliteFeedbackSchema creates the feedback table and query filter indexes.
const sqliteFeedbackSchema = `
CREATE TABLE IF NOT EXISTS feedback (
	id TEXT PRIMARY KEY,
	response_id TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	vote TEXT NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	comment TEXT NOT NULL DEFAULT '',
	metadata_json TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_feedback_response_id ON feedback(response_id);
CREATE INDEX IF NOT EXISTS idx_feedback_session_id ON feedback(session_id);
CREATE INDEX IF NOT EXISTS idx_feedback_user_id ON feedback(user_id);
`

// MemoryStore is a concurrency-safe in-memory implementation of contract.FeedbackStore.
type MemoryStore struct {
	mu      sync.RWMutex
	records []contract.FeedbackRecord
}

// NewMemoryStore initializes an empty in-memory feedback store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{}
}

// Save assigns defaults, deep-copies metadata, and persists a FeedbackRecord in memory.
func (m *MemoryStore) Save(_ context.Context, rec contract.FeedbackRecord) (*contract.FeedbackRecord, error) {
	prepared, err := prepareFeedbackRecord(rec)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, prepared)
	cp := cloneFeedbackRecord(prepared)
	return &cp, nil
}

// Query filters feedback records by ResponseID, SessionID, UserID, Limit, and Offset inside the store.
func (m *MemoryStore) Query(_ context.Context, q contract.FeedbackQuery) ([]contract.FeedbackRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	matched := make([]contract.FeedbackRecord, 0, len(m.records))
	for _, rec := range m.records {
		if !matchesFeedbackQuery(rec, q) {
			continue
		}
		matched = append(matched, cloneFeedbackRecord(rec))
	}
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CreatedAt.After(matched[j].CreatedAt)
		}
		return matched[i].ID < matched[j].ID
	})
	return sliceFeedbackPage(matched, q.Limit, q.Offset), nil
}

// SQLiteStore implements contract.FeedbackStore backed by pure-Go SQLite with SQL-side query predicates.
type SQLiteStore struct {
	db    *sql.DB
	owned bool
}

// NewSQLiteStore opens a SQLite database at path and applies the feedback schema migration.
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

// NewSQLiteStoreWithDB attaches a feedback store to an existing *sql.DB connection.
func NewSQLiteStoreWithDB(db *sql.DB) (*SQLiteStore, error) {
	if db == nil {
		return nil, fmt.Errorf("sqlite db must be non-nil")
	}
	if _, err := db.Exec(sqliteFeedbackSchema); err != nil {
		return nil, fmt.Errorf("migrate feedback schema: %w", err)
	}
	// Migrate durable state and outbox tables alongside the base feedback table.
	if _, err := db.Exec(sqliteFeedbackStateSchema); err != nil {
		return nil, fmt.Errorf("migrate feedback_state schema: %w", err)
	}
	if _, err := db.Exec(sqliteFeedbackOutboxSchema); err != nil {
		return nil, fmt.Errorf("migrate feedback_outbox schema: %w", err)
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

// Save validates and persists a FeedbackRecord into SQLite.
func (s *SQLiteStore) Save(ctx context.Context, rec contract.FeedbackRecord) (*contract.FeedbackRecord, error) {
	prepared, err := prepareFeedbackRecord(rec)
	if err != nil {
		return nil, err
	}
	metaRaw, err := json.Marshal(prepared.Metadata)
	if err != nil {
		return nil, fmt.Errorf("encode feedback metadata: %w", err)
	}
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO feedback (id, response_id, session_id, user_id, vote, reason, comment, metadata_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   response_id = excluded.response_id,
		   session_id = excluded.session_id,
		   user_id = excluded.user_id,
		   vote = excluded.vote,
		   reason = excluded.reason,
		   comment = excluded.comment,
		   metadata_json = excluded.metadata_json,
		   created_at = excluded.created_at`,
		prepared.ID, prepared.ResponseID, prepared.SessionID, prepared.UserID,
		prepared.Vote, prepared.Reason, prepared.Comment, string(metaRaw),
		prepared.CreatedAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite save feedback: %w", err)
	}
	cp := cloneFeedbackRecord(prepared)
	return &cp, nil
}

// Query applies ResponseID, SessionID, UserID, Limit, and Offset predicates inside SQLite.
func (s *SQLiteStore) Query(ctx context.Context, q contract.FeedbackQuery) ([]contract.FeedbackRecord, error) {
	query, args := buildFeedbackQuerySQL(q)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite query feedback: %w", err)
	}
	defer rows.Close()
	return scanFeedbackRows(rows)
}

// buildFeedbackQuerySQL constructs a parameterized WHERE/ORDER/LIMIT/OFFSET SQL statement.
func buildFeedbackQuerySQL(q contract.FeedbackQuery) (string, []any) {
	var clauses []string
	var args []any
	if q.ResponseID != "" {
		clauses = append(clauses, "response_id = ?")
		args = append(args, q.ResponseID)
	}
	if q.SessionID != "" {
		clauses = append(clauses, "session_id = ?")
		args = append(args, q.SessionID)
	}
	if q.UserID != "" {
		clauses = append(clauses, "user_id = ?")
		args = append(args, q.UserID)
	}
	var b strings.Builder
	b.WriteString(`SELECT id, response_id, session_id, user_id, vote, reason, comment, metadata_json, created_at FROM feedback`)
	if len(clauses) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(clauses, " AND "))
	}
	b.WriteString(" ORDER BY created_at DESC, id ASC")
	// SQLite requires a LIMIT clause whenever OFFSET is set; -1 means no upper cap.
	if q.Limit > 0 {
		b.WriteString(" LIMIT ?")
		args = append(args, q.Limit)
	} else if q.Offset > 0 {
		b.WriteString(" LIMIT -1")
	}
	if q.Offset > 0 {
		b.WriteString(" OFFSET ?")
		args = append(args, q.Offset)
	}
	return b.String(), args
}

// scanFeedbackRows decodes rows returned by a feedback SQL query.
func scanFeedbackRows(rows *sql.Rows) ([]contract.FeedbackRecord, error) {
	var out []contract.FeedbackRecord
	for rows.Next() {
		var rec contract.FeedbackRecord
		var metaRaw, ts string
		if err := rows.Scan(&rec.ID, &rec.ResponseID, &rec.SessionID, &rec.UserID, &rec.Vote, &rec.Reason, &rec.Comment, &metaRaw, &ts); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(metaRaw), &rec.Metadata); err != nil {
			return nil, fmt.Errorf("decode feedback metadata: %w", err)
		}
		if rec.Metadata == nil {
			rec.Metadata = map[string]any{}
		}
		rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// prepareFeedbackRecord validates required fields and fills ID, Metadata, and CreatedAt defaults.
func prepareFeedbackRecord(rec contract.FeedbackRecord) (contract.FeedbackRecord, error) {
	if strings.TrimSpace(rec.ResponseID) == "" {
		return contract.FeedbackRecord{}, fmt.Errorf("feedback response_id must be non-empty")
	}
	if strings.TrimSpace(rec.Vote) == "" {
		return contract.FeedbackRecord{}, fmt.Errorf("feedback vote must be non-empty")
	}
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = newFeedbackID()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	if rec.Metadata == nil {
		rec.Metadata = map[string]any{}
	}
	return cloneFeedbackRecord(rec), nil
}

// matchesFeedbackQuery checks non-empty filter fields against a single record.
func matchesFeedbackQuery(rec contract.FeedbackRecord, q contract.FeedbackQuery) bool {
	if q.ResponseID != "" && rec.ResponseID != q.ResponseID {
		return false
	}
	if q.SessionID != "" && rec.SessionID != q.SessionID {
		return false
	}
	if q.UserID != "" && rec.UserID != q.UserID {
		return false
	}
	return true
}

// sliceFeedbackPage applies non-negative offset and optional positive limit to sorted results.
func sliceFeedbackPage(items []contract.FeedbackRecord, limit, offset int) []contract.FeedbackRecord {
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return []contract.FeedbackRecord{}
	}
	items = items[offset:]
	if limit > 0 && len(items) > limit {
		return items[:limit]
	}
	return items
}

// cloneFeedbackRecord deep-copies a FeedbackRecord's metadata map.
func cloneFeedbackRecord(rec contract.FeedbackRecord) contract.FeedbackRecord {
	raw, err := json.Marshal(rec.Metadata)
	if err == nil {
		var cp map[string]any
		if json.Unmarshal(raw, &cp) == nil {
			rec.Metadata = cp
		}
	}
	if rec.Metadata == nil {
		rec.Metadata = map[string]any{}
	}
	return rec
}

// newFeedbackID generates a random hex identifier prefixed with "fb_".
func newFeedbackID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "fb_" + hex.EncodeToString(buf[:])
}
