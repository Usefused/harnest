// Hook, task, and cron execution helpers for the wazero WebAssembly executor.
package wasm

import (
	"context"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
)

// ExecuteHook invokes a lifecycle hook unit inside the WASM module and maps its output to HookResponse.
func (e *Executor) ExecuteHook(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	unitName := resolveUnitName(e.cfg.ModuleName, req.Phase)
	call := contract.ToolCallRequest{
		InvocationID: req.InvocationID,
		CallID:       req.CallID,
		SessionID:    req.SessionID,
		Name:         unitName,
		Input:        req.Payload,
		Principal:    req.Principal,
	}
	ctx = WithCallMetadata(ctx, CallMetadata{
		Framework: req.Framework,
		AgentName: req.AgentName,
		Metadata:  req.Metadata,
	})
	res, err := e.Execute(ctx, call)
	return hostops.MapHookResult(res, err)
}

// ExecuteTask invokes a background task unit inside the WASM module with taskName and input.
func (e *Executor) ExecuteTask(ctx context.Context, taskName string, input map[string]any, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	call.Name = resolveUnitName(taskName, e.cfg.ModuleName)
	call.Input = input
	return e.Execute(ctx, call)
}

// ExecuteCron invokes a scheduled cron unit inside the WASM module with an empty input object.
func (e *Executor) ExecuteCron(ctx context.Context, cronName string, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	call.Name = resolveUnitName(cronName, e.cfg.ModuleName)
	call.Input = map[string]any{}
	return e.Execute(ctx, call)
}

// resolveUnitName picks the first non-blank identifier among preferred and fallback names.
func resolveUnitName(preferred, fallback string) string {
	// Prefer the explicit caller-supplied unit identifier when present.
	if trimmed := strings.TrimSpace(preferred); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(fallback)
}
