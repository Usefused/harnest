// Package sidecar implements the bidirectional SidecarProtocol v1 NDJSON server for governance and embedded loops.
package sidecar

import (
	"encoding/json"

	"harnest.dev/harnest/internal/agentir"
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

// PackToolSchema describes one tool exposed by active Fused governance packs.
type PackToolSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
}

// PackHelloDetail advertises one loaded pack's filesystem location, packages, and pack.py presence for host SDKs.
type PackHelloDetail struct {
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Dir         string   `json:"dir"`
	Digest      string   `json:"digest"`
	Enforcement string   `json:"enforcement,omitempty"`
	Packages    []string `json:"packages,omitempty"`
	HasPackPy   bool     `json:"has_pack_py,omitempty"`
	WheelsDir   string   `json:"wheels_dir,omitempty"`
}

// HelloResult advertises protocol version, composed pack metadata, and pack-provided tools.
type HelloResult struct {
	Version       int                         `json:"version"`
	CLIVersion    string                      `json:"cli_version,omitempty"`
	HasGovernance bool                        `json:"has_governance"`
	Packs         []agentir.GovernancePackRef `json:"packs,omitempty"`
	PackDetails   []PackHelloDetail           `json:"pack_details,omitempty"`
	PackTools     []PackToolSchema            `json:"pack_tools,omitempty"`
}

// PolicyInvokeRequest carries inputs for policy.before_invoke and policy.after_invoke.
type PolicyInvokeRequest struct {
	Framework string             `json:"framework,omitempty"`
	AgentName string             `json:"agent_name,omitempty"`
	RunID     string             `json:"run_id,omitempty"`
	SessionID string             `json:"session_id,omitempty"`
	Input     any                `json:"input,omitempty"`
	Text      string             `json:"text,omitempty"`
	Output    any                `json:"output,omitempty"`
	Error     string             `json:"error,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
}

// PolicyInvokeReply carries outcomes from policy.before_invoke and policy.after_invoke.
type PolicyInvokeReply struct {
	Decision         string `json:"decision"`
	Reason           string `json:"reason,omitempty"`
	ShortCircuitText string `json:"short_circuit_text,omitempty"`
	RewrittenInput   any    `json:"rewritten_input,omitempty"`
	RewrittenOutput  any    `json:"rewritten_output,omitempty"`
}

// PolicyBeforeToolRequest carries tool call metadata for policy.before_tool evaluation.
type PolicyBeforeToolRequest struct {
	Framework string             `json:"framework,omitempty"`
	AgentName string             `json:"agent_name,omitempty"`
	RunID     string             `json:"run_id,omitempty"`
	SessionID string             `json:"session_id,omitempty"`
	CallID    string             `json:"call_id,omitempty"`
	Tool      string             `json:"tool"`
	Args      map[string]any     `json:"args,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
}

// PolicyBeforeToolReply returns allow, deny, or require_approval alongside optional arg mutations.
type PolicyBeforeToolReply struct {
	Decision       string         `json:"decision"`
	Reason         string         `json:"reason,omitempty"`
	OnDeny         string         `json:"on_deny,omitempty"`
	ApprovalPrompt string         `json:"approval_prompt,omitempty"`
	ModifiedArgs   map[string]any `json:"modified_args,omitempty"`
}

// PolicyAfterToolRequest carries tool execution outputs for audit and redaction hooks.
type PolicyAfterToolRequest struct {
	Framework string             `json:"framework,omitempty"`
	AgentName string             `json:"agent_name,omitempty"`
	RunID     string             `json:"run_id,omitempty"`
	SessionID string             `json:"session_id,omitempty"`
	CallID    string             `json:"call_id,omitempty"`
	Tool      string             `json:"tool"`
	Args      map[string]any     `json:"args,omitempty"`
	Result    any                `json:"result,omitempty"`
	Error     string             `json:"error,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
}

// PolicyAfterToolReply returns optional drop flag and rewritten tool result payload.
type PolicyAfterToolReply struct {
	Drop            bool `json:"drop,omitempty"`
	RewrittenResult any  `json:"rewritten_result,omitempty"`
}

// PolicyBeforeModelRequest carries outbound model details for allowlist, budget, and hook checks.
type PolicyBeforeModelRequest struct {
	Framework string             `json:"framework,omitempty"`
	AgentName string             `json:"agent_name,omitempty"`
	RunID     string             `json:"run_id,omitempty"`
	SessionID string             `json:"session_id,omitempty"`
	Provider  string             `json:"provider,omitempty"`
	Model     string             `json:"model,omitempty"`
	Tools     []string           `json:"tools,omitempty"`
	Principal contract.Principal `json:"principal,omitempty"`
}

// PolicyBeforeModelReply returns decision plus optional model override, hidden tools, and directives.
type PolicyBeforeModelReply struct {
	Decision         string   `json:"decision"`
	Reason           string   `json:"reason,omitempty"`
	ModelOverride    string   `json:"model_override,omitempty"`
	HideTools        []string `json:"hide_tools,omitempty"`
	SystemDirectives []string `json:"system_directives,omitempty"`
}

// PolicyAfterModelRequest carries model response metrics and text for post-model governance checks.
type PolicyAfterModelRequest struct {
	Framework    string             `json:"framework,omitempty"`
	AgentName    string             `json:"agent_name,omitempty"`
	RunID        string             `json:"run_id,omitempty"`
	SessionID    string             `json:"session_id,omitempty"`
	Provider     string             `json:"provider,omitempty"`
	Model        string             `json:"model,omitempty"`
	InputTokens  int                `json:"input_tokens,omitempty"`
	OutputTokens int                `json:"output_tokens,omitempty"`
	Text         string             `json:"text,omitempty"`
	Principal    contract.Principal `json:"principal,omitempty"`
}

// PolicyAfterModelReply returns decision and optional rewritten assistant text.
type PolicyAfterModelReply struct {
	Decision        string `json:"decision"`
	Reason          string `json:"reason,omitempty"`
	RewrittenOutput string `json:"rewritten_output,omitempty"`
}

// PackToolCallRequest invokes a Fused Pack-contributed tool by name.
type PackToolCallRequest struct {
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
