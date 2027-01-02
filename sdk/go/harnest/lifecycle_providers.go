// Typed portable runtime provider registrars on LifecycleNamespace covering all 22 IR binding kinds.
package harnest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ModelProviderRequest carries decoded stream fields alongside Raw so custom fields added by
// ModelLifecycleHooks.Before survive wire transport intact.
type ModelProviderRequest struct {
	ModelStreamRequest
	Raw map[string]any `json:"-"`
}

// ModelLifecycleHooks customizes one model ID's request, response, error, and shutdown lifecycle.
type ModelLifecycleHooks struct {
	Before  func(ctx *Ctx, body map[string]any) (map[string]any, error)
	After   func(ctx *Ctx, res ModelStreamResult) (ModelStreamResult, error)
	OnError func(ctx *Ctx) error
	Close   func(ctx *Ctx) error
}

// SessionStoreHooks implements conversation session and durable journal persistence on Lifecycle.SessionStore.
type SessionStoreHooks struct {
	Get        func(ctx *Ctx, sessionID string) (*SessionRecord, error)
	Put        func(ctx *Ctx, session *SessionRecord) error
	List       func(ctx *Ctx, userID string) ([]*SessionRecord, error)
	Delete     func(ctx *Ctx, sessionID string) error
	GetJournal func(ctx *Ctx, sessionID, key string) (any, bool, error)
	PutJournal func(ctx *Ctx, sessionID, key string, value any) error
}

// AssetStoreHooks implements binary/media asset persistence on Lifecycle.AssetStore.
type AssetStoreHooks struct {
	Get    func(ctx *Ctx, assetID string) (*AssetRecord, error)
	Put    func(ctx *Ctx, req AssetPutRequest) (*AssetRecord, error)
	Delete func(ctx *Ctx, assetID string) error
}

// MemoryStoreHooks implements scoped long-term key-value persistence on Lifecycle.MemoryStore.
type MemoryStoreHooks struct {
	Get    func(ctx *Ctx, scope, key string) (any, bool, error)
	Put    func(ctx *Ctx, scope, key string, value any) error
	Search func(ctx *Ctx, scope, prefix string, limit int) (map[string]any, error)
	Delete func(ctx *Ctx, scope, key string) error
}

// DurabilityStoreHooks implements run statuses, continuation waits, distributed leases, and A2A tasks.
type DurabilityStoreHooks struct {
	SaveRunStatus   func(ctx *Ctx, rec RunStatusRecord) error
	GetRunStatus    func(ctx *Ctx, runID string) (*RunStatusRecord, error)
	ListRunStatuses func(ctx *Ctx, userID string, limit int) ([]RunStatusRecord, error)
	SaveWait        func(ctx *Ctx, rec WaitRecord) error
	GetWait         func(ctx *Ctx, continuationID string) (*WaitRecord, error)
	ListWaits       func(ctx *Ctx, userID string) ([]WaitRecord, error)
	DeleteWait      func(ctx *Ctx, continuationID string) error
	AcquireLease    func(ctx *Ctx, runID, owner string, ttl time.Duration) (bool, error)
	ReleaseLease    func(ctx *Ctx, runID, owner string) error
	SaveA2ATask     func(ctx *Ctx, rec A2ATaskRecord) error
	GetA2ATask      func(ctx *Ctx, taskID string) (*A2ATaskRecord, error)
	ListA2ATasks    func(ctx *Ctx, userID string, limit, offset int) ([]A2ATaskRecord, error)
}

// DurabilityCodecHooks implements paired durable checkpoint encoding and decoding.
type DurabilityCodecHooks struct {
	Encode func(ctx *Ctx, value any) ([]byte, error)
	Decode func(ctx *Ctx, data []byte) (any, error)
}

// MCPOAuthToken carries one end user's OAuth 2.1 credentials and refresh metadata for a remote MCP server.
// String and GoString redact secret fields so accidental logging never leaks tokens.
type MCPOAuthToken struct {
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

// String returns a redacted summary so fmt logging never prints raw OAuth tokens.
func (t MCPOAuthToken) String() string {
	return fmt.Sprintf("MCPOAuthToken{access:%s, refresh:%s, expiresAt:%s}", RedactedCredentialValue, RedactedCredentialValue, t.ExpiresAt.UTC().Format(time.RFC3339))
}

// GoString returns a redacted summary so %#v formatting never prints raw OAuth tokens.
func (t MCPOAuthToken) GoString() string { return t.String() }

// MCPOAuthPendingFlow carries one single-use PKCE handshake for multi-replica callback completion.
type MCPOAuthPendingFlow struct {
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

// String returns a redacted summary so logging a pending PKCE flow never prints verifiers or secrets.
func (f MCPOAuthPendingFlow) String() string {
	return fmt.Sprintf("MCPOAuthPendingFlow{server:%q, user:%q, verifier:%s, expiresAt:%s}", f.ServerID, f.UserID, RedactedCredentialValue, f.ExpiresAt.UTC().Format(time.RFC3339))
}

// GoString returns a redacted summary so %#v formatting never prints PKCE verifiers or secrets.
func (f MCPOAuthPendingFlow) GoString() string { return f.String() }

// MCPOAuthStoreHooks implements bring-your-own-DB per-user MCP OAuth token (and optional multi-replica PKCE flow) storage.
type MCPOAuthStoreHooks struct {
	GetToken        func(ctx *Ctx, userID, serverID string) (*MCPOAuthToken, error)
	PutToken        func(ctx *Ctx, userID, serverID string, tok *MCPOAuthToken) error
	DeleteToken     func(ctx *Ctx, userID, serverID string) error
	ListUserServers func(ctx *Ctx, userID string) ([]string, error)
	PutFlow         func(ctx *Ctx, flow MCPOAuthPendingFlow) error
	PopFlow         func(ctx *Ctx, state string) (*MCPOAuthPendingFlow, error)
	AbortFlow       func(ctx *Ctx, serverID, state string) error
	DeleteUserFlows func(ctx *Ctx, userID, serverID string) error
}

// wireMCPOAuthInput decodes private bridge payloads for store.mcp_oauth.* operations.
type wireMCPOAuthInput struct {
	UserID   string               `json:"user_id"`
	ServerID string               `json:"server_id"`
	State    string               `json:"state"`
	Token    *MCPOAuthToken       `json:"token"`
	Flow     *MCPOAuthPendingFlow `json:"flow"`
}

// CustomStoreRequest carries the store name, invoked method, and JSON arguments for Lifecycle.CustomStore.
type CustomStoreRequest struct {
	Store  string         `json:"store"`
	Method string         `json:"method"`
	Args   map[string]any `json:"args"`
}

// SkillSourceHooks implements dynamic progressive-disclosure skill listing, loading, and resource reads.
type SkillSourceHooks struct {
	List     func(ctx *Ctx, query, cursor string, limit int) (SkillPage, error)
	Load     func(ctx *Ctx, id, version string) (SkillDocument, error)
	Resource func(ctx *Ctx, id, path, version string) (SkillResource, error)
}

// TelemetryHooks receives completed tracing spans and graceful shutdown flush signals.
type TelemetryHooks struct {
	Export   func(ctx *Ctx, spans []ExportedSpan) error
	Shutdown func(ctx *Ctx) error
}

// HTTPRouteRequest carries the method, URI, sanitized headers, and raw body for Lifecycle.HTTPRoute.
type HTTPRouteRequest struct {
	Method  string      `json:"method"`
	URL     string      `json:"url"`
	Headers http.Header `json:"headers"`
	Body    []byte      `json:"body"`
}

// HTTPRouteResponse carries the HTTP status, headers, and raw body returned from Lifecycle.HTTPRoute.
type HTTPRouteResponse struct {
	Status  int         `json:"status"`
	Headers http.Header `json:"headers,omitempty"`
	Body    []byte      `json:"body,omitempty"`
}

// ResourceHooks manages startup, projection, and graceful shutdown for a named managed resource.
type ResourceHooks struct {
	Start func(ctx *Ctx) error
	Close func(ctx *Ctx) error
	Get   func(ctx *Ctx) (any, error)
}

// TokenScopeRequest carries verified run identity metadata passed to Lifecycle.TokenScope.
type TokenScopeRequest struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
}

// ApprovalRequest describes an inline human approval prompt handled by Lifecycle.Interaction.
type ApprovalRequest struct {
	Message  string         `json:"message,omitempty"`
	ToolName string         `json:"tool_name,omitempty"`
	Input    map[string]any `json:"input,omitempty"`
	State    any            `json:"state,omitempty"`
}

// ApprovalDecision reports whether an inline approval prompt was approved and an optional reason.
type ApprovalDecision struct {
	Approved bool   `json:"approved"`
	Reason   string `json:"reason,omitempty"`
}

// ClientToolRequest describes a client-hosted tool call handled by Lifecycle.Interaction.
type ClientToolRequest struct {
	Name  string         `json:"name,omitempty"`
	Input map[string]any `json:"input,omitempty"`
}

// ClientToolResult returns the output or error produced by a client-hosted tool call.
type ClientToolResult struct {
	Output any    `json:"output,omitempty"`
	IsErr  bool   `json:"is_err,omitempty"`
	Error  string `json:"error,omitempty"`
}

// InteractionHooks handles inline live approvals and client-hosted tool calls.
type InteractionHooks struct {
	Approve    func(ctx *Ctx, req ApprovalRequest) (ApprovalDecision, error)
	ClientTool func(ctx *Ctx, req ClientToolRequest) (ClientToolResult, error)
}

// Shared internal wire decoding envelopes reused across typed provider adapters.
type (
	providerOpHandler func(ctx *Ctx, input map[string]any) (any, error)
	wireIDs           struct {
		SessionID      string `json:"session_id"`
		AssetID        string `json:"asset_id"`
		RunID          string `json:"run_id"`
		ContinuationID string `json:"continuation_id"`
		TaskID         string `json:"task_id"`
	}
	wireSessionInput struct {
		SessionID string         `json:"session_id"`
		Key       string         `json:"key"`
		Value     any            `json:"value"`
		Session   *SessionRecord `json:"session"`
	}
	wireUserQuery struct {
		UserID string `json:"user_id"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
	}
	wireMemoryInput struct {
		Scope  string `json:"scope"`
		Key    string `json:"key"`
		Prefix string `json:"prefix"`
		Limit  int    `json:"limit"`
		Value  any    `json:"value"`
	}
	wireLeaseInput struct {
		RunID string `json:"run_id"`
		Owner string `json:"owner"`
		TTLMs int64  `json:"ttl_ms"`
	}
	wireSkillInput struct {
		ID      string `json:"id"`
		Path    string `json:"path"`
		Version string `json:"version"`
		Query   string `json:"query"`
		Cursor  string `json:"cursor"`
		Limit   int    `json:"limit"`
	}
	wireTokenInput struct {
		Messages []ModelMessage    `json:"messages"`
		Tools    []ModelToolSchema `json:"tools"`
	}
	wireBytesInput struct {
		Data []byte `json:"data"`
	}
	wireSpansInput struct {
		Spans []ExportedSpan `json:"spans"`
	}
)

// decodeProviderInput converts a raw wire input map into a strongly typed Go struct via JSON round-trip.
func decodeProviderInput[T any](raw map[string]any) (T, error) {
	var out T
	// Treat nil or empty maps as zero values without unnecessary marshaling.
	if len(raw) == 0 {
		return out, nil
	}
	encoded, err := json.Marshal(raw)
	// Reject non-JSON payloads before invoking user code.
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(encoded, &out)
	return out, err
}

// dispatchProviderOp routes one wire operation through a static lookup map to keep handler complexity flat.
func dispatchProviderOp(kind string, routes map[string]providerOpHandler) func(*Ctx, providerRequest) (any, error) {
	return func(ctx *Ctx, req providerRequest) (any, error) {
		handler, ok := routes[req.Operation]
		// Reject unexpected operations explicitly instead of silently returning nil.
		if !ok {
			return nil, fmt.Errorf("harnest: unexpected %s operation %q", kind, req.Operation)
		}
		return handler(ctx, req.Input)
	}
}

// opDecode decodes raw wire input into In and invokes fn, returning fallback immediately when active is false.
func opDecode[In any](fallback any, active bool, fn func(*Ctx, In) (any, error)) providerOpHandler {
	// Return safe protocol fallback for omitted optional hooks without decoding input.
	if !active {
		return func(*Ctx, map[string]any) (any, error) { return fallback, nil }
	}
	return func(ctx *Ctx, raw map[string]any) (any, error) {
		in, err := decodeProviderInput[In](raw)
		if err != nil {
			return nil, err
		}
		return fn(ctx, in)
	}
}

// opAction adapts an optional error-only hook accepting a decoded input struct.
func opAction[In any](fn func(*Ctx, In) error) providerOpHandler {
	return opDecode(nil, fn != nil, func(ctx *Ctx, in In) (any, error) { return nil, fn(ctx, in) })
}

// opVoid adapts an optional zero-input error hook.
func opVoid(fn func(*Ctx) error) providerOpHandler {
	// Omitted void hooks succeed silently.
	if fn == nil {
		return func(*Ctx, map[string]any) (any, error) { return nil, nil }
	}
	return func(ctx *Ctx, _ map[string]any) (any, error) { return nil, fn(ctx) }
}

// bindSingleOp registers a single-operation provider and forwards nil handlers to manifest validation.
func (l LifecycleNamespace) bindSingleOp(kind, op, name string, handler providerOpHandler) {
	// Let bindProvider record a manifest error when a caller supplies a nil handler.
	if handler == nil {
		l.target().bindProvider(kind, name, nil)
		return
	}
	l.target().bindProvider(kind, name, dispatchProviderOp(kind, map[string]providerOpHandler{op: handler}))
}

// bindTypedSingleOp registers a single-operation provider that decodes wire input into In before invoking fn.
func bindTypedSingleOp[In any](l LifecycleNamespace, kind, op, name string, active bool, fn func(*Ctx, In) (any, error)) {
	// Propagate missing user callbacks to bindSingleOp so manifest validation reports them.
	if !active {
		l.bindSingleOp(kind, op, name, nil)
		return
	}
	l.bindSingleOp(kind, op, name, opDecode(nil, true, fn))
}

// ModelProvider registers a custom streaming LLM provider (such as an internal model gateway) under name.
func (l LifecycleNamespace) ModelProvider(name string, fn func(ctx *Ctx, req ModelProviderRequest) (ModelStreamResult, error)) {
	// Reject nil callbacks through bindSingleOp's manifest validation.
	if fn == nil {
		l.bindSingleOp("modelProvider", "model.stream", name, nil)
		return
	}
	l.bindSingleOp("modelProvider", "model.stream", name, func(ctx *Ctx, raw map[string]any) (any, error) {
		decoded, err := decodeProviderInput[ModelStreamRequest](raw)
		if err != nil {
			return nil, err
		}
		return fn(ctx, ModelProviderRequest{ModelStreamRequest: decoded, Raw: raw})
	})
}

// ModelLifecycle registers request, response, error, and close hooks for modelID (defaults to "default").
func (l LifecycleNamespace) ModelLifecycle(modelID string, hooks ModelLifecycleHooks) {
	// Default blank model IDs to "default" so single-model agents omit boilerplate.
	if strings.TrimSpace(modelID) == "" {
		modelID = "default"
	}
	l.target().bindProvider("modelLifecycle", modelID, dispatchProviderOp("modelLifecycle", map[string]providerOpHandler{
		"model.before": func(ctx *Ctx, raw map[string]any) (any, error) {
			// Preserve request unchanged when no before hook is supplied.
			if hooks.Before == nil {
				return raw, nil
			}
			out, err := hooks.Before(ctx, raw)
			// Treat a nil replacement map as pass-through.
			if out == nil {
				return raw, err
			}
			return out, err
		},
		"model.after": func(ctx *Ctx, raw map[string]any) (any, error) {
			// Preserve response unchanged when no after hook is supplied.
			if hooks.After == nil {
				return raw, nil
			}
			res, err := decodeProviderInput[ModelStreamResult](raw)
			if err != nil {
				return nil, err
			}
			return hooks.After(ctx, res)
		},
		"model.error": opVoid(hooks.OnError),
		"model.close": opVoid(hooks.Close),
	}))
}

// SessionStore registers a custom conversation session and durable journal store.
func (l LifecycleNamespace) SessionStore(hooks SessionStoreHooks) {
	empty := map[string]any{}
	l.target().bindProvider("sessionStore", "default", dispatchProviderOp("sessionStore", map[string]providerOpHandler{
		"store.session.get": opDecode(empty, hooks.Get != nil, func(c *Ctx, in wireIDs) (any, error) {
			r, e := hooks.Get(c, in.SessionID)
			return map[string]any{"session": r}, e
		}),
		"store.session.put": opDecode(nil, hooks.Put != nil, func(c *Ctx, in wireSessionInput) (any, error) { return nil, hooks.Put(c, in.Session) }),
		"store.session.list": opDecode(empty, hooks.List != nil, func(c *Ctx, in wireUserQuery) (any, error) {
			r, e := hooks.List(c, in.UserID)
			return map[string]any{"sessions": r}, e
		}),
		"store.session.delete": opDecode(nil, hooks.Delete != nil, func(c *Ctx, in wireIDs) (any, error) { return nil, hooks.Delete(c, in.SessionID) }),
		"store.session.get_journal": opDecode(map[string]any{"found": false}, hooks.GetJournal != nil, func(c *Ctx, in wireSessionInput) (any, error) {
			v, ok, e := hooks.GetJournal(c, in.SessionID, in.Key)
			return map[string]any{"value": v, "found": ok}, e
		}),
		"store.session.put_journal": opDecode(nil, hooks.PutJournal != nil, func(c *Ctx, in wireSessionInput) (any, error) {
			return nil, hooks.PutJournal(c, in.SessionID, in.Key, in.Value)
		}),
	}))
}

// AssetStore registers a custom binary/media asset store.
func (l LifecycleNamespace) AssetStore(hooks AssetStoreHooks) {
	empty := map[string]any{}
	l.target().bindProvider("assetStore", "default", dispatchProviderOp("assetStore", map[string]providerOpHandler{
		"store.asset.get": opDecode(empty, hooks.Get != nil, func(c *Ctx, in wireIDs) (any, error) {
			r, e := hooks.Get(c, in.AssetID)
			return map[string]any{"asset": r}, e
		}),
		"store.asset.put": opDecode(empty, hooks.Put != nil, func(c *Ctx, in AssetPutRequest) (any, error) {
			r, e := hooks.Put(c, in)
			return map[string]any{"asset": r}, e
		}),
		"store.asset.delete": opDecode(nil, hooks.Delete != nil, func(c *Ctx, in wireIDs) (any, error) { return nil, hooks.Delete(c, in.AssetID) }),
	}))
}

// MemoryStore registers a custom scoped long-term key-value memory store.
func (l LifecycleNamespace) MemoryStore(hooks MemoryStoreHooks) {
	l.target().bindProvider("memoryStore", "default", dispatchProviderOp("memoryStore", map[string]providerOpHandler{
		"store.memory.get": opDecode(map[string]any{"found": false}, hooks.Get != nil, func(c *Ctx, in wireMemoryInput) (any, error) {
			v, ok, e := hooks.Get(c, in.Scope, in.Key)
			return map[string]any{"value": v, "found": ok}, e
		}),
		"store.memory.put": opDecode(nil, hooks.Put != nil, func(c *Ctx, in wireMemoryInput) (any, error) { return nil, hooks.Put(c, in.Scope, in.Key, in.Value) }),
		"store.memory.search": opDecode(map[string]any{}, hooks.Search != nil, func(c *Ctx, in wireMemoryInput) (any, error) {
			r, e := hooks.Search(c, in.Scope, in.Prefix, in.Limit)
			return map[string]any{"items": r}, e
		}),
		"store.memory.delete": opDecode(nil, hooks.Delete != nil, func(c *Ctx, in wireMemoryInput) (any, error) { return nil, hooks.Delete(c, in.Scope, in.Key) }),
	}))
}

// DurabilityStore registers a custom durability store for run statuses, waits, leases, and A2A tasks.
func (l LifecycleNamespace) DurabilityStore(hooks DurabilityStoreHooks) {
	empty := map[string]any{}
	l.target().bindProvider("durabilityStore", "default", dispatchProviderOp("durabilityStore", map[string]providerOpHandler{
		"store.durability.save_run_status": opAction(hooks.SaveRunStatus),
		"store.durability.get_run_status": opDecode(empty, hooks.GetRunStatus != nil, func(c *Ctx, in wireIDs) (any, error) {
			r, e := hooks.GetRunStatus(c, in.RunID)
			return map[string]any{"record": r}, e
		}),
		"store.durability.list_run_statuses": opDecode(empty, hooks.ListRunStatuses != nil, func(c *Ctx, in wireUserQuery) (any, error) {
			r, e := hooks.ListRunStatuses(c, in.UserID, in.Limit)
			return map[string]any{"records": r}, e
		}),
		"store.durability.save_wait": opAction(hooks.SaveWait),
		"store.durability.get_wait": opDecode(empty, hooks.GetWait != nil, func(c *Ctx, in wireIDs) (any, error) {
			r, e := hooks.GetWait(c, in.ContinuationID)
			return map[string]any{"record": r}, e
		}),
		"store.durability.list_waits": opDecode(empty, hooks.ListWaits != nil, func(c *Ctx, in wireUserQuery) (any, error) {
			r, e := hooks.ListWaits(c, in.UserID)
			return map[string]any{"records": r}, e
		}),
		"store.durability.delete_wait": opDecode(nil, hooks.DeleteWait != nil, func(c *Ctx, in wireIDs) (any, error) { return nil, hooks.DeleteWait(c, in.ContinuationID) }),
		"store.durability.acquire_lease": opDecode(map[string]any{"acquired": false}, hooks.AcquireLease != nil, func(c *Ctx, in wireLeaseInput) (any, error) {
			ok, e := hooks.AcquireLease(c, in.RunID, in.Owner, time.Duration(in.TTLMs)*time.Millisecond)
			return map[string]any{"acquired": ok}, e
		}),
		"store.durability.release_lease": opDecode(nil, hooks.ReleaseLease != nil, func(c *Ctx, in wireLeaseInput) (any, error) { return nil, hooks.ReleaseLease(c, in.RunID, in.Owner) }),
		"store.durability.save_a2a_task": opAction(hooks.SaveA2ATask),
		"store.durability.get_a2a_task": opDecode(empty, hooks.GetA2ATask != nil, func(c *Ctx, in wireIDs) (any, error) {
			r, e := hooks.GetA2ATask(c, in.TaskID)
			return map[string]any{"record": r}, e
		}),
		"store.durability.list_a2a_tasks": opDecode(empty, hooks.ListA2ATasks != nil, func(c *Ctx, in wireUserQuery) (any, error) {
			r, e := hooks.ListA2ATasks(c, in.UserID, in.Limit, in.Offset)
			return map[string]any{"records": r}, e
		}),
	}))
}

// DurabilityCodec registers a custom checkpoint serialization codec requiring both Encode and Decode.
func (l LifecycleNamespace) DurabilityCodec(hooks DurabilityCodecHooks) {
	// Refuse half-configured codecs because mismatched serialization corrupts durable checkpoints.
	if hooks.Encode == nil || hooks.Decode == nil {
		l.target().bindProvider("durabilityCodec", "default", nil)
		return
	}
	l.target().bindProvider("durabilityCodec", "default", dispatchProviderOp("durabilityCodec", map[string]providerOpHandler{
		"store.durability.encode": func(c *Ctx, raw map[string]any) (any, error) {
			d, e := hooks.Encode(c, raw["value"])
			return map[string]any{"data": d}, e
		},
		"store.durability.decode": opDecode(nil, true, func(c *Ctx, in wireBytesInput) (any, error) {
			v, e := hooks.Decode(c, in.Data)
			return map[string]any{"value": v}, e
		}),
	}))
}

// CustomStore registers a named custom store callable from tools via ctx.Storage(name).
func (l LifecycleNamespace) CustomStore(name string, fn func(ctx *Ctx, req CustomStoreRequest) (any, error)) {
	bindTypedSingleOp(l, "customStore", "store.custom", name, fn != nil, func(c *Ctx, req CustomStoreRequest) (any, error) {
		val, err := fn(c, req)
		return map[string]any{"result": val}, err
	})
}

// Credentials registers the runtime credential resolver for ctx.Credentials().
func (l LifecycleNamespace) Credentials(fn func(ctx *Ctx, req CredentialRequest) (string, error)) {
	bindTypedSingleOp(l, "credentialProvider", "credential.resolve", "default", fn != nil, func(c *Ctx, req CredentialRequest) (any, error) {
		secret, err := fn(c, req)
		return map[string]any{"credential": secret}, err
	})
}

// SkillSource registers a named dynamic progressive-disclosure skill source.
func (l LifecycleNamespace) SkillSource(name string, hooks SkillSourceHooks) {
	l.target().bindProvider("skillSource", name, dispatchProviderOp("skillSource", map[string]providerOpHandler{
		"skill.list":     opDecode(SkillPage{}, hooks.List != nil, func(c *Ctx, in wireSkillInput) (any, error) { return hooks.List(c, in.Query, in.Cursor, in.Limit) }),
		"skill.load":     opDecode(SkillDocument{}, hooks.Load != nil, func(c *Ctx, in wireSkillInput) (any, error) { return hooks.Load(c, in.ID, in.Version) }),
		"skill.resource": opDecode(SkillResource{}, hooks.Resource != nil, func(c *Ctx, in wireSkillInput) (any, error) { return hooks.Resource(c, in.ID, in.Path, in.Version) }),
	}))
}

// Telemetry registers a custom tracing span exporter receiving completed spans and shutdown notifications.
func (l LifecycleNamespace) Telemetry(hooks TelemetryHooks) {
	l.target().bindProvider("spanExporter", "default", dispatchProviderOp("spanExporter", map[string]providerOpHandler{
		"telemetry.export":   opDecode(nil, hooks.Export != nil, func(c *Ctx, in wireSpansInput) (any, error) { return nil, hooks.Export(c, in.Spans) }),
		"telemetry.shutdown": opVoid(hooks.Shutdown),
	}))
}

// SandboxProvider registers a named custom isolated code execution sandbox provider.
func (l LifecycleNamespace) SandboxProvider(name string, fn func(ctx *Ctx, req SandboxRequest) (SandboxResult, error)) {
	bindTypedSingleOp(l, "sandboxProvider", "sandbox.run", name, fn != nil, func(c *Ctx, req SandboxRequest) (any, error) {
		return fn(c, req)
	})
}

// HTTPRoute registers a custom HTTP route mounted on the runtime server mux.
func (l LifecycleNamespace) HTTPRoute(pattern string, fn func(ctx *Ctx, req HTTPRouteRequest) (HTTPRouteResponse, error)) {
	bindTypedSingleOp(l, "httpRoute", "http.request", pattern, fn != nil, func(c *Ctx, req HTTPRouteRequest) (any, error) {
		return fn(c, req)
	})
}

// Resource registers a named managed application resource started at boot, projected via ctx.Resource(name), and closed on shutdown.
func (l LifecycleNamespace) Resource(name string, hooks ResourceHooks) {
	l.target().bindProvider("resource", name, dispatchProviderOp("resource", map[string]providerOpHandler{
		"resource.start": opVoid(hooks.Start),
		"resource.close": opVoid(hooks.Close),
		"resource.get": func(c *Ctx, _ map[string]any) (any, error) {
			// Return nil projection when the resource only manages start/close lifecycle.
			if hooks.Get == nil {
				return nil, nil
			}
			return hooks.Get(c)
		},
	}))
}

// TokenCounter registers a custom token counter callback for agentID.
func (l LifecycleNamespace) TokenCounter(agentID string, fn func(ctx *Ctx, messages []ModelMessage, tools []ModelToolSchema) (TokenCount, error)) {
	bindTypedSingleOp(l, "tokenCounter", "token.count", agentID, fn != nil, func(c *Ctx, in wireTokenInput) (any, error) {
		return fn(c, in.Messages, in.Tools)
	})
}

// TokenObserver registers a content-free token budget observer for agentID.
func (l LifecycleNamespace) TokenObserver(agentID string, fn func(ctx *Ctx, report TokenReport) error) {
	bindTypedSingleOp(l, "tokenObserver", "token.observe", agentID, fn != nil, func(c *Ctx, rep TokenReport) (any, error) {
		return nil, fn(c, rep)
	})
}

// ToolSelector registers a per-turn tool selector callback for agentID.
func (l LifecycleNamespace) ToolSelector(agentID string, fn func(ctx *Ctx, messages []ModelMessage, tools []ModelToolSchema) ([]ModelToolSchema, error)) {
	bindTypedSingleOp(l, "toolSelector", "token.select", agentID, fn != nil, func(c *Ctx, in wireTokenInput) (any, error) {
		return fn(c, in.Messages, in.Tools)
	})
}

// RequestTransform registers an outbound message/tool request transform callback for agentID.
func (l LifecycleNamespace) RequestTransform(agentID string, fn func(ctx *Ctx, messages []ModelMessage, tools []ModelToolSchema) ([]ModelMessage, []ModelToolSchema, error)) {
	bindTypedSingleOp(l, "requestTransform", "token.transform", agentID, fn != nil, func(c *Ctx, in wireTokenInput) (any, error) {
		msgs, tools, err := fn(c, in.Messages, in.Tools)
		return map[string]any{"messages": msgs, "tools": tools}, err
	})
}

// TokenScope registers a per-run dynamic token policy scope resolver for agentID.
func (l LifecycleNamespace) TokenScope(agentID string, fn func(ctx *Ctx, req TokenScopeRequest) (TokenPolicy, error)) {
	bindTypedSingleOp(l, "tokenScope", "token.scope", agentID, fn != nil, func(c *Ctx, req TokenScopeRequest) (any, error) {
		return fn(c, req)
	})
}

// Interaction registers inline responders for live approvals and client-hosted tool calls.
func (l LifecycleNamespace) Interaction(hooks InteractionHooks) {
	l.target().bindProvider("interaction", "default", dispatchProviderOp("interaction", map[string]providerOpHandler{
		"approval.request":    opDecode(ApprovalDecision{Approved: false}, hooks.Approve != nil, func(c *Ctx, r ApprovalRequest) (any, error) { return hooks.Approve(c, r) }),
		"client_tool.request": opDecode(ClientToolResult{IsErr: true, Error: "client tool handler not configured"}, hooks.ClientTool != nil, func(c *Ctx, r ClientToolRequest) (any, error) { return hooks.ClientTool(c, r) }),
	}))
}

// OnlineEvaluator registers a background evaluator scoring leased evaluation events.
func (l LifecycleNamespace) OnlineEvaluator(fn func(ctx *Ctx, lease map[string]any) (map[string]any, error)) {
	// Reject nil callbacks through bindSingleOp's manifest validation.
	if fn == nil {
		l.bindSingleOp("onlineEvaluator", "eval.score", "default", nil)
		return
	}
	l.bindSingleOp("onlineEvaluator", "eval.score", "default", func(c *Ctx, raw map[string]any) (any, error) {
		return fn(c, raw)
	})
}

// EvalExporter registers an evaluation exporter receiving redacted capture events.
func (l LifecycleNamespace) EvalExporter(fn func(ctx *Ctx, event map[string]any) error) {
	// Reject nil callbacks through bindSingleOp's manifest validation.
	if fn == nil {
		l.bindSingleOp("evalExporter", "eval.export", "default", nil)
		return
	}
	l.bindSingleOp("evalExporter", "eval.export", "default", func(c *Ctx, raw map[string]any) (any, error) {
		return nil, fn(c, raw)
	})
}

// MCPOAuthStore registers a bring-your-own-DB store for per-user MCP OAuth 2.1 tokens and optional multi-replica PKCE flows.
func (l LifecycleNamespace) MCPOAuthStore(hooks MCPOAuthStoreHooks) {
	empty := map[string]any{}
	unsupported := map[string]any{"unsupported": true}
	l.target().bindProvider("mcpOAuthStore", "default", dispatchProviderOp("mcpOAuthStore", map[string]providerOpHandler{
		"store.mcp_oauth.get_token": opDecode(empty, hooks.GetToken != nil, func(c *Ctx, in wireMCPOAuthInput) (any, error) {
			tok, err := hooks.GetToken(c, in.UserID, in.ServerID)
			return map[string]any{"token": tok}, err
		}),
		"store.mcp_oauth.put_token": opDecode(nil, hooks.PutToken != nil, func(c *Ctx, in wireMCPOAuthInput) (any, error) {
			return nil, hooks.PutToken(c, in.UserID, in.ServerID, in.Token)
		}),
		"store.mcp_oauth.delete_token": opDecode(nil, hooks.DeleteToken != nil, func(c *Ctx, in wireMCPOAuthInput) (any, error) {
			return nil, hooks.DeleteToken(c, in.UserID, in.ServerID)
		}),
		"store.mcp_oauth.list_user_servers": opDecode(map[string]any{"servers": []string{}}, hooks.ListUserServers != nil, func(c *Ctx, in wireMCPOAuthInput) (any, error) {
			servers, err := hooks.ListUserServers(c, in.UserID)
			return map[string]any{"servers": servers}, err
		}),
		"store.mcp_oauth.put_flow": opDecode(unsupported, hooks.PutFlow != nil, func(c *Ctx, in wireMCPOAuthInput) (any, error) {
			if in.Flow == nil {
				return nil, fmt.Errorf("missing pending oauth flow payload")
			}
			return empty, hooks.PutFlow(c, *in.Flow)
		}),
		"store.mcp_oauth.pop_flow": opDecode(unsupported, hooks.PopFlow != nil, func(c *Ctx, in wireMCPOAuthInput) (any, error) {
			flow, err := hooks.PopFlow(c, in.State)
			return map[string]any{"flow": flow}, err
		}),
		"store.mcp_oauth.abort_flow": opDecode(unsupported, hooks.AbortFlow != nil, func(c *Ctx, in wireMCPOAuthInput) (any, error) {
			return empty, hooks.AbortFlow(c, in.ServerID, in.State)
		}),
		"store.mcp_oauth.delete_user_flows": opDecode(unsupported, hooks.DeleteUserFlows != nil, func(c *Ctx, in wireMCPOAuthInput) (any, error) {
			return empty, hooks.DeleteUserFlows(c, in.UserID, in.ServerID)
		}),
	}))
}
