// Package loopclient implements LoopProtocol v1 client transports for stdio, Unix socket, and HTTP SSE external loops.
package loopclient

import (
	"context"
	"fmt"
	"maps"

	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// ProtocolVersion is the normative LoopProtocol version implemented by this package.
	ProtocolVersion = 1
	// DefaultHarnessVersion identifies the Fused Go runtime in initialize frames.
	DefaultHarnessVersion = "0.6.0"
)

// HarnessInfo identifies the Fused runtime capabilities advertised during initialize.
type HarnessInfo struct {
	Version      string   `json:"version"`
	Capabilities []string `json:"capabilities"`
}

// LoopCapabilities declares optional features supported by an external loop.
type LoopCapabilities struct {
	Streaming     bool `json:"streaming"`
	Resume        bool `json:"resume"`
	Cancel        bool `json:"cancel"`
	ExternalTools bool `json:"external_tools"`
	StateDelta    bool `json:"state_delta"`
	Reasoning     bool `json:"reasoning"`
	Multimodal    bool `json:"multimodal"`
}

// InitializedInfo describes the external loop returned by initialize or GET /describe.
type InitializedInfo struct {
	Name         string           `json:"name"`
	Framework    string           `json:"framework"`
	Capabilities LoopCapabilities `json:"capabilities"`
	InputSchema  map[string]any   `json:"input_schema,omitempty"`
	OutputSchema map[string]any   `json:"output_schema,omitempty"`
}

// RunContext carries invocation identity, principal claims, deadline, and HTTP callback details.
type RunContext struct {
	InvocationID  string             `json:"invocation_id"`
	Principal     contract.Principal `json:"principal,omitempty"`
	DeadlineMs    int64              `json:"deadline_ms,omitempty"`
	CallbackURL   string             `json:"callback_url,omitempty"`
	CallbackToken string             `json:"callback_token,omitempty"`
}

// RunPayload encodes a LoopProtocol v1 run request body.
type RunPayload struct {
	RunID     string                `json:"run_id"`
	SessionID string                `json:"session_id"`
	Input     any                   `json:"input"`
	Messages  []contract.Message    `json:"messages,omitempty"`
	State     map[string]any        `json:"state,omitempty"`
	Metadata  map[string]any        `json:"metadata,omitempty"`
	Tools     []contract.ToolSchema `json:"tools,omitempty"`
	Budget    contract.Budget       `json:"budget,omitempty"`
	Ctx       RunContext            `json:"ctx"`
}

// ResumePayload encodes a LoopProtocol v1 resume request body.
type ResumePayload struct {
	RunID          string                `json:"run_id"`
	SessionID      string                `json:"session_id,omitempty"`
	ContinuationID string                `json:"continuation_id"`
	Reason         string                `json:"reason"`
	State          map[string]any        `json:"state,omitempty"`
	Payload        map[string]any        `json:"payload,omitempty"`
	Tools          []contract.ToolSchema `json:"tools,omitempty"`
	Ctx            *RunContext           `json:"ctx,omitempty"`
}

// DonePayload encodes a successful terminal loop response.
type DonePayload struct {
	Text       string         `json:"text,omitempty"`
	Result     any            `json:"result,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	StateDelta map[string]any `json:"state_delta,omitempty"`
}

// SuspendPayload encodes a suspended loop response awaiting human input or external signal.
type SuspendPayload struct {
	Reason         string         `json:"reason"`
	ContinuationID string         `json:"continuation_id"`
	Message        string         `json:"message,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	State          map[string]any `json:"state,omitempty"`
}

// FailedPayload encodes a terminal failure response from an external loop.
type FailedPayload struct {
	Code      string `json:"code,omitempty"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

// CallbackError represents a structured error returned in a reverse callback reply.
type CallbackError struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// ReplyPayload encodes the Fused runtime response to a loop reverse callback.
type ReplyPayload struct {
	OK     bool           `json:"ok"`
	Output any            `json:"output,omitempty"`
	Error  *CallbackError `json:"error,omitempty"`
}

// Envelope represents any single NDJSON or SSE JSON frame in LoopProtocol v1.
type Envelope struct {
	V           int              `json:"v"`
	ID          string           `json:"id,omitempty"`
	Op          string           `json:"op,omitempty"`
	Seq         int64            `json:"seq,omitempty"`
	Harness     *HarnessInfo     `json:"harness,omitempty"`
	Run         *RunPayload      `json:"run,omitempty"`
	Resume      *ResumePayload   `json:"resume,omitempty"`
	RunID       string           `json:"run_id,omitempty"`
	Initialized *InitializedInfo `json:"initialized,omitempty"`
	Event       map[string]any   `json:"event,omitempty"`
	Done        *DonePayload     `json:"done,omitempty"`
	Suspend     *SuspendPayload  `json:"suspend,omitempty"`
	Failed      *FailedPayload   `json:"failed,omitempty"`
	Call        map[string]any   `json:"call,omitempty"`
	Reply       *ReplyPayload    `json:"reply,omitempty"`
	OK          *bool            `json:"ok,omitempty"`
}

// runMeta tracks active invocation metadata needed to populate reverse callback requests.
type runMeta struct {
	RunID     string
	SessionID string
	Principal contract.Principal
}

// defaultHarnessCapabilities lists the capabilities advertised by the Fused Go runtime.
func defaultHarnessCapabilities() []string {
	return []string{"tools", "assets", "state", "approvals", "client_tools", "journal", "credentials"}
}

// buildRunEnvelope converts a contract.RunRequest into a LoopProtocol v1 run Envelope.
func buildRunEnvelope(reqID string, req contract.RunRequest, callbackURL string, callbackToken string) Envelope {
	return Envelope{
		V:  ProtocolVersion,
		ID: reqID,
		Op: "run",
		Run: &RunPayload{
			RunID:     req.RunID,
			SessionID: req.SessionID,
			Input:     req.Input,
			Messages:  req.Messages,
			State:     req.State,
			Metadata:  req.Metadata,
			Tools:     req.Tools,
			Budget:    req.Budget,
			Ctx: RunContext{
				InvocationID:  req.RunID,
				Principal:     req.Principal,
				DeadlineMs:    req.DeadlineMs,
				CallbackURL:   callbackURL,
				CallbackToken: callbackToken,
			},
		},
	}
}

// buildResumeEnvelope converts a contract.ResumeRequest into a LoopProtocol v1 resume Envelope.
func buildResumeEnvelope(reqID string, req contract.ResumeRequest, callbackURL string, callbackToken string) Envelope {
	var ctxInfo *RunContext
	// Attach callback routing context when HTTP reverse callbacks or principal info exist.
	if callbackURL != "" || req.Principal.UserID != "" || len(req.Principal.Claims) > 0 {
		ctxInfo = &RunContext{
			InvocationID:  req.RunID,
			Principal:     req.Principal,
			CallbackURL:   callbackURL,
			CallbackToken: callbackToken,
		}
	}
	return Envelope{
		V:  ProtocolVersion,
		ID: reqID,
		Op: "resume",
		Resume: &ResumePayload{
			RunID:          req.RunID,
			SessionID:      req.SessionID,
			ContinuationID: req.ContinuationID,
			Reason:         req.Reason,
			State:          req.State,
			Payload:        req.Payload,
			Tools:          req.Tools,
			Ctx:            ctxInfo,
		},
	}
}

// emitStreamEvent translates an inbound LoopProtocol event map into contract.StreamEvent and accumulates state deltas.
func emitStreamEvent(raw map[string]any, stateDelta map[string]any, emit contract.EmitFunc) {
	// Skip malformed event frames without a string event type.
	eventType, _ := raw["type"].(string)
	if eventType == "" {
		return
	}
	data := make(map[string]any, len(raw))
	for k, v := range raw {
		// Keep event type on StreamEvent.Type instead of duplicating it in Data.
		if k == "type" {
			continue
		}
		data[k] = v
	}
	// Merge incremental state.delta maps in emission order so RunResult reflects cumulative changes.
	if eventType == "state.delta" {
		if delta, ok := raw["delta"].(map[string]any); ok {
			maps.Copy(stateDelta, delta)
		}
	}
	// Deliver to caller stream handler only when a listener was supplied.
	if emit != nil {
		emit(contract.StreamEvent{Type: eventType, Data: data})
	}
}

// resultFromEnvelope extracts a terminal contract.RunResult when env carries done, suspend, or failed.
func resultFromEnvelope(env Envelope, stateDelta map[string]any) (contract.RunResult, bool) {
	// Populate final result fields from done envelope and accumulated state delta.
	if env.Done != nil {
		merged := cloneStateDelta(stateDelta, env.Done.StateDelta)
		return contract.RunResult{
			Status:     contract.StatusDone,
			Text:       env.Done.Text,
			Output:     env.Done.Result,
			StateDelta: merged,
			Metadata:   env.Done.Metadata,
		}, true
	}
	// Preserve opaque checkpoint and continuation metadata when suspended.
	if env.Suspend != nil {
		return contract.RunResult{
			Status:     contract.StatusSuspended,
			StateDelta: cloneStateDelta(stateDelta, nil),
			Suspend: &contract.SuspendInfo{
				Reason:         env.Suspend.Reason,
				ContinuationID: env.Suspend.ContinuationID,
				Message:        env.Suspend.Message,
				Payload:        env.Suspend.Payload,
				State:          env.Suspend.State,
			},
		}, true
	}
	// Surface structured loop failures without masking retryability or error codes.
	if env.Failed != nil {
		return contract.RunResult{
			Status:       contract.StatusFailed,
			StateDelta:   cloneStateDelta(stateDelta, nil),
			ErrorCode:    env.Failed.Code,
			ErrorMessage: env.Failed.Message,
			Retryable:    env.Failed.Retryable,
		}, true
	}
	return contract.RunResult{}, false
}

// cloneStateDelta returns a copy of accumulated deltas merged with any terminal delta, or nil if empty.
func cloneStateDelta(accumulated map[string]any, terminal map[string]any) map[string]any {
	// Return nil rather than an empty map when no state updates occurred.
	if len(accumulated) == 0 && len(terminal) == 0 {
		return nil
	}
	out := make(map[string]any, len(accumulated)+len(terminal))
	maps.Copy(out, accumulated)
	maps.Copy(out, terminal)
	return out
}

// dispatchCallback routes a reverse call frame to the appropriate contract.HarnessCallbacks method.
func dispatchCallback(ctx context.Context, cb contract.HarnessCallbacks, meta runMeta, call map[string]any) ReplyPayload {
	// Reject reverse calls cleanly when the caller provided no callback handler.
	if cb == nil {
		return errorReply("unavailable", "harness callbacks are not configured")
	}
	op, _ := call["op"].(string)
	// Dispatch by documented LoopProtocol v1 callback operation name.
	switch op {
	case "tool.call":
		return callToolCallback(ctx, cb, meta, call)
	case "approval.request":
		return callApprovalCallback(ctx, cb, meta, call)
	case "client_tool.request":
		return callClientToolCallback(ctx, cb, meta, call)
	case "state.get":
		return callStateGetCallback(ctx, cb, meta, call)
	case "journal.get":
		return callJournalGetCallback(ctx, cb, meta, call)
	case "journal.put":
		return callJournalPutCallback(ctx, cb, meta, call)
	default:
		return errorReply("unsupported", fmt.Sprintf("unsupported callback operation %q", op))
	}
}

// callToolCallback executes a Fused-owned tool callback and formats its reply frame.
func callToolCallback(ctx context.Context, cb contract.HarnessCallbacks, meta runMeta, call map[string]any) ReplyPayload {
	sessionID, err := effectiveSessionID(call, meta)
	// Reject cross-session callback overrides before invoking any tool.
	if err != nil {
		return errorReply("forbidden", err.Error())
	}
	name := stringField(call, "name")
	callID := stringField(call, "call_id")
	input := mapField(call, "input")
	res, err := cb.CallTool(ctx, contract.ToolCallRequest{
		InvocationID: meta.RunID,
		CallID:       callID,
		SessionID:    sessionID,
		Name:         name,
		Input:        input,
		Principal:    meta.Principal,
	})
	// Propagate transport or executor errors as structured tool_error replies.
	if err != nil {
		return errorReply("tool_error", err.Error())
	}
	// Honor explicit tool-level error flag even when Go error is nil.
	if res.IsErr {
		msg := res.Error
		if msg == "" {
			msg = "tool execution failed"
		}
		return errorReply("tool_error", msg)
	}
	return ReplyPayload{OK: true, Output: res.Output}
}

// callApprovalCallback forwards an approval prompt to contract.HarnessCallbacks.
func callApprovalCallback(ctx context.Context, cb contract.HarnessCallbacks, meta runMeta, call map[string]any) ReplyPayload {
	sessionID, err := effectiveSessionID(call, meta)
	// Reject cross-session callback overrides before requesting approval.
	if err != nil {
		return errorReply("forbidden", err.Error())
	}
	toolName := stringField(call, "tool_name")
	// Accept "name" as fallback if a loop populates name instead of tool_name.
	if toolName == "" {
		toolName = stringField(call, "name")
	}
	decision, err := cb.RequestApproval(ctx, contract.ApprovalRequest{
		SessionID: sessionID,
		RunID:     meta.RunID,
		ToolName:  toolName,
		CallID:    stringField(call, "call_id"),
		Message:   stringField(call, "message"),
		Input:     mapField(call, "input"),
	})
	// Report approval transport failures as structured callback errors.
	if err != nil {
		return errorReply("approval_error", err.Error())
	}
	return ReplyPayload{
		OK:     true,
		Output: map[string]any{"approved": decision.Approved, "reason": decision.Reason},
	}
}

// callClientToolCallback forwards a browser/client-side tool request to contract.HarnessCallbacks.
func callClientToolCallback(ctx context.Context, cb contract.HarnessCallbacks, meta runMeta, call map[string]any) ReplyPayload {
	sessionID, err := effectiveSessionID(call, meta)
	// Reject cross-session callback overrides before invoking client tools.
	if err != nil {
		return errorReply("forbidden", err.Error())
	}
	res, err := cb.RequestClientTool(ctx, contract.ClientToolRequest{
		SessionID: sessionID,
		RunID:     meta.RunID,
		CallID:    stringField(call, "call_id"),
		Name:      stringField(call, "name"),
		Input:     mapField(call, "input"),
	})
	// Surface client tool invocation errors cleanly to the loop.
	if err != nil {
		return errorReply("client_tool_error", err.Error())
	}
	// Honor explicit tool-level error flag even when Go error is nil.
	if res.IsErr {
		return errorReply("client_tool_error", res.Error)
	}
	return ReplyPayload{OK: true, Output: res.Output}
}

// callStateGetCallback reads current session state for the active session.
func callStateGetCallback(ctx context.Context, cb contract.HarnessCallbacks, meta runMeta, call map[string]any) ReplyPayload {
	sessionID, err := effectiveSessionID(call, meta)
	// Reject cross-session state reads before querying the store.
	if err != nil {
		return errorReply("forbidden", err.Error())
	}
	state, err := cb.GetState(ctx, sessionID)
	// Surface store lookup errors rather than silently returning empty state.
	if err != nil {
		return errorReply("state_error", err.Error())
	}
	return ReplyPayload{OK: true, Output: state}
}

// callJournalGetCallback reads a durable journal key for replay-safe side effects.
func callJournalGetCallback(ctx context.Context, cb contract.HarnessCallbacks, meta runMeta, call map[string]any) ReplyPayload {
	sessionID, err := effectiveSessionID(call, meta)
	// Reject cross-session journal reads before querying the store.
	if err != nil {
		return errorReply("forbidden", err.Error())
	}
	val, found, err := cb.GetJournal(ctx, sessionID, stringField(call, "key"))
	// Surface journal storage errors cleanly to the loop.
	if err != nil {
		return errorReply("journal_error", err.Error())
	}
	return ReplyPayload{
		OK:     true,
		Output: map[string]any{"found": found, "value": val},
	}
}

// callJournalPutCallback writes a durable journal entry for the active session.
func callJournalPutCallback(ctx context.Context, cb contract.HarnessCallbacks, meta runMeta, call map[string]any) ReplyPayload {
	sessionID, err := effectiveSessionID(call, meta)
	// Reject cross-session journal writes before mutating durable state.
	if err != nil {
		return errorReply("forbidden", err.Error())
	}
	err = cb.PutJournal(ctx, sessionID, stringField(call, "key"), call["value"])
	// Report persistence failures so loops do not assume durability succeeded.
	if err != nil {
		return errorReply("journal_error", err.Error())
	}
	return ReplyPayload{OK: true, Output: map[string]any{"stored": true}}
}

// defaultRunID falls back to the envelope request id when a caller omits RunID so cancel always correlates.
func defaultRunID(runID string, reqID string) string {
	if runID != "" {
		return runID
	}
	return reqID
}

// effectiveSessionID locks callbacks to the active run session and rejects cross-session overrides.
func effectiveSessionID(call map[string]any, meta runMeta) (string, error) {
	sid := stringField(call, "session_id")
	// Reject explicit session overrides that diverge from the active run's session.
	if sid != "" && meta.SessionID != "" && sid != meta.SessionID {
		return "", fmt.Errorf("callback session_id %q does not match active session %q", sid, meta.SessionID)
	}
	if sid != "" {
		return sid, nil
	}
	return meta.SessionID, nil
}

// stringField extracts a string value from a dynamic JSON map, returning "" when absent or non-string.
func stringField(m map[string]any, key string) string {
	val, _ := m[key].(string)
	return val
}

// mapField extracts a nested object from a dynamic JSON map, returning nil when absent or non-object.
func mapField(m map[string]any, key string) map[string]any {
	val, _ := m[key].(map[string]any)
	return val
}

// errorReply constructs a failed ReplyPayload with the given error code and message.
func errorReply(code string, message string) ReplyPayload {
	return ReplyPayload{
		OK:    false,
		Error: &CallbackError{Code: code, Message: message},
	}
}
