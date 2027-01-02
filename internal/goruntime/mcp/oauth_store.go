// Package mcp implements per-user OAuth 2.1 token storage, error envelopes, and SSRF-checked HTTP helpers.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// OAuthToken aliases contract.MCPOAuthToken so runtime callers and custom stores share one canonical type.
type OAuthToken = contract.MCPOAuthToken

// MCPOAuthTokenStore aliases contract.MCPOAuthTokenStore for zero-copy runtime wiring without slim-tag coupling.
type MCPOAuthTokenStore = contract.MCPOAuthTokenStore

// userServerKey uniquely identifies one end user's OAuth credentials for one remote MCP server.
type userServerKey struct {
	userID   string
	serverID string
}

// MemoryOAuthTokenStore stores per-(userID, serverID) OAuth tokens strictly in process memory.
type MemoryOAuthTokenStore struct {
	mu     sync.RWMutex
	tokens map[userServerKey]*OAuthToken
}

// NewMemoryOAuthTokenStore creates an empty in-memory per-user MCP OAuth token store.
func NewMemoryOAuthTokenStore() *MemoryOAuthTokenStore {
	return &MemoryOAuthTokenStore{
		tokens: make(map[userServerKey]*OAuthToken),
	}
}

// GetToken returns a defensive copy of the stored token for (userID, serverID), or nil when absent.
func (s *MemoryOAuthTokenStore) GetToken(_ context.Context, userID, serverID string) (*OAuthToken, error) {
	// Guard against nil stores or incomplete isolation keys so tokens are never looked up ambiguously.
	if s == nil || strings.TrimSpace(userID) == "" || strings.TrimSpace(serverID) == "" {
		return nil, nil
	}
	key := userServerKey{userID: strings.TrimSpace(userID), serverID: strings.TrimSpace(serverID)}
	s.mu.RLock()
	tok := s.tokens[key]
	s.mu.RUnlock()
	return tok.Clone(), nil
}

// PutToken stores a defensive copy of tok keyed strictly by (userID, serverID).
func (s *MemoryOAuthTokenStore) PutToken(_ context.Context, userID, serverID string, tok *OAuthToken) error {
	// Reject incomplete keys or nil tokens so isolation invariants cannot be violated.
	if s == nil || strings.TrimSpace(userID) == "" || strings.TrimSpace(serverID) == "" || tok == nil {
		return fmt.Errorf("oauth token store requires non-empty userID, serverID, and token")
	}
	key := userServerKey{userID: strings.TrimSpace(userID), serverID: strings.TrimSpace(serverID)}
	s.mu.Lock()
	s.tokens[key] = tok.Clone()
	s.mu.Unlock()
	return nil
}

// DeleteToken removes any stored OAuth token for (userID, serverID).
func (s *MemoryOAuthTokenStore) DeleteToken(_ context.Context, userID, serverID string) error {
	// Ignore nil stores or blank keys cleanly during idempotent disconnect cleanup.
	if s == nil || strings.TrimSpace(userID) == "" || strings.TrimSpace(serverID) == "" {
		return nil
	}
	key := userServerKey{userID: strings.TrimSpace(userID), serverID: strings.TrimSpace(serverID)}
	s.mu.Lock()
	delete(s.tokens, key)
	s.mu.Unlock()
	return nil
}

// ListUserServers returns sorted MCP server IDs currently holding a stored token for userID.
func (s *MemoryOAuthTokenStore) ListUserServers(_ context.Context, userID string) ([]string, error) {
	// Return an empty list when the store is nil or userID is blank.
	if s == nil || strings.TrimSpace(userID) == "" {
		return nil, nil
	}
	uid := strings.TrimSpace(userID)
	s.mu.RLock()
	var servers []string
	for k := range s.tokens {
		// Include only servers owned by the requested userID.
		if k.userID == uid {
			servers = append(servers, k.serverID)
		}
	}
	s.mu.RUnlock()
	sort.Strings(servers)
	return servers, nil
}

// OAuthRequiredError signals that an end user must authorize or re-authorize a remote MCP server via OAuth 2.1.
type OAuthRequiredError struct {
	ServerID   string
	StartPath  string
	StatusPath string
	Reason     string
}

// Error returns a concise, actionable authorization prompt containing only safe route paths (never tokens).
func (e *OAuthRequiredError) Error() string {
	// Guard against nil receivers defensively.
	if e == nil {
		return "MCP OAuth authorization required"
	}
	startPath := e.StartPath
	// Default the connect endpoint path when omitted by the caller.
	if startPath == "" {
		startPath = fmt.Sprintf("/mcp/%s/oauth/start", e.ServerID)
	}
	statusPath := e.StatusPath
	// Default the status endpoint path when omitted by the caller.
	if statusPath == "" {
		statusPath = "/mcp/oauth/status"
	}
	return fmt.Sprintf("authorization required for MCP server %q: connect via POST %s (check status at GET %s)", e.ServerID, startPath, statusPath)
}

// IsOAuthRequired reports whether err or any wrapped error is an *OAuthRequiredError.
func IsOAuthRequired(err error) (*OAuthRequiredError, bool) {
	var target *OAuthRequiredError
	// Unwrap error chains so callers can surface structured auth-required outcomes.
	if errors.As(err, &target) && target != nil {
		return target, true
	}
	return nil, false
}

// OAuthNotFoundError indicates the requested MCP server ID is unknown or does not have OAuth enabled.
type OAuthNotFoundError struct {
	ServerID string
}

// Error formats the missing OAuth server identifier safely.
func (e *OAuthNotFoundError) Error() string {
	return fmt.Sprintf("OAuth is not enabled for MCP server %q", e.ServerID)
}

// OAuthValidationError represents a client-fixable OAuth flow error (expired/replayed state, invalid callback).
type OAuthValidationError struct {
	Message string
}

// Error returns the caller-safe validation message.
func (e *OAuthValidationError) Error() string {
	return e.Message
}

// OAuthUpstreamError wraps an upstream OAuth metadata, registration, or token endpoint failure without raw tokens.
type OAuthUpstreamError struct {
	Message string
}

// Error returns the sanitized upstream error message.
func (e *OAuthUpstreamError) Error() string {
	return e.Message
}

// OAuthConnectionStatus summarizes a user's connection state for one OAuth-enabled MCP server without leaking tokens.
type OAuthConnectionStatus struct {
	Server    string     `json:"server"`
	Connected bool       `json:"connected"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	Scopes    []string   `json:"scopes,omitempty"`
	StartPath string     `json:"startPath"`
}

// validateHTTPURL verifies raw is an absolute http:// or https:// URL with a host and no embedded credentials.
func validateHTTPURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.ParseRequestURI(trimmed)
	// Reject non-HTTP(S) schemes (such as file:// or javascript:) and hostless URLs.
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("invalid http(s) url %q", raw)
	}
	// Reject embedded credentials in discovered or configured endpoint URLs.
	if parsed.User != nil {
		return nil, fmt.Errorf("url %q must not contain embedded credentials", raw)
	}
	return parsed, nil
}

// checkOutboundURL enforces HTTP(S) syntax and any configured SSRF/network URLChecker before dialing.
func checkOutboundURL(raw string, checker func(string) error) error {
	// Ensure every outbound OAuth request targets a valid absolute http(s) URL.
	if _, err := validateHTTPURL(raw); err != nil {
		return err
	}
	// Enforce runtime PermissionPolicy.AllowURL / SSRF checks whenever configured.
	if checker != nil {
		if err := checker(strings.TrimSpace(raw)); err != nil {
			return fmt.Errorf("outbound oauth url denied: %w", err)
		}
	}
	return nil
}

// newCheckedOAuthHTTPClient clones base and enforces checkOutboundURL on every redirect hop to prevent SSRF bypasses.
func newCheckedOAuthHTTPClient(base *http.Client, checker func(string) error) *http.Client {
	var out http.Client
	// Copy caller transport and timeout settings while avoiding mutation of the shared http.Client.
	if base != nil {
		out = *base
	}
	// Apply a bounded default timeout when the injected client specifies none.
	if out.Timeout <= 0 {
		out.Timeout = 30 * time.Second
	}
	prevRedirect := out.CheckRedirect
	out.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Enforce redirect depth limits consistent with net/http defaults.
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		// Re-check every redirect target against scheme and SSRF URL policy.
		if err := checkOutboundURL(req.URL.String(), checker); err != nil {
			return err
		}
		// Preserve any caller-supplied redirect policy after passing URL validation.
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		return nil
	}
	return &out
}
