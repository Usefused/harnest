// HTTP runtime bridge proxies for CustomStore, SessionStore, AssetStore, MemoryStore, DurabilityStore, and DurabilityCodec.
package goappbridge

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// wireStorageProxies populates custom, session, asset, memory, and durability store proxies on opts from caps.
func (b *Bridge) wireStorageProxies(caps Capabilities, opts *goruntime.BuildOptions) {
	// Append protected session state keys declared in Go lifecycle/provider setup.
	if len(caps.ProtectedStateKeys) > 0 {
		opts.ProtectedStateKeys = append(opts.ProtectedStateKeys, caps.ProtectedStateKeys...)
	}
	// Proxy each named CustomStore to POST /store/custom.
	if len(caps.CustomStores) > 0 {
		if opts.CustomStores == nil {
			opts.CustomStores = make(map[string]contract.CustomStore, len(caps.CustomStores))
		}
		for _, storeName := range caps.CustomStores {
			opts.CustomStores[storeName] = &customStoreProxy{bridge: b, name: storeName}
		}
	}
	// Proxy SessionStore operations when the Go App registered a custom SessionStore.
	if caps.SessionStore {
		opts.SessionStore = &sessionStoreProxy{bridge: b}
	}
	// Proxy AssetStore operations when the Go App registered a custom AssetStore.
	if caps.AssetStore {
		opts.AssetStore = &assetStoreProxy{bridge: b}
	}
	// Proxy MemoryStore operations when the Go App registered a custom MemoryStore.
	if caps.MemoryStore {
		opts.MemoryStore = &memoryStoreProxy{bridge: b}
	}
	// Proxy DurabilityStore operations when the Go App registered a custom DurabilityStore.
	if caps.DurabilityStore {
		opts.DurabilityStore = &durabilityStoreProxy{bridge: b}
	}
	// Proxy DurabilityCodec operations when the Go App registered a custom DurabilityCodec.
	if caps.DurabilityCodec {
		opts.DurabilityCodec = &durabilityCodecProxy{bridge: b}
	}
}

// customStoreProxy forwards Call requests to POST /store/custom.
type customStoreProxy struct {
	bridge *Bridge
	name   string
}

// Call invokes method with args on the named CustomStore inside agent-app.
func (c *customStoreProxy) Call(ctx context.Context, method string, args map[string]any) (any, error) {
	var out struct {
		Result any `json:"result"`
	}
	err := c.bridge.postJSON(ctx, "/store/custom", map[string]any{
		"store":  c.name,
		"method": method,
		"args":   nonNilMap(args),
	}, &out)
	return out.Result, err
}

// sessionStoreProxy implements contract.SessionStore over POST /store/session/*.
type sessionStoreProxy struct {
	bridge *Bridge
}

// GetSession retrieves a session record via POST /store/session/get.
func (s *sessionStoreProxy) GetSession(ctx context.Context, sessionID string) (*contract.SessionRecord, error) {
	var out struct {
		Session *contract.SessionRecord `json:"session"`
	}
	err := s.bridge.postJSON(ctx, "/store/session/get", map[string]any{"session_id": sessionID}, &out)
	return out.Session, err
}

// PutSession persists a session record via POST /store/session/put.
func (s *sessionStoreProxy) PutSession(ctx context.Context, rec *contract.SessionRecord) error {
	return s.bridge.postJSON(ctx, "/store/session/put", map[string]any{"session": rec}, nil)
}

// DeleteSession deletes a session record via POST /store/session/delete.
func (s *sessionStoreProxy) DeleteSession(ctx context.Context, sessionID string) error {
	return s.bridge.postJSON(ctx, "/store/session/delete", map[string]any{"session_id": sessionID}, nil)
}

// ListSessions lists session records for userID via POST /store/session/list.
func (s *sessionStoreProxy) ListSessions(ctx context.Context, userID string) ([]*contract.SessionRecord, error) {
	var out struct {
		Sessions []*contract.SessionRecord `json:"sessions"`
	}
	err := s.bridge.postJSON(ctx, "/store/session/list", map[string]any{"user_id": userID}, &out)
	return out.Sessions, err
}

// GetJournal reads a durable journal entry via POST /store/session/get_journal.
func (s *sessionStoreProxy) GetJournal(ctx context.Context, sessionID, key string) (any, bool, error) {
	var out struct {
		Value any  `json:"value"`
		Found bool `json:"found"`
	}
	err := s.bridge.postJSON(ctx, "/store/session/get_journal", map[string]any{
		"session_id": sessionID,
		"key":        key,
	}, &out)
	return out.Value, out.Found, err
}

// PutJournal writes a durable journal entry via POST /store/session/put_journal.
func (s *sessionStoreProxy) PutJournal(ctx context.Context, sessionID, key string, value any) error {
	return s.bridge.postJSON(ctx, "/store/session/put_journal", map[string]any{
		"session_id": sessionID,
		"key":        key,
		"value":      value,
	}, nil)
}

// assetStoreProxy implements contract.AssetStore over POST /store/asset/*.
type assetStoreProxy struct {
	bridge *Bridge
}

// Put uploads a binary asset via POST /store/asset/put.
func (a *assetStoreProxy) Put(ctx context.Context, req contract.AssetPutRequest) (*contract.AssetRecord, error) {
	var out struct {
		Asset *contract.AssetRecord `json:"asset"`
	}
	err := a.bridge.postJSON(ctx, "/store/asset/put", req, &out)
	return out.Asset, err
}

// Get retrieves a binary asset via POST /store/asset/get.
func (a *assetStoreProxy) Get(ctx context.Context, assetID string) (*contract.AssetRecord, error) {
	var out struct {
		Asset *contract.AssetRecord `json:"asset"`
	}
	err := a.bridge.postJSON(ctx, "/store/asset/get", map[string]any{"asset_id": assetID}, &out)
	return out.Asset, err
}

// Delete removes a binary asset via POST /store/asset/delete.
func (a *assetStoreProxy) Delete(ctx context.Context, assetID string) error {
	return a.bridge.postJSON(ctx, "/store/asset/delete", map[string]any{"asset_id": assetID}, nil)
}

// memoryStoreProxy implements contract.MemoryStore over POST /store/memory/*.
type memoryStoreProxy struct {
	bridge *Bridge
}

// Put writes a scoped memory entry via POST /store/memory/put.
func (m *memoryStoreProxy) Put(ctx context.Context, scope, key string, value any) error {
	return m.bridge.postJSON(ctx, "/store/memory/put", map[string]any{
		"scope": scope,
		"key":   key,
		"value": value,
	}, nil)
}

// Get reads a scoped memory entry via POST /store/memory/get.
func (m *memoryStoreProxy) Get(ctx context.Context, scope, key string) (any, bool, error) {
	var out struct {
		Value any  `json:"value"`
		Found bool `json:"found"`
	}
	err := m.bridge.postJSON(ctx, "/store/memory/get", map[string]any{"scope": scope, "key": key}, &out)
	return out.Value, out.Found, err
}

// Search performs a scoped prefix search via POST /store/memory/search.
func (m *memoryStoreProxy) Search(ctx context.Context, scope, prefix string, limit int) (map[string]any, error) {
	var out struct {
		Items map[string]any `json:"items"`
	}
	err := m.bridge.postJSON(ctx, "/store/memory/search", map[string]any{
		"scope":  scope,
		"prefix": prefix,
		"limit":  limit,
	}, &out)
	return out.Items, err
}

// Delete removes a scoped memory entry via POST /store/memory/delete.
func (m *memoryStoreProxy) Delete(ctx context.Context, scope, key string) error {
	return m.bridge.postJSON(ctx, "/store/memory/delete", map[string]any{"scope": scope, "key": key}, nil)
}

// durabilityStoreProxy implements contract.DurabilityStore over POST /store/durability/*.
type durabilityStoreProxy struct {
	bridge *Bridge
}

// SaveRunStatus saves a RunStatusRecord via POST /store/durability/save_run_status.
func (d *durabilityStoreProxy) SaveRunStatus(ctx context.Context, rec contract.RunStatusRecord) error {
	return d.bridge.postJSON(ctx, "/store/durability/save_run_status", rec, nil)
}

// GetRunStatus retrieves a RunStatusRecord via POST /store/durability/get_run_status.
func (d *durabilityStoreProxy) GetRunStatus(ctx context.Context, runID string) (*contract.RunStatusRecord, error) {
	var out struct {
		Record *contract.RunStatusRecord `json:"record"`
	}
	err := d.bridge.postJSON(ctx, "/store/durability/get_run_status", map[string]any{"run_id": runID}, &out)
	return out.Record, err
}

// ListRunStatuses lists RunStatusRecords via POST /store/durability/list_run_statuses.
func (d *durabilityStoreProxy) ListRunStatuses(ctx context.Context, userID string, limit int) ([]contract.RunStatusRecord, error) {
	var out struct {
		Records []contract.RunStatusRecord `json:"records"`
	}
	err := d.bridge.postJSON(ctx, "/store/durability/list_run_statuses", map[string]any{"user_id": userID, "limit": limit}, &out)
	return out.Records, err
}

// SaveWait saves a WaitRecord via POST /store/durability/save_wait.
func (d *durabilityStoreProxy) SaveWait(ctx context.Context, rec contract.WaitRecord) error {
	return d.bridge.postJSON(ctx, "/store/durability/save_wait", rec, nil)
}

// GetWait retrieves a WaitRecord via POST /store/durability/get_wait.
func (d *durabilityStoreProxy) GetWait(ctx context.Context, continuationID string) (*contract.WaitRecord, error) {
	var out struct {
		Record *contract.WaitRecord `json:"record"`
	}
	err := d.bridge.postJSON(ctx, "/store/durability/get_wait", map[string]any{"continuation_id": continuationID}, &out)
	return out.Record, err
}

// ListWaits lists WaitRecords via POST /store/durability/list_waits.
func (d *durabilityStoreProxy) ListWaits(ctx context.Context, userID string) ([]contract.WaitRecord, error) {
	var out struct {
		Records []contract.WaitRecord `json:"records"`
	}
	err := d.bridge.postJSON(ctx, "/store/durability/list_waits", map[string]any{"user_id": userID}, &out)
	return out.Records, err
}

// DeleteWait deletes a WaitRecord via POST /store/durability/delete_wait.
func (d *durabilityStoreProxy) DeleteWait(ctx context.Context, continuationID string) error {
	return d.bridge.postJSON(ctx, "/store/durability/delete_wait", map[string]any{"continuation_id": continuationID}, nil)
}

// AcquireLease acquires a distributed run lease via POST /store/durability/acquire_lease.
func (d *durabilityStoreProxy) AcquireLease(ctx context.Context, runID, owner string, ttl time.Duration) (bool, error) {
	var out struct {
		Acquired bool `json:"acquired"`
	}
	err := d.bridge.postJSON(ctx, "/store/durability/acquire_lease", map[string]any{
		"run_id": runID,
		"owner":  owner,
		"ttl_ms": ttl.Milliseconds(),
	}, &out)
	return out.Acquired, err
}

// ReleaseLease releases a distributed run lease via POST /store/durability/release_lease.
func (d *durabilityStoreProxy) ReleaseLease(ctx context.Context, runID, owner string) error {
	return d.bridge.postJSON(ctx, "/store/durability/release_lease", map[string]any{"run_id": runID, "owner": owner}, nil)
}

// SaveA2ATask saves an A2ATaskRecord via POST /store/durability/save_a2a_task.
func (d *durabilityStoreProxy) SaveA2ATask(ctx context.Context, rec contract.A2ATaskRecord) error {
	return d.bridge.postJSON(ctx, "/store/durability/save_a2a_task", rec, nil)
}

// GetA2ATask retrieves an A2ATaskRecord via POST /store/durability/get_a2a_task.
func (d *durabilityStoreProxy) GetA2ATask(ctx context.Context, taskID string) (*contract.A2ATaskRecord, error) {
	var out struct {
		Record *contract.A2ATaskRecord `json:"record"`
	}
	err := d.bridge.postJSON(ctx, "/store/durability/get_a2a_task", map[string]any{"task_id": taskID}, &out)
	return out.Record, err
}

// ListA2ATasks lists A2ATaskRecords via POST /store/durability/list_a2a_tasks.
func (d *durabilityStoreProxy) ListA2ATasks(ctx context.Context, userID string, limit, offset int) ([]contract.A2ATaskRecord, error) {
	var out struct {
		Records []contract.A2ATaskRecord `json:"records"`
	}
	err := d.bridge.postJSON(ctx, "/store/durability/list_a2a_tasks", map[string]any{
		"user_id": userID,
		"limit":   limit,
		"offset":  offset,
	}, &out)
	return out.Records, err
}

// durabilityCodecProxy implements contract.DurabilityCodec over POST /store/durability/{encode,decode}.
type durabilityCodecProxy struct {
	bridge *Bridge
}

// Encode serializes v via POST /store/durability/encode.
func (d *durabilityCodecProxy) Encode(v any) ([]byte, error) {
	var out struct {
		Data []byte `json:"data"`
	}
	err := d.bridge.postJSON(context.Background(), "/store/durability/encode", map[string]any{"value": v}, &out)
	return out.Data, err
}

// Decode deserializes data into target via POST /store/durability/decode.
func (d *durabilityCodecProxy) Decode(data []byte, target any) error {
	var out struct {
		Value any `json:"value"`
	}
	if err := d.bridge.postJSON(context.Background(), "/store/durability/decode", map[string]any{"data": data}, &out); err != nil {
		return err
	}
	// Populate typed destinations as well as generic interface values.
	raw, err := json.Marshal(out.Value)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

// mcpOAuthTokenWire carries secret-bearing OAuth token fields strictly over the private internal provider bridge.
type mcpOAuthTokenWire struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	ClientSecret string    `json:"client_secret,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	ClientID     string    `json:"client_id,omitempty"`
	TokenURL     string    `json:"token_url,omitempty"`
	RevokeURL    string    `json:"revoke_url,omitempty"`
	Resource     string    `json:"resource,omitempty"`
	AuthMethod   string    `json:"auth_method,omitempty"`
}

// mcpOAuthFlowWire carries pending PKCE handshake fields strictly over the private internal provider bridge.
type mcpOAuthFlowWire struct {
	State        string    `json:"state"`
	UserID       string    `json:"user_id"`
	ServerID     string    `json:"server_id"`
	CodeVerifier string    `json:"code_verifier"`
	RedirectURI  string    `json:"redirect_uri"`
	ReturnURL    string    `json:"return_url,omitempty"`
	Resource     string    `json:"resource,omitempty"`
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"client_secret,omitempty"`
	AuthMethod   string    `json:"auth_method,omitempty"`
	TokenURL     string    `json:"token_url"`
	RevokeURL    string    `json:"revoke_url,omitempty"`
	Scopes       []string  `json:"scopes,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// mcpOAuthStoreProxy bridges a polyglot lifecycle.mcpOAuthStore provider to contract.MCPOAuthTokenStore and MCPOAuthFlowStore.
type mcpOAuthStoreProxy struct {
	provider   *unitProvider
	mu         sync.Mutex
	localFlows map[string]contract.MCPOAuthPendingFlow
}

// newMCPOAuthStoreProxy constructs a bridge proxy with an in-memory flow fallback when the user omits flow hooks.
func newMCPOAuthStoreProxy(p *unitProvider) *mcpOAuthStoreProxy {
	return &mcpOAuthStoreProxy{
		provider:   p,
		localFlows: make(map[string]contract.MCPOAuthPendingFlow),
	}
}

// GetToken fetches a persisted user OAuth token via store.mcp_oauth.get_token.
func (m *mcpOAuthStoreProxy) GetToken(ctx context.Context, userID, serverID string) (*contract.MCPOAuthToken, error) {
	var out struct {
		Token *mcpOAuthTokenWire `json:"token"`
	}
	err := m.provider.invoke(ctx, "store.mcp_oauth.get_token", map[string]any{"user_id": userID, "server_id": serverID}, &out, nil)
	if err != nil || out.Token == nil {
		return nil, err
	}
	return out.Token.toContract(), nil
}

// PutToken persists a user OAuth token via store.mcp_oauth.put_token.
func (m *mcpOAuthStoreProxy) PutToken(ctx context.Context, userID, serverID string, tok *contract.MCPOAuthToken) error {
	return m.provider.invoke(ctx, "store.mcp_oauth.put_token", map[string]any{
		"user_id":   userID,
		"server_id": serverID,
		"token":     tokenToWire(tok),
	}, nil, nil)
}

// DeleteToken removes a user OAuth token via store.mcp_oauth.delete_token.
func (m *mcpOAuthStoreProxy) DeleteToken(ctx context.Context, userID, serverID string) error {
	return m.provider.invoke(ctx, "store.mcp_oauth.delete_token", map[string]any{"user_id": userID, "server_id": serverID}, nil, nil)
}

// ListUserServers lists connected MCP server IDs for userID via store.mcp_oauth.list_user_servers.
func (m *mcpOAuthStoreProxy) ListUserServers(ctx context.Context, userID string) ([]string, error) {
	var out struct {
		Servers []string `json:"servers"`
	}
	err := m.provider.invoke(ctx, "store.mcp_oauth.list_user_servers", map[string]any{"user_id": userID}, &out, nil)
	return out.Servers, err
}

// PutFlow stores a single-use PKCE handshake on the provider, falling back locally when the provider omits flow hooks.
func (m *mcpOAuthStoreProxy) PutFlow(ctx context.Context, flow contract.MCPOAuthPendingFlow) error {
	var out struct {
		Unsupported bool `json:"unsupported"`
	}
	if err := m.provider.invoke(ctx, "store.mcp_oauth.put_flow", map[string]any{"flow": flowToWire(flow)}, &out, nil); err != nil {
		return err
	}
	// Fall back to in-process memory when the user only implemented token hooks on single-node deployments.
	if out.Unsupported {
		m.mu.Lock()
		m.localFlows[flow.State] = flow
		m.mu.Unlock()
	}
	return nil
}

// PopFlow atomically fetches and deletes one pending PKCE handshake from the provider or local fallback map.
func (m *mcpOAuthStoreProxy) PopFlow(ctx context.Context, state string) (*contract.MCPOAuthPendingFlow, error) {
	var out struct {
		Flow        *mcpOAuthFlowWire `json:"flow"`
		Unsupported bool              `json:"unsupported"`
	}
	if err := m.provider.invoke(ctx, "store.mcp_oauth.pop_flow", map[string]any{"state": state}, &out, nil); err != nil {
		return nil, err
	}
	// Pop from local memory when the user omitted optional multi-replica flow hooks.
	if out.Unsupported {
		m.mu.Lock()
		flow, ok := m.localFlows[state]
		delete(m.localFlows, state)
		m.mu.Unlock()
		if !ok {
			return nil, nil
		}
		return &flow, nil
	}
	if out.Flow == nil {
		return nil, nil
	}
	return out.Flow.toContract(), nil
}

// AbortFlow removes an errored pending PKCE flow matching (serverID, state) from the provider or local fallback.
func (m *mcpOAuthStoreProxy) AbortFlow(ctx context.Context, serverID, state string) error {
	var out struct {
		Unsupported bool `json:"unsupported"`
	}
	if err := m.provider.invoke(ctx, "store.mcp_oauth.abort_flow", map[string]any{"server_id": serverID, "state": state}, &out, nil); err != nil {
		return err
	}
	// Mirror abort cleanup into local memory when optional flow hooks were omitted.
	if out.Unsupported {
		m.mu.Lock()
		if flow, ok := m.localFlows[state]; ok && flow.ServerID == serverID {
			delete(m.localFlows, state)
		}
		m.mu.Unlock()
	}
	return nil
}

// DeleteUserFlows clears pending PKCE flows for (userID, serverID) from the provider or local fallback.
func (m *mcpOAuthStoreProxy) DeleteUserFlows(ctx context.Context, userID, serverID string) error {
	var out struct {
		Unsupported bool `json:"unsupported"`
	}
	if err := m.provider.invoke(ctx, "store.mcp_oauth.delete_user_flows", map[string]any{"user_id": userID, "server_id": serverID}, &out, nil); err != nil {
		return err
	}
	// Clear local fallback flows when optional flow hooks were omitted.
	if out.Unsupported {
		m.mu.Lock()
		for k, flow := range m.localFlows {
			if flow.UserID == userID && flow.ServerID == serverID {
				delete(m.localFlows, k)
			}
		}
		m.mu.Unlock()
	}
	return nil
}

// tokenToWire adapts a contract.MCPOAuthToken into its explicit secret-bearing bridge payload.
func tokenToWire(tok *contract.MCPOAuthToken) *mcpOAuthTokenWire {
	if tok == nil {
		return nil
	}
	return &mcpOAuthTokenWire{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ClientSecret: tok.ClientSecret,
		TokenType:    tok.TokenType,
		Scope:        tok.Scope,
		ExpiresAt:    tok.ExpiresAt,
		ClientID:     tok.ClientID,
		TokenURL:     tok.TokenURL,
		RevokeURL:    tok.RevokeURL,
		Resource:     tok.Resource,
		AuthMethod:   tok.AuthMethod,
	}
}

// toContract converts a bridge token payload back into a redacted contract.MCPOAuthToken.
func (w *mcpOAuthTokenWire) toContract() *contract.MCPOAuthToken {
	return &contract.MCPOAuthToken{
		AccessToken:  w.AccessToken,
		RefreshToken: w.RefreshToken,
		ClientSecret: w.ClientSecret,
		TokenType:    w.TokenType,
		Scope:        w.Scope,
		ExpiresAt:    w.ExpiresAt,
		ClientID:     w.ClientID,
		TokenURL:     w.TokenURL,
		RevokeURL:    w.RevokeURL,
		Resource:     w.Resource,
		AuthMethod:   w.AuthMethod,
	}
}

// flowToWire adapts a contract.MCPOAuthPendingFlow into its explicit bridge payload.
func flowToWire(f contract.MCPOAuthPendingFlow) mcpOAuthFlowWire {
	return mcpOAuthFlowWire{
		State:        f.State,
		UserID:       f.UserID,
		ServerID:     f.ServerID,
		CodeVerifier: f.CodeVerifier,
		RedirectURI:  f.RedirectURI,
		ReturnURL:    f.ReturnURL,
		Resource:     f.Resource,
		ClientID:     f.ClientID,
		ClientSecret: f.ClientSecret,
		AuthMethod:   f.AuthMethod,
		TokenURL:     f.TokenURL,
		RevokeURL:    f.RevokeURL,
		Scopes:       append([]string(nil), f.Scopes...),
		ExpiresAt:    f.ExpiresAt,
	}
}

// toContract converts a bridge flow payload back into a redacted contract.MCPOAuthPendingFlow.
func (w *mcpOAuthFlowWire) toContract() *contract.MCPOAuthPendingFlow {
	return &contract.MCPOAuthPendingFlow{
		State:        w.State,
		UserID:       w.UserID,
		ServerID:     w.ServerID,
		CodeVerifier: w.CodeVerifier,
		RedirectURI:  w.RedirectURI,
		ReturnURL:    w.ReturnURL,
		Resource:     w.Resource,
		ClientID:     w.ClientID,
		ClientSecret: w.ClientSecret,
		AuthMethod:   w.AuthMethod,
		TokenURL:     w.TokenURL,
		RevokeURL:    w.RevokeURL,
		Scopes:       append([]string(nil), w.Scopes...),
		ExpiresAt:    w.ExpiresAt,
	}
}
