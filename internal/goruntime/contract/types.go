// Package contract defines the shared execution interfaces and canonical turn types for the Go native runtime.
package contract

import (
	"context"
	"errors"
)

// ErrSuspendPending signals that an approval or client-tool callback must suspend execution for async resume.
var ErrSuspendPending = errors.New("suspend pending")

// Status represents the terminal outcome of a Runnable turn.
type Status string

const (
	// StatusDone indicates the run completed normally with final output.
	StatusDone Status = "done"
	// StatusSuspended indicates execution paused pending approval, client tool, or signal resume.
	StatusSuspended Status = "suspend"
	// StatusFailed indicates execution ended with an error.
	StatusFailed Status = "failed"
)

// Principal identifies the authenticated caller and custom claims.
type Principal struct {
	UserID string         `json:"user_id,omitempty"`
	Claims map[string]any `json:"claims,omitempty"`
}

// ContentPart represents a typed segment inside a message.
type ContentPart struct {
	Type string         `json:"type"`
	Text string         `json:"text,omitempty"`
	Data map[string]any `json:"data,omitempty"`
}

// Message represents one conversation turn item in canonical IR/runtime shape.
type Message struct {
	Role       string        `json:"role"`
	Name       string        `json:"name,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Content    []ContentPart `json:"content"`
}

// Budget specifies step and token safety caps for an invocation.
type Budget struct {
	MaxSteps  int `json:"max_steps,omitempty"`
	MaxTokens int `json:"max_tokens,omitempty"`
}

// ToolSchema describes a tool exposed to a model or external loop.
type ToolSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
}

// RunRequest carries inputs and context for starting an execution turn.
type RunRequest struct {
	RunID      string         `json:"run_id"`
	SessionID  string         `json:"session_id"`
	Input      any            `json:"input"`
	Messages   []Message      `json:"messages,omitempty"`
	State      map[string]any `json:"state,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	Tools      []ToolSchema   `json:"tools,omitempty"`
	Budget     Budget         `json:"budget,omitempty"`
	Principal  Principal      `json:"principal,omitempty"`
	DeadlineMs int64          `json:"deadline_ms,omitempty"`
}

// ResumeRequest resumes a previously suspended invocation.
type ResumeRequest struct {
	RunID          string         `json:"run_id"`
	SessionID      string         `json:"session_id"`
	ContinuationID string         `json:"continuation_id"`
	Reason         string         `json:"reason"`
	State          map[string]any `json:"state,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	Tools          []ToolSchema   `json:"tools,omitempty"`
	Principal      Principal      `json:"principal,omitempty"`
}

// StreamEvent carries incremental output or status events emitted during a turn.
type StreamEvent struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data,omitempty"`
}

// SuspendInfo describes why an execution turn paused and how to resume it.
type SuspendInfo struct {
	Reason         string         `json:"reason"`
	ContinuationID string         `json:"continuation_id"`
	Message        string         `json:"message,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	State          map[string]any `json:"state,omitempty"`
}

// RunResult holds the terminal outcome, accumulated state delta, and usage counts of a turn.
type RunResult struct {
	Status       Status         `json:"status"`
	Text         string         `json:"text,omitempty"`
	Output       any            `json:"output,omitempty"`
	StateDelta   map[string]any `json:"state_delta,omitempty"`
	Suspend      *SuspendInfo   `json:"suspend,omitempty"`
	ErrorCode    string         `json:"error_code,omitempty"`
	ErrorMessage string         `json:"error_message,omitempty"`
	Retryable    bool           `json:"retryable,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
}

// EmitFunc delivers canonical streaming events from a Runnable back to callers.
type EmitFunc func(StreamEvent)

// Runnable is implemented uniformly by the native Go loop, graph engine, and LoopProtocol clients.
type Runnable interface {
	Run(ctx context.Context, req RunRequest, emit EmitFunc) (RunResult, error)
	Resume(ctx context.Context, req ResumeRequest, emit EmitFunc) (RunResult, error)
}

// ToolCallRequest describes an invocation of a named tool runtime (Go, WASM, Python unit, MCP, or subagent).
type ToolCallRequest struct {
	InvocationID string         `json:"invocation_id"`
	CallID       string         `json:"call_id"`
	SessionID    string         `json:"session_id,omitempty"`
	Name         string         `json:"name"`
	Input        map[string]any `json:"input"`
	Principal    Principal      `json:"principal,omitempty"`
}

// ToolCallResult captures the output or structured error returned by a tool runtime.
type ToolCallResult struct {
	Output any    `json:"output,omitempty"`
	IsErr  bool   `json:"is_error,omitempty"`
	Error  string `json:"error,omitempty"`
}

// ToolExecutor dispatches a tool call to its backing runtime.
type ToolExecutor interface {
	Execute(ctx context.Context, call ToolCallRequest) (ToolCallResult, error)
}

// ApprovalRequest pauses for human confirmation before continuing sensitive tool execution.
type ApprovalRequest struct {
	SessionID string         `json:"session_id"`
	RunID     string         `json:"run_id"`
	ToolName  string         `json:"tool_name"`
	CallID    string         `json:"call_id"`
	Message   string         `json:"message"`
	Input     map[string]any `json:"input,omitempty"`
}

// ApprovalDecision records the human approval outcome.
type ApprovalDecision struct {
	Approved bool   `json:"approved"`
	Reason   string `json:"reason,omitempty"`
}

// ClientToolRequest requests execution of a tool hosted in the client/browser session.
type ClientToolRequest struct {
	SessionID string         `json:"session_id"`
	RunID     string         `json:"run_id"`
	CallID    string         `json:"call_id"`
	Name      string         `json:"name"`
	Input     map[string]any `json:"input,omitempty"`
}

// HarnessCallbacks exposes Harnest tools, approvals, state, and durable journals to loops.
type HarnessCallbacks interface {
	CallTool(ctx context.Context, req ToolCallRequest) (ToolCallResult, error)
	RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
	RequestClientTool(ctx context.Context, req ClientToolRequest) (ToolCallResult, error)
	GetState(ctx context.Context, sessionID string) (map[string]any, error)
	GetJournal(ctx context.Context, sessionID string, key string) (any, bool, error)
	PutJournal(ctx context.Context, sessionID string, key string, value any) error
}

// SessionRecord stores durable messages, server state, and pending continuation snapshots.
type SessionRecord struct {
	ID         string         `json:"id"`
	UserID     string         `json:"user_id,omitempty"`
	Messages   []Message      `json:"messages"`
	State      map[string]any `json:"state"`
	Checkpoint *SuspendInfo   `json:"checkpoint,omitempty"`
}

// SessionStore persists and retrieves conversation state across Memory, Postgres, and Redis backends.
type SessionStore interface {
	GetSession(ctx context.Context, sessionID string) (*SessionRecord, error)
	PutSession(ctx context.Context, rec *SessionRecord) error
	DeleteSession(ctx context.Context, sessionID string) error
	ListSessions(ctx context.Context, userID string) ([]*SessionRecord, error)
	GetJournal(ctx context.Context, sessionID string, key string) (any, bool, error)
	PutJournal(ctx context.Context, sessionID string, key string, value any) error
}
