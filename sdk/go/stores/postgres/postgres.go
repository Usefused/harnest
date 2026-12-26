// Package postgres provides an opt-in PostgreSQL harnest.SessionStore backed by pgx/v5.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/usefused/harnest/sdk/go/harnest"
)

var validTablePrefix = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// Config configures DSN, optional table prefix, and automatic schema migration for Store.
type Config struct {
	DSN          string
	TablePrefix  string
	CreateSchema bool
}

// Store implements harnest.SessionStore against PostgreSQL using pgx/v5.
type Store struct {
	mu          sync.Mutex
	conn        *pgx.Conn
	sessionsTbl string
	journalTbl  string
}

// Compile-time check ensuring Store satisfies harnest.SessionStore.
var _ harnest.SessionStore = (*Store)(nil)

// New connects to PostgreSQL using cfg and optionally creates session and journal tables.
func New(ctx context.Context, cfg Config) (*Store, error) {
	// Reject blank DSNs upfront so callers get a clear configuration error.
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, fmt.Errorf("postgres store requires non-empty DSN")
	}
	sessionsTbl, journalTbl, err := tableNames(cfg.TablePrefix)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.Connect(ctx, cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	s := &Store{conn: conn, sessionsTbl: sessionsTbl, journalTbl: journalTbl}
	if cfg.CreateSchema {
		if err := s.ensureSchema(ctx); err != nil {
			_ = conn.Close(ctx)
			return nil, err
		}
	}
	return s, nil
}

// tableNames validates prefix and returns parameterized session and journal table names.
func tableNames(prefix string) (string, string, error) {
	p := strings.TrimSpace(prefix)
	if p == "" {
		p = "harnest_"
	}
	// Restrict table prefixes to safe SQL identifiers to block SQL injection.
	if !validTablePrefix.MatchString(p) {
		return "", "", fmt.Errorf("invalid postgres table prefix %q", prefix)
	}
	return p + "sessions", p + "journal", nil
}

// ensureSchema creates session and journal tables idempotently when CreateSchema is true.
func (s *Store) ensureSchema(ctx context.Context) error {
	ddl := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL DEFAULT '',
	payload JSONB NOT NULL,
	expires_at TIMESTAMPTZ,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE TABLE IF NOT EXISTS %s (
	session_id TEXT NOT NULL,
	key TEXT NOT NULL,
	value JSONB NOT NULL,
	PRIMARY KEY (session_id, key)
);`, s.sessionsTbl, s.journalTbl)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.conn.Exec(ctx, ddl)
	return err
}

// Close closes the underlying PostgreSQL connection.
func (s *Store) Close(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return nil
	}
	return s.conn.Close(ctx)
}

// GetSession retrieves a non-expired session record by ID, returning (nil, nil) when absent.
func (s *Store) GetSession(ctx context.Context, sessionID string) (*harnest.SessionRecord, error) {
	q := fmt.Sprintf(`SELECT payload FROM %s WHERE id = $1 AND (expires_at IS NULL OR expires_at > NOW())`, s.sessionsTbl)
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw []byte
	err := s.conn.QueryRow(ctx, q, sessionID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec harnest.SessionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// PutSession inserts or updates a session record atomically.
func (s *Store) PutSession(ctx context.Context, rec *harnest.SessionRecord) error {
	if rec == nil || strings.TrimSpace(rec.ID) == "" {
		return fmt.Errorf("session record requires non-empty id")
	}
	cp := *rec
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(&cp)
	if err != nil {
		return err
	}
	q := fmt.Sprintf(`
INSERT INTO %s (id, user_id, payload, expires_at, updated_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (id) DO UPDATE SET
	user_id = EXCLUDED.user_id,
	payload = EXCLUDED.payload,
	expires_at = EXCLUDED.expires_at,
	updated_at = EXCLUDED.updated_at`, s.sessionsTbl)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.conn.Exec(ctx, q, cp.ID, cp.UserID, raw, cp.ExpiresAt, cp.UpdatedAt)
	return err
}

// DeleteSession removes a session and all of its durable journal entries.
func (s *Store) DeleteSession(ctx context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.conn.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE session_id = $1`, s.journalTbl), sessionID); err != nil {
		return err
	}
	_, err := s.conn.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, s.sessionsTbl), sessionID)
	return err
}

// ListSessions lists non-expired sessions owned by userID (or all sessions when userID is blank).
func (s *Store) ListSessions(ctx context.Context, userID string) ([]*harnest.SessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		rows pgx.Rows
		err  error
	)
	if strings.TrimSpace(userID) == "" {
		rows, err = s.conn.Query(ctx, fmt.Sprintf(`SELECT payload FROM %s WHERE expires_at IS NULL OR expires_at > NOW() ORDER BY updated_at DESC`, s.sessionsTbl))
	} else {
		rows, err = s.conn.Query(ctx, fmt.Sprintf(`SELECT payload FROM %s WHERE user_id = $1 AND (expires_at IS NULL OR expires_at > NOW()) ORDER BY updated_at DESC`, s.sessionsTbl), userID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*harnest.SessionRecord
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var rec harnest.SessionRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, err
		}
		out = append(out, &rec)
	}
	return out, rows.Err()
}

// GetJournal retrieves one durable journal entry by session ID and key.
func (s *Store) GetJournal(ctx context.Context, sessionID string, key string) (any, bool, error) {
	q := fmt.Sprintf(`SELECT value FROM %s WHERE session_id = $1 AND key = $2`, s.journalTbl)
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw []byte
	err := s.conn.QueryRow(ctx, q, sessionID, key).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var val any
	if err := json.Unmarshal(raw, &val); err != nil {
		return nil, false, err
	}
	return val, true, nil
}

// PutJournal inserts or overwrites one durable journal entry for sessionID and key.
func (s *Store) PutJournal(ctx context.Context, sessionID string, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	q := fmt.Sprintf(`
INSERT INTO %s (session_id, key, value) VALUES ($1, $2, $3)
ON CONFLICT (session_id, key) DO UPDATE SET value = EXCLUDED.value`, s.journalTbl)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.conn.Exec(ctx, q, sessionID, key, raw)
	return err
}
