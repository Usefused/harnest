// File wire.go provides shared permissions, protocol v1 suspend/effects decoding, wire ctx metadata, and tail-buffer helpers.
package hostops

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Permissions scopes environment variable inheritance and allowed reverse host operations for a unit worker.
type Permissions struct {
	AllowedOps []string
	AllowedEnv []string
	DenyAllEnv bool
}

// OpAllowed reports whether op is permitted by allowedOps (empty allowlists permit all operations).
func OpAllowed(allowedOps []string, op string) bool {
	// Permit all reverse host operations when no allowlist policy is configured.
	if len(allowedOps) == 0 {
		return true
	}
	for _, allowed := range allowedOps {
		trimmed := strings.TrimSpace(allowed)
		// Match either the wildcard grant or an exact trimmed operation name.
		if trimmed == "*" || trimmed == op {
			return true
		}
	}
	return false
}

// OpAllowed checks whether op is permitted by p when p is non-nil.
func (p *Permissions) OpAllowed(op string) bool {
	// Allow all operations when no Permissions struct was attached.
	if p == nil {
		return true
	}
	return OpAllowed(p.AllowedOps, op)
}

// AllowedOpsSlice returns p.AllowedOps safely when p may be nil.
func (p *Permissions) AllowedOpsSlice() []string {
	// Return nil allowlist when no Permissions policy is set.
	if p == nil {
		return nil
	}
	return p.AllowedOps
}

// BuildEnvAllowSet constructs a lookup set when perms restricts inherited host environment variables.
func BuildEnvAllowSet(perms *Permissions) map[string]bool {
	// Return nil when full host environment inheritance is allowed.
	if perms == nil || len(perms.AllowedEnv) == 0 {
		return nil
	}
	set := make(map[string]bool, len(perms.AllowedEnv))
	for _, key := range perms.AllowedEnv {
		// Ignore blank allowlist entries so empty strings never match malformed env lines.
		if trimmed := strings.TrimSpace(key); trimmed != "" {
			set[trimmed] = true
		}
	}
	return set
}

// WireSuspend holds the JSON shape of a unit protocol v1 suspend frame object.
type WireSuspend struct {
	Reason         string         `json:"reason"`
	ContinuationID string         `json:"continuation_id,omitempty"`
	Message        string         `json:"message"`
	Payload        map[string]any `json:"payload,omitempty"`
	State          any            `json:"state"`
}

// ParseWireSuspend converts a protocol v1 WireSuspend frame into contract.SuspendInfo.
func ParseWireSuspend(s *WireSuspend, callID string) *contract.SuspendInfo {
	// Guard against nil suspend pointers cleanly.
	if s == nil {
		return nil
	}
	reason := strings.TrimSpace(s.Reason)
	// Default empty suspend reasons to human approval per unit protocol v1.
	if reason == "" {
		reason = "approval"
	}
	contID := strings.TrimSpace(s.ContinuationID)
	// Fall back to the active tool call ID when the guest omits continuation_id.
	if contID == "" && callID != "" {
		contID = callID
	}
	return &contract.SuspendInfo{
		Reason:         reason,
		ContinuationID: contID,
		Message:        s.Message,
		Payload:        s.Payload,
		State:          toStateMap(s.State),
	}
}

// ParseSuspendMap converts an untyped JSON suspend map (such as WASI stdout envelopes) into contract.SuspendInfo.
func ParseSuspendMap(m map[string]any, callID string) *contract.SuspendInfo {
	// Return nil when no suspend object was present.
	if m == nil {
		return nil
	}
	return ParseWireSuspend(&WireSuspend{
		Reason:         StringArg(m, "reason"),
		ContinuationID: StringArg(m, "continuation_id"),
		Message:        StringArg(m, "message"),
		Payload:        optMapArg(m, "payload"),
		State:          m["state"],
	}, callID)
}

// toStateMap preserves map suspension state directly and wraps non-map JSON values under "value".
func toStateMap(state any) map[string]any {
	// Preserve nil state when the unit attached no resumption payload.
	if state == nil {
		return nil
	}
	// Keep JSON object states unwrapped so struct fields remain directly accessible.
	if m, ok := state.(map[string]any); ok {
		return m
	}
	return map[string]any{"value": state}
}

// ParseEffects decodes protocol v1 array effects or canonical object effects from raw JSON bytes.
func ParseEffects(raw json.RawMessage) *contract.ToolEffects {
	trimmed := strings.TrimSpace(string(raw))
	// Skip JSON unmarshaling for absent or empty effect containers.
	if isBlankEffectsJSON(trimmed) {
		return nil
	}
	var decoded any
	// Ignore malformed effect payloads cleanly so primary tool outputs are not discarded.
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil
	}
	return ParseEffectsValue(decoded)
}

// isBlankEffectsJSON reports whether trimmed represents an empty or null JSON effects payload.
func isBlankEffectsJSON(trimmed string) bool {
	return trimmed == "" || trimmed == "null" || trimmed == "[]" || trimmed == "{}"
}

// ParseEffectsValue converts a decoded JSON slice or map of effects into contract.ToolEffects.
func ParseEffectsValue(raw any) *contract.ToolEffects {
	// Support both protocol v1 array items and canonical {"tasks": ..., "ui_events": ...} objects.
	switch v := raw.(type) {
	case []any:
		return parseEffectArray(v)
	case map[string]any:
		return parseEffectObject(v)
	default:
		return nil
	}
}

// parseEffectArray decodes protocol v1 effect array items ({"defer_task": ...}, {"ui_event": ...}).
func parseEffectArray(items []any) *contract.ToolEffects {
	out := &contract.ToolEffects{}
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		// Skip non-object entries safely.
		if !ok {
			continue
		}
		// Collect deferred background task items.
		if dt, ok := item["defer_task"].(map[string]any); ok {
			out.DeferTasks = append(out.DeferTasks, decodeDeferTaskMap(dt))
		}
		// Collect emitted UI event items.
		if ui, ok := item["ui_event"].(map[string]any); ok {
			out.UIEvents = append(out.UIEvents, ui)
		}
	}
	// Return nil when no recognized side effects were decoded.
	if len(out.DeferTasks) == 0 && len(out.UIEvents) == 0 {
		return nil
	}
	return out
}

// parseEffectObject decodes canonical object-shaped effects ({"tasks": [...], "ui_events": [...]}).
func parseEffectObject(obj map[string]any) *contract.ToolEffects {
	out := &contract.ToolEffects{
		DeferTasks: decodeDeferTaskSlice(obj["tasks"]),
		UIEvents:   decodeUIEventSlice(obj["ui_events"]),
	}
	// Return nil when both tasks and ui_events are empty.
	if len(out.DeferTasks) == 0 && len(out.UIEvents) == 0 {
		return nil
	}
	return out
}

// decodeDeferTaskSlice converts an untyped JSON array of task maps into []contract.DeferTaskEffect.
func decodeDeferTaskSlice(raw any) []contract.DeferTaskEffect {
	items, ok := raw.([]any)
	// Return nil when tasks is absent or not an array.
	if !ok || len(items) == 0 {
		return nil
	}
	out := make([]contract.DeferTaskEffect, 0, len(items))
	for _, item := range items {
		// Decode each valid task map entry.
		if dt, isMap := item.(map[string]any); isMap {
			out = append(out, decodeDeferTaskMap(dt))
		}
	}
	return out
}

// decodeUIEventSlice converts an untyped JSON array of event objects into []map[string]any.
func decodeUIEventSlice(raw any) []map[string]any {
	items, ok := raw.([]any)
	// Return nil when ui_events is absent or not an array.
	if !ok || len(items) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		// Retain each valid event object map.
		if ev, isMap := item.(map[string]any); isMap {
			out = append(out, ev)
		}
	}
	return out
}

// decodeDeferTaskMap converts a JSON defer_task map into a contract.DeferTaskEffect.
func decodeDeferTaskMap(m map[string]any) contract.DeferTaskEffect {
	return contract.DeferTaskEffect{
		Task:   StringArg(m, "task"),
		Queue:  StringArg(m, "queue"),
		Input:  optMapArg(m, "input"),
		Delay:  ExtractDelay(m),
		RunID:  StringArg(m, "run_id"),
		CallID: StringArg(m, "call_id"),
	}
}

type callMetaKey struct{}

// CallMetadata carries optional extended unit.Ctx fields beyond contract.ToolCallRequest.
type CallMetadata struct {
	Framework       string
	AgentName       string
	ParentAgentName string
	Depth           int
	IsRoot          *bool
	IdempotencyKey  string
	Metadata        map[string]any
}

// WithCallMetadata attaches extended invocation metadata to ctx for wire ctx encoding across unit runtimes.
func WithCallMetadata(ctx context.Context, meta CallMetadata) context.Context {
	return context.WithValue(ctx, callMetaKey{}, meta)
}

// callMetadataFromContext extracts extended invocation metadata from ctx when attached.
func callMetadataFromContext(ctx context.Context) CallMetadata {
	// Return zero value when ctx is nil or carries no extended metadata.
	if ctx == nil {
		return CallMetadata{}
	}
	meta, _ := ctx.Value(callMetaKey{}).(CallMetadata)
	return meta
}

// PopulateExtendedWireCtx writes all extended unit.Ctx fields and idempotency_key onto ctxObj.
func PopulateExtendedWireCtx(ctx context.Context, call contract.ToolCallRequest, ctxObj map[string]any) {
	meta := callMetadataFromContext(ctx)
	isRoot := meta.Depth == 0
	// Respect an explicit host is_root flag instead of inferring solely from depth.
	if meta.IsRoot != nil {
		isRoot = *meta.IsRoot
	}
	ctxObj["session_id"] = call.SessionID
	ctxObj["framework"] = meta.Framework
	ctxObj["agent_name"] = meta.AgentName
	ctxObj["parent_agent_name"] = meta.ParentAgentName
	ctxObj["depth"] = meta.Depth
	ctxObj["is_root"] = isRoot
	ctxObj["metadata"] = cloneCtxMetadata(meta.Metadata)
	ctxObj["idempotency_key"] = deriveIdempotencyKey(meta.IdempotencyKey, call.InvocationID, call.CallID)
}

// deriveIdempotencyKey prefers an explicit override, falling back to invocationID:callID correlation.
func deriveIdempotencyKey(explicit, invocationID, callID string) string {
	// Preserve caller-supplied idempotency key verbatim when present.
	if explicit != "" {
		return explicit
	}
	// Combine invocation and call IDs deterministically matching sdk/go/internal/unit/ctx.go.
	if invocationID != "" && callID != "" {
		return invocationID + ":" + callID
	}
	// Fall back to whichever identifier is populated.
	if callID != "" {
		return callID
	}
	return invocationID
}

// cloneCtxMetadata returns a shallow copy of src, or an empty object map when nil or empty.
func cloneCtxMetadata(src map[string]any) map[string]any {
	// Emit a non-nil empty object so wire consumers always see a valid JSON map.
	if len(src) == 0 {
		return map[string]any{}
	}
	cp := make(map[string]any, len(src))
	for k, v := range src {
		cp[k] = v
	}
	return cp
}

// TailBuffer retains up to limit trailing bytes written to subprocess stderr streams safely across goroutines.
type TailBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

// NewTailBuffer constructs a concurrency-safe bounded tail buffer capped at limit trailing bytes.
func NewTailBuffer(limit int) *TailBuffer {
	return &TailBuffer{limit: limit}
}

// Write appends p while bounding retained memory to b.limit trailing bytes.
func (b *TailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	// Trim oldest bytes when captured output exceeds the configured cap.
	if b.limit > 0 && len(b.buf) > b.limit {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.limit:]...)
	}
	return len(p), nil
}

// String returns the trimmed diagnostic text captured so far.
func (b *TailBuffer) String() string {
	// Return empty safely when called on a nil TailBuffer pointer.
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}

// ResolveSessionID locks storage and state operations to activeSession when one is set.
func ResolveSessionID(activeSession string, args map[string]any) (string, error) {
	reqSess := StringArg(args, "session_id")
	// Prevent cross-session reads or writes when an active call already belongs to a session.
	if activeSession != "" && reqSess != "" && reqSess != activeSession {
		return "", fmt.Errorf("cross-session access denied: requested %q, active session is %q", reqSess, activeSession)
	}
	// Default to the active call's session ID whenever present.
	if activeSession != "" {
		return activeSession, nil
	}
	return reqSess, nil
}

// DecodeAssetData decodes base64 asset bytes from data_base64 or base64, falling back to raw string data.
func DecodeAssetData(args map[string]any) ([]byte, error) {
	b64 := FirstNonEmpty(StringArg(args, "data_base64"), StringArg(args, "base64"))
	// Decode canonical base64 fields first.
	if b64 != "" {
		return base64.StdEncoding.DecodeString(b64)
	}
	// Accept raw string payloads as a convenience fallback.
	if raw, ok := args["data"].(string); ok {
		return []byte(raw), nil
	}
	return nil, nil
}

// SandboxFilesArg converts an untyped JSON slice into []contract.SandboxFile.
func SandboxFilesArg(raw any) []contract.SandboxFile {
	items, ok := raw.([]any)
	// Return nil when no staged sandbox files were supplied.
	if !ok || len(items) == 0 {
		return nil
	}
	files := make([]contract.SandboxFile, 0, len(items))
	for _, item := range items {
		m, isMap := item.(map[string]any)
		// Skip non-object entries safely.
		if !isMap {
			continue
		}
		files = append(files, contract.SandboxFile{
			Name:          StringArg(m, "name"),
			ContentBase64: StringArg(m, "content_base64"),
			MimeType:      StringArg(m, "mime_type"),
		})
	}
	return files
}

// ExtractDelay reads delay_ms, delay_seconds, or nanosecond delay from args.
func ExtractDelay(args map[string]any) time.Duration {
	// Prefer millisecond delay fields emitted by unit protocol v1 SDKs.
	if ms := IntArg(args, "delay_ms"); ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	// Fall back to whole-second delay fields when supplied.
	if secs := IntArg(args, "delay_seconds"); secs > 0 {
		return time.Duration(secs) * time.Second
	}
	// Support Go time.Duration nanosecond fields from canonical object effects.
	if ns := IntArg(args, "delay"); ns > 0 {
		return time.Duration(ns)
	}
	return 0
}

// StringArg safely returns a string value for key from args.
func StringArg(args map[string]any, key string) string {
	val, _ := args[key].(string)
	return val
}

// MapArg returns a map value for key or an empty map when absent.
func MapArg(args map[string]any, key string) map[string]any {
	// Return existing non-nil map values directly.
	if val, ok := args[key].(map[string]any); ok && val != nil {
		return val
	}
	return map[string]any{}
}

// IntArg extracts an integer from JSON float64, int, or int64 map values.
func IntArg(args map[string]any, key string) int {
	// Coerce common JSON and Go numeric representations uniformly.
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}

// StringSliceArg extracts a slice of strings from an untyped JSON array or []string.
func StringSliceArg(raw any) []string {
	// Preserve native Go string slices directly when passed in-process.
	if direct, ok := raw.([]string); ok {
		if len(direct) == 0 {
			return nil
		}
		return append([]string(nil), direct...)
	}
	items, ok := raw.([]any)
	// Return nil when raw is absent or not an array.
	if !ok || len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		// Copy string elements while ignoring non-string entries safely.
		if s, isStr := item.(string); isStr {
			out = append(out, s)
		}
	}
	return out
}

// FirstNonEmpty returns the first non-empty string argument.
func FirstNonEmpty(values ...string) string {
	for _, v := range values {
		// Return immediately upon encountering a populated candidate.
		if v != "" {
			return v
		}
	}
	return ""
}

// optStringArg returns a pointer to key's string value when present.
func optStringArg(args map[string]any, key string) *string {
	// Preserve explicit empty strings separately from omitted fields.
	if v, ok := args[key].(string); ok {
		return &v
	}
	return nil
}

// optBoolArg returns a pointer to key's bool value when present.
func optBoolArg(args map[string]any, key string) *bool {
	// Preserve explicit false separately from omitted fields.
	if v, ok := args[key].(bool); ok {
		return &v
	}
	return nil
}

// optFloatArg returns a pointer to key's numeric float64 value when present.
func optFloatArg(args map[string]any, key string) *float64 {
	// Coerce float64, int, and int64 fields into a heap float64 pointer.
	switch v := args[key].(type) {
	case float64:
		return &v
	case int:
		f := float64(v)
		return &f
	case int64:
		f := float64(v)
		return &f
	default:
		return nil
	}
}

// optMapArg returns key's object map when present and non-nil.
func optMapArg(args map[string]any, key string) map[string]any {
	// Distinguish populated object maps from omitted or null values.
	if m, ok := args[key].(map[string]any); ok && m != nil {
		return m
	}
	return nil
}

// stringMapArg converts a JSON map of string values into map[string]string.
func stringMapArg(raw any) map[string]string {
	m, ok := raw.(map[string]any)
	// Return nil when headers are absent or not an object.
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		// Copy string entries while skipping non-string values safely.
		if s, isStr := v.(string); isStr {
			out[k] = s
		}
	}
	return out
}

// okOrErr formats a callback return value and error into hostops' (value, errKind, errMsg) tuple.
func okOrErr(val any, err error) (any, string, string) {
	// Propagate callback errors under the standard "error" kind.
	if err != nil {
		return nil, "error", err.Error()
	}
	return val, "", ""
}
