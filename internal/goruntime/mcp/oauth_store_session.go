// Package mcp adapts any contract.SessionStore (such as a user-supplied database via lifecycle.sessionStore) into a persistent MCP OAuth token and PKCE flow store.
package mcp

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Reserved session ID and synthetic owner prefixes isolate internal MCP OAuth records from user conversation sessions.
const (
	SessionMCPOAuthIDPrefix   = "_harnest_mcp_oauth:"
	sessionMCPOAuthTokPrefix  = SessionMCPOAuthIDPrefix + "tok:"
	sessionMCPOAuthFlowPrefix = SessionMCPOAuthIDPrefix + "flow:"
	sessionMCPOAuthUserPrefix = "_harnest_mcp_oauth_user:"
	sessionMCPOAuthFlowOwner  = "_harnest_mcp_oauth_flow:"
)

// SessionBackedOAuthStore persists per-user OAuth tokens and pending PKCE flows inside an existing contract.SessionStore.
type SessionBackedOAuthStore struct {
	sessions contract.SessionStore
	codec    *oauthPayloadCodec
	now      func() time.Time
}

// Compile-time checks verifying SessionBackedOAuthStore satisfies both token and PKCE flow store contracts.
var (
	_ MCPOAuthTokenStore         = (*SessionBackedOAuthStore)(nil)
	_ contract.MCPOAuthFlowStore = (*SessionBackedOAuthStore)(nil)
)

// NewSessionBackedOAuthStore wraps sessions using optional AES-256-GCM encryption from HARNEST_MCP_OAUTH_ENCRYPTION_KEY.
func NewSessionBackedOAuthStore(sessions contract.SessionStore) (*SessionBackedOAuthStore, error) {
	// Require a concrete SessionStore before building the OAuth storage adapter.
	if sessions == nil {
		return nil, fmt.Errorf("session-backed mcp oauth store requires a non-nil SessionStore")
	}
	codec, err := newOAuthPayloadCodecFromEnv()
	if err != nil {
		return nil, err
	}
	return &SessionBackedOAuthStore{
		sessions: sessions,
		codec:    codec,
		now:      time.Now,
	}, nil
}

// tokenSessionID returns a unique, escaped reserved session ID for one (userID, serverID) OAuth token.
func tokenSessionID(userID, serverID string) string {
	return sessionMCPOAuthTokPrefix + url.QueryEscape(userID) + ":" + url.QueryEscape(serverID)
}

// tokenOwnerID returns the synthetic hidden owner namespace isolating OAuth token rows from real user sessions.
func tokenOwnerID(userID string) string {
	return sessionMCPOAuthUserPrefix + url.QueryEscape(userID)
}

// flowSessionID returns the reserved session ID for one single-use PKCE handshake state.
func flowSessionID(state string) string {
	return sessionMCPOAuthFlowPrefix + url.QueryEscape(state)
}

// flowOwnerID returns the synthetic owner namespace tracking pending PKCE flows for (userID, serverID).
func flowOwnerID(userID, serverID string) string {
	return sessionMCPOAuthFlowOwner + url.QueryEscape(userID) + ":" + url.QueryEscape(serverID)
}

// GetToken retrieves and decodes the OAuthToken stored under (userID, serverID), returning (nil, nil) when absent.
func (s *SessionBackedOAuthStore) GetToken(ctx context.Context, userID, serverID string) (*OAuthToken, error) {
	uid, sid := strings.TrimSpace(userID), strings.TrimSpace(serverID)
	// Return nil cleanly for blank isolation keys.
	if s == nil || s.sessions == nil || uid == "" || sid == "" {
		return nil, nil
	}
	rec, err := s.sessions.GetSession(ctx, tokenSessionID(uid, sid))
	if err != nil || rec == nil {
		return nil, err
	}
	payload, _ := rec.ServerState["payload"].(string)
	// Treat malformed records without a payload as absent.
	if payload == "" {
		return nil, nil
	}
	return s.codec.decodeToken(payload)
}

// PutToken encodes (and optionally encrypts) tok and stores it as a hidden internal SessionRecord.
func (s *SessionBackedOAuthStore) PutToken(ctx context.Context, userID, serverID string, tok *OAuthToken) error {
	uid, sid := strings.TrimSpace(userID), strings.TrimSpace(serverID)
	// Reject blank isolation keys or nil tokens before touching the underlying SessionStore.
	if s == nil || s.sessions == nil || uid == "" || sid == "" || tok == nil {
		return fmt.Errorf("oauth token store requires non-empty userID, serverID, and token")
	}
	payload, err := s.codec.encodeToken(tok)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	return s.sessions.PutSession(ctx, &contract.SessionRecord{
		ID:     tokenSessionID(uid, sid),
		UserID: tokenOwnerID(uid),
		Hidden: true,
		ServerState: map[string]any{
			"payload":   payload,
			"server_id": sid,
		},
		CreatedAt: now,
		UpdatedAt: now,
	})
}

// DeleteToken removes the hidden SessionRecord storing (userID, serverID)'s OAuth token.
func (s *SessionBackedOAuthStore) DeleteToken(ctx context.Context, userID, serverID string) error {
	uid, sid := strings.TrimSpace(userID), strings.TrimSpace(serverID)
	// Treat blank keys as idempotent no-ops during disconnect.
	if s == nil || s.sessions == nil || uid == "" || sid == "" {
		return nil
	}
	return s.sessions.DeleteSession(ctx, tokenSessionID(uid, sid))
}

// ListUserServers lists sorted MCP server IDs currently stored for userID via synthetic owner listing.
func (s *SessionBackedOAuthStore) ListUserServers(ctx context.Context, userID string) ([]string, error) {
	uid := strings.TrimSpace(userID)
	// Return nil cleanly for blank user IDs.
	if s == nil || s.sessions == nil || uid == "" {
		return nil, nil
	}
	recs, err := s.sessions.ListSessions(ctx, tokenOwnerID(uid))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(recs))
	for _, rec := range recs {
		if rec == nil {
			continue
		}
		if sid, ok := rec.ServerState["server_id"].(string); ok && sid != "" {
			out = append(out, sid)
		}
	}
	sort.Strings(out)
	return out, nil
}

// PutFlow stores a TTL-bounded hidden SessionRecord holding one single-use PKCE handshake.
func (s *SessionBackedOAuthStore) PutFlow(ctx context.Context, flow contract.MCPOAuthPendingFlow) error {
	state := strings.TrimSpace(flow.State)
	// Require a non-empty state token before writing to the SessionStore.
	if s == nil || s.sessions == nil || state == "" {
		return fmt.Errorf("oauth flow store requires non-empty state")
	}
	payload, err := s.codec.encodeFlow(flow)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	exp := flow.ExpiresAt.UTC()
	ttlSec := exp.Sub(now).Seconds()
	// Clamp non-positive TTLs to 1 second so stores enforcing TTL never reject the record.
	if ttlSec <= 0 {
		ttlSec = 1
	}
	return s.sessions.PutSession(ctx, &contract.SessionRecord{
		ID:         flowSessionID(state),
		UserID:     flowOwnerID(strings.TrimSpace(flow.UserID), strings.TrimSpace(flow.ServerID)),
		Hidden:     true,
		TTLSeconds: &ttlSec,
		ExpiresAt:  &exp,
		ServerState: map[string]any{
			"payload":   payload,
			"server_id": strings.TrimSpace(flow.ServerID),
		},
		CreatedAt: now,
		UpdatedAt: now,
	})
}

// PopFlow fetches and immediately deletes one pending PKCE flow SessionRecord by state.
func (s *SessionBackedOAuthStore) PopFlow(ctx context.Context, state string) (*contract.MCPOAuthPendingFlow, error) {
	trimmed := strings.TrimSpace(state)
	// Return miss cleanly for blank state tokens.
	if s == nil || s.sessions == nil || trimmed == "" {
		return nil, nil
	}
	key := flowSessionID(trimmed)
	rec, err := s.sessions.GetSession(ctx, key)
	if err != nil || rec == nil {
		return nil, err
	}
	if err := s.sessions.DeleteSession(ctx, key); err != nil {
		return nil, err
	}
	payload, _ := rec.ServerState["payload"].(string)
	if payload == "" {
		return nil, nil
	}
	return s.codec.decodeFlow(payload)
}

// AbortFlow deletes a pending PKCE flow SessionRecord only when it belongs to serverID.
func (s *SessionBackedOAuthStore) AbortFlow(ctx context.Context, serverID, state string) error {
	// Skip cleanup when store or parameters are empty.
	if s == nil || s.sessions == nil || strings.TrimSpace(serverID) == "" || strings.TrimSpace(state) == "" {
		return nil
	}
	key := flowSessionID(strings.TrimSpace(state))
	rec, err := s.sessions.GetSession(ctx, key)
	if err != nil || rec == nil {
		return err
	}
	// Delete only when the stored server_id matches to prevent cross-server state probing.
	if gotServer, _ := rec.ServerState["server_id"].(string); gotServer == strings.TrimSpace(serverID) {
		return s.sessions.DeleteSession(ctx, key)
	}
	return nil
}

// DeleteUserFlows removes all pending PKCE flow SessionRecords owned by (userID, serverID).
func (s *SessionBackedOAuthStore) DeleteUserFlows(ctx context.Context, userID, serverID string) error {
	uid, sid := strings.TrimSpace(userID), strings.TrimSpace(serverID)
	// Skip cleanup when store or keys are empty.
	if s == nil || s.sessions == nil || uid == "" || sid == "" {
		return nil
	}
	recs, err := s.sessions.ListSessions(ctx, flowOwnerID(uid, sid))
	if err != nil {
		return err
	}
	for _, rec := range recs {
		if rec != nil && rec.ID != "" {
			_ = s.sessions.DeleteSession(ctx, rec.ID)
		}
	}
	return nil
}
