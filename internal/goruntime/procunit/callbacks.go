// Package procunit delegates reverse callback dispatch, permission checks, and wire decoding to hostops for compiled-unit workers.
package procunit

import (
	"context"
	"encoding/json"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
)

// Permissions scopes environment inheritance and allowed reverse host ops for a unit subprocess.
type Permissions = hostops.Permissions

// CallMetadata carries optional extended unit.Ctx fields beyond contract.ToolCallRequest.
type CallMetadata = hostops.CallMetadata

// wireSuspend aliases the protocol v1 suspend response object shape from hostops.
type wireSuspend = hostops.WireSuspend

// WithCallMetadata attaches extended invocation metadata to ctx for wire ctx encoding.
func WithCallMetadata(ctx context.Context, meta CallMetadata) context.Context {
	return hostops.WithCallMetadata(ctx, meta)
}

// invokeCronCallback delivers a live callback only to this serving Unit worker.
func (e *Executor) invokeCronCallback(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return e.InvokeRaw(ctx, contract.CronCallbackUnit, call.Input, call)
}

// dispatchReverseOp routes protocol v1 reverse host operations to HarnessCallbacks via hostops.
func (e *Executor) dispatchReverseOp(ctx context.Context, active contract.ToolCallRequest, op string, args map[string]any) (any, string, string) {
	// An exec worker exits after one call and cannot retain a live closure.
	if e.mode == "serve" {
		active.CronWorker = e.invokeCronCallback
	}
	return hostops.Dispatch(ctx, e.cfg.Callbacks, active, e.cfg.Permissions.AllowedOpsSlice(), op, args)
}

// parseWireEffects converts protocol v1 array or object effects into contract.ToolEffects.
func parseWireEffects(raw json.RawMessage) *contract.ToolEffects {
	return hostops.ParseEffects(raw)
}

// parseWireSuspend converts a protocol v1 suspend frame into contract.SuspendInfo.
func parseWireSuspend(s *wireSuspend, callID string) *contract.SuspendInfo {
	return hostops.ParseWireSuspend(s, callID)
}

// mapHookResult translates a ToolCallResult produced by a hook unit into contract.HookResponse.
func mapHookResult(res contract.ToolCallResult, err error) (contract.HookResponse, error) {
	return hostops.MapHookResult(res, err)
}

// populateExtendedWireCtx writes all extended unit.Ctx fields and idempotency_key onto ctxObj.
func populateExtendedWireCtx(ctx context.Context, call contract.ToolCallRequest, ctxObj map[string]any) {
	hostops.PopulateExtendedWireCtx(ctx, call, ctxObj)
}
