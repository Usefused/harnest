// Package sidecar implements the bidirectional SidecarProtocol v1 NDJSON server for packs and embedded loops.
package sidecar

import (
	"encoding/json"

	"harnest.dev/harnest/internal/embeddedapp"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/procunit"
)

// ProtocolVersion identifies the SidecarProtocol wire version spoken over stdin/stdout NDJSON.
const ProtocolVersion = 1

// Envelope carries one NDJSON frame in either direction between the host process and the Go sidecar.
type Envelope struct {
	V      int             `json:"v"`
	ID     string          `json:"id,omitempty"`
	Op     string          `json:"op,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result any             `json:"result,omitempty"`
	Error  *RPCError       `json:"error,omitempty"`
	Event  *EventFrame     `json:"event,omitempty"`
	Call   *ReverseCall    `json:"call,omitempty"`
	Reply  *ReverseReply   `json:"reply,omitempty"`
}

// RPCError describes a structured failure returned for a sidecar request.
type RPCError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// EventFrame carries one live streaming event emitted while executing loop.run or loop.resume.
type EventFrame struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data,omitempty"`
}

// ReverseCall invokes a host-owned in-memory unit closure (@tool, @task, @cron, or @lifecycle hook).
type ReverseCall struct {
	Op      string         `json:"op"`
	Unit    string         `json:"unit"`
	Kind    string         `json:"kind"`
	Input   map[string]any `json:"input,omitempty"`
	Context map[string]any `json:"context,omitempty"`
}

// ReverseReply carries the host outcome for an outbound ReverseCall.
type ReverseReply struct {
	OK        bool            `json:"ok"`
	Output    any             `json:"output,omitempty"`
	Effects   json.RawMessage `json:"effects,omitempty"`
	Suspended *SuspendFrame   `json:"suspended,omitempty"`
	Error     *ReverseError   `json:"error,omitempty"`
}

// SuspendFrame conveys a mid-call suspension raised by an embedded host unit.
type SuspendFrame struct {
	Message string         `json:"message,omitempty"`
	State   map[string]any `json:"state,omitempty"`
}

// ReverseError describes an error returned by an embedded host unit invocation.
type ReverseError struct {
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

// HelloResult describes the sidecar and, for a company CLI, the pack inside it.
type HelloResult struct {
	Version    int         `json:"version"`
	CLIVersion string      `json:"cli_version,omitempty"`
	Pack       *PackDetail `json:"pack,omitempty"`
}

// PackDetail is what an ADK or LangGraph app receives from the original agent.
type PackDetail struct {
	Name         string                `json:"name"`
	Version      string                `json:"version"`
	Command      string                `json:"command"`
	Instructions string                `json:"instructions,omitempty"`
	Tools        []contract.ToolSchema `json:"tools,omitempty"`
	// HoldsAnswers is true when hooks check the finished answer, so the app must not stream it earlier.
	HoldsAnswers bool `json:"holds_answers,omitempty"`
	// PythonProject is the original's pyproject.toml, whose packages its Python tools need.
	PythonProject string `json:"python_project,omitempty"`
}

// PolicyRequest reports one step of a turn to the pack's rules and hooks. Each step fills in the fields it has.
type PolicyRequest struct {
	Framework string             `json:"framework,omitempty"`
	AgentName string             `json:"agent_name,omitempty"`
	RunID     string             `json:"run_id,omitempty"`
	SessionID string             `json:"session_id,omitempty"`
	CallID    string             `json:"call_id,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
	Error     string             `json:"error,omitempty"`

	Input any    `json:"input,omitempty"`
	Text  string `json:"text,omitempty"`

	Tool   string         `json:"tool,omitempty"`
	Args   map[string]any `json:"args,omitempty"`
	Result any            `json:"result,omitempty"`

	Provider     string   `json:"provider,omitempty"`
	Model        string   `json:"model,omitempty"`
	Tools        []string `json:"tools,omitempty"`
	Messages     []any    `json:"messages,omitempty"`
	InputTokens  int      `json:"input_tokens,omitempty"`
	OutputTokens int      `json:"output_tokens,omitempty"`
	ToolCalls    int      `json:"tool_calls,omitempty"`
}

// PolicyReply says whether the step may continue and what changes.
type PolicyReply struct {
	Decision       string `json:"decision"`
	Reason         string `json:"reason,omitempty"`
	OnDeny         string `json:"on_deny,omitempty"`
	ApprovalPrompt string `json:"approval_prompt,omitempty"`
	// Input replaces the user's message or the tool's arguments.
	Input any `json:"input,omitempty"`
	// Output replaces the answer or the tool's result. Before a step, it is used instead of running the step.
	Output        any      `json:"output,omitempty"`
	ModelOverride string   `json:"model_override,omitempty"`
	HideTools     []string `json:"hide_tools,omitempty"`
	// AllowedTools is null when every tool may be used.
	AllowedTools     []string `json:"allowed_tools"`
	SystemDirectives []string `json:"system_directives,omitempty"`
}

// PackToolCall runs one of the pack's tools.
type PackToolCall struct {
	Name      string             `json:"name"`
	Args      map[string]any     `json:"args,omitempty"`
	RunID     string             `json:"run_id,omitempty"`
	SessionID string             `json:"session_id,omitempty"`
	CallID    string             `json:"call_id,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
}

// LoopInitRequest compiles a host-supplied describe.app manifest and unit descriptors into a live Runtime.
type LoopInitRequest struct {
	Workspace embeddedapp.Workspace     `json:"workspace,omitempty"`
	Bundle    string                    `json:"bundle,omitempty"`
	Pack      string                    `json:"pack,omitempty"`
	App       json.RawMessage           `json:"app"`
	Units     []procunit.UnitDescriptor `json:"units,omitempty"`
	BaseDir   string                    `json:"base_dir,omitempty"`
}

// LoopRunRequest starts one embedded Harnest Loop turn.
type LoopRunRequest struct {
	Format    string             `json:"format,omitempty"`
	State     map[string]any     `json:"state,omitempty"`
	Metadata  map[string]any     `json:"metadata,omitempty"`
	RunID     string             `json:"run_id,omitempty"`
	SessionID string             `json:"session_id,omitempty"`
	Input     any                `json:"input"`
	Stream    bool               `json:"stream,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
}

// LoopResumeRequest resumes a previously suspended embedded Harnest Loop turn.
type LoopResumeRequest struct {
	RunID          string             `json:"run_id,omitempty"`
	SessionID      string             `json:"session_id,omitempty"`
	ContinuationID string             `json:"continuation_id"`
	Reason         string             `json:"reason,omitempty"`
	Approved       *bool              `json:"approved,omitempty"`
	State          map[string]any     `json:"state,omitempty"`
	Payload        map[string]any     `json:"payload,omitempty"`
	Stream         bool               `json:"stream,omitempty"`
	Principal      contract.Principal `json:"principal,omitempty"`
}

// LoopCancelRequest cancels an in-flight embedded Harnest Loop turn.
type LoopCancelRequest struct {
	RunID string `json:"run_id"`
}

// LoopHostCallRequest proxies a protocol v1 Ctx host helper call (state, memory, journal, credentials) into Go goruntime.
type LoopHostCallRequest struct {
	RunID     string             `json:"run_id,omitempty"`
	CallID    string             `json:"call_id,omitempty"`
	SessionID string             `json:"session_id,omitempty"`
	Op        string             `json:"op"`
	Args      map[string]any     `json:"args,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
}

// LoopHostCallReply returns either a successful host op value or a structured HostError kind/message.
type LoopHostCallReply struct {
	OK           bool   `json:"ok"`
	Value        any    `json:"value,omitempty"`
	ErrorKind    string `json:"error_kind,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}
