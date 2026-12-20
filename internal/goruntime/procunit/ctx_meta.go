// Extended invocation metadata helpers for populating unit protocol v1 ctx fields in procunit.
package procunit

import (
	"context"

	"harnest.dev/harnest/internal/goruntime/contract"
)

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

// WithCallMetadata attaches extended invocation metadata to ctx for wire ctx encoding.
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

// populateExtendedWireCtx writes all 7 extended unit.Ctx fields and idempotency_key onto ctxObj.
func populateExtendedWireCtx(ctx context.Context, call contract.ToolCallRequest, ctxObj map[string]any) {
	meta := callMetadataFromContext(ctx)
	isRoot := meta.Depth == 0
	// Respect explicit host is_root flag instead of inferring solely from depth.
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
	// Combine invocation and call IDs deterministically matching sdk/go/unit/ctx.go.
	if invocationID != "" && callID != "" {
		return invocationID + ":" + callID
	}
	// Fall back to whichever identifier is populated.
	if callID != "" {
		return callID
	}
	return invocationID
}

// cloneCtxMetadata returns a shallow copy of src, or an empty object map when nil/empty.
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
