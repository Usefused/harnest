//go:build harnest_Postgres || harnest_postgres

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
	"time"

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
	insertSession string
	updateSession string
	deleteSession string
	deleteJournal string
	reapExpired   string
	listAll       string
	listByUser    string
	getJournal    string
	putJournal    string
}

// pgConnPool manages a bounded pool of pgx.Conn instances without requiring external pool dependencies.
type pgConnPool struct {
	cfg    *pgx.ConnConfig
	conns  chan *pgx.Conn
	sem    chan struct{}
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
		sem:   make(chan struct{}, maxConns),
	}
}

// acquire reserves a pool slot and returns a pinged idle pgx.Conn or a freshly dialed connection.
func (p *pgConnPool) acquire(ctx context.Context) (*pgx.Conn, error) {
	// Enforce MaxConns strictly across active callers while respecting cancellation.
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	// Fail immediately and return slot if the store was already closed.
	if closed {
		<-p.sem
		return nil, fmt.Errorf("postgres store is closed")
	}
	conn, err := p.takeHealthyOrDial(ctx)
	if err != nil {
		<-p.sem
		return nil, err
	}
	return conn, nil
}

// takeHealthyOrDial reuses a ping-verified idle connection or opens a new PostgreSQL connection.
func (p *pgConnPool) takeHealthyOrDial(ctx context.Context) (*pgx.Conn, error) {
	for {
		select {
		case conn := <-p.conns:
			// Verify pooled idle connection liveness before handing it to a query.
			if conn != nil && !conn.IsClosed() && conn.Ping(ctx) == nil {
				return conn, nil
			}
			closeConnBounded(conn)
		default:
			return pgx.ConnectConfig(ctx, p.cfg)
		}
	}
}

// closeConnBounded closes a pgx connection with a fresh short timeout context.
func closeConnBounded(conn *pgx.Conn) {
	if conn == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = conn.Close(closeCtx)
}

// release returns a healthy connection to the idle channel under p.mu and releases its MaxConns slot.
func (p *pgConnPool) release(_ context.Context, conn *pgx.Conn, opErr error) {
	defer func() { <-p.sem }()
	// Guard against nil connections.
	if conn == nil {
		return
	}
	// Hold p.mu across closed check and enqueue so close() never races with release().
	p.mu.Lock()
	discard := p.closed || conn.IsClosed() || isFatalConnErr(opErr)
	if !discard {
		select {
		case p.conns <- conn:
		default:
			discard = true
		}
	}
	p.mu.Unlock()
	if discard {
		closeConnBounded(conn)
	}
}

// close drains and closes all idle connections held in the pool.
func (p *pgConnPool) close(_ context.Context) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	var toClose []*pgx.Conn
	for {
		select {
		case conn := <-p.conns:
			if conn != nil {
				toClose = append(toClose, conn)
			}
		default:
			p.mu.Unlock()
			for _, conn := range toClose {
				closeConnBounded(conn)
			}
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
	server_state JSONB NOT NULL DEFAULT '{}'::jsonb,
	metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
	hidden BOOLEAN NOT NULL DEFAULT FALSE,
	ttl_seconds DOUBLE PRECISION,
	expires_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	checkpoint JSONB,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
ALTER TABLE %s ADD COLUMN IF NOT EXISTS server_state JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE %s ADD COLUMN IF NOT EXISTS metadata JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE %s ADD COLUMN IF NOT EXISTS hidden BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE %s ADD COLUMN IF NOT EXISTS ttl_seconds DOUBLE PRECISION;
ALTER TABLE %s ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;
ALTER TABLE %s ADD COLUMN IF NOT EXISTS created_at TIMESTAMPTZ NOT NULL DEFAULT NOW();
CREATE INDEX IF NOT EXISTS %s_user_idx ON %s (user_id);
CREATE INDEX IF NOT EXISTS %s_expires_idx ON %s (expires_at) WHERE expires_at IS NOT NULL;
CREATE TABLE IF NOT EXISTS %s (
	session_id TEXT NOT NULL,
	entry_key TEXT NOT NULL,
	value JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (session_id, entry_key)
);`, sessTbl, sessTbl, sessTbl, sessTbl, sessTbl, sessTbl, sessTbl, sessTbl, sessTbl, sessTbl, sessTbl, jourTbl)

	const sessionCols = `id, user_id, messages, state, server_state, metadata, hidden, ttl_seconds, expires_at, created_at, updated_at, checkpoint`
	insert := fmt.Sprintf("INSERT INTO %s (%s) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)", sessTbl, sessionCols)
	return postgresQueries{
		sessionsTable: sessTbl,
		journalTable:  jourTbl,
		createSQL:     createSQL,
		getSession:    fmt.Sprintf(`SELECT %s FROM %s WHERE id = $1 AND (expires_at IS NULL OR expires_at > NOW())`, sessionCols, sessTbl),
		insertSession: insert + fmt.Sprintf(" ON CONFLICT (id) DO UPDATE SET (%s) = ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) WHERE %s.expires_at <= NOW()", sessionCols, sessTbl),
		updateSession: fmt.Sprintf("UPDATE %s SET (%s) = ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) WHERE id=$1 AND created_at=$13 AND updated_at=$14 AND (expires_at IS NULL OR expires_at > NOW())", sessTbl, sessionCols),
		putSession: insert + `
ON CONFLICT (id) DO UPDATE SET
	user_id = EXCLUDED.user_id,
	messages = EXCLUDED.messages,
	state = EXCLUDED.state,
	server_state = EXCLUDED.server_state,
	metadata = EXCLUDED.metadata,
	hidden = EXCLUDED.hidden,
	ttl_seconds = EXCLUDED.ttl_seconds,
	expires_at = EXCLUDED.expires_at,
	updated_at = EXCLUDED.updated_at,
	checkpoint = EXCLUDED.checkpoint`,
		deleteSession: fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, sessTbl),
		deleteJournal: fmt.Sprintf(`DELETE FROM %s WHERE session_id = $1`, jourTbl),
		reapExpired:   fmt.Sprintf(`DELETE FROM %s WHERE expires_at IS NOT NULL AND expires_at <= $1 RETURNING id`, sessTbl),
		listAll:       fmt.Sprintf(`SELECT %s FROM %s WHERE (expires_at IS NULL OR expires_at > NOW()) ORDER BY id ASC`, sessionCols, sessTbl),
		listByUser:    fmt.Sprintf(`SELECT %s FROM %s WHERE user_id = $1 AND (expires_at IS NULL OR expires_at > NOW()) ORDER BY id ASC`, sessionCols, sessTbl),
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

// PutSession upserts a SessionRecord including policy columns using parameterized SQL.
func (s *PostgresStore) PutSession(ctx context.Context, rec *contract.SessionRecord) error {
	_, err := s.writeSession(ctx, rec, s.queries.putSession, nil)
	return err
}

// CompareAndSwapSession guards both insertion and replacement across PostgreSQL workers.
func (s *PostgresStore) CompareAndSwapSession(ctx context.Context, expected, next *contract.SessionRecord) (bool, error) {
	// A missing session may only replace an already expired row.
	if expected == nil {
		return s.writeSession(ctx, next, s.queries.insertSession, nil)
	}
	return s.writeSession(ctx, next, s.queries.updateSession, expected)
}

// writeSession encodes once for all PostgreSQL writes and reports revision conflicts separately.
func (s *PostgresStore) writeSession(ctx context.Context, rec *contract.SessionRecord, query string, expected *contract.SessionRecord) (bool, error) {
	// Reject nil records or missing session IDs before encoding.
	if rec == nil || rec.ID == "" {
		return false, fmt.Errorf("session record and id must be non-empty")
	}
	prepared := prepareSessionForSave(rec, time.Time{}, time.Now().UTC())
	msgsRaw, stateRaw, cpRaw, err := encodeSessionColumns(prepared)
	// Avoid opening a connection for an invalid transcript.
	if err != nil {
		return false, err
	}
	serverStateRaw, metaRaw, err := encodeSessionPolicyColumns(prepared)
	// Invalid policy data must never be silently discarded.
	if err != nil {
		return false, err
	}
	args := []any{prepared.ID, prepared.UserID, msgsRaw, stateRaw, serverStateRaw, metaRaw, prepared.Hidden, prepared.TTLSeconds, prepared.ExpiresAt, prepared.CreatedAt, prepared.UpdatedAt, cpRaw}
	// Only the revision-guarded update has the two comparison parameters.
	if expected != nil {
		args = append(args, expected.CreatedAt, expected.UpdatedAt)
	}
	conn, err := s.pool.acquire(ctx)
	// A pool failure is different from losing a concurrent update.
	if err != nil {
		return false, err
	}
	tag, execErr := conn.Exec(ctx, query, args...)
	s.pool.release(ctx, conn, execErr)
	return tag.RowsAffected() == 1, execErr
}

// ReapExpired deletes expired sessions and their journals, returning the count of removed sessions.
func (s *PostgresStore) ReapExpired(ctx context.Context, now time.Time) (int, error) {
	// Default to current UTC time when caller passes zero value.
	if now.IsZero() {
		now = time.Now().UTC()
	}
	conn, err := s.pool.acquire(ctx)
	if err != nil {
		return 0, err
	}
	count, execErr := s.reapExpiredTx(ctx, conn, now)
	s.pool.release(ctx, conn, execErr)
	return count, execErr
}

// reapExpiredTx removes expired session rows and cascades journal deletion in one transaction.
func (s *PostgresStore) reapExpiredTx(ctx context.Context, conn *pgx.Conn, now time.Time) (int, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, s.queries.reapExpired, now)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, s.queries.deleteJournal, id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(ids), nil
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

// encodeSessionPolicyColumns serializes ServerState and Metadata JSONB payloads.
func encodeSessionPolicyColumns(rec *contract.SessionRecord) ([]byte, []byte, error) {
	serverState := rec.ServerState
	// Normalize nil server_state map to an empty JSON object for consistent SQL storage.
	if serverState == nil {
		serverState = map[string]any{}
	}
	serverStateRaw, err := json.Marshal(serverState)
	if err != nil {
		return nil, nil, fmt.Errorf("encode session server_state: %w", err)
	}
	meta := rec.Metadata
	// Normalize nil metadata map to an empty JSON object.
	if meta == nil {
		meta = map[string]any{}
	}
	metaRaw, err := json.Marshal(meta)
	if err != nil {
		return nil, nil, fmt.Errorf("encode session metadata: %w", err)
	}
	return serverStateRaw, metaRaw, nil
}

// scanSessionRow decodes one PostgreSQL session row including policy columns into a SessionRecord.
func scanSessionRow(row pgx.Row) (*contract.SessionRecord, error) {
	var rec contract.SessionRecord
	var msgsRaw, stateRaw, serverStateRaw, metaRaw, cpRaw []byte
	var ttl *float64
	var expiresAt *time.Time
	err := row.Scan(
		&rec.ID, &rec.UserID, &msgsRaw, &stateRaw,
		&serverStateRaw, &metaRaw, &rec.Hidden, &ttl,
		&expiresAt, &rec.CreatedAt, &rec.UpdatedAt, &cpRaw,
	)
	if err != nil {
		return nil, err
	}
	rec.TTLSeconds = ttl
	rec.ExpiresAt = expiresAt
	if err := decodeSessionJSONColumns(&rec, msgsRaw, stateRaw, serverStateRaw, metaRaw, cpRaw); err != nil {
		return nil, err
	}
	return &rec, nil
}

// decodeSessionJSONColumns unmarshals JSONB columns into rec with safe non-nil map defaults.
func decodeSessionJSONColumns(rec *contract.SessionRecord, msgsRaw, stateRaw, serverStateRaw, metaRaw, cpRaw []byte) error {
	if err := unmarshalOptionalJSON(msgsRaw, &rec.Messages, "messages"); err != nil {
		return err
	}
	if err := unmarshalOptionalJSON(stateRaw, &rec.State, "state"); err != nil {
		return err
	}
	if err := unmarshalOptionalJSON(serverStateRaw, &rec.ServerState, "server_state"); err != nil {
		return err
	}
	if err := unmarshalOptionalJSON(metaRaw, &rec.Metadata, "metadata"); err != nil {
		return err
	}
	if rec.State == nil {
		rec.State = map[string]any{}
	}
	if len(cpRaw) > 0 {
		var cp contract.SuspendInfo
		if err := json.Unmarshal(cpRaw, &cp); err != nil {
			return fmt.Errorf("decode session checkpoint: %w", err)
		}
		rec.Checkpoint = &cp
	}
	return nil
}

// unmarshalOptionalJSON decodes raw JSON bytes into target when non-empty.
func unmarshalOptionalJSON(raw []byte, target any, label string) error {
	// Leave target untouched when SQL returned NULL or empty bytes.
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("decode session %s: %w", label, err)
	}
	return nil
}

// init registers the session driver only when selected at link time.
func init() {
	open := func(ctx context.Context, dsn string) (contract.SessionStore, error) {
		return NewPostgresStore(ctx, PostgresConfig{DSN: dsn, CreateSchema: true})
	}
	remoteStores["postgres"] = open
	remoteStores["postgresql"] = open
}
