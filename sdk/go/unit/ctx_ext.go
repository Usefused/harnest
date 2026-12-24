// Extended host context accessors (session state, credentials, assets, UI events,
// client tools, journals, memory, skills, MCP, and invocation resources) for Harnest units.
package unit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// MaxUIEventBytes caps a single emitted UI event JSON payload at 64 KiB.
const MaxUIEventBytes = 65536

// RedactedCredentialValue is emitted whenever a Credential is formatted or JSON-encoded.
const RedactedCredentialValue = "[REDACTED]"

// Credential wraps a resolved secret string so logging and JSON marshaling never expose it.
type Credential struct {
	value string
}

// NewCredential constructs an opaque Credential wrapping raw.
func NewCredential(raw string) Credential {
	return Credential{value: raw}
}

// Reveal returns the underlying secret value at an authorized boundary.
func (c Credential) Reveal() string { return c.value }

// String always returns "[REDACTED]" so fmt verbs never leak the secret.
func (c Credential) String() string { return RedactedCredentialValue }

// GoString always returns "[REDACTED]" so %#v formatting never leaks the secret.
func (c Credential) GoString() string { return RedactedCredentialValue }

// MarshalJSON encodes the credential as the JSON string "[REDACTED]".
func (c Credential) MarshalJSON() ([]byte, error) {
	return json.Marshal(RedactedCredentialValue)
}

// Session returns a handle for reading and mutating public and server-private session state.
func (c *Ctx) Session() Session {
	return Session{ctx: c}
}

// Session provides typed operations over public and server-private session state.
type Session struct {
	ctx    *Ctx
	prefix string
}

// Namespace returns a child Session view whose public and server keys are prefixed with prefix.
func (s Session) Namespace(prefix string) Session {
	trimmed := strings.Trim(strings.TrimSpace(prefix), ":")
	// Return the unchanged view when callers pass an empty namespace segment.
	if trimmed == "" {
		return s
	}
	nextPrefix := trimmed
	// Compose nested namespaces using colon separators for deterministic scoping.
	if s.prefix != "" {
		nextPrefix = s.prefix + ":" + trimmed
	}
	return Session{ctx: s.ctx, prefix: nextPrefix}
}

// key applies the configured namespace prefix to a session state key.
func (s Session) key(raw string) string {
	// Leave keys untouched on the root session view.
	if s.prefix == "" {
		return raw
	}
	return s.prefix + ":" + raw
}

// Get reads a public session state entry into out and reports whether the key existed.
func (s Session) Get(key string, out any) (bool, error) {
	var snapshot map[string]any
	// Fetch the active session state snapshot from the host.
	if err := s.ctx.call("state.get", map[string]any{}, &snapshot); err != nil {
		return false, err
	}
	val, ok := snapshot[s.key(key)]
	// Return false cleanly when the requested key is absent from session state.
	if !ok {
		return false, nil
	}
	return true, decodeAnyInto(val, out)
}

// Set writes a single public session state key.
func (s Session) Set(key string, value any) error {
	return s.ctx.call("state.set", map[string]any{"key": s.key(key), "value": value}, nil)
}

// Update merges multiple public session state entries atomically on the host.
func (s Session) Update(updates map[string]any) error {
	scoped := make(map[string]any, len(updates))
	for k, v := range updates {
		scoped[s.key(k)] = v
	}
	return s.ctx.call("state.update", map[string]any{"updates": scoped}, nil)
}

// Delete removes a single public session state key.
func (s Session) Delete(key string) error {
	return s.ctx.call("state.delete", map[string]any{"key": s.key(key)}, nil)
}

// GetServer reads a server-private session state entry into out and reports whether it existed.
func (s Session) GetServer(key string, out any) (bool, error) {
	var reply struct {
		Found bool            `json:"found"`
		Value json.RawMessage `json:"value"`
	}
	// Query server-private state through the dedicated host operation.
	if err := s.ctx.call("state.server_get", map[string]any{"key": s.key(key)}, &reply); err != nil {
		return false, err
	}
	// Skip decoding when the host reported no stored entry for key.
	if !reply.Found {
		return false, nil
	}
	return true, decodeRawInto(reply.Value, out)
}

// SetServer writes a server-private session state entry.
func (s Session) SetServer(key string, value any) error {
	return s.ctx.call("state.server_set", map[string]any{"key": s.key(key), "value": value}, nil)
}

// DeleteServer removes a server-private session state entry.
func (s Session) DeleteServer(key string) error {
	return s.ctx.call("state.server_delete", map[string]any{"key": s.key(key)}, nil)
}

// ServerSnapshot returns the current server-private session state map (filtered to the namespace when scoped).
func (s Session) ServerSnapshot() (map[string]any, error) {
	var snapshot map[string]any
	// Retrieve the complete server-private state snapshot for this session.
	if err := s.ctx.call("state.server_snapshot", map[string]any{}, &snapshot); err != nil {
		return nil, err
	}
	// Return the full snapshot directly on the root namespace.
	if s.prefix == "" {
		return snapshot, nil
	}
	scoped := make(map[string]any)
	head := s.prefix + ":"
	for k, v := range snapshot {
		// Strip the namespace prefix so callers see relative keys matching Namespace().
		if strings.HasPrefix(k, head) {
			scoped[strings.TrimPrefix(k, head)] = v
		}
	}
	return scoped, nil
}

// Credentials returns a handle for resolving scoped secrets from the host.
func (c *Ctx) Credentials() Credentials {
	return Credentials{ctx: c}
}

// Credentials resolves named secrets into redacted opaque Credential wrappers.
type Credentials struct {
	ctx *Ctx
}

// Resolve fetches the named credential from the host and returns an opaque Credential.
func (cr Credentials) Resolve(ctx context.Context, name string) (Credential, error) {
	return cr.ResolveWithScopes(ctx, name, nil)
}

// ResolveWithScopes fetches the named credential scoped to explicit OAuth/provider scopes.
func (cr Credentials) ResolveWithScopes(ctx context.Context, name string, scopes []string) (Credential, error) {
	trimmed := strings.TrimSpace(name)
	// Reject blank credential names before issuing a host request.
	if trimmed == "" {
		return Credential{}, &HostError{Op: "credential.get", Kind: "error", Message: "credential name must be non-empty"}
	}
	args := map[string]any{"name": trimmed}
	// Omit scopes when empty so hosts without scope filtering see the legacy wire payload.
	if cleaned := cleanScopes(scopes); len(cleaned) > 0 {
		args["scopes"] = cleaned
	}
	var reply struct {
		Value string `json:"value"`
	}
	// Propagate caller cancellation context while fetching the secret.
	if err := cr.ctx.callWithContext(ctx, "credential.get", args, &reply); err != nil {
		return Credential{}, err
	}
	return NewCredential(reply.Value), nil
}

// cleanScopes trims whitespace and removes empty entries from a credential scope list.
func cleanScopes(scopes []string) []string {
	// Skip allocation when no scopes were requested.
	if len(scopes) == 0 {
		return nil
	}
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		// Drop blank entries so hosts never receive empty scope tokens.
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// AssetMeta carries binary asset metadata without loading the raw payload bytes.
type AssetMeta struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	Filename  string `json:"filename,omitempty"`
	MimeType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
	CreatedAt string `json:"created_at,omitempty"`
}

// Asset pairs AssetMeta with the decoded binary payload bytes.
type Asset struct {
	AssetMeta
	Data []byte `json:"data,omitempty"`
}

// Assets returns a handle for storing, reading, inspecting, deleting, and signing session assets.
func (c *Ctx) Assets() Assets {
	return Assets{ctx: c}
}

// Assets provides operations over host-managed binary and media assets.
type Assets struct {
	ctx *Ctx
}

// Put uploads binary asset data to the host asset store and returns its stored metadata.
func (a Assets) Put(filename, mimeType string, data []byte) (AssetMeta, error) {
	var meta AssetMeta
	args := map[string]any{
		"filename":    filename,
		"mime_type":   mimeType,
		"data_base64": base64.StdEncoding.EncodeToString(data),
	}
	err := a.ctx.call("asset.put", args, &meta)
	return meta, err
}

// Get downloads a stored asset by ID and decodes its base64 payload bytes.
func (a Assets) Get(assetID string) (Asset, error) {
	var reply struct {
		AssetMeta
		DataBase64 string `json:"data_base64"`
	}
	// Request the asset payload and metadata from the host.
	if err := a.ctx.call("asset.get", map[string]any{"asset_id": assetID}, &reply); err != nil {
		return Asset{}, err
	}
	raw, err := base64.StdEncoding.DecodeString(reply.DataBase64)
	// Report corrupted base64 payloads as decode errors instead of returning truncated bytes.
	if err != nil {
		return Asset{}, fmt.Errorf("decode asset %q data: %w", assetID, err)
	}
	return Asset{AssetMeta: reply.AssetMeta, Data: raw}, nil
}

// Stat returns metadata for assetID without transferring binary content.
func (a Assets) Stat(assetID string) (AssetMeta, error) {
	var meta AssetMeta
	err := a.ctx.call("asset.stat", map[string]any{"asset_id": assetID}, &meta)
	return meta, err
}

// Delete removes assetID from the host asset store.
func (a Assets) Delete(assetID string) error {
	return a.ctx.call("asset.delete", map[string]any{"asset_id": assetID}, nil)
}

// URL requests a signed download URL for assetID valid for ttlSeconds.
func (a Assets) URL(assetID string, ttlSeconds int) (string, error) {
	var reply struct {
		URL string `json:"url"`
	}
	args := map[string]any{"asset_id": assetID, "ttl_seconds": ttlSeconds}
	// Delegate URL signing to the host so storage credentials never reach unit workers.
	if err := a.ctx.call("asset.url", args, &reply); err != nil {
		return "", err
	}
	return reply.URL, nil
}

// EmitUI emits a bounded custom UI event (<= 64 KiB JSON) over the host streaming channel.
func (c *Ctx) EmitUI(ctx context.Context, event map[string]any) error {
	encoded, err := json.Marshal(event)
	// Reject unserializable event maps before writing to the protocol pipe.
	if err != nil {
		return fmt.Errorf("encode ui event: %w", err)
	}
	// Enforce the 64 KiB ceiling locally so oversized frames never stall SSE/WS transports.
	if len(encoded) > MaxUIEventBytes {
		return fmt.Errorf("ui event exceeds %d bytes (got %d)", MaxUIEventBytes, len(encoded))
	}
	return c.callWithContext(ctx, "ui.emit", map[string]any{"event": event}, nil)
}

// RequestClientTool asks the host to invoke a client-hosted tool and wait for its result.
func (c *Ctx) RequestClientTool(ctx context.Context, name string, args map[string]any) (any, error) {
	trimmed := strings.TrimSpace(name)
	// Reject blank client-tool names before issuing a host request.
	if trimmed == "" {
		return nil, &HostError{Op: "client_tool.request", Kind: "error", Message: "client tool name must be non-empty"}
	}
	// Normalize nil args to an empty JSON object matching the unit protocol.
	if args == nil {
		args = map[string]any{}
	}
	var out any
	err := c.callWithContext(ctx, "client_tool.request", map[string]any{"name": trimmed, "input": args}, &out)
	return out, err
}

// Journal returns a handle for reading and writing durable replay journal entries.
func (c *Ctx) Journal() Journal {
	return Journal{ctx: c}
}

// Journal provides durable key-value operations scoped to the active session.
type Journal struct {
	ctx *Ctx
}

// Get reads a durable journal entry into out and reports whether it was found.
func (j Journal) Get(key string, out any) (bool, error) {
	var reply struct {
		Found bool            `json:"found"`
		Value json.RawMessage `json:"value"`
	}
	// Fetch the journal entry from the host session store.
	if err := j.ctx.call("journal.get", map[string]any{"key": key}, &reply); err != nil {
		return false, err
	}
	// Skip decoding when the host found no recorded entry for key.
	if !reply.Found {
		return false, nil
	}
	return true, decodeRawInto(reply.Value, out)
}

// Put writes a durable journal entry scoped to the active session.
func (j Journal) Put(key string, value any) error {
	return j.ctx.call("journal.put", map[string]any{"key": key, "value": value}, nil)
}

// Memory returns a handle for searching and writing scoped long-term memory entries.
func (c *Ctx) Memory() Memory {
	return Memory{ctx: c}
}

// Memory provides long-term key-value search and write operations through the host.
type Memory struct {
	ctx *Ctx
}

// Search returns memory entries matching scope and prefix up to limit items.
func (m Memory) Search(scope, prefix string, limit int) (map[string]any, error) {
	var out map[string]any
	args := map[string]any{"scope": scope, "prefix": prefix, "limit": limit}
	err := m.ctx.call("memory.search", args, &out)
	return out, err
}

// Store saves value under scope and key in the host memory store.
func (m Memory) Store(scope, key string, value any) error {
	return m.ctx.call("memory.store", map[string]any{"scope": scope, "key": key, "value": value}, nil)
}

// SkillDescriptor summarizes a progressive-disclosure skill returned by the host.
type SkillDescriptor struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Version     string   `json:"version,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Resources   []string `json:"resources,omitempty"`
}

// SkillDocument pairs a SkillDescriptor with its full SKILL.md markdown content.
type SkillDocument struct {
	Descriptor SkillDescriptor `json:"descriptor"`
	Content    string          `json:"content"`
}

// Skills returns a handle for loading progressive-disclosure skills from the host.
func (c *Ctx) Skills() Skills {
	return Skills{ctx: c}
}

// Skills loads versioned skill documents through the host runtime.
type Skills struct {
	ctx *Ctx
}

// Load retrieves a skill document by ID and optional version string.
func (s Skills) Load(id, version string) (SkillDocument, error) {
	var doc SkillDocument
	err := s.ctx.call("skill.load", map[string]any{"id": id, "version": version}, &doc)
	return doc, err
}

// List returns the descriptors of skills available to the active invocation.
func (s Skills) List() ([]SkillDescriptor, error) {
	var skills []SkillDescriptor
	// Fetch the catalog from the host runtime via skill.list.
	if err := s.ctx.call("skill.list", map[string]any{}, &skills); err != nil {
		return nil, err
	}
	return skills, nil
}

// LoadResource reads a supplementary resource file inside a skill package by ID and relative path.
func (s Skills) LoadResource(id, path string) (string, error) {
	var raw json.RawMessage
	// Request the resource content from the host runtime.
	if err := s.ctx.call("skill.load_resource", map[string]any{"id": id, "path": path}, &raw); err != nil {
		return "", err
	}
	return decodeResourceText(raw)
}

// decodeResourceText accepts either a bare JSON string or an object containing a "content" string field.
func decodeResourceText(raw json.RawMessage) (string, error) {
	// Return empty cleanly when the host sent no payload body.
	if len(raw) == 0 {
		return "", nil
	}
	var text string
	// Support hosts returning the resource body directly as a JSON string.
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil
	}
	var obj struct {
		Content string `json:"content"`
	}
	// Fall back to the wrapped {"content": "..."} shape used by structured resource replies.
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", err
	}
	return obj.Content, nil
}

// RecordOutcome reports whether the active invocation achieved the business outcome for skill learning.
func (s Skills) RecordOutcome(successful bool) error {
	return s.ctx.call("skill.record_outcome", map[string]any{"successful": successful}, nil)
}

// Propose nominates a reusable workflow as a learned skill candidate without granting publication rights.
func (s Skills) Propose(name, reason string) (bool, error) {
	trimmed := strings.TrimSpace(name)
	// Reject blank proposal names locally before issuing a host request.
	if trimmed == "" {
		return false, &HostError{Op: "skill.propose", Kind: "error", Message: "skill proposal name must be non-empty"}
	}
	var reply struct {
		Accepted *bool `json:"accepted"`
		Proposed *bool `json:"proposed"`
	}
	// Delegate proposal policy checks and persistence to the host runtime.
	if err := s.ctx.call("skill.propose", map[string]any{"name": trimmed, "reason": reason}, &reply); err != nil {
		return false, err
	}
	// Honor explicit accepted flag first for backward compatibility with existing hosts.
	if reply.Accepted != nil {
		return *reply.Accepted, nil
	}
	// Fall back to explicit proposed flag emitted by skill learning callback dispatchers.
	if reply.Proposed != nil {
		return *reply.Proposed, nil
	}
	// Default to true only when the host acknowledged ok without either boolean field.
	return true, nil
}

// StepCall names a step of a Harnest feature and the input for its built-in version.
type StepCall struct {
	Step    string
	Builtin string
	With    map[string]any
	Input   any
}

// RunStep runs Harnest's version of a step. Code that replaces a step uses it to add to the built-in instead of rewriting it.
func (c *Ctx) RunStep(call StepCall, out any) error {
	args := map[string]any{"step": call.Step, "input": call.Input}
	if call.Builtin != "" {
		args["builtin"], args["with"] = call.Builtin, call.With
	}
	return c.call("step.run", args, out)
}

// MCP returns a handle for calling tools on a named MCP server via the host.
func (c *Ctx) MCP(server string) MCPClient {
	return MCPClient{ctx: c, server: server}
}

// MCPClient invokes tools exposed by a host-managed MCP server.
type MCPClient struct {
	ctx    *Ctx
	server string
}

// Call invokes tool on the configured MCP server and decodes its JSON result into out.
func (m MCPClient) Call(tool string, args map[string]any, out any) error {
	// Normalize nil args to an empty object so MCP servers receive valid JSON arguments.
	if args == nil {
		args = map[string]any{}
	}
	payload := map[string]any{"server": m.server, "tool": tool, "args": args}
	return m.ctx.call("mcp.call", payload, out)
}

// ReadResource reads an MCP resource by URI from the configured server.
func (m MCPClient) ReadResource(uri string) (any, error) {
	var out any
	err := m.ctx.call("mcp.read_resource", map[string]any{"server": m.server, "uri": uri}, &out)
	return out, err
}

// GetPrompt resolves a named prompt template on the configured MCP server.
func (m MCPClient) GetPrompt(name string, args map[string]any) (any, error) {
	// Normalize nil args to an empty object so MCP prompt requests stay well-formed.
	if args == nil {
		args = map[string]any{}
	}
	var out any
	err := m.ctx.call("mcp.get_prompt", map[string]any{"server": m.server, "name": name, "args": args}, &out)
	return out, err
}

// ApprovalDecision carries the inline decision returned by the approval.request reverse op.
type ApprovalDecision struct {
	Approved bool   `json:"approved"`
	Reason   string `json:"reason,omitempty"`
}

// TaskDefer enqueues a background task immediately via the task.defer reverse host op.
func (c *Ctx) TaskDefer(ctx context.Context, task string, input map[string]any, queue string, delayMS int) (string, error) {
	trimmed := strings.TrimSpace(task)
	// Reject blank task names before issuing a host request.
	if trimmed == "" {
		return "", &HostError{Op: "task.defer", Kind: "error", Message: "task name must be non-empty"}
	}
	// Normalize nil input maps to an empty JSON object matching the unit protocol.
	if input == nil {
		input = map[string]any{}
	}
	args := map[string]any{"task": trimmed, "input": input}
	// Include optional queue override only when explicitly supplied.
	if q := strings.TrimSpace(queue); q != "" {
		args["queue"] = q
	}
	// Include optional delay only when positive.
	if delayMS > 0 {
		args["delay_ms"] = delayMS
	}
	var reply struct {
		TaskID string `json:"task_id"`
	}
	// Propagate caller cancellation context while enqueuing the deferred task.
	if err := c.callWithContext(ctx, "task.defer", args, &reply); err != nil {
		return "", err
	}
	return reply.TaskID, nil
}

// RequestApprovalLive issues an inline approval.request reverse call and waits for the host decision.
func (c *Ctx) RequestApprovalLive(ctx context.Context, message string, input map[string]any, state any) (ApprovalDecision, error) {
	args := map[string]any{"message": message}
	// Attach explicit input overrides when supplied by the caller.
	if input != nil {
		args["input"] = input
	}
	// Attach opaque resume state only when provided.
	if state != nil {
		args["state"] = state
	}
	var decision ApprovalDecision
	err := c.callWithContext(ctx, "approval.request", args, &decision)
	return decision, err
}

// Resource fetches an invocation-scoped dependency or resource by name from the host.
func (c *Ctx) Resource(name string) (any, error) {
	var out any
	err := c.call("resource.get", map[string]any{"name": name}, &out)
	return out, err
}

// decodeAnyInto marshals an untyped JSON value into target when target is non-nil.
func decodeAnyInto(value any, target any) error {
	// Allow callers to perform presence checks by passing a nil destination pointer.
	if target == nil {
		return nil
	}
	raw, err := json.Marshal(value)
	// Report encoding errors when converting dynamic map values to typed targets.
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

// decodeRawInto unmarshals raw JSON bytes into target when both are present.
func decodeRawInto(raw json.RawMessage, target any) error {
	// Skip decoding when callers pass nil target or the host sent an empty payload.
	if target == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, target)
}
