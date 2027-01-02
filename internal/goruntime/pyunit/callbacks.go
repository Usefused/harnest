// Package pyunit delegates reverse callback dispatch, permission checks, and wire decoding to hostops for Python unit workers.
package pyunit

import (
	"context"
	"encoding/json"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
)

// Permissions scopes environment inheritance and allowed reverse host ops for a Python unit worker.
type Permissions = hostops.Permissions

// CallMetadata carries optional extended unit.Ctx fields beyond contract.ToolCallRequest.
type CallMetadata = hostops.CallMetadata

// wireSuspend aliases the protocol v1 suspend payload emitted by Python units.
type wireSuspend = hostops.WireSuspend

// WithCallMetadata attaches extended invocation metadata to ctx for wire ctx encoding.
func WithCallMetadata(ctx context.Context, meta CallMetadata) context.Context {
	return hostops.WithCallMetadata(ctx, meta)
}

// invokeCronCallback addresses the worker's private callback registry outside the tool catalogue.
func (e *Executor) invokeCronCallback(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return e.InvokeRaw(ctx, contract.CronCallbackUnit, call.Input, call)
}

// dispatchReverseCall routes protocol v1 reverse ops to HarnessCallbacks via hostops.
func (e *Executor) dispatchReverseCall(entry pendingCall, frame protocolFrame) map[string]any {
	seq := frame.Call.Seq
	// Python uses a persistent worker, so callbacks can return to this executor.
	entry.call.CronWorker = e.invokeCronCallback
	out, kind, msg := hostops.Dispatch(
		entry.ctx,
		e.cfg.Callbacks,
		entry.call,
		e.cfg.Permissions.AllowedOpsSlice(),
		frame.Call.Op,
		frame.Call.Args,
	)
	// Return a structured protocol v1 error envelope whenever hostops reports a non-empty error kind.
	if kind != "" {
		return reverseError(seq, msg, kind)
	}
	return map[string]any{"seq": seq, "ok": out}
}

// reverseError constructs a protocol v1 error reply payload for a reverse call.
func reverseError(seq int64, message, kind string) map[string]any {
	return map[string]any{
		"seq":   seq,
		"error": map[string]any{"message": message, "kind": kind},
	}
}

// parseProtocolEffects converts protocol v1 array or object effects into contract.ToolEffects.
func parseProtocolEffects(raw json.RawMessage) *contract.ToolEffects {
	return hostops.ParseEffects(raw)
}

// parseProtocolSuspend converts a wireSuspend into contract.SuspendInfo.
func parseProtocolSuspend(s *wireSuspend, callID string) *contract.SuspendInfo {
	return hostops.ParseWireSuspend(s, callID)
}

// mapHookResult translates a ToolCallResult returned by a hook unit into contract.HookResponse.
func mapHookResult(res contract.ToolCallResult, err error) (contract.HookResponse, error) {
	return hostops.MapHookResult(res, err)
}

// populateExtendedWireCtx writes all extended unit.Ctx fields and idempotency_key onto ctxObj.
func populateExtendedWireCtx(ctx context.Context, call contract.ToolCallRequest, ctxObj map[string]any) {
	hostops.PopulateExtendedWireCtx(ctx, call, ctxObj)
}
