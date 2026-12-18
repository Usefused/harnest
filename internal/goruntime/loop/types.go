// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"context"
	"fmt"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
)

// ErrSuspendPending aliases contract.ErrSuspendPending so callbacks and loop checks share one sentinel error.
var ErrSuspendPending = contract.ErrSuspendPending

// ToolBinding pairs a tool schema and IR options with its runtime executor.
type ToolBinding struct {
	Schema   contract.ToolSchema
	Options  *agentir.ToolOptionsSpec
	Executor contract.ToolExecutor
}

// SubagentBinding wraps a child agent Runnable so it can be invoked as a tool.
type SubagentBinding struct {
	Name        string
	Description string
	Runnable    contract.Runnable
}

// Config configures a native Go turn-loop Agent implementing contract.Runnable.
type Config struct {
	Agent           agentir.AgentSpec
	Model           llm.ModelConfig
	Instruction     string
	LLM             llm.Client
	Store           contract.SessionStore
	Callbacks       contract.HarnessCallbacks
	Skills          *skills.Loader
	Tools           map[string]ToolBinding
	Subagents       map[string]SubagentBinding
	CompactionChars int
}

// checkpointState captures durable turn-loop state across approval or client-tool suspensions.
type checkpointState struct {
	RunID         string                `json:"run_id"`
	SessionID     string                `json:"session_id"`
	UserID        string                `json:"user_id,omitempty"`
	SuspendReason string                `json:"suspend_reason,omitempty"`
	Step          int                   `json:"step"`
	MaxSteps      int                   `json:"max_steps,omitempty"`
	MaxTokens     int                   `json:"max_tokens,omitempty"`
	TotalTokens   int                   `json:"total_tokens"`
	Messages      []contract.Message    `json:"messages"`
	Transcript    []contract.Message    `json:"transcript,omitempty"`
	ExtraTools    []contract.ToolSchema `json:"extra_tools,omitempty"`
	State         map[string]any        `json:"state,omitempty"`
	StateDelta    map[string]any        `json:"state_delta,omitempty"`
	PendingCalls  []llm.ToolCall        `json:"pending_calls"`
	SuspendIndex  int                   `json:"suspend_index"`
	CompletedOuts []toolOutcome         `json:"completed_outs,omitempty"`
	LastSig       string                `json:"last_sig,omitempty"`
	DoomCount     int                   `json:"doom_count,omitempty"`
	Nudged        bool                  `json:"nudged,omitempty"`
	LoadedSkills  []string              `json:"loaded_skills,omitempty"`
}

// toolOutcome records the execution result and deferred state mutations of a single tool call inside a step batch.
type toolOutcome struct {
	Call        llm.ToolCall            `json:"call"`
	Result      contract.ToolCallResult `json:"result"`
	Err         string                  `json:"err,omitempty"`
	LoadedSkill string                  `json:"loaded_skill,omitempty"`
	StateDelta  map[string]any          `json:"state_delta,omitempty"`
}

// turnState holds mutable execution state across steps of one Run or Resume invocation.
type turnState struct {
	runID        string
	sessionID    string
	principal    contract.Principal
	step         int
	maxSteps     int
	maxTokens    int
	totalTokens  int
	messages     []contract.Message
	transcript   []contract.Message
	state        map[string]any
	stateDelta   map[string]any
	loadedSkills map[string]struct{}
	doom         doomTracker
	emit         contract.EmitFunc
	baseInstr    string
	tools        []contract.ToolSchema
	extraTools   []contract.ToolSchema
}

// appendMessage appends a message to both the active LLM prompt window and the full persisted transcript.
func (s *turnState) appendMessage(msg contract.Message) {
	s.messages = append(s.messages, msg)
	s.transcript = append(s.transcript, msg)
}

// doomTracker counts consecutive identical failing tool calls to prevent infinite retry loops.
type doomTracker struct {
	threshold int
	lastSig   string
	count     int
	nudged    bool
}

// emitEvent delivers a StreamEvent when the caller supplied a non-nil emitter.
func emitEvent(emit contract.EmitFunc, evType string, data map[string]any) {
	// Skip emission safely when running non-streaming invocations without an observer.
	if emit == nil {
		return
	}
	emit(contract.StreamEvent{Type: evType, Data: data})
}

// buildToolCallPart creates a canonical assistant tool_call ContentPart.
func buildToolCallPart(tc llm.ToolCall) contract.ContentPart {
	return contract.ContentPart{
		Type: "tool_call",
		Data: map[string]any{
			"id":        tc.ID,
			"name":      tc.Name,
			"arguments": tc.Arguments,
		},
	}
}

// newFailedResult builds a standardized failed RunResult with optional retryability.
func newFailedResult(code, message string, delta map[string]any) contract.RunResult {
	return contract.RunResult{
		Status:       contract.StatusFailed,
		ErrorCode:    code,
		ErrorMessage: message,
		StateDelta:   delta,
	}
}

// validateConfig ensures mandatory Agent dependencies are present before execution.
func validateConfig(cfg Config) error {
	// Reject agents missing an LLM client because turn execution cannot proceed.
	if cfg.LLM == nil {
		return fmt.Errorf("agent %q requires an llm.Client", cfg.Agent.Name)
	}
	return nil
}

// effectiveMaxSteps resolves the step cap from request budget, agent spec, or safe default.
func effectiveMaxSteps(req contract.RunRequest, spec agentir.AgentSpec) int {
	// Request-level budget overrides agent defaults.
	if req.Budget.MaxSteps > 0 {
		return req.Budget.MaxSteps
	}
	// Agent spec loop config provides the next level of authority.
	if spec.Loop != nil && spec.Loop.MaxSteps != nil && *spec.Loop.MaxSteps > 0 {
		return *spec.Loop.MaxSteps
	}
	return 20
}

// effectiveMaxTokens resolves the token cap from request budget or agent loop config.
func effectiveMaxTokens(req contract.RunRequest, spec agentir.AgentSpec) int {
	// Request-level budget overrides agent defaults.
	if req.Budget.MaxTokens > 0 {
		return req.Budget.MaxTokens
	}
	if spec.Loop != nil && spec.Loop.MaxTokens != nil && *spec.Loop.MaxTokens > 0 {
		return *spec.Loop.MaxTokens
	}
	return 0
}

// effectiveToolConcurrency resolves bounded parallel tool execution limit.
func effectiveToolConcurrency(spec agentir.AgentSpec) int {
	// Respect explicit loop concurrency limit when provided.
	if spec.Loop != nil && spec.Loop.MaxToolConcurrency != nil && *spec.Loop.MaxToolConcurrency > 0 {
		return *spec.Loop.MaxToolConcurrency
	}
	return 4
}

// effectiveDoomThreshold resolves the consecutive identical failing call threshold.
func effectiveDoomThreshold(spec agentir.AgentSpec) int {
	// Respect explicit doom-loop threshold when configured.
	if spec.Loop != nil && spec.Loop.DoomLoopThreshold != nil && *spec.Loop.DoomLoopThreshold > 0 {
		return *spec.Loop.DoomLoopThreshold
	}
	return 3
}

// resolveToolSchemaInput checks whether ctx is cancelled before starting a step.
func checkContext(ctx context.Context) error {
	// Abort turn execution cleanly if caller context expired or was cancelled.
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}
