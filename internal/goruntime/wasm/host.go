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
)

const (
	// hostModuleName is the WASM import module name exposing Fused reverse-call host functions.
	hostModuleName = "harnest"
	// hostErrInvalidMemory indicates an invalid memory instance or out-of-bounds pointer/length.
	hostErrInvalidMemory int32 = -1
	// hostErrBufferTooSmall indicates the response JSON exceeded the guest-provided resp_cap.
	hostErrBufferTooSmall int32 = -2
)

type callContextKey struct{}

type callContextValue struct {
	call      contract.ToolCallRequest
	callbacks contract.HarnessCallbacks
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

// withCallContext attaches the active tool call metadata and harness callbacks to ctx.
func withCallContext(ctx context.Context, call contract.ToolCallRequest, callbacks contract.HarnessCallbacks) context.Context {
	return context.WithValue(ctx, callContextKey{}, callContextValue{call: call, callbacks: callbacks})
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

// handleHostCall decodes the reverse-call JSON payload and routes it to HarnessCallbacks.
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

// dispatchHostCall routes supported reverse operations to contract.HarnessCallbacks.
func dispatchHostCall(ctx context.Context, callCtx callContextValue, op string, args map[string]any) hostCallReply {
	switch op {
	case "tool.call":
		return dispatchToolCall(ctx, callCtx, args)
	case "state.get":
		return dispatchStateGet(ctx, callCtx, args)
	case "journal.get":
		return dispatchJournalGet(ctx, callCtx, args)
	case "journal.put":
		return dispatchJournalPut(ctx, callCtx, args)
	default:
		return hostErrorReply(fmt.Sprintf("unsupported host op %q", op), "not_found")
	}
}

// dispatchToolCall invokes another tool via HarnessCallbacks.CallTool.
func dispatchToolCall(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	name, _ := args["name"].(string)
	// Require a target tool name so CallTool receives a valid identifier.
	if name == "" {
		return hostErrorReply("tool.call requires args.name", "error")
	}
	input, _ := args["input"].(map[string]any)
	// Normalize omitted input objects to an empty map.
	if input == nil {
		input = map[string]any{}
	}
	res, err := callCtx.callbacks.CallTool(ctx, contract.ToolCallRequest{
		InvocationID: callCtx.call.InvocationID,
		CallID:       callCtx.call.CallID,
		SessionID:    callCtx.call.SessionID,
		Name:         name,
		Input:        input,
		Principal:    callCtx.call.Principal,
	})
	// Propagate host execution errors cleanly as structured replies.
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	// Convert tool-level IsErr results into host error replies so guests can branch on them.
	if res.IsErr {
		return hostErrorReply(res.Error, "error")
	}
	return hostCallReply{OK: res.Output}
}

// dispatchStateGet fetches session state for the active session ID.
func dispatchStateGet(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	sessionID, err := resolveSessionID(callCtx.call.SessionID, args)
	// Reject cross-session overrides so guests cannot read another user's state.
	if err != nil {
		return hostErrorReply(err.Error(), "forbidden")
	}
	state, err := callCtx.callbacks.GetState(ctx, sessionID)
	// Return error reply if state lookup fails.
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: state}
}

// dispatchJournalGet fetches one durable journal entry by key within the active session.
func dispatchJournalGet(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	sessionID, err := resolveSessionID(callCtx.call.SessionID, args)
	// Reject cross-session overrides so guests cannot read another session's journal.
	if err != nil {
		return hostErrorReply(err.Error(), "forbidden")
	}
	key, _ := args["key"].(string)
	// Require a journal key before querying the store.
	if key == "" {
		return hostErrorReply("journal.get requires args.key", "error")
	}
	val, found, err := callCtx.callbacks.GetJournal(ctx, sessionID, key)
	// Return error reply if journal lookup fails.
	if err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: map[string]any{"found": found, "value": val}}
}

// dispatchJournalPut persists one durable journal entry by key within the active session.
func dispatchJournalPut(ctx context.Context, callCtx callContextValue, args map[string]any) hostCallReply {
	sessionID, err := resolveSessionID(callCtx.call.SessionID, args)
	// Reject cross-session overrides so guests cannot mutate another session's journal.
	if err != nil {
		return hostErrorReply(err.Error(), "forbidden")
	}
	key, _ := args["key"].(string)
	// Require a journal key before mutating durable storage.
	if key == "" {
		return hostErrorReply("journal.put requires args.key", "error")
	}
	if err := callCtx.callbacks.PutJournal(ctx, sessionID, key, args["value"]); err != nil {
		return hostErrorReply(err.Error(), "error")
	}
	return hostCallReply{OK: map[string]any{"saved": true}}
}

// resolveSessionID locks storage calls to the active call's session when one is set.
func resolveSessionID(active string, args map[string]any) (string, error) {
	if sid, ok := args["session_id"].(string); ok && sid != "" {
		// Prevent cross-session reads/writes when an active call already carries a session ID.
		if active != "" && sid != active {
			return "", fmt.Errorf("cross-session access denied: requested %q, active session is %q", sid, active)
		}
		return sid, nil
	}
	return active, nil
}

// writeHostReply serializes the reply JSON and copies it into guest linear memory within respCap.
func writeHostReply(mem api.Memory, respPtr, respCap uint32, reply hostCallReply) int32 {
	encoded, err := json.Marshal(reply)
	// Fallback to a static error payload if marshaling a dynamic OK value fails.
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
