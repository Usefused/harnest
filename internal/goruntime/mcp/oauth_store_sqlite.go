// Package mcp implements a pure-Go SQLite persistent per-user OAuth 2.1 token and atomic PKCE flow store.
package mcp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/store"
)

// sqliteMCPOAuthSchema creates isolated tables for per-user OAuth tokens and single-use PKCE flow states.
const sqliteMCPOAuthSchema = `
CREATE TABLE IF NOT EXISTS harnest_mcp_oauth_tokens (
	user_id TEXT NOT NULL,
	server_id TEXT NOT NULL,
	payload TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (user_id, server_id)
);
CREATE INDEX IF NOT EXISTS idx_harnest_mcp_oauth_tokens_user ON harnest_mcp_oauth_tokens(user_id);
CREATE TABLE IF NOT EXISTS harnest_mcp_oauth_flows (
	state TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	server_id TEXT NOT NULL,
	payload TEXT NOT NULL,
	expires_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_harnest_mcp_oauth_flows_user ON harnest_mcp_oauth_flows(user_id, server_id);
CREATE INDEX IF NOT EXISTS idx_harnest_mcp_oauth_flows_expires ON harnest_mcp_oauth_flows(expires_at);
`

// SQLiteOAuthTokenStore persists per-(userID, serverID) OAuth tokens and single-use PKCE flows in SQLite.
type SQLiteOAuthTokenStore struct {
	db    *sql.DB
	codec *oauthPayloadCodec
	now   func() time.Time
}

// Compile-time checks verifying SQLiteOAuthTokenStore satisfies both token and multi-replica flow store interfaces.
var (
	_ MCPOAuthTokenStore         = (*SQLiteOAuthTokenStore)(nil)
	_ contract.MCPOAuthFlowStore = (*SQLiteOAuthTokenStore)(nil)
)

// NewSQLiteOAuthTokenStore opens or creates a SQLite database at path with optional AES-256-GCM encryption from env.
func NewSQLiteOAuthTokenStore(ctx context.Context, path string) (*SQLiteOAuthTokenStore, error) {
	codec, err := newOAuthPayloadCodecFromEnv()
	if err != nil {
		return nil, err
	}
	return newSQLiteOAuthTokenStoreWithCodec(ctx, path, codec)
}

// newSQLiteOAuthTokenStoreWithCodec constructs a SQLiteOAuthTokenStore using an explicit payload codec.
func newSQLiteOAuthTokenStoreWithCodec(ctx context.Context, path string, codec *oauthPayloadCodec) (*SQLiteOAuthTokenStore, error) {
	db, err := store.OpenSQLiteDB(path)
	if err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx, sqliteMCPOAuthSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite mcp oauth schema: %w", err)
	}
	// Tighten file permissions on local SQLite files holding OAuth credentials (best-effort on non-POSIX filesystems).
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		_ = os.Chmod(path, 0o600)
	}
	return &SQLiteOAuthTokenStore{
		db:    db,
		codec: codec,
		now:   time.Now,
	}, nil
}

// Close closes the underlying SQLite database handle.
func (s *SQLiteOAuthTokenStore) Close() error {
	// Guard against nil receivers or already-closed handles.
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// GetToken retrieves and decrypts the stored OAuthToken for (userID, serverID), returning (nil, nil) when absent.
func (s *SQLiteOAuthTokenStore) GetToken(ctx context.Context, userID, serverID string) (*OAuthToken, error) {
	uid := strings.TrimSpace(userID)
	sid := strings.TrimSpace(serverID)
	// Reject incomplete lookup keys cleanly without scanning rows.
	if s == nil || s.db == nil || uid == "" || sid == "" {
		return nil, nil
	}
	var payload string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT payload FROM harnest_mcp_oauth_tokens WHERE user_id = ? AND server_id = ?`,
		uid, sid,
	).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.codec.decodeToken(payload)
}

// PutToken encodes (and optionally encrypts) tok and upserts it under (userID, serverID).
func (s *SQLiteOAuthTokenStore) PutToken(ctx context.Context, userID, serverID string, tok *OAuthToken) error {
	uid := strings.TrimSpace(userID)
	sid := strings.TrimSpace(serverID)
	// Enforce non-empty isolation keys and token values before touching SQLite.
	if s == nil || s.db == nil || uid == "" || sid == "" || tok == nil {
		return fmt.Errorf("oauth token store requires non-empty userID, serverID, and token")
	}
	payload, err := s.codec.encodeToken(tok)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO harnest_mcp_oauth_tokens (user_id, server_id, payload, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT (user_id, server_id) DO UPDATE SET payload = excluded.payload, updated_at = excluded.updated_at`,
		uid, sid, payload, s.now().UTC().Format(time.RFC3339Nano),
	)
	return err
}

// DeleteToken removes any persisted OAuthToken for (userID, serverID).
func (s *SQLiteOAuthTokenStore) DeleteToken(ctx context.Context, userID, serverID string) error {
	uid := strings.TrimSpace(userID)
	sid := strings.TrimSpace(serverID)
	// Treat blank keys or nil stores as idempotent no-ops during disconnect cleanup.
	if s == nil || s.db == nil || uid == "" || sid == "" {
		return nil
	}
	_, err := s.db.ExecContext(
		ctx,
		`DELETE FROM harnest_mcp_oauth_tokens WHERE user_id = ? AND server_id = ?`,
		uid, sid,
	)
	return err
}

// ListUserServers returns sorted MCP server IDs currently holding a stored token for userID.
func (s *SQLiteOAuthTokenStore) ListUserServers(ctx context.Context, userID string) ([]string, error) {
	uid := strings.TrimSpace(userID)
	// Return nil cleanly for blank user IDs or nil stores.
	if s == nil || s.db == nil || uid == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT server_id FROM harnest_mcp_oauth_tokens WHERE user_id = ? ORDER BY server_id ASC`,
		uid,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		out = append(out, sid)
	}
	return out, rows.Err()
}

// PutFlow prunes expired PKCE flows and stores one single-use handshake record keyed by state.
func (s *SQLiteOAuthTokenStore) PutFlow(ctx context.Context, flow contract.MCPOAuthPendingFlow) error {
	// Require a non-empty state token so callback lookup stays unambiguous.
	if s == nil || s.db == nil || strings.TrimSpace(flow.State) == "" {
		return fmt.Errorf("oauth flow store requires non-empty state")
	}
	payload, err := s.codec.encodeFlow(flow)
	if err != nil {
		return err
	}
	nowStr := s.now().UTC().Format(time.RFC3339Nano)
	expStr := flow.ExpiresAt.UTC().Format(time.RFC3339Nano)
	// Prune expired pending flows opportunistically to keep the table bounded.
	_, _ = s.db.ExecContext(ctx, `DELETE FROM harnest_mcp_oauth_flows WHERE expires_at <= ?`, nowStr)
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO harnest_mcp_oauth_flows (state, user_id, server_id, payload, expires_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (state) DO UPDATE SET user_id = excluded.user_id, server_id = excluded.server_id, payload = excluded.payload, expires_at = excluded.expires_at`,
		strings.TrimSpace(flow.State), strings.TrimSpace(flow.UserID), strings.TrimSpace(flow.ServerID), payload, expStr,
	)
	return err
}

// PopFlow atomically fetches and deletes one pending PKCE flow by state so replay attempts always fail.
func (s *SQLiteOAuthTokenStore) PopFlow(ctx context.Context, state string) (*contract.MCPOAuthPendingFlow, error) {
	trimmed := strings.TrimSpace(state)
	// Return miss immediately for blank state tokens or uninitialized stores.
	if s == nil || s.db == nil || trimmed == "" {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var payload string
	err = tx.QueryRowContext(ctx, `SELECT payload FROM harnest_mcp_oauth_flows WHERE state = ?`, trimmed).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM harnest_mcp_oauth_flows WHERE state = ?`, trimmed); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.codec.decodeFlow(payload)
}

// AbortFlow deletes a pending PKCE flow only when state belongs to serverID.
func (s *SQLiteOAuthTokenStore) AbortFlow(ctx context.Context, serverID, state string) error {
	// Skip cleanup when store or parameters are empty.
	if s == nil || s.db == nil || strings.TrimSpace(serverID) == "" || strings.TrimSpace(state) == "" {
		return nil
	}
	_, err := s.db.ExecContext(
		ctx,
		`DELETE FROM harnest_mcp_oauth_flows WHERE state = ? AND server_id = ?`,
		strings.TrimSpace(state), strings.TrimSpace(serverID),
	)
	return err
}

// DeleteUserFlows clears all pending PKCE flows owned by (userID, serverID) on disconnect.
func (s *SQLiteOAuthTokenStore) DeleteUserFlows(ctx context.Context, userID, serverID string) error {
	// Skip cleanup when store or keys are empty.
	if s == nil || s.db == nil || strings.TrimSpace(userID) == "" || strings.TrimSpace(serverID) == "" {
		return nil
	}
	_, err := s.db.ExecContext(
		ctx,
		`DELETE FROM harnest_mcp_oauth_flows WHERE user_id = ? AND server_id = ?`,
		strings.TrimSpace(userID), strings.TrimSpace(serverID),
	)
	return err
}
