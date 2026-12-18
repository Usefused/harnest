// Package store implements contract.SessionStore backends for memory, PostgreSQL, and Redis.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"

	"harnest.dev/harnest/internal/goruntime/contract"
)

var validSQLIdent = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// PostgresConfig configures table names, pool size, and DSN for PostgresStore.
type PostgresConfig struct {
	DSN          string
	TablePrefix  string
	MaxConns     int
	CreateSchema bool
}

// postgresQueries holds validated, parameterized SQL statements for a configured table prefix.
type postgresQueries struct {
	sessionsTable string
	journalTable  string
	createSQL     string
	getSession    string
	putSession    string
	deleteSession string
	deleteJournal string
	listAll       string
	listByUser    string
	getJournal    string
	putJournal    string
}

// pgConnPool manages a bounded pool of pgx.Conn instances without requiring external pool dependencies.
type pgConnPool struct {
	cfg    *pgx.ConnConfig
	conns  chan *pgx.Conn
	mu     sync.Mutex
	closed bool
}

// newPGConnPool initializes a bounded connection pool using a parsed pgx.ConnConfig.
func newPGConnPool(cfg *pgx.ConnConfig, maxConns int) *pgConnPool {
	// Default to a modest pool size when caller did not specify MaxConns.
	if maxConns <= 0 {
		maxConns = 8
	}
	return &pgConnPool{
		cfg:   cfg,
		conns: make(chan *pgx.Conn, maxConns),
	}
}

// acquire returns an idle pgx.Conn from the pool or dials a fresh connection.
func (p *pgConnPool) acquire(ctx context.Context) (*pgx.Conn, error) {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	// Fail immediately if the store was already closed.
	if closed {
		return nil, fmt.Errorf("postgres store is closed")
	}
	select {
	case conn := <-p.conns:
		// Ping or return live idle connection; redial if connection closed.
		if conn != nil && !conn.IsClosed() {
			return conn, nil
		}
		return pgx.ConnectConfig(ctx, p.cfg)
	default:
		return pgx.ConnectConfig(ctx, p.cfg)
	}
}

// release returns a healthy connection to the idle channel or closes it on error or overflow.
func (p *pgConnPool) release(ctx context.Context, conn *pgx.Conn, opErr error) {
	// Guard against nil connections.
	if conn == nil {
		return
	}
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	// Discard connections that closed, saw errors, or belong to a shut-down pool.
	if closed || conn.IsClosed() || isFatalConnErr(opErr) {
		_ = conn.Close(ctx)
		return
	}
	select {
	case p.conns <- conn:
	default:
		_ = conn.Close(ctx)
	}
}

// close drains and closes all idle connections held in the pool.
func (p *pgConnPool) close(ctx context.Context) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	for {
		select {
		case conn := <-p.conns:
			if conn != nil {
				_ = conn.Close(ctx)
			}
		default:
			return
		}
	}
}

// isFatalConnErr distinguishes application-level ErrNoRows from transport failures.
func isFatalConnErr(err error) bool {
	// ErrNoRows leaves the underlying connection healthy for reuse.
	if err == nil || errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	return true
}

// PostgresStore implements contract.SessionStore backed by pgx/v5.
type PostgresStore struct {
	pool    *pgConnPool
	queries postgresQueries
}

// buildPostgresQueries validates the table prefix and constructs parameterized SQL statements.
func buildPostgresQueries(prefix string) (postgresQueries, error) {
	// Use standard prefix when caller omitted custom namespacing.
	if prefix == "" {
		prefix = "harnest_"
	}
	// Enforce strict identifier characters because table names cannot be SQL-parameterized.
	if !validSQLIdent.MatchString(prefix) {
		return postgresQueries{}, fmt.Errorf("invalid postgres table prefix %q", prefix)
	}
	sessTbl := prefix + "sessions"
	jourTbl := prefix + "journal"
	createSQL := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL DEFAULT '',
	messages JSONB NOT NULL DEFAULT '[]'::jsonb,
	state JSONB NOT NULL DEFAULT '{}'::jsonb,
	checkpoint JSONB,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS %s_user_idx ON %s (user_id);
CREATE TABLE IF NOT EXISTS %s (
	session_id TEXT NOT NULL,
	entry_key TEXT NOT NULL,
	value JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (session_id, entry_key)
);`, sessTbl, sessTbl, sessTbl, jourTbl)

	return postgresQueries{
		sessionsTable: sessTbl,
		journalTable:  jourTbl,
		createSQL:     createSQL,
		getSession:    fmt.Sprintf(`SELECT id, user_id, messages, state, checkpoint FROM %s WHERE id = $1`, sessTbl),
		putSession:    fmt.Sprintf(`INSERT INTO %s (id, user_id, messages, state, checkpoint, updated_at) VALUES ($1, $2, $3, $4, $5, NOW()) ON CONFLICT (id) DO UPDATE SET user_id = EXCLUDED.user_id, messages = EXCLUDED.messages, state = EXCLUDED.state, checkpoint = EXCLUDED.checkpoint, updated_at = NOW()`, sessTbl),
		deleteSession: fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, sessTbl),
		deleteJournal: fmt.Sprintf(`DELETE FROM %s WHERE session_id = $1`, jourTbl),
		listAll:       fmt.Sprintf(`SELECT id, user_id, messages, state, checkpoint FROM %s ORDER BY id ASC`, sessTbl),
		listByUser:    fmt.Sprintf(`SELECT id, user_id, messages, state, checkpoint FROM %s WHERE user_id = $1 ORDER BY id ASC`, sessTbl),
		getJournal:    fmt.Sprintf(`SELECT value FROM %s WHERE session_id = $1 AND entry_key = $2`, jourTbl),
		putJournal:    fmt.Sprintf(`INSERT INTO %s (session_id, entry_key, value, updated_at) VALUES ($1, $2, $3, NOW()) ON CONFLICT (session_id, entry_key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`, jourTbl),
	}, nil
}

// NewPostgresStore connects a pgx store using cfg and optionally initializes schema tables.
func NewPostgresStore(ctx context.Context, cfg PostgresConfig) (*PostgresStore, error) {
	// Reject blank DSN upfront before parsing connection configuration.
	if strings.TrimSpace(cfg.DSN) == "" {
		return nil, fmt.Errorf("postgres DSN must be non-empty")
	}
	queries, err := buildPostgresQueries(cfg.TablePrefix)
	if err != nil {
		return nil, err
	}
	connCfg, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("parse postgres DSN: %w", err)
	}
	store := &PostgresStore{
		pool:    newPGConnPool(connCfg, cfg.MaxConns),
		queries: queries,
	}
	// Create tables automatically when CreateSchema is requested.
	if cfg.CreateSchema {
		if err := store.EnsureSchema(ctx); err != nil {
			store.Close()
			return nil, err
		}
	}
	return store, nil
}

// EnsureSchema executes idempotent DDL statements to create session and journal tables.
func (s *PostgresStore) EnsureSchema(ctx context.Context) error {
	// Guard against uninitialized store.
	if s == nil || s.pool == nil {
		return fmt.Errorf("postgres store is not initialized")
	}
	conn, err := s.pool.acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire postgres conn: %w", err)
	}
	_, execErr := conn.Exec(ctx, s.queries.createSQL)
	s.pool.release(ctx, conn, execErr)
	if execErr != nil {
		return fmt.Errorf("init postgres schema: %w", execErr)
	}
	return nil
}

// Close closes all pooled PostgreSQL connections.
func (s *PostgresStore) Close() {
	// Allow safe Close calls on nil receivers.
	if s != nil && s.pool != nil {
		s.pool.close(context.Background())
	}
}

// GetSession loads a SessionRecord by ID using parameterized SQL.
func (s *PostgresStore) GetSession(ctx context.Context, sessionID string) (*contract.SessionRecord, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("session_id must be non-empty")
	}
	conn, err := s.pool.acquire(ctx)
	if err != nil {
		return nil, err
	}
	row := conn.QueryRow(ctx, s.queries.getSession, sessionID)
	rec, scanErr := scanSessionRow(row)
	s.pool.release(ctx, conn, scanErr)
	// Return nil, nil for absent rows per SessionStore contract.
	if errors.Is(scanErr, pgx.ErrNoRows) {
		return nil, nil
	}
	return rec, scanErr
}

// PutSession upserts a SessionRecord as JSONB columns using parameterized SQL.
func (s *PostgresStore) PutSession(ctx context.Context, rec *contract.SessionRecord) error {
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("session record and id must be non-empty")
	}
	msgsRaw, stateRaw, cpRaw, err := encodeSessionColumns(rec)
	if err != nil {
		return err
	}
	conn, err := s.pool.acquire(ctx)
	if err != nil {
		return err
	}
	_, execErr := conn.Exec(ctx, s.queries.putSession, rec.ID, rec.UserID, msgsRaw, stateRaw, cpRaw)
	s.pool.release(ctx, conn, execErr)
	return execErr
}

// DeleteSession deletes a session and its journal entries inside a transaction.
func (s *PostgresStore) DeleteSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("session_id must be non-empty")
	}
	conn, err := s.pool.acquire(ctx)
	if err != nil {
		return err
	}
	execErr := s.deleteSessionTx(ctx, conn, sessionID)
	s.pool.release(ctx, conn, execErr)
	return execErr
}

// deleteSessionTx executes transactional journal and session row deletion on one connection.
func (s *PostgresStore) deleteSessionTx(ctx context.Context, conn *pgx.Conn, sessionID string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, s.queries.deleteJournal, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, s.queries.deleteSession, sessionID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ListSessions lists sessions ordered by ID, optionally filtered by userID.
func (s *PostgresStore) ListSessions(ctx context.Context, userID string) ([]*contract.SessionRecord, error) {
	conn, err := s.pool.acquire(ctx)
	if err != nil {
		return nil, err
	}
	out, qErr := s.querySessions(ctx, conn, userID)
	s.pool.release(ctx, conn, qErr)
	return out, qErr
}

// querySessions runs the list query on an acquired connection and decodes all rows.
func (s *PostgresStore) querySessions(ctx context.Context, conn *pgx.Conn, userID string) ([]*contract.SessionRecord, error) {
	var rows pgx.Rows
	var err error
	// Use dedicated parameterized query when filtering by userID.
	if userID == "" {
		rows, err = conn.Query(ctx, s.queries.listAll)
	} else {
		rows, err = conn.Query(ctx, s.queries.listByUser, userID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*contract.SessionRecord
	for rows.Next() {
		rec, scanErr := scanSessionRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetJournal fetches a JSON-encoded journal entry by sessionID and key.
func (s *PostgresStore) GetJournal(ctx context.Context, sessionID string, key string) (any, bool, error) {
	if sessionID == "" || key == "" {
		return nil, false, fmt.Errorf("session_id and journal key must be non-empty")
	}
	conn, err := s.pool.acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	var raw []byte
	scanErr := conn.QueryRow(ctx, s.queries.getJournal, sessionID, key).Scan(&raw)
	s.pool.release(ctx, conn, scanErr)
	if errors.Is(scanErr, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if scanErr != nil {
		return nil, false, scanErr
	}
	var val any
	if err := json.Unmarshal(raw, &val); err != nil {
		return nil, false, err
	}
	return val, true, nil
}

// PutJournal upserts a JSON-encoded journal entry under sessionID and key.
func (s *PostgresStore) PutJournal(ctx context.Context, sessionID string, key string, value any) error {
	if sessionID == "" || key == "" {
		return fmt.Errorf("session_id and journal key must be non-empty")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode journal value: %w", err)
	}
	conn, err := s.pool.acquire(ctx)
	if err != nil {
		return err
	}
	_, execErr := conn.Exec(ctx, s.queries.putJournal, sessionID, key, raw)
	s.pool.release(ctx, conn, execErr)
	return execErr
}

// encodeSessionColumns serializes messages, state, and optional checkpoint JSONB payloads.
func encodeSessionColumns(rec *contract.SessionRecord) ([]byte, []byte, []byte, error) {
	msgs := rec.Messages
	// Normalize nil message slice to empty JSON array.
	if msgs == nil {
		msgs = []contract.Message{}
	}
	msgsRaw, err := json.Marshal(msgs)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode session messages: %w", err)
	}
	state := rec.State
	// Normalize nil state map to empty JSON object.
	if state == nil {
		state = map[string]any{}
	}
	stateRaw, err := json.Marshal(state)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode session state: %w", err)
	}
	var cpRaw []byte
	// Keep SQL checkpoint column NULL when no suspend info exists.
	if rec.Checkpoint != nil {
		cpRaw, err = json.Marshal(rec.Checkpoint)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("encode session checkpoint: %w", err)
		}
	}
	return msgsRaw, stateRaw, cpRaw, nil
}

// scanSessionRow decodes one PostgreSQL session row into a SessionRecord.
func scanSessionRow(row pgx.Row) (*contract.SessionRecord, error) {
	var rec contract.SessionRecord
	var msgsRaw, stateRaw, cpRaw []byte
	if err := row.Scan(&rec.ID, &rec.UserID, &msgsRaw, &stateRaw, &cpRaw); err != nil {
		return nil, err
	}
	if len(msgsRaw) > 0 {
		if err := json.Unmarshal(msgsRaw, &rec.Messages); err != nil {
			return nil, fmt.Errorf("decode session messages: %w", err)
		}
	}
	if len(stateRaw) > 0 {
		if err := json.Unmarshal(stateRaw, &rec.State); err != nil {
			return nil, fmt.Errorf("decode session state: %w", err)
		}
	}
	if rec.State == nil {
		rec.State = map[string]any{}
	}
	if len(cpRaw) > 0 {
		var cp contract.SuspendInfo
		if err := json.Unmarshal(cpRaw, &cp); err != nil {
			return nil, fmt.Errorf("decode session checkpoint: %w", err)
		}
		rec.Checkpoint = &cp
	}
	return &rec, nil
}
