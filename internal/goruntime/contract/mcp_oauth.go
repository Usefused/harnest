// Package contract defines per-user MCP OAuth 2.1 token records and pluggable token persistence interfaces.
package contract

import (
	"context"
	"fmt"
	"time"
)

// MCPOAuthToken stores a user's OAuth 2.1 credentials and refresh metadata for one remote MCP server.
// Secret fields carry json:"-" and redacted String/GoString formatting so tokens never leak into logs or traces.
type MCPOAuthToken struct {
	AccessToken  string    `json:"-"`
	RefreshToken string    `json:"-"`
	ClientSecret string    `json:"-"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	ClientID     string    `json:"client_id,omitempty"`
	TokenURL     string    `json:"token_url,omitempty"`
	RevokeURL    string    `json:"revoke_url,omitempty"`
	Resource     string    `json:"resource,omitempty"`
	AuthMethod   string    `json:"auth_method,omitempty"`
}

// Clone returns a deep copy of t so callers cannot race on shared stored token records.
func (t *MCPOAuthToken) Clone() *MCPOAuthToken {
	// Return nil safely when copying an absent token pointer.
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

// String returns a secret-free summary so accidental fmt or structured log calls never leak OAuth credentials.
func (t MCPOAuthToken) String() string {
	return fmt.Sprintf("MCPOAuthToken{access:%s, refresh:%s, expiresAt:%s}", RedactedCredentialValue, RedactedCredentialValue, t.ExpiresAt.UTC().Format(time.RFC3339))
}

// GoString returns a secret-free summary so %#v formatting never leaks raw OAuth tokens or client secrets.
func (t MCPOAuthToken) GoString() string {
	return t.String()
}

// MCPOAuthPendingFlow stores one single-use PKCE handshake for multi-replica callback completion.
// Secret fields carry json:"-" and redacted String/GoString formatting so verifiers and client secrets never leak.
type MCPOAuthPendingFlow struct {
	State        string    `json:"state"`
	UserID       string    `json:"user_id"`
	ServerID     string    `json:"server_id"`
	CodeVerifier string    `json:"-"`
	RedirectURI  string    `json:"redirect_uri"`
	ReturnURL    string    `json:"return_url,omitempty"`
	Resource     string    `json:"resource,omitempty"`
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"-"`
	AuthMethod   string    `json:"auth_method,omitempty"`
	TokenURL     string    `json:"token_url"`
	RevokeURL    string    `json:"revoke_url,omitempty"`
	Scopes       []string  `json:"scopes,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// String returns a secret-free summary so logging a pending PKCE flow never exposes code_verifier or client_secret.
func (f MCPOAuthPendingFlow) String() string {
	return fmt.Sprintf("MCPOAuthPendingFlow{server:%q, user:%q, verifier:%s, expiresAt:%s}", f.ServerID, f.UserID, RedactedCredentialValue, f.ExpiresAt.UTC().Format(time.RFC3339))
}

// GoString returns a secret-free summary so %#v formatting never leaks PKCE verifiers or client secrets.
func (f MCPOAuthPendingFlow) GoString() string {
	return f.String()
}

// MCPOAuthTokenStore persists per-(userID, serverID) OAuth 2.1 tokens across user sessions and server restarts.
type MCPOAuthTokenStore interface {
	GetToken(ctx context.Context, userID, serverID string) (*MCPOAuthToken, error)
	PutToken(ctx context.Context, userID, serverID string, tok *MCPOAuthToken) error
	DeleteToken(ctx context.Context, userID, serverID string) error
	ListUserServers(ctx context.Context, userID string) ([]string, error)
}

// MCPOAuthFlowStore optionally persists single-use PKCE authorization states so callbacks can land on any replica.
type MCPOAuthFlowStore interface {
	PutFlow(ctx context.Context, flow MCPOAuthPendingFlow) error
	PopFlow(ctx context.Context, state string) (*MCPOAuthPendingFlow, error)
	AbortFlow(ctx context.Context, serverID, state string) error
	DeleteUserFlows(ctx context.Context, userID, serverID string) error
}
