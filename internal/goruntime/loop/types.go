// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"context"
	"fmt"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/lifecycle"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
)

// ErrSuspendPending aliases contract.ErrSuspendPending so callbacks and loop checks share one sentinel error.
var ErrSuspendPending = contract.ErrSuspendPending

// ToolBinding pairs a tool schema, optional output schema, IR options, dynamic authorizer, and runtime executor.
type ToolBinding struct {
	Schema       contract.ToolSchema
	OutputSchema map[string]any
	Options      *agentir.ToolOptionsSpec
	Executor     contract.ToolExecutor
	Authorizer   func(ctx context.Context, principal contract.AgentRuntimePrincipal) error
}

// SubagentBinding wraps a child agent Runnable so it can be invoked as a tool.
type SubagentBinding struct {
	Name        string
	Description string
	Runnable    contract.Runnable
}

// Config configures a native Go turn-loop Agent implementing contract.Runnable.
type Config struct {
	Agent               agentir.AgentSpec
	Model               llm.ModelConfig
	Instruction         string
	LLM                 llm.Client
	Store               contract.SessionStore
	BindCronSession     bool
	Assets              contract.AssetStore
	Callbacks           contract.HarnessCallbacks
	Hooks               contract.HookExecutor
	Telemetry           contract.TelemetryRecorder
	OutputPolicy        *contract.OutputPolicy
	TokenPolicy         *contract.TokenPolicy
	AgentPrincipal      *contract.AgentRuntimePrincipal
	OutputRepairRetries *int
	Skills              *skills.Loader
	SkillSelector       skills.Selector
	Tools               map[string]ToolBinding
	DynamicTools        func(ctx context.Context, principal contract.Principal) map[string]ToolBinding
	Subagents           map[string]SubagentBinding
	CompactionChars     int
	ResolveModelClient  func(provider, model string) (llm.Client, llm.ModelConfig, bool)
	Lifecycle           Lifecycle
}

// defaultOutputRepairRetries bounds structured-output repair attempts when unset on Config.
const defaultOutputRepairRetries = 1

// effectiveOutputRepairRetries returns the configured repair retry budget or defaultOutputRepairRetries.
func effectiveOutputRepairRetries(cfg Config) int {
	// Honor explicit zero to allow callers to disable structured output repair retries.
	if cfg.OutputRepairRetries != nil {
		if *cfg.OutputRepairRetries < 0 {
			return 0
		}
		return *cfg.OutputRepairRetries
	}
	return defaultOutputRepairRetries
}

// effectiveOutputPolicy returns cfg.OutputPolicy when set, or the safe DefaultOutputPolicy otherwise.
func effectiveOutputPolicy(cfg Config) contract.OutputPolicy {
	// Fall back to safe defaults so thinking and raw metadata stay hidden when unset.
	if cfg.OutputPolicy == nil {
		return contract.DefaultOutputPolicy()
	}
	return *cfg.OutputPolicy
}

// subagentSuspendState captures nested subagent continuation identity across parent suspend/resume.
type subagentSuspendState struct {
	Name                string         `json:"name"`
	ChildSessionID      string         `json:"child_session_id,omitempty"`
	ChildContinuationID string         `json:"child_continuation_id,omitempty"`
	ChildState          map[string]any `json:"child_state,omitempty"`
}

// checkpointState captures durable turn-loop state across approval, client-tool, or subagent suspensions.
type checkpointState struct {
	// Loaded separately from storage. Never serialize the entire session into its own checkpoint.
	base             *contract.SessionRecord
	RunID            string                `json:"run_id"`
	SessionID        string                `json:"session_id"`
	UserID           string                `json:"user_id,omitempty"`
	SuspendReason    string                `json:"suspend_reason,omitempty"`
	Step             int                   `json:"step"`
	ModelCalls       int                   `json:"model_calls,omitempty"`
	MaxSteps         int                   `json:"max_steps,omitempty"`
	MaxTokens        int                   `json:"max_tokens,omitempty"`
	InputTokens      int                   `json:"input_tokens,omitempty"`
	TotalTokens      int                   `json:"total_tokens"`
	Messages         []contract.Message    `json:"messages"`
	Transcript       []contract.Message    `json:"transcript,omitempty"`
	ExtraTools       []contract.ToolSchema `json:"extra_tools,omitempty"`
	State            map[string]any        `json:"state,omitempty"`
	ServerState      map[string]any        `json:"server_state,omitempty"`
	Metadata         map[string]any        `json:"metadata,omitempty"`
	StateDelta       map[string]any        `json:"state_delta,omitempty"`
	PendingCalls     []llm.ToolCall        `json:"pending_calls"`
	SuspendIndex     int                   `json:"suspend_index"`
	ArgumentHash     string                `json:"argument_hash,omitempty"`
	MidCallToolState map[string]any        `json:"mid_call_tool_state,omitempty"`
	SubagentSuspend  *subagentSuspendState `json:"subagent_suspend,omitempty"`
	CompletedOuts    []toolOutcome         `json:"completed_outs,omitempty"`
	LastSig          string                `json:"last_sig,omitempty"`
	DoomCount        int                   `json:"doom_count,omitempty"`
	Nudged           bool                  `json:"nudged,omitempty"`
	LoadedSkills     []string              `json:"loaded_skills,omitempty"`
}

// toolOutcome records the execution result and deferred state mutations of a single tool call inside a step batch.
type toolOutcome struct {
	Call             llm.ToolCall            `json:"call"`
	Result           contract.ToolCallResult `json:"result"`
	Err              string                  `json:"err,omitempty"`
	EndRun           bool                    `json:"end_run,omitempty"`
	LoadedSkill      string                  `json:"loaded_skill,omitempty"`
	StateDelta       map[string]any          `json:"state_delta,omitempty"`
	ServerState      map[string]any          `json:"server_state,omitempty"`
	HideTools        []string                `json:"hide_tools,omitempty"`
	SystemDirectives []string                `json:"system_directives,omitempty"`
	SubagentSuspend  *subagentSuspendState   `json:"subagent_suspend,omitempty"`
}

// turnState holds mutable execution state across steps of one Run or Resume invocation.
type turnState struct {
	scheduled            bool
	base                 *contract.SessionRecord
	start                int
	runID                string
	sessionID            string
	principal            contract.Principal
	agentPrincipal       *contract.AgentRuntimePrincipal
	step                 int
	maxSteps             int
	maxTokens            int
	inputTokens          int
	totalTokens          int
	tokenState           *contract.TokenBudgetState
	lastModel            string
	lastProvider         string
	lastFinishReason     string
	outputRepairAttempts int
	messages             []contract.Message
	// Indexed by position in the append-only message window, never by an untrusted tool call ID.
	modelContent     map[int][]contract.ContentPart
	pendingMessages  []contract.Message
	transcript       []contract.Message
	state            map[string]any
	serverState      map[string]any
	metadata         map[string]any
	stateDelta       map[string]any
	loadedSkills     map[string]struct{}
	doom             doomTracker
	emit             contract.EmitFunc
	baseInstr        string
	tools            []contract.ToolSchema
	toolBindings     map[string]ToolBinding
	extraTools       []contract.ToolSchema
	stepHiddenTools  map[string]bool
	stepAllowedTools map[string]bool
	pendingFinish    *contract.RunResult
	pendingOutput    any
	hasPendingOutput bool
	// Notes and summaries are rebuilt for each run and never checkpointed.
	memoryNotes   string
	summary       lifecycle.SavedSummary
	summaryLoaded bool
	summaryFailed bool
	savedMessages int
	resumed       bool
}

// resolveTools returns live dynamic tool bindings when configured, or static cfg.Tools otherwise.
func (cfg Config) resolveTools(ctx context.Context, principal contract.Principal) map[string]ToolBinding {
	// Skip dynamic resolution when no OAuth/dynamic tool provider is registered.
	if cfg.DynamicTools == nil {
		return cfg.Tools
	}
	dyn := cfg.DynamicTools(ctx, principal)
	// Fall back to static tools when the dynamic resolver returned an empty map.
	if len(dyn) == 0 {
		return cfg.Tools
	}
	return dyn
}

// lookupTool fetches the active ToolBinding for name from per-turn bindings before falling back to cfg.Tools.
func (s *turnState) lookupTool(cfg Config, name string) (ToolBinding, bool) {
	// Prefer per-turn resolved bindings so lazily discovered OAuth MCP tools are immediately executable.
	if s != nil && s.toolBindings != nil {
		b, ok := s.toolBindings[name]
		return b, ok
	}
	b, ok := cfg.Tools[name]
	return b, ok
}

// appendMessage appends a message to both the active LLM prompt window and the full persisted transcript.
func (s *turnState) appendMessage(msg contract.Message) {
	msg.RunID = s.runID
	s.messages = append(s.messages, msg)
	s.transcript = append(s.transcript, msg)
}

// markRequest labels the message that opened this run. Labels sent by the caller are dropped.
func (s *turnState) markRequest(scheduled bool) {
	for i := s.start; i < len(s.transcript); i++ {
		s.transcript[i].RunID, s.transcript[i].Scheduled = "", false
	}
	// Earlier input messages are history the caller supplied, not this run's request.
	if len(s.transcript) > s.start {
		request := &s.transcript[len(s.transcript)-1]
		request.RunID, request.Scheduled = s.runID, scheduled
	}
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
