// Package store implements contract.SessionStore using pure-Go SQLite with WAL durability.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// DefaultSQLitePath is the default filesystem location for SQLite-backed session storage.
const DefaultSQLitePath = ".harnest/sessions.db"

// Where the other kinds of data go when a project names no path.
const (
	DefaultDurabilitySQLitePath = ".harnest/durability.db"
	DefaultFeedbackSQLitePath   = ".harnest/feedback.db"
	DefaultEvalsSQLitePath      = ".harnest/evals.db"
	DefaultSkillsSQLitePath     = ".harnest/skills.db"
	DefaultMCPOAuthSQLitePath   = ".harnest/mcp_oauth.db"
	DefaultAssetsPath           = ".harnest/assets"
)

// sqliteSessionSchema creates the sessions and journal tables idempotently.
const sqliteSessionSchema = `
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL DEFAULT '',
	messages_json TEXT NOT NULL,
	state_json TEXT NOT NULL,
	server_state_json TEXT NOT NULL DEFAULT '{}',
	metadata_json TEXT NOT NULL DEFAULT '{}',
	hidden INTEGER NOT NULL DEFAULT 0,
	ttl_seconds REAL,
	expires_at TEXT,
	created_at TEXT NOT NULL DEFAULT '',
	checkpoint_json TEXT,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id);
CREATE TABLE IF NOT EXISTS session_journals (
	session_id TEXT NOT NULL,
	key TEXT NOT NULL,
	value_json TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (session_id, key)
);
`

// sqliteColumnMigration pairs a column name with its ALTER TABLE ADD COLUMN clause for backward-compatible upgrades.
type sqliteColumnMigration struct {
	name string
	ddl  string
}

var sqliteSessionExtraColumns = []sqliteColumnMigration{
	{name: "server_state_json", ddl: "server_state_json TEXT NOT NULL DEFAULT '{}'"},
	{name: "metadata_json", ddl: "metadata_json TEXT NOT NULL DEFAULT '{}'"},
	{name: "hidden", ddl: "hidden INTEGER NOT NULL DEFAULT 0"},
	{name: "ttl_seconds", ddl: "ttl_seconds REAL"},
	{name: "expires_at", ddl: "expires_at TEXT"},
	{name: "created_at", ddl: "created_at TEXT NOT NULL DEFAULT ''"},
}

// OpenSQLiteDB opens a pure-Go SQLite database configured with WAL mode and busy timeout.
func OpenSQLiteDB(path string) (*sql.DB, error) {
	trimmed := strings.TrimSpace(path)
	// Reject empty database paths so callers never open an unintended unnamed temp file.
	if trimmed == "" {
		return nil, fmt.Errorf("sqlite path must be non-empty")
	}
	// Ensure parent directories exist for filesystem-backed database paths.
	if trimmed != ":memory:" && !strings.HasPrefix(trimmed, "file::memory:") {
		if err := os.MkdirAll(filepath.Dir(trimmed), 0o755); err != nil {
			return nil, fmt.Errorf("create sqlite parent directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", trimmed)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", trimmed, err)
	}
	// Serialize connections in-process to avoid SQLITE_BUSY under concurrent Go goroutines.
	db.SetMaxOpenConns(1)
	if err := configureSQLitePragmas(db, trimmed); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// configureSQLitePragmas applies durability and locking pragmas appropriate for the database target.
func configureSQLitePragmas(db *sql.DB, path string) error {
	pragmas := []string{
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA foreign_keys = ON;",
	}
	// WAL mode only applies to file-backed SQLite databases, not :memory:.
	if path != ":memory:" && !strings.HasPrefix(path, "file::memory:") {
		pragmas = append([]string{"PRAGMA journal_mode = WAL;"}, pragmas...)
	}
	for _, stmt := range pragmas {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("apply sqlite pragma %q: %w", stmt, err)
		}
	}
	return nil
}

// SQLiteStore implements contract.SessionStore backed by a pure-Go SQLite database.
type SQLiteStore struct {
	expiryCleanup
	db    *sql.DB
	owned bool
}

// NewSQLiteStore opens a SQLite database at path and applies the session schema migration.
func NewSQLiteStore(path string) (*SQLiteStore, error) {
	db, err := OpenSQLiteDB(path)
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

// NewSQLiteStoreWithDB initializes a SQLiteStore on an existing *sql.DB connection.
func NewSQLiteStoreWithDB(db *sql.DB) (*SQLiteStore, error) {
	// Guard against nil database handles before running migrations.
	if db == nil {
		return nil, fmt.Errorf("sqlite db must be non-nil")
	}
	if _, err := db.Exec(sqliteSessionSchema); err != nil {
		return nil, fmt.Errorf("migrate sqlite session schema: %w", err)
	}
	if err := migrateSQLiteSessionColumns(db); err != nil {
		return nil, err
	}
	return &SQLiteStore{db: db}, nil
}

// migrateSQLiteSessionColumns adds policy/timestamp columns to pre-existing sessions tables without data loss.
func migrateSQLiteSessionColumns(db *sql.DB) error {
	existing, err := inspectSQLiteTableColumns(db, "sessions")
	// Abort initialization when schema introspection fails.
	if err != nil {
		return err
	}
	for _, col := range sqliteSessionExtraColumns {
		// Skip columns already present on the sessions table.
		if existing[col.name] {
			continue
		}
		if _, err := db.Exec("ALTER TABLE sessions ADD COLUMN " + col.ddl); err != nil {
			return fmt.Errorf("sqlite add column %q: %w", col.name, err)
		}
	}
	return nil
}

// inspectSQLiteTableColumns returns the set of existing column names on table via PRAGMA table_info.
func inspectSQLiteTableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	// Surface pragma query errors immediately.
	if err != nil {
		return nil, fmt.Errorf("inspect sqlite table %q: %w", table, err)
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scan table_info %q: %w", table, err)
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

// Close closes the underlying SQLite handle when this store opened it.
func (s *SQLiteStore) Close() error {
	// Leave caller-managed DB handles open when injected via NewSQLiteStoreWithDB.
	if s == nil || s.db == nil || !s.owned {
		return nil
	}
	return s.db.Close()
}

// sqliteSessionRow holds raw scanned column values for one SQLite sessions row.
type sqliteSessionRow struct {
	id          string
	userID      string
	msgsRaw     string
	stateRaw    string
	srvStateRaw string
	metaRaw     string
	hiddenInt   int
	ttlSeconds  sql.NullFloat64
	expiresAt   sql.NullString
	createdAt   string
	updatedAt   string
	cpRaw       sql.NullString
}

const sqliteSelectSessionCols = `id, user_id, messages_json, state_json, server_state_json, metadata_json, hidden, ttl_seconds, expires_at, created_at, updated_at, checkpoint_json`

// GetSession retrieves a session record by ID, returning nil, nil when absent or expired.
func (s *SQLiteStore) GetSession(ctx context.Context, sessionID string) (*contract.SessionRecord, error) {
	// Reject blank IDs consistently with other SessionStore implementations.
	if sessionID == "" {
		return nil, fmt.Errorf("session_id must be non-empty")
	}
	var row sqliteSessionRow
	err := s.db.QueryRowContext(
		ctx,
		`SELECT `+sqliteSelectSessionCols+` FROM sessions WHERE id = ?`,
		sessionID,
	).Scan(
		&row.id, &row.userID, &row.msgsRaw, &row.stateRaw,
		&row.srvStateRaw, &row.metaRaw, &row.hiddenInt, &row.ttlSeconds,
		&row.expiresAt, &row.createdAt, &row.updatedAt, &row.cpRaw,
	)
	// Distinguish missing rows from real query errors.
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite get session %q: %w", sessionID, err)
	}
	rec, err := decodeSQLiteSession(row)
	if err != nil {
		return nil, err
	}
	// Evict sessions past their idle TTL deadline and report absent.
	if isSessionExpired(rec, time.Now().UTC()) {
		_ = s.deleteSession(ctx, sessionID, rec)
		return nil, nil
	}
	return rec, nil
}

// PutSession inserts or replaces a durable session record in SQLite, refreshing timestamps and idle TTL.
func (s *SQLiteStore) PutSession(ctx context.Context, rec *contract.SessionRecord) error {
	// Require a valid record and non-empty primary key before writing.
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("session record and id must be non-empty")
	}
	now := time.Now().UTC()
	prevCreated := s.lookupActiveCreatedAt(ctx, rec.ID, now)
	_, err := s.writeSession(ctx, prepareSessionForSave(rec, prevCreated, now), nil, false)
	return err
}

// CompareAndSwapSession uses a single guarded SQL statement across independent connections.
func (s *SQLiteStore) CompareAndSwapSession(ctx context.Context, expected, next *contract.SessionRecord) (bool, error) {
	// Avoid writing malformed identifiers even when called outside the loop.
	if next == nil || next.ID == "" {
		return false, fmt.Errorf("session record and id must be non-empty")
	}
	var created time.Time
	now := time.Now().UTC()
	// An expired snapshot is never a permissible update target.
	if expected != nil {
		if isSessionExpired(expected, now) {
			return false, nil
		}
		created = expected.CreatedAt
	}
	return s.writeSession(ctx, prepareSessionForSave(next, created, now), expected, true)
}

// writeSession shares one encoding and column order for creation, replacement and guarded updates.
func (s *SQLiteStore) writeSession(ctx context.Context, prepared, expected *contract.SessionRecord, conditional bool) (bool, error) {
	encoded, err := encodeSQLiteSession(prepared)
	// Encoding failures never partially update the session.
	if err != nil {
		return false, err
	}
	const columns = `(id, user_id, messages_json, state_json, server_state_json, metadata_json,
		hidden, ttl_seconds, expires_at, created_at, checkpoint_json, updated_at)`
	const values = `(?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12)`
	args := []any{prepared.ID, prepared.UserID, encoded.msgsRaw, encoded.stateRaw,
		encoded.srvStateRaw, encoded.metaRaw, encoded.hiddenInt, encoded.ttlSeconds,
		encoded.expiresAt, encoded.createdAt, encoded.cpRaw, encoded.updatedAt}
	query := "INSERT INTO sessions " + columns + " VALUES " + values
	// Separate creation from update so an old writer can never recreate a deleted row.
	switch {
	case !conditional:
		// Keep the existing unconditional store API for explicit replacement.
		query += " ON CONFLICT(id) DO UPDATE SET " + columns + " = " + values
	case expected == nil:
		// A concurrent insert must be merged before retry.
		query += " ON CONFLICT(id) DO NOTHING"
	default:
		// A matching creation time also prevents reuse of a deleted session ID.
		query = "UPDATE sessions SET " + columns + " = " + values + " WHERE id = ? AND updated_at = ? AND created_at = ?"
		args = append(args, expected.ID, expected.UpdatedAt.UTC().Format(time.RFC3339Nano), expected.CreatedAt.UTC().Format(time.RFC3339Nano))
	}
	result, err := s.db.ExecContext(ctx, query, args...)
	// Only a zero-row successful write represents a revision conflict.
	if err != nil {
		return false, fmt.Errorf("sqlite put session %q: %w", prepared.ID, err)
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// lookupActiveCreatedAt reads any existing non-expired session's CreatedAt timestamp for recID.
func (s *SQLiteStore) lookupActiveCreatedAt(ctx context.Context, recID string, now time.Time) time.Time {
	var createdRaw, updatedRaw string
	var expiresRaw sql.NullString
	err := s.db.QueryRowContext(
		ctx,
		`SELECT created_at, updated_at, expires_at FROM sessions WHERE id = ?`,
		recID,
	).Scan(&createdRaw, &updatedRaw, &expiresRaw)
	// Return zero time when no prior row exists.
	if err != nil {
		return time.Time{}
	}
	// Treat already-expired rows as deleted so re-created IDs get a fresh CreatedAt timestamp.
	if exp := parseOptionalTime(expiresRaw); exp != nil && now.After(*exp) {
		return time.Time{}
	}
	return parseTimeWithFallback(createdRaw, updatedRaw)
}

// DeleteSession atomically removes a session and all of its journal entries.
func (s *SQLiteStore) DeleteSession(ctx context.Context, sessionID string) error {
	return s.deleteSession(ctx, sessionID, nil)
}

// deleteSession guards lazy expiry against concurrent TTL refreshes inside the delete transaction.
func (s *SQLiteStore) deleteSession(ctx context.Context, sessionID string, expired *contract.SessionRecord) error {
	// Reject blank IDs so deletes stay explicitly scoped.
	if sessionID == "" {
		return fmt.Errorf("session_id must be non-empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite begin delete tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	query := `DELETE FROM sessions WHERE id = ?`
	args := []any{sessionID}
	// Delete only the specific expired revision observed before the transaction.
	if expired != nil {
		query += " AND updated_at = ?"
		args = append(args, expired.UpdatedAt.UTC().Format(time.RFC3339Nano))
	}
	result, err := tx.ExecContext(ctx, query, args...)
	// Roll back both row and journal changes on errors.
	if err != nil {
		return fmt.Errorf("sqlite delete session %q: %w", sessionID, err)
	}
	// Explicit HTTP deletion already reclaimed its assets before deleting the session.
	if expired != nil {
		n, err := result.RowsAffected()
		// A refreshed or replaced session retains both assets and journal.
		if err != nil || n == 0 {
			return err
		}
		// Roll back on cleanup failure so the next expiry sweep can retry.
		if err := s.reclaim(ctx, expired); err != nil {
			return err
		}
	}
	// Journals must disappear in the same transaction as their owning session.
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_journals WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("sqlite delete session journals %q: %w", sessionID, err)
	}
	return tx.Commit()
}

// ListSessions returns non-expired stored sessions ordered by ID, optionally filtered by owner userID.
func (s *SQLiteStore) ListSessions(ctx context.Context, userID string) ([]*contract.SessionRecord, error) {
	rows, err := s.querySessionRows(ctx, userID)
	if err != nil {
		return nil, err
	}
	out, expired, scanErr := scanSessionRows(rows, time.Now().UTC())
	_ = rows.Close()
	// Surface row decoding failures before attempting cleanup writes.
	if scanErr != nil {
		return nil, scanErr
	}
	// Purge expired sessions after closing rows so single-connection SQLite handles never block.
	for _, rec := range expired {
		_ = s.deleteSession(ctx, rec.ID, rec)
	}
	return out, nil
}

// querySessionRows executes either the owner-filtered or full-table session query.
func (s *SQLiteStore) querySessionRows(ctx context.Context, userID string) (*sql.Rows, error) {
	// Push userID predicate into SQL so callers only load relevant sessions.
	if userID != "" {
		return s.db.QueryContext(
			ctx,
			`SELECT `+sqliteSelectSessionCols+` FROM sessions WHERE user_id = ? ORDER BY id ASC`,
			userID,
		)
	}
	return s.db.QueryContext(
		ctx,
		`SELECT `+sqliteSelectSessionCols+` FROM sessions ORDER BY id ASC`,
	)
}

// scanSessionRows decodes active session rows and collects expired session IDs for deferred eviction.
func scanSessionRows(rows *sql.Rows, now time.Time) ([]*contract.SessionRecord, []*contract.SessionRecord, error) {
	var out []*contract.SessionRecord
	var expired []*contract.SessionRecord
	for rows.Next() {
		var row sqliteSessionRow
		err := rows.Scan(
			&row.id, &row.userID, &row.msgsRaw, &row.stateRaw,
			&row.srvStateRaw, &row.metaRaw, &row.hiddenInt, &row.ttlSeconds,
			&row.expiresAt, &row.createdAt, &row.updatedAt, &row.cpRaw,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("sqlite scan session row: %w", err)
		}
		rec, err := decodeSQLiteSession(row)
		if err != nil {
			return nil, nil, err
		}
		// Omit sessions past their idle TTL deadline and mark them for cleanup.
		if isSessionExpired(rec, now) {
			expired = append(expired, rec)
			continue
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("sqlite iterate session rows: %w", err)
	}
	return out, expired, nil
}

// GetJournal retrieves a durable journal entry for sessionID and key.
func (s *SQLiteStore) GetJournal(ctx context.Context, sessionID string, key string) (any, bool, error) {
	// Require non-empty scope and key identifiers before querying.
	if sessionID == "" || key == "" {
		return nil, false, fmt.Errorf("session_id and journal key must be non-empty")
	}
	var raw string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT value_json FROM session_journals WHERE session_id = ? AND key = ?`,
		sessionID, key,
	).Scan(&raw)
	// Missing journal entry reports a clean cache miss.
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("sqlite get journal %q/%q: %w", sessionID, key, err)
	}
	var val any
	if err := json.Unmarshal([]byte(raw), &val); err != nil {
		return nil, false, fmt.Errorf("sqlite decode journal %q/%q: %w", sessionID, key, err)
	}
	return val, true, nil
}

// PutJournal stores or updates a durable journal entry for sessionID and key.
func (s *SQLiteStore) PutJournal(ctx context.Context, sessionID string, key string, value any) error {
	// Require non-empty scope and key identifiers before writing.
	if sessionID == "" || key == "" {
		return fmt.Errorf("session_id and journal key must be non-empty")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("sqlite encode journal %q/%q: %w", sessionID, key, err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO session_journals (session_id, key, value_json, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(session_id, key) DO UPDATE SET
		   value_json = excluded.value_json,
		   updated_at = excluded.updated_at`,
		sessionID, key, string(raw), now,
	)
	if err != nil {
		return fmt.Errorf("sqlite put journal %q/%q: %w", sessionID, key, err)
	}
	return nil
}

// encodeSQLiteSession serializes messages, state, server state, metadata, policy flags, timestamps, and checkpoint.
func encodeSQLiteSession(rec *contract.SessionRecord) (sqliteSessionRow, error) {
	msgsRaw, err := encodeNonNilSliceJSON(rec.Messages)
	if err != nil {
		return sqliteSessionRow{}, fmt.Errorf("encode session messages: %w", err)
	}
	stateRaw, err := encodeNonNilMapJSON(rec.State)
	if err != nil {
		return sqliteSessionRow{}, fmt.Errorf("encode session state: %w", err)
	}
	srvRaw, err := encodeNonNilMapJSON(rec.ServerState)
	if err != nil {
		return sqliteSessionRow{}, fmt.Errorf("encode session server_state: %w", err)
	}
	metaRaw, err := encodeNonNilMapJSON(rec.Metadata)
	if err != nil {
		return sqliteSessionRow{}, fmt.Errorf("encode session metadata: %w", err)
	}
	cpRaw, err := encodeOptionalCheckpointJSON(rec.Checkpoint)
	if err != nil {
		return sqliteSessionRow{}, err
	}
	return buildEncodedSessionRow(rec, msgsRaw, stateRaw, srvRaw, metaRaw, cpRaw), nil
}

// buildEncodedSessionRow packages serialized JSON strings and scalar policy columns into sqliteSessionRow.
func buildEncodedSessionRow(rec *contract.SessionRecord, msgsRaw, stateRaw, srvRaw, metaRaw string, cpRaw sql.NullString) sqliteSessionRow {
	hiddenInt := 0
	// Represent boolean hidden visibility as SQLite integer 0/1.
	if rec.Hidden {
		hiddenInt = 1
	}
	var ttl sql.NullFloat64
	// Persist nullable TTLSeconds only when set on the record.
	if rec.TTLSeconds != nil {
		ttl = sql.NullFloat64{Float64: *rec.TTLSeconds, Valid: true}
	}
	var exp sql.NullString
	// Format nullable ExpiresAt in RFC3339Nano UTC when present.
	if rec.ExpiresAt != nil {
		exp = sql.NullString{String: rec.ExpiresAt.UTC().Format(time.RFC3339Nano), Valid: true}
	}
	return sqliteSessionRow{
		msgsRaw:     msgsRaw,
		stateRaw:    stateRaw,
		srvStateRaw: srvRaw,
		metaRaw:     metaRaw,
		hiddenInt:   hiddenInt,
		ttlSeconds:  ttl,
		expiresAt:   exp,
		createdAt:   rec.CreatedAt.UTC().Format(time.RFC3339Nano),
		updatedAt:   rec.UpdatedAt.UTC().Format(time.RFC3339Nano),
		cpRaw:       cpRaw,
	}
}

// encodeNonNilSliceJSON marshals a Message slice as a non-null JSON array string.
func encodeNonNilSliceJSON(msgs []contract.Message) (string, error) {
	// Store [] rather than null for nil slices.
	if msgs == nil {
		msgs = []contract.Message{}
	}
	raw, err := json.Marshal(msgs)
	return string(raw), err
}

// encodeNonNilMapJSON marshals a map as a non-null JSON object string.
func encodeNonNilMapJSON(m map[string]any) (string, error) {
	// Store {} rather than null for nil maps.
	if m == nil {
		m = map[string]any{}
	}
	raw, err := json.Marshal(m)
	return string(raw), err
}

// encodeOptionalCheckpointJSON marshals a nullable SuspendInfo checkpoint into sql.NullString.
func encodeOptionalCheckpointJSON(cp *contract.SuspendInfo) (sql.NullString, error) {
	// Leave column NULL when no suspension checkpoint is active.
	if cp == nil {
		return sql.NullString{}, nil
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("encode session checkpoint: %w", err)
	}
	return sql.NullString{String: string(raw), Valid: true}, nil
}

// decodeSQLiteSession reconstructs a contract.SessionRecord from persisted SQLite columns.
func decodeSQLiteSession(row sqliteSessionRow) (*contract.SessionRecord, error) {
	rec := &contract.SessionRecord{
		ID:        row.id,
		UserID:    row.userID,
		Hidden:    row.hiddenInt != 0,
		ExpiresAt: parseOptionalTime(row.expiresAt),
		CreatedAt: parseTimeWithFallback(row.createdAt, row.updatedAt),
		UpdatedAt: parseTimeWithFallback(row.updatedAt, row.createdAt),
	}
	// Restore nullable TTLSeconds pointer when stored.
	if row.ttlSeconds.Valid {
		v := row.ttlSeconds.Float64
		rec.TTLSeconds = &v
	}
	if err := json.Unmarshal([]byte(row.msgsRaw), &rec.Messages); err != nil {
		return nil, fmt.Errorf("decode session messages %q: %w", row.id, err)
	}
	if err := decodeJSONMap(row.stateRaw, &rec.State, true); err != nil {
		return nil, fmt.Errorf("decode session state %q: %w", row.id, err)
	}
	if err := decodeJSONMap(row.srvStateRaw, &rec.ServerState, false); err != nil {
		return nil, fmt.Errorf("decode session server_state %q: %w", row.id, err)
	}
	if err := decodeJSONMap(row.metaRaw, &rec.Metadata, false); err != nil {
		return nil, fmt.Errorf("decode session metadata %q: %w", row.id, err)
	}
	if err := decodeOptionalCheckpoint(row.id, row.cpRaw, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// decodeJSONMap unmarshals raw JSON object text into dst, optionally normalizing empty/null maps to non-nil {}.
func decodeJSONMap(raw string, dst *map[string]any, ensureNonNil bool) error {
	trimmed := strings.TrimSpace(raw)
	// Decode non-empty JSON payloads into dst.
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), dst); err != nil {
			return err
		}
	}
	// Keep public State non-nil while allowing empty ServerState/Metadata to omit cleanly if unset.
	if ensureNonNil && *dst == nil {
		*dst = map[string]any{}
	}
	return nil
}

// decodeOptionalCheckpoint unmarshals a nullable checkpoint_json column onto rec.Checkpoint.
func decodeOptionalCheckpoint(id string, cpRaw sql.NullString, rec *contract.SessionRecord) error {
	// Skip decoding when the checkpoint column is NULL or blank.
	if !cpRaw.Valid || cpRaw.String == "" {
		return nil
	}
	var cp contract.SuspendInfo
	if err := json.Unmarshal([]byte(cpRaw.String), &cp); err != nil {
		return fmt.Errorf("decode session checkpoint %q: %w", id, err)
	}
	rec.Checkpoint = &cp
	return nil
}

// parseOptionalTime parses an optional RFC3339Nano/RFC3339 timestamp column into *time.Time.
func parseOptionalTime(raw sql.NullString) *time.Time {
	// Return nil when timestamp column is NULL or empty.
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw.String))
	if err != nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}

// parseTimeWithFallback parses primary RFC3339Nano timestamp text, falling back to secondary when blank or legacy.
func parseTimeWithFallback(primary, secondary string) time.Time {
	for _, candidate := range []string{primary, secondary} {
		trimmed := strings.TrimSpace(candidate)
		// Skip empty strings (such as legacy rows migrated with created_at = '').
		if trimmed == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}
