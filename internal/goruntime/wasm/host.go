// Package wasm owns the pure-Go wazero WebAssembly executor for Fused tools.
package wasm

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
)

const (
	// hostModuleName is the WASM import module name exposing Fused reverse-call host functions.
	hostModuleName = "harnest"
	// hostErrInvalidMemory indicates an invalid memory instance or out-of-bounds pointer/length.
	hostErrInvalidMemory int32 = -1
	// hostErrBufferTooSmall indicates the response JSON exceeded the guest-provided resp_cap.
	hostErrBufferTooSmall int32 = -2
)

// CallMetadata carries optional extended unit.Ctx fields beyond contract.ToolCallRequest.
type CallMetadata = hostops.CallMetadata

// WithCallMetadata attaches extended invocation metadata to ctx for WASI ctx encoding.
func WithCallMetadata(ctx context.Context, meta CallMetadata) context.Context {
	return hostops.WithCallMetadata(ctx, meta)
}

type callContextKey struct{}

type callContextValue struct {
	call       contract.ToolCallRequest
	callbacks  contract.HarnessCallbacks
	allowedOps []string
}

type hostCallEnvelope struct {
	Op   string         `json:"op"`
	Args map[string]any `json:"args"`
	Call *struct {
		Op   string         `json:"op"`
		Args map[string]any `json:"args"`
	} `json:"call,omitempty"`
}

type hostCallReply struct {
	OK    any            `json:"ok,omitempty"`
	Error *hostCallError `json:"error,omitempty"`
}

type hostCallError struct {
	Message string `json:"message"`
	Kind    string `json:"kind"`
}

// withCallContext attaches the active tool call metadata, harness callbacks, and op allowlist to ctx.
func withCallContext(ctx context.Context, call contract.ToolCallRequest, callbacks contract.HarnessCallbacks, allowedOps ...string) context.Context {
	return context.WithValue(ctx, callContextKey{}, callContextValue{
		call:       call,
		callbacks:  callbacks,
		allowedOps: allowedOps,
	})
}

// instantiateHostModule registers the "harnest" host module and its host_call export on rt.
func instantiateHostModule(ctx context.Context, rt wazero.Runtime) error {
	_, err := rt.NewHostModuleBuilder(hostModuleName).
		NewFunctionBuilder().
		WithFunc(hostCallFunc).
		Export("host_call").
		Instantiate(ctx)
	return err
}

// hostCallFunc reads a JSON reverse-call request from guest linear memory, dispatches it, and writes the JSON reply.
func hostCallFunc(ctx context.Context, m api.Module, reqPtr, reqLen, respPtr, respCap uint32) int32 {
	mem := m.Memory()
	// Abort immediately when the guest module exports no linear memory.
	if mem == nil {
		return hostErrInvalidMemory
	}
	reqBytes, ok := mem.Read(reqPtr, reqLen)
	// Reject out-of-bounds guest request pointers before parsing.
	if !ok {
		return hostErrInvalidMemory
	}
	reply := handleHostCall(ctx, reqBytes)
	return writeHostReply(mem, respPtr, respCap, reply)
}

// handleHostCall decodes the reverse-call JSON payload and routes it to HarnessCallbacks via hostops.
func handleHostCall(ctx context.Context, reqBytes []byte) hostCallReply {
	env, err := parseHostEnvelope(reqBytes)
	// Surface malformed JSON or missing op as a structured error reply inside guest memory.
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	val, hasCtx := ctx.Value(callContextKey{}).(callContextValue)
	// Reject calls when the executor did not bind HarnessCallbacks for this invocation.
	if !hasCtx || val.callbacks == nil {
		return hostErrorReply("harness callbacks unavailable", "unavailable")
	}
	return dispatchHostCall(ctx, val, env.Op, env.Args)
}

// parseHostEnvelope parses either a flat {op, args} request or a wrapped {call: {op, args}} frame.
func parseHostEnvelope(raw []byte) (hostCallEnvelope, error) {
	var env hostCallEnvelope
	// Decode the JSON payload into our envelope structure.
	if err := json.Unmarshal(raw, &env); err != nil {
		return hostCallEnvelope{}, fmt.Errorf("invalid host_call JSON: %w", err)
	}
	// Support protocol-shaped {"call": {"op": ..., "args": ...}} wrappers as well as flat payloads.
	if env.Call != nil && env.Op == "" {
		env.Op = env.Call.Op
		env.Args = env.Call.Args
	}
	// Require a non-empty op name for routing.
	if env.Op == "" {
		return hostCallEnvelope{}, fmt.Errorf("host_call requires non-empty op")
	}
	return env, nil
}

// dispatchHostCall routes supported reverse operations to contract.HarnessCallbacks via hostops.
func dispatchHostCall(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	out, kind, msg := hostops.Dispatch(ctx, callCtx.callbacks, callCtx.call, callCtx.allowedOps, op, args)
	// Convert non-empty error kinds into a structured WASM host error reply.
	if kind != "" {
		return hostErrorReply(msg, kind)
	}
	return hostCallReply{OK: out}
}

// writeHostReply serializes the reply JSON and copies it into guest linear memory within respCap.
func writeHostReply(mem api.Memory, respPtr, respCap uint32, reply hostCallReply) int32 {
	encoded, err := json.Marshal(reply)
	// Fall back to a static error payload if marshaling a dynamic OK value fails.
	if err != nil {
		encoded = []byte(`{"error":{"message":"marshal host reply failed","kind":"error"}}`)
	}
	// Report required length as a negative value when the reply exceeds respCap so guests can resize.
	if uint32(len(encoded)) > respCap {
		// Guard against int32 overflow; valid JSON replies are >= 2 bytes so -len never collides with -1.
		if len(encoded) > math.MaxInt32 {
			return hostErrBufferTooSmall
		}
		return -int32(len(encoded))
	}
	// Verify the target range is writable inside guest linear memory.
	if !mem.Write(respPtr, encoded) {
		return hostErrInvalidMemory
	}
	return int32(len(encoded))
}

// hostErrorReply builds a JSON error reply envelope.
func hostErrorReply(message, kind string) hostCallReply {
	return hostCallReply{Error: &hostCallError{Message: message, Kind: kind}}
}

// populateExtendedWireCtx writes all extended unit.Ctx fields and idempotency_key onto ctxObj.
func populateExtendedWireCtx(ctx context.Context, call contract.ToolCallRequest, ctxObj map[string]any) {
	hostops.PopulateExtendedWireCtx(ctx, call, ctxObj)
}
