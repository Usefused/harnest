// Extended reverse host callback dispatchers (assets, credentials, session state,
// journals, UI events, client tools, memory, skills, MCP, and resources) for unitRunner.
package harnest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

// skillLearningCallbacks defines the minimal local interface for skill learning reverse host ops.
type skillLearningCallbacks interface {
	SkillRecordOutcome(ctx context.Context, successful bool) error
	SkillPropose(ctx context.Context, name, reason string) (bool, error)
}

// dispatchExtendedHostOp routes non-core reverse host callbacks to local providers first and callbackURL second.
func (u *unitRunner) dispatchExtendedHostOp(pending *pendingUnitCall, op string, args map[string]any) (any, string, error) {
	// Group operations by subsystem prefix to keep dispatch complexity bounded.
	switch {
	case strings.HasPrefix(op, "asset."):
		return u.handleHostAssetOp(pending, op, args)
	case op == "credential.get":
		return u.handleHostCredentialOp(pending, args)
	case strings.HasPrefix(op, "state."):
		return u.handleHostStateOp(pending, op, args)
	case strings.HasPrefix(op, "journal."):
		return u.handleHostJournalOp(pending, op, args)
	case op == "ui.emit":
		return u.handleHostUIEmitOp(pending, args)
	case op == "client_tool.request":
		return u.handleHostClientToolOp(pending, args)
	case strings.HasPrefix(op, "memory."):
		return u.handleHostMemoryOp(pending, op, args)
	case strings.HasPrefix(op, "skill."):
		return u.handleHostSkillOp(pending, op, args)
	// Harnest's version of a step and the decision model live in the runtime.
	case op == "session.lease", op == "subagent.call", op == "model.delta", op == "step.run", op == "decision.evaluate":
		return u.handleHostForwardedOp(pending, op, args)
	// Authorize task execution and schedule creation on the owning host.
	case op == "mcp.read_resource", op == "mcp.get_prompt", op == "approval.request", op == "mcp.call", op == "resource.get", op == "cron.create", op == "task.create", op == "task.run", op == "task.defer":
		return u.handleHostForwardedOp(pending, op, args)
	default:
		return nil, "unavailable", fmt.Errorf("unsupported host operation %q", op)
	}
}

// handleHostSkillOp routes skill.load, skill.record_outcome, and skill.propose callbacks.
func (u *unitRunner) handleHostSkillOp(pending *pendingUnitCall, op string, args map[string]any) (any, string, error) {
	// Dispatch by exact skill operation name to keep dispatchExtendedHostOp complexity bounded.
	switch op {
	case "skill.load":
		return u.handleHostSkillLoadOp(pending, args)
	case "skill.record_outcome":
		return u.handleHostSkillRecordOutcomeOp(pending, args)
	case "skill.propose":
		return u.handleHostSkillProposeOp(pending, args)
	default:
		return u.handleHostForwardedOp(pending, op, args)
	}
}

// handleHostAssetOp serves asset.put/get/delete locally when AssetStore is registered, forwarding otherwise.
func (u *unitRunner) handleHostAssetOp(pending *pendingUnitCall, op string, args map[string]any) (any, string, error) {
	u.reg.mu.RLock()
	store := u.reg.assetStore
	u.reg.mu.RUnlock()
	// Forward all asset ops when no local AssetStore is registered and callbackURL is available.
	if store == nil {
		return u.handleHostForwardedOp(pending, op, args)
	}
	return u.runLocalAssetOp(pending, store, op, args)
}

// runLocalAssetOp executes supported local AssetStore operations and forwards stat/url when callbackURL is present.
func (u *unitRunner) runLocalAssetOp(pending *pendingUnitCall, store AssetStore, op string, args map[string]any) (any, string, error) {
	assetID := firstString(stringFromMap(args, "asset_id"), stringFromMap(args, "id"))
	switch op {
	case "asset.put":
		raw, err := decodeHostAssetBytes(args)
		// Reject malformed base64 asset payloads before touching storage.
		if err != nil {
			return nil, "error", err
		}
		rec, err := store.Put(pending.ctx, AssetPutRequest{
			ID:        stringFromMap(args, "id"),
			SessionID: pending.sessionID,
			UserID:    pending.principal.UserID,
			Filename:  stringFromMap(args, "filename"),
			MimeType:  stringFromMap(args, "mime_type"),
			Data:      raw,
		})
		return rec, "error", err
	case "asset.get":
		rec, err := store.Get(pending.ctx, assetID)
		// Surface storage errors and missing assets clearly.
		if err != nil || rec == nil {
			return assetNotFoundOrErr(assetID, err)
		}
		return encodeAssetRecordReply(rec), "", nil
	case "asset.delete":
		return map[string]any{"deleted": true}, "error", store.Delete(pending.ctx, assetID)
	case "asset.stat":
		rec, err := store.Get(pending.ctx, assetID)
		// Surface storage errors and missing assets without returning payload bytes.
		if err != nil || rec == nil {
			return assetNotFoundOrErr(assetID, err)
		}
		return encodeAssetStatReply(rec), "", nil
	default:
		return u.handleHostForwardedOp(pending, op, args)
	}
}

// handleHostCredentialOp resolves named credentials via local ScopedCredentialProviderFunc, CredentialProviderFunc, or callbackURL.
func (u *unitRunner) handleHostCredentialOp(pending *pendingUnitCall, args map[string]any) (any, string, error) {
	name := firstString(stringFromMap(args, "name"), stringFromMap(args, "key"))
	// Reject blank credential names before invoking any provider.
	if name == "" {
		return nil, "error", fmt.Errorf("credential.get requires args.name")
	}
	scopes := sliceOfStringsFromMap(args, "scopes")
	u.reg.mu.RLock()
	scopedResolver := u.reg.scopedCredentialProvider
	resolver := u.reg.credentialProvider
	u.reg.mu.RUnlock()
	// Prefer scoped opaque Credential provider when registered so full session/scope metadata is forwarded.
	if scopedResolver != nil {
		cred, err := scopedResolver(pending.ctx, CredentialRequest{
			Name:         name,
			Audience:     firstString(stringFromMap(args, "audience"), name),
			Scopes:       scopes,
			InvocationID: pending.invocationID,
			SessionID:    pending.sessionID,
			Principal:    pending.principal,
		})
		return map[string]any{"name": name, "value": cred.Reveal()}, "error", err
	}
	// Fall back to legacy string CredentialProviderFunc when registered.
	if resolver != nil {
		val, err := resolver(pending.ctx, name, scopes, pending.principal)
		return map[string]any{"name": name, "value": val}, "error", err
	}
	return u.handleHostForwardedOp(pending, "credential.get", args)
}

// handleHostStateOp serves public and server-private session state operations locally or via callbackURL.
func (u *unitRunner) handleHostStateOp(pending *pendingUnitCall, op string, args map[string]any) (any, string, error) {
	// Forward directly to runtime host when callbackURL is configured so state stays authoritative.
	if pending.callbackURL != "" {
		return u.forwardHostCallback(pending, op, args)
	}
	u.reg.mu.RLock()
	store := u.reg.sessionStore
	u.reg.mu.RUnlock()
	// Fail clearly when neither callbackURL nor local SessionStore is available.
	if store == nil {
		return nil, "unavailable", fmt.Errorf("session store unavailable for %q", op)
	}
	return u.runLocalStateOp(pending, store, op, args)
}

// runLocalStateOp executes state.get/set/update/delete and server-state mutations against a local SessionStore.
func (u *unitRunner) runLocalStateOp(pending *pendingUnitCall, store SessionStore, op string, args map[string]any) (any, string, error) {
	rec, err := store.GetSession(pending.ctx, pending.sessionID)
	// Return storage errors or synthesize an empty session record when absent.
	if err != nil {
		return nil, "error", err
	}
	if rec == nil {
		rec = &SessionRecord{ID: pending.sessionID, State: map[string]any{}, ServerState: map[string]any{}}
	}
	ensureSessionMaps(rec)
	return applyLocalStateOp(pending, store, rec, op, args)
}

// ensureSessionMaps guarantees public and server state maps are non-nil before mutation.
func ensureSessionMaps(rec *SessionRecord) {
	// Initialize public state map when missing.
	if rec.State == nil {
		rec.State = map[string]any{}
	}
	// Initialize server-private state map when missing.
	if rec.ServerState == nil {
		rec.ServerState = map[string]any{}
	}
}

// reservedStatePrefix marks internal runtime session state keys forbidden from tool/unit mutation.
const reservedStatePrefix = "_harnest"

// isReservedStateKey reports whether key uses the runtime-reserved _harnest prefix.
func isReservedStateKey(key string) bool {
	return strings.HasPrefix(strings.TrimSpace(key), reservedStatePrefix)
}

// applyLocalStateOp applies one state.* or state.server_* operation and persists changes when needed.
func applyLocalStateOp(pending *pendingUnitCall, store SessionStore, rec *SessionRecord, op string, args map[string]any) (any, string, error) {
	key := stringFromMap(args, "key")
	// Reject writes/deletes targeting reserved _harnest* keys before mutating session state.
	if err := validateLocalStateWrite(op, key, args); err != nil {
		return nil, "denied", err
	}
	// Serve read operations directly without calling PutSession.
	if val, handled := readLocalStateOp(rec, op, key); handled {
		return val, "", nil
	}
	if err := mutateLocalStateOp(rec, op, key, args); err != nil {
		return nil, "unavailable", err
	}
	return map[string]any{"saved": true}, "error", store.PutSession(pending.ctx, rec)
}

// readLocalStateOp handles read-only public and server-private session state queries.
func readLocalStateOp(rec *SessionRecord, op, key string) (any, bool) {
	switch op {
	case "state.get":
		return cloneAnyMap(rec.State), true
	case "state.server_get":
		val, ok := rec.ServerState[key]
		return map[string]any{"found": ok, "value": val}, true
	case "state.server_snapshot":
		return cloneAnyMap(rec.ServerState), true
	default:
		return nil, false
	}
}

// mutateLocalStateOp applies one validated public or server-private session state mutation.
func mutateLocalStateOp(rec *SessionRecord, op, key string, args map[string]any) error {
	switch op {
	case "state.set":
		rec.State[key] = args["value"]
	case "state.update":
		for k, v := range mapFromMap(args, "updates") {
			rec.State[k] = v
		}
	case "state.delete":
		delete(rec.State, key)
	case "state.server_set":
		rec.ServerState[key] = args["value"]
	case "state.server_delete":
		delete(rec.ServerState, key)
	default:
		return fmt.Errorf("unsupported host operation %q", op)
	}
	return nil
}

// validateLocalStateWrite blocks local state writes and deletes targeting reserved _harnest* keys.
func validateLocalStateWrite(op, key string, args map[string]any) error {
	// Validate single-key write/delete ops directly against the reserved prefix.
	switch op {
	case "state.set", "state.delete", "state.server_set", "state.server_delete":
		if isReservedStateKey(key) {
			return fmt.Errorf("state key %q is reserved", key)
		}
	case "state.update":
		// Validate every key upfront so partial updates never leak before rejecting.
		for k := range mapFromMap(args, "updates") {
			if isReservedStateKey(k) {
				return fmt.Errorf("state key %q is reserved", k)
			}
		}
	}
	return nil
}

// handleHostJournalOp executes journal.get and journal.put against callbackURL or local SessionStore.
func (u *unitRunner) handleHostJournalOp(pending *pendingUnitCall, op string, args map[string]any) (any, string, error) {
	// Forward to runtime host when callbackURL is configured so durable journals stay centralized.
	if pending.callbackURL != "" {
		return u.forwardHostCallback(pending, op, args)
	}
	u.reg.mu.RLock()
	store := u.reg.sessionStore
	u.reg.mu.RUnlock()
	// Fail clearly when no session store is available.
	if store == nil {
		return nil, "unavailable", fmt.Errorf("session store unavailable for %q", op)
	}
	key := stringFromMap(args, "key")
	// Reject blank journal keys before touching storage.
	if key == "" {
		return nil, "error", fmt.Errorf("%s requires args.key", op)
	}
	if op == "journal.get" {
		val, found, err := store.GetJournal(pending.ctx, pending.sessionID, key)
		return map[string]any{"found": found, "value": val}, "error", err
	}
	return map[string]any{"saved": true}, "error", store.PutJournal(pending.ctx, pending.sessionID, key, args["value"])
}

// handleHostUIEmitOp enforces the 64 KiB UI event cap before forwarding ui.emit to callbackURL.
func (u *unitRunner) handleHostUIEmitOp(pending *pendingUnitCall, args map[string]any) (any, string, error) {
	event := args
	// Unwrap {"event": {...}} envelope matching unit.Ctx.EmitUI.
	if nested, ok := args["event"].(map[string]any); ok && nested != nil {
		event = nested
	}
	encoded, err := json.Marshal(event)
	// Reject unserializable or oversized UI event payloads locally.
	if err != nil || len(encoded) > unit.MaxUIEventBytes {
		return nil, "error", fmt.Errorf("ui event exceeds %d byte cap or is not JSON-serializable", unit.MaxUIEventBytes)
	}
	// Forward to runtime SSE/WS sink when callbackURL is configured.
	if pending.callbackURL != "" {
		return u.forwardHostCallback(pending, "ui.emit", args)
	}
	return map[string]any{"emitted": true}, "", nil
}

// handleHostClientToolOp forwards client_tool.request invocations to the runtime host.
func (u *unitRunner) handleHostClientToolOp(pending *pendingUnitCall, args map[string]any) (any, string, error) {
	// Require a target client tool name before forwarding.
	if stringFromMap(args, "name") == "" {
		return nil, "error", fmt.Errorf("client_tool.request requires args.name")
	}
	return u.handleHostForwardedOp(pending, "client_tool.request", args)
}

// handleHostMemoryOp serves memory.search and memory.store locally when MemoryStore is registered, forwarding otherwise.
func (u *unitRunner) handleHostMemoryOp(pending *pendingUnitCall, op string, args map[string]any) (any, string, error) {
	u.reg.mu.RLock()
	store := u.reg.memoryStore
	u.reg.mu.RUnlock()
	// Forward when no local MemoryStore is configured.
	if store == nil {
		return u.handleHostForwardedOp(pending, op, args)
	}
	scope := stringFromMap(args, "scope")
	if op == "memory.search" {
		limit := intFromMap(args, "limit")
		out, err := store.Search(pending.ctx, scope, stringFromMap(args, "prefix"), limit)
		return out, "error", err
	}
	return map[string]any{"stored": true}, "error", store.Put(pending.ctx, scope, stringFromMap(args, "key"), args["value"])
}

// handleHostSkillLoadOp loads a skill from local SkillSources before forwarding to callbackURL.
func (u *unitRunner) handleHostSkillLoadOp(pending *pendingUnitCall, args map[string]any) (any, string, error) {
	id := stringFromMap(args, "id")
	version := stringFromMap(args, "version")
	u.reg.mu.RLock()
	sources := make([]SkillSource, 0, len(u.reg.skillSources))
	for _, src := range u.reg.skillSources {
		sources = append(sources, src)
	}
	u.reg.mu.RUnlock()
	for _, src := range sources {
		doc, err := src.LoadSkill(pending.ctx, id, version)
		// Return the first skill source match cleanly.
		if err == nil {
			return doc, "", nil
		}
	}
	return u.handleHostForwardedOp(pending, "skill.load", args)
}

// handleHostSkillRecordOutcomeOp dispatches skill.record_outcome locally or forwards to callbackURL.
func (u *unitRunner) handleHostSkillRecordOutcomeOp(pending *pendingUnitCall, args map[string]any) (any, string, error) {
	successful, ok := args["successful"].(bool)
	// Reject non-boolean outcome flags so learning stats cannot be corrupted silently.
	if !ok {
		return nil, "error", fmt.Errorf("skill.record_outcome requires boolean args.successful")
	}
	// Delegate to a local skill source implementing skillLearningCallbacks when registered.
	if cb, found := u.findLocalSkillLearner(); found {
		return map[string]any{"recorded": true}, "error", cb.SkillRecordOutcome(pending.ctx, successful)
	}
	return u.handleHostForwardedOp(pending, "skill.record_outcome", args)
}

// handleHostSkillProposeOp dispatches skill.propose locally or forwards to callbackURL.
func (u *unitRunner) handleHostSkillProposeOp(pending *pendingUnitCall, args map[string]any) (any, string, error) {
	name := strings.TrimSpace(stringFromMap(args, "name"))
	// Reject blank skill proposal names before invoking any handler or forwarding upstream.
	if name == "" {
		return nil, "error", fmt.Errorf("skill.propose requires args.name")
	}
	// Delegate to a local skill source implementing skillLearningCallbacks when registered.
	if cb, found := u.findLocalSkillLearner(); found {
		proposed, err := cb.SkillPropose(pending.ctx, name, stringFromMap(args, "reason"))
		return map[string]any{"proposed": proposed}, "error", err
	}
	return u.handleHostForwardedOp(pending, "skill.propose", args)
}

// findLocalSkillLearner returns the first registered SkillSource that implements skillLearningCallbacks.
func (u *unitRunner) findLocalSkillLearner() (skillLearningCallbacks, bool) {
	u.reg.mu.RLock()
	defer u.reg.mu.RUnlock()
	for _, src := range u.reg.skillSources {
		// Detect optional skill learning capability via minimal local interface assertion.
		if learner, ok := src.(skillLearningCallbacks); ok {
			return learner, true
		}
	}
	return nil, false
}

// handleHostForwardedOp forwards op to pending.callbackURL or returns unavailable when unhosted.
func (u *unitRunner) handleHostForwardedOp(pending *pendingUnitCall, op string, args map[string]any) (any, string, error) {
	// Forward to goruntime callback endpoint when available.
	if pending.callbackURL != "" {
		return u.forwardHostCallback(pending, op, args)
	}
	return nil, "unavailable", fmt.Errorf("host operation %q unavailable without callback URL", op)
}

// decodeHostAssetBytes decodes base64 or raw string asset bytes from args.
func decodeHostAssetBytes(args map[string]any) ([]byte, error) {
	// Prefer base64 fields matching the unit protocol contract.
	if b64 := firstString(stringFromMap(args, "data_base64"), stringFromMap(args, "base64")); b64 != "" {
		return base64.StdEncoding.DecodeString(b64)
	}
	// Accept raw UTF-8 text data as a convenience fallback.
	if raw, ok := args["data"].(string); ok {
		return []byte(raw), nil
	}
	return nil, nil
}

// assetNotFoundOrErr normalizes nil asset lookup results into a not_found host error.
func assetNotFoundOrErr(assetID string, err error) (any, string, error) {
	// Propagate underlying store errors verbatim.
	if err != nil {
		return nil, "error", err
	}
	return nil, "not_found", fmt.Errorf("asset %q not found", assetID)
}

// encodeAssetRecordReply serializes an AssetRecord with base64-encoded payload bytes.
func encodeAssetRecordReply(rec *AssetRecord) map[string]any {
	out := encodeAssetStatReply(rec)
	out["data_base64"] = base64.StdEncoding.EncodeToString(rec.Data)
	return out
}

// encodeAssetStatReply serializes AssetRecord metadata without raw payload bytes.
func encodeAssetStatReply(rec *AssetRecord) map[string]any {
	return map[string]any{
		"id":         rec.ID,
		"session_id": rec.SessionID,
		"user_id":    rec.UserID,
		"filename":   rec.Filename,
		"mime_type":  rec.MimeType,
		"size_bytes": rec.SizeBytes,
		"created_at": rec.CreatedAt,
	}
}
