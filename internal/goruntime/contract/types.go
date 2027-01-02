// Package contract defines the shared execution interfaces and canonical turn types for the Go native runtime.
package contract

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
)

// ErrSuspendPending signals that an approval or client-tool callback must suspend execution for async resume.
var ErrSuspendPending = errors.New("suspend pending")

// ErrDropEvent signals that an on_event hook chose to omit an emitted streaming event.
var ErrDropEvent = errors.New("drop event")

// ErrInvalidCursor signals that a pagination cursor cannot be parsed by a store backend.
var ErrInvalidCursor = errors.New("invalid cursor")

// ActiveRunTracker records tool invocations executed during an active turn for outcome observation callbacks.
type ActiveRunTracker struct {
	mu           sync.Mutex
	InvocationID string
	Tools        []string
}

// RecordTool appends a completed tool name to the active turn tracker safely across parallel tool goroutines.
func (t *ActiveRunTracker) RecordTool(name string) {
	// Ignore nil trackers or blank tool names so callbacks remain safe outside turn loops.
	if t == nil {
		return
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return
	}
	t.mu.Lock()
	t.Tools = append(t.Tools, trimmed)
	t.mu.Unlock()
}

// Snapshot returns the invocation ID and a copied slice of recorded tool names.
func (t *ActiveRunTracker) Snapshot() (string, []string) {
	// Return empty defaults when no tracker is attached to context.
	if t == nil {
		return "", nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := append([]string(nil), t.Tools...)
	return t.InvocationID, cp
}

// activeRunTrackerContextKey is the unexported context key carrying the turn ActiveRunTracker.
type activeRunTrackerContextKey struct{}

// WithActiveRunTracker returns a derived context carrying tracker for downstream tool/unit callbacks.
func WithActiveRunTracker(ctx context.Context, tr *ActiveRunTracker) context.Context {
	return context.WithValue(ctx, activeRunTrackerContextKey{}, tr)
}

// ActiveRunTrackerFromContext extracts the active turn tracker from ctx, or nil when absent.
func ActiveRunTrackerFromContext(ctx context.Context) *ActiveRunTracker {
	// Guard against nil contexts passed by unit tests or background hooks.
	if ctx == nil {
		return nil
	}
	tr, _ := ctx.Value(activeRunTrackerContextKey{}).(*ActiveRunTracker)
	return tr
}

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

// Principal identifies the authenticated caller, custom claims, and ephemeral credentials.
type Principal struct {
	UserID      string            `json:"user_id,omitempty"`
	Claims      map[string]any    `json:"claims,omitempty"`
	Credentials map[string]string `json:"-"`
}

// AgentRuntimePrincipal identifies the runtime agent identity and its granted permissions,
// kept distinct from caller authentication principals so HTTP and agent privileges never conflate.
type AgentRuntimePrincipal struct {
	Subject     string         `json:"subject,omitempty"`
	Permissions []string       `json:"permissions,omitempty"`
	Scopes      []string       `json:"scopes,omitempty"`
	Claims      map[string]any `json:"claims,omitempty"`
}

// HasPermission reports whether the agent runtime principal explicitly grants perm.
func (p AgentRuntimePrincipal) HasPermission(perm string) bool {
	target := strings.TrimSpace(perm)
	// Reject blank permission names so empty strings never accidentally match.
	if target == "" {
		return false
	}
	for _, granted := range p.Permissions {
		// Require an exact trimmed match to avoid implicit wildcard escalation.
		if strings.TrimSpace(granted) == target {
			return true
		}
	}
	return false
}

// callerPrincipalContextKey is the unexported context key carrying the active caller Principal.
type callerPrincipalContextKey struct{}

// WithPrincipal returns a derived context carrying the active caller Principal for scoped host callbacks.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, callerPrincipalContextKey{}, p)
}

// PrincipalFromContext returns the active caller Principal stored on ctx, or an empty Principal when absent.
func PrincipalFromContext(ctx context.Context) Principal {
	// Return zero value safely when callers pass a nil context.
	if ctx == nil {
		return Principal{}
	}
	if p, ok := ctx.Value(callerPrincipalContextKey{}).(Principal); ok {
		return p
	}
	return Principal{}
}

// agentPrincipalContextKey is the unexported context key carrying an active AgentRuntimePrincipal.
type agentPrincipalContextKey struct{}

// WithAgentPrincipal returns a derived context carrying a copy of p as the active AgentRuntimePrincipal.
// Passing nil explicitly clears any inherited principal so callers cannot retain stale runtime grants.
func WithAgentPrincipal(ctx context.Context, p *AgentRuntimePrincipal) context.Context {
	// Store a typed nil pointer when clearing so parent context values are shadowed.
	if p == nil {
		return context.WithValue(ctx, agentPrincipalContextKey{}, (*AgentRuntimePrincipal)(nil))
	}
	cp := cloneAgentRuntimePrincipal(*p)
	return context.WithValue(ctx, agentPrincipalContextKey{}, &cp)
}

// AgentPrincipalFromContext returns a copy of the active AgentRuntimePrincipal stored on ctx, or nil when absent.
func AgentPrincipalFromContext(ctx context.Context) *AgentRuntimePrincipal {
	// Return nil safely when callers pass a nil context.
	if ctx == nil {
		return nil
	}
	p, ok := ctx.Value(agentPrincipalContextKey{}).(*AgentRuntimePrincipal)
	// Treat missing or explicitly cleared principals as absent.
	if !ok || p == nil {
		return nil
	}
	cp := cloneAgentRuntimePrincipal(*p)
	return &cp
}

// cloneAgentRuntimePrincipal copies slices and claims maps so callers cannot mutate shared context principals.
func cloneAgentRuntimePrincipal(src AgentRuntimePrincipal) AgentRuntimePrincipal {
	cp := AgentRuntimePrincipal{Subject: src.Subject}
	// Preserve nil vs populated slices while preventing external slice aliasing.
	if src.Permissions != nil {
		cp.Permissions = append([]string(nil), src.Permissions...)
	}
	if src.Scopes != nil {
		cp.Scopes = append([]string(nil), src.Scopes...)
	}
	if src.Claims != nil {
		cp.Claims = make(map[string]any, len(src.Claims))
		for k, v := range src.Claims {
			cp.Claims[k] = v
		}
	}
	return cp
}

// RedactedCredentialValue is emitted whenever a Credential is formatted or encoded to JSON.
const RedactedCredentialValue = "[REDACTED]"

// Credential wraps a raw secret string so logging, formatting, and JSON marshaling emit "[REDACTED]".
type Credential struct {
	value string
}

// NewCredential constructs an opaque Credential wrapping the supplied raw secret.
func NewCredential(raw string) Credential {
	return Credential{value: raw}
}

// Reveal returns the underlying raw secret for intentional use at an authorized boundary.
func (c Credential) Reveal() string {
	return c.value
}

// String always returns "[REDACTED]" so fmt verbs never leak the raw secret.
func (c Credential) String() string {
	return RedactedCredentialValue
}

// GoString always returns "[REDACTED]" so %#v formatting never leaks the raw secret.
func (c Credential) GoString() string {
	return RedactedCredentialValue
}

// MarshalJSON encodes the credential as the JSON string "[REDACTED]".
func (c Credential) MarshalJSON() ([]byte, error) {
	return json.Marshal(RedactedCredentialValue)
}

// ContentPart represents a typed text, multimodal, data, or asset reference segment inside a message.
type ContentPart struct {
	Type      string         `json:"type"`
	Text      string         `json:"text,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
	MimeType  string         `json:"mime_type,omitempty"`
	Base64    string         `json:"base64,omitempty"`
	URL       string         `json:"url,omitempty"`
	AssetID   string         `json:"asset_id,omitempty"`
	Filename  string         `json:"filename,omitempty"`
	SizeBytes int64          `json:"size_bytes,omitempty"`
}

// Message represents one conversation turn item in canonical IR/runtime shape.
type Message struct {
	Role       string        `json:"role"`
	Name       string        `json:"name,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Content    []ContentPart `json:"content"`
	// IsError marks the result of a tool call that failed.
	IsError bool `json:"is_error,omitempty"`
	// RunID names the run that added the message, so background work can find one run in a session.
	RunID string `json:"run_id,omitempty"`
	// Scheduled marks a prompt that a schedule sent, so nothing mistakes it for the user's own words.
	Scheduled bool `json:"scheduled,omitempty"`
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
	// Scheduled turns must still belong to the original session when history is read.
	CronOwner *CronOwner `json:"-"`
	RunID     string     `json:"run_id"`
	SessionID string     `json:"session_id"`
	Input     any        `json:"input"`
	// ModelInput is private to model steps in the current invocation. Input is the safe projection.
	ModelInput []ContentPart  `json:"-"`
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
	// SessionHandled prevents a transport from reapplying a native commit after deletion.
	SessionHandled bool           `json:"-"`
	RunID          string         `json:"run_id,omitempty"`
	SessionID      string         `json:"session_id,omitempty"`
	Status         Status         `json:"status"`
	Text           string         `json:"text,omitempty"`
	Output         any            `json:"output,omitempty"`
	StateDelta     map[string]any `json:"state_delta,omitempty"`
	Suspend        *SuspendInfo   `json:"suspend,omitempty"`
	ErrorCode      string         `json:"error_code,omitempty"`
	ErrorMessage   string         `json:"error_message,omitempty"`
	Retryable      bool           `json:"retryable,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
}

// EmitFunc delivers canonical streaming events from a Runnable back to callers.
type EmitFunc func(StreamEvent)

// Runnable is implemented uniformly by the native Go loop, graph engine, remote A2A, and LoopProtocol clients.
type Runnable interface {
	Run(ctx context.Context, req RunRequest, emit EmitFunc) (RunResult, error)
	Resume(ctx context.Context, req ResumeRequest, emit EmitFunc) (RunResult, error)
}

// CronToolName is the reserved opt-in Loop schedule manager.
const CronToolName = "manage_cron"

// CronCallbackUnit is a private Unit invocation handled only by SDK callback registries.
const CronCallbackUnit = "__harnest_cron_callback__"

// CronWorker routes a private invocation back to the same serving Unit executor.
type CronWorker func(context.Context, ToolCallRequest) (ToolCallResult, error)

// CronCallback is an in-memory handle. No executable code crosses the wire.
type CronCallback struct {
	ID     string
	Worker CronWorker
}

// CronOwner binds a private schedule to one agent and one session lifetime without storing credentials.
type CronOwner struct {
	// A graph unit keeps its isolated worker identity while the graph session owns the job.
	UnitSessionID string    `json:"unit_session_id,omitempty"`
	Managed       bool      `json:"managed,omitempty"`
	UserID        string    `json:"user_id"`
	SessionID     string    `json:"session_id"`
	CreatedAt     time.Time `json:"created_at"`
	AgentID       string    `json:"agent_id"`
}

// WorkerSession returns the original unit scope for handler dispatch and callback cleanup.
func (o CronOwner) WorkerSession() string {
	// Ordinary tools execute directly in their owning session.
	if o.UnitSessionID == "" {
		return o.SessionID
	}
	return o.UnitSessionID
}

// Matches verifies the immutable owner and creation time before executing a saved job.
func (o CronOwner) Matches(rec *SessionRecord) bool {
	return rec != nil && o.SessionID == rec.ID && o.UserID == rec.UserID && o.CreatedAt.Equal(rec.CreatedAt)
}

// DeferTaskEffect captures a background task enqueue requested by a unit or tool.
type DeferTaskEffect struct {
	ReturnOutput bool          `json:"-"`
	TaskRetries  *int          `json:"-"`
	CronCallback *CronCallback `json:"-"`
	// Only the scheduler can supply an owner. Never accept this from wire effects.
	CronOwner *CronOwner     `json:"-"`
	Task      string         `json:"task"`
	Queue     string         `json:"queue,omitempty"`
	Input     map[string]any `json:"input,omitempty"`
	Delay     time.Duration  `json:"delay,omitempty"`
	RunID     string         `json:"run_id,omitempty"`
	CallID    string         `json:"call_id,omitempty"`
}

// ToolEffects bundles deferred side effects emitted by a tool or unit upon completion.
type ToolEffects struct {
	DeferTasks []DeferTaskEffect `json:"tasks,omitempty"`
	UIEvents   []map[string]any  `json:"ui_events,omitempty"`
}

// ToolCallRequest describes an invocation of a named tool runtime (Go, WASM, Python unit, MCP, or subagent).
type ToolCallRequest struct {
	// Only the invoking model provider can emit deltas for its stream.
	ModelEmit EmitFunc `json:"-"`
	// Bound by the receiving adapter only when the Unit worker can retain callbacks.
	CronWorker   CronWorker     `json:"-"`
	InvocationID string         `json:"invocation_id"`
	CallID       string         `json:"call_id"`
	SessionID    string         `json:"session_id,omitempty"`
	Name         string         `json:"name"`
	Input        map[string]any `json:"input"`
	Principal    Principal      `json:"principal,omitempty"`
}

// ToolCallResult captures the output, error, effects, or mid-call suspension returned by a tool runtime.
type ToolCallResult struct {
	Output  any          `json:"output,omitempty"`
	IsErr   bool         `json:"is_error,omitempty"`
	Error   string       `json:"error,omitempty"`
	Effects *ToolEffects `json:"effects,omitempty"`
	Suspend *SuspendInfo `json:"suspend,omitempty"`
}

// ToolExecutor dispatches a tool call to its backing runtime.
type ToolExecutor interface {
	Execute(ctx context.Context, call ToolCallRequest) (ToolCallResult, error)
}

// ResumableToolExecutor extends ToolExecutor for units that support mid-call approval suspension and OnResume.
type ResumableToolExecutor interface {
	ToolExecutor
	Resume(ctx context.Context, call ToolCallRequest, approved bool, reason string, state map[string]any) (ToolCallResult, error)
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

// SandboxFile carries a single base64-encoded file staged into or emitted from a sandbox run.
type SandboxFile struct {
	Name          string `json:"name"`
	ContentBase64 string `json:"content_base64"`
	MimeType      string `json:"mime_type,omitempty"`
}

// SandboxRunRequest describes code execution inside a named sandbox profile.
type SandboxRunRequest struct {
	Name           string        `json:"name"`
	Code           string        `json:"code"`
	Files          []SandboxFile `json:"files,omitempty"`
	TimeoutSeconds int           `json:"timeout_seconds,omitempty"`
	SessionID      string        `json:"session_id,omitempty"`
	CallID         string        `json:"call_id,omitempty"`
}

// Canonical sandbox execution result status values.
const (
	SandboxStatusSucceeded           = "succeeded"
	SandboxStatusFailed              = "failed"
	SandboxStatusTimedOut            = "timed_out"
	SandboxStatusOutputLimitExceeded = "output_limit_exceeded"
	SandboxStatusCancelled           = "cancelled"
)

// Canonical sandbox network policy mode values.
const (
	SandboxNetworkNone         = "none"
	SandboxNetworkUnrestricted = "unrestricted"
	SandboxNetworkAllowlist    = "allowlist"
)

// SandboxNetworkPolicy specifies outbound network access rules enforced for a sandbox run.
type SandboxNetworkPolicy struct {
	Mode                 string   `json:"mode"`
	AllowedHosts         []string `json:"allowed_hosts,omitempty"`
	AllowedPorts         []int    `json:"allowed_ports,omitempty"`
	BlockPrivateNetworks bool     `json:"block_private_networks,omitempty"`
}

// Validate checks that the network policy mode, host allowlist, and port bounds are consistent.
func (p SandboxNetworkPolicy) Validate() error {
	switch p.Mode {
	case SandboxNetworkNone, SandboxNetworkUnrestricted:
		// Reject allowlist fields outside allowlist mode so callers do not assume they take effect.
		if len(p.AllowedHosts) > 0 || len(p.AllowedPorts) > 0 {
			return errors.New("allowed_hosts and allowed_ports are only valid when mode is allowlist")
		}
		return nil
	case SandboxNetworkAllowlist:
		// Require valid allowlist entries before permitting outbound sandbox traffic.
		if err := validateAllowlistHosts(p.AllowedHosts); err != nil {
			return err
		}
		return validateAllowedPorts(p.AllowedPorts)
	default:
		return errors.New("sandbox network policy mode must be none, unrestricted, or allowlist")
	}
}

// validateAllowlistHosts ensures allowlist mode specifies at least one non-empty hostname.
func validateAllowlistHosts(hosts []string) error {
	// Refuse an empty allowlist because it is ambiguous between deny-all and misconfiguration.
	if len(hosts) == 0 {
		return errors.New("allowed_hosts must not be empty when mode is allowlist")
	}
	for _, host := range hosts {
		// Reject blank host entries that cannot match any valid destination.
		if strings.TrimSpace(host) == "" {
			return errors.New("allowed_hosts entries must not be empty")
		}
	}
	return nil
}

// validateAllowedPorts ensures every configured TCP/UDP port lies in the valid 1..65535 range.
func validateAllowedPorts(ports []int) error {
	for _, port := range ports {
		// Reject out-of-range port numbers before passing policy to a sandbox runtime.
		if port < 1 || port > 65535 {
			return errors.New("allowed_ports entries must be between 1 and 65535")
		}
	}
	return nil
}

// SandboxRunResult reports exit status, streams, and output files from a sandbox execution.
type SandboxRunResult struct {
	Status   string        `json:"status"`
	ExitCode int           `json:"exit_code"`
	Stdout   string        `json:"stdout,omitempty"`
	Stderr   string        `json:"stderr,omitempty"`
	Files    []SandboxFile `json:"files,omitempty"`
}

// AssetRecord describes binary/media metadata stored in an AssetStore.
type AssetRecord struct {
	ID        string    `json:"id"`
	SessionID string    `json:"session_id,omitempty"`
	UserID    string    `json:"user_id,omitempty"`
	Filename  string    `json:"filename,omitempty"`
	MimeType  string    `json:"mime_type"`
	SizeBytes int64     `json:"size_bytes"`
	Data      []byte    `json:"data,omitempty"`
	Transient bool      `json:"transient,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// OwnedBy checks both dimensions of a session asset before exposing its bytes or metadata.
func (r *AssetRecord) OwnedBy(sessionID, userID string) bool {
	return r != nil && r.SessionID == sessionID && r.UserID == userID
}

// AssetPutRequest uploads a binary asset scoped to a session or user.
type AssetPutRequest struct {
	ID        string `json:"id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	Filename  string `json:"filename,omitempty"`
	MimeType  string `json:"mime_type"`
	Data      []byte `json:"data"`
	Transient bool   `json:"transient,omitempty"`
}

// Canonical lifecycle hook phase names supported by the Harnest Loop runtime.
const (
	PhaseAuthenticate        = "authenticate"
	PhaseBeforeInvoke        = "before_invoke"
	PhaseAfterInvoke         = "after_invoke"
	PhaseOnEvent             = "on_event"
	PhaseOnError             = "on_error"
	PhaseBeforeModel         = "before_model"
	PhaseAfterModel          = "after_model"
	PhaseOnModelError        = "on_model_error"
	PhaseBeforeTool          = "before_tool"
	PhaseAfterTool           = "after_tool"
	PhaseOnToolError         = "on_tool_error"
	PhaseHTTPScope           = "http_scope"
	PhaseBeforeCreateSession = "before_create_session"
	PhaseBeforeListSessions  = "before_list_sessions"
	PhaseSessionCreated      = "session_created"
	PhaseBeforeHTTP          = "before_http"
	PhaseAfterHTTP           = "after_http"
	PhaseOnHTTPError         = "on_http_error"
	PhaseHTTPAgentPrincipal  = "http_agent_principal"
	PhaseBeforeMCP           = "before_mcp"
	PhaseAfterMCP            = "after_mcp"
	PhaseOnMCPError          = "on_mcp_error"
	PhaseFeedbackConfigure   = "feedback_configure"
	PhaseFeedbackBefore      = "feedback_before"
	PhaseFeedbackAfter       = "feedback_after"
	PhaseFeedbackOnError     = "feedback_on_error"
	PhaseOnlineEval          = "online_eval"
)

// HookPrincipal carries authenticated caller identity, claims, and ephemeral credentials from auth hooks.
type HookPrincipal struct {
	UserID      string            `json:"user_id,omitempty"`
	Claims      map[string]any    `json:"claims,omitempty"`
	Credentials map[string]string `json:"credentials,omitempty"`
}

// HookRequest delivers lifecycle phase context to an ordered HookExecutor.
type HookRequest struct {
	Phase        string            `json:"phase"`
	Framework    string            `json:"framework,omitempty"`
	AgentName    string            `json:"agent_name,omitempty"`
	InvocationID string            `json:"invocation_id,omitempty"`
	SessionID    string            `json:"session_id,omitempty"`
	CallID       string            `json:"call_id,omitempty"`
	Method       string            `json:"method,omitempty"`
	Path         string            `json:"path,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	Query        map[string]string `json:"query,omitempty"`
	Metadata     map[string]any    `json:"metadata,omitempty"`
	State        map[string]any    `json:"state,omitempty"`
	ServerState  map[string]any    `json:"server_state,omitempty"`
	Principal    Principal         `json:"principal,omitempty"`
	Payload      map[string]any    `json:"payload,omitempty"`
}

// HookResponse carries optional overrides, mutations, or event drops returned by a hook unit.
type HookResponse struct {
	DropEvent         bool                   `json:"drop_event,omitempty"`
	ModelOverride     string                 `json:"model_override,omitempty"`
	AllowedTools      []string               `json:"allowed_tools,omitempty"`
	HideTools         []string               `json:"hide_tools,omitempty"`
	SystemDirectives  []string               `json:"system_directives,omitempty"`
	ShortCircuitText  *string                `json:"short_circuit_text,omitempty"`
	FinishResult      any                    `json:"finish_result,omitempty"`
	RewrittenInput    any                    `json:"rewritten_input,omitempty"`
	RewrittenOutput   any                    `json:"rewritten_output,omitempty"`
	RewrittenMessages []Message              `json:"rewritten_messages,omitempty"`
	Principal         *HookPrincipal         `json:"principal,omitempty"`
	AgentPrincipal    *AgentRuntimePrincipal `json:"agent_principal,omitempty"`
	Headers           map[string]string      `json:"headers,omitempty"`
	StatusCode        int                    `json:"status_code,omitempty"`
	StateDelta        map[string]any         `json:"state_delta,omitempty"`
	ServerState       map[string]any         `json:"server_state,omitempty"`
	Hidden            *bool                  `json:"hidden,omitempty"`
	TTLSeconds        *float64               `json:"ttl_seconds,omitempty"`
	IncludeHidden     *bool                  `json:"include_hidden,omitempty"`
	Scores            map[string]any         `json:"scores,omitempty"`
	Payload           map[string]any         `json:"payload,omitempty"`
	Error             string                 `json:"error,omitempty"`
}

// FeedbackRecord stores user feedback correlated to a response/session.
type FeedbackRecord struct {
	ID         string         `json:"id"`
	ResponseID string         `json:"response_id"`
	SessionID  string         `json:"session_id,omitempty"`
	UserID     string         `json:"user_id,omitempty"`
	Vote       string         `json:"vote"`
	Reason     string         `json:"reason,omitempty"`
	Comment    string         `json:"comment,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
}

// FeedbackQuery filters stored feedback records inside the datastore.
type FeedbackQuery struct {
	ResponseID string `json:"response_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	UserID     string `json:"user_id,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Offset     int    `json:"offset,omitempty"`
}

// EvalCaptureRecord stores redacted online evaluation telemetry for scoring or export.
type EvalCaptureRecord struct {
	ID         string         `json:"id"`
	ResponseID string         `json:"response_id"`
	SessionID  string         `json:"session_id,omitempty"`
	UserID     string         `json:"user_id,omitempty"`
	Outcome    string         `json:"outcome,omitempty"`
	Scores     map[string]any `json:"scores,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
}

// RunStatusRecord persists response status across restarts for /responses/{id} and durability views.
type RunStatusRecord struct {
	RunID     string         `json:"run_id"`
	SessionID string         `json:"session_id"`
	UserID    string         `json:"user_id,omitempty"`
	Status    string         `json:"status"`
	Response  map[string]any `json:"response,omitempty"`
	Error     string         `json:"error,omitempty"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// WaitRecord persists an active continuation/approval/client-tool wait across restarts.
type WaitRecord struct {
	ContinuationID string         `json:"continuation_id"`
	RunID          string         `json:"run_id"`
	SessionID      string         `json:"session_id"`
	UserID         string         `json:"user_id,omitempty"`
	Reason         string         `json:"reason"`
	Message        string         `json:"message,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	State          map[string]any `json:"state,omitempty"`
	Status         string         `json:"status"`
	CreatedAt      time.Time      `json:"created_at"`
}

// A2ATaskRecord persists stateful A2A task records and updates.
type A2ATaskRecord struct {
	ID        string         `json:"id"`
	ContextID string         `json:"context_id,omitempty"`
	UserID    string         `json:"user_id,omitempty"`
	State     string         `json:"state"`
	Payload   map[string]any `json:"payload,omitempty"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// TaskResult records execution outcome for a queued task or cron run.
type TaskResult struct {
	TaskID   string `json:"task_id"`
	Task     string `json:"task"`
	Queue    string `json:"queue"`
	Status   string `json:"status"`
	Output   any    `json:"output,omitempty"`
	Error    string `json:"error,omitempty"`
	Attempts int    `json:"attempts"`
}

// AuditEvent captures privacy-safe durable state change audit metadata.
type AuditEvent struct {
	Operation string
	Trigger   string
	Outcome   string
	Action    string
	SessionID string
	RunID     string
}

// TelemetrySpan represents an active tracing span created by TelemetryRecorder.
type TelemetrySpan interface {
	SetAttribute(key string, value any)
	RecordError(err error)
	End()
}

// HarnessCallbacks exposes Harnest tools, approvals, state, journals, assets, credentials, sandboxes, custom stores, tasks, and UI events to loops.
type HarnessCallbacks interface {
	CallTool(ctx context.Context, req ToolCallRequest) (ToolCallResult, error)
	RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
	RequestClientTool(ctx context.Context, req ClientToolRequest) (ToolCallResult, error)
	GetState(ctx context.Context, sessionID string) (map[string]any, error)
	GetJournal(ctx context.Context, sessionID string, key string) (any, bool, error)
	PutJournal(ctx context.Context, sessionID string, key string, value any) error
	GetAsset(ctx context.Context, assetID string) (*AssetRecord, error)
	PutAsset(ctx context.Context, req AssetPutRequest) (*AssetRecord, error)
	GetCredential(ctx context.Context, name string, principal Principal) (string, error)
	RunSandbox(ctx context.Context, req SandboxRunRequest) (SandboxRunResult, error)
	CallCustomStore(ctx context.Context, storeName, method string, args map[string]any) (any, error)
	DeferTask(ctx context.Context, effect DeferTaskEffect) (string, error)
	EmitUI(ctx context.Context, event map[string]any) error
}

// UnimplementedCallbacks provides default not-supported implementations for optional HarnessCallbacks methods.
type UnimplementedCallbacks struct{}

// GetAsset returns an unavailable error when no AssetStore is wired.
func (UnimplementedCallbacks) GetAsset(context.Context, string) (*AssetRecord, error) {
	return nil, errors.New("asset store unavailable")
}

// PutAsset returns an unavailable error when no AssetStore is wired.
func (UnimplementedCallbacks) PutAsset(context.Context, AssetPutRequest) (*AssetRecord, error) {
	return nil, errors.New("asset store unavailable")
}

// GetCredential returns an unavailable error when no credential provider is wired.
func (UnimplementedCallbacks) GetCredential(context.Context, string, Principal) (string, error) {
	return "", errors.New("credential provider unavailable")
}

// RunSandbox returns an unavailable error when no sandbox executor is wired.
func (UnimplementedCallbacks) RunSandbox(context.Context, SandboxRunRequest) (SandboxRunResult, error) {
	return SandboxRunResult{}, errors.New("sandbox executor unavailable")
}

// CallCustomStore returns an unavailable error when no custom store registry is wired.
func (UnimplementedCallbacks) CallCustomStore(context.Context, string, string, map[string]any) (any, error) {
	return nil, errors.New("custom store unavailable")
}

// DeferTask returns an unavailable error when no task dispatcher is wired.
func (UnimplementedCallbacks) DeferTask(context.Context, DeferTaskEffect) (string, error) {
	return "", errors.New("task dispatcher unavailable")
}

// EmitUI ignores UI events when no UI sink is wired.
func (UnimplementedCallbacks) EmitUI(context.Context, map[string]any) error {
	return nil
}

// SessionRecord stores durable messages, public/server state, visibility/TTL policy, and pending checkpoints.
type SessionRecord struct {
	ID          string         `json:"id"`
	UserID      string         `json:"user_id,omitempty"`
	Messages    []Message      `json:"messages"`
	State       map[string]any `json:"state"`
	ServerState map[string]any `json:"server_state,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	Hidden      bool           `json:"hidden,omitempty"`
	TTLSeconds  *float64       `json:"ttl_seconds,omitempty"`
	ExpiresAt   *time.Time     `json:"expires_at,omitempty"`
	CreatedAt   time.Time      `json:"created_at,omitempty"`
	UpdatedAt   time.Time      `json:"updated_at,omitempty"`
	Checkpoint  *SuspendInfo   `json:"checkpoint,omitempty"`
}

// SessionStore persists and retrieves conversation state across Memory, SQLite, Postgres, and Redis backends.
type SessionStore interface {
	GetSession(ctx context.Context, sessionID string) (*SessionRecord, error)
	PutSession(ctx context.Context, rec *SessionRecord) error
	DeleteSession(ctx context.Context, sessionID string) error
	ListSessions(ctx context.Context, userID string) ([]*SessionRecord, error)
	GetJournal(ctx context.Context, sessionID string, key string) (any, bool, error)
	PutJournal(ctx context.Context, sessionID string, key string, value any) error
}

// DurabilityStore persists response statuses, continuations/waits, run leases, journals, and A2A task records.
type DurabilityStore interface {
	SaveRunStatus(ctx context.Context, rec RunStatusRecord) error
	GetRunStatus(ctx context.Context, runID string) (*RunStatusRecord, error)
	ListRunStatuses(ctx context.Context, userID string, limit int) ([]RunStatusRecord, error)
	SaveWait(ctx context.Context, rec WaitRecord) error
	GetWait(ctx context.Context, continuationID string) (*WaitRecord, error)
	ListWaits(ctx context.Context, userID string) ([]WaitRecord, error)
	DeleteWait(ctx context.Context, continuationID string) error
	AcquireLease(ctx context.Context, runID, owner string, ttl time.Duration) (bool, error)
	ReleaseLease(ctx context.Context, runID, owner string) error
	SaveA2ATask(ctx context.Context, rec A2ATaskRecord) error
	GetA2ATask(ctx context.Context, taskID string) (*A2ATaskRecord, error)
	ListA2ATasks(ctx context.Context, userID string, limit, offset int) ([]A2ATaskRecord, error)
}

// SessionAssetCleaner finds uploads by durable ownership without a separate server index.
type SessionAssetCleaner interface {
	DeleteSessionAssets(ctx context.Context, sessionID, userID string) error
}

// AssetStore persists session-scoped binary/media assets with quota enforcement.
type AssetStore interface {
	Put(ctx context.Context, req AssetPutRequest) (*AssetRecord, error)
	Get(ctx context.Context, assetID string) (*AssetRecord, error)
	Delete(ctx context.Context, assetID string) error
}

// MemoryStore provides scoped key-value long-term memory storage.
type MemoryStore interface {
	Put(ctx context.Context, scope, key string, value any) error
	Get(ctx context.Context, scope, key string) (any, bool, error)
	Search(ctx context.Context, scope, prefix string, limit int) (map[string]any, error)
	Delete(ctx context.Context, scope, key string) error
}

// FeedbackStore persists user feedback records with datastore-side filtering.
type FeedbackStore interface {
	Save(ctx context.Context, rec FeedbackRecord) (*FeedbackRecord, error)
	Query(ctx context.Context, q FeedbackQuery) ([]FeedbackRecord, error)
}

// EvalCaptureStore persists redacted online evaluation captures.
type EvalCaptureStore interface {
	Save(ctx context.Context, rec EvalCaptureRecord) error
	Get(ctx context.Context, id string) (*EvalCaptureRecord, error)
	List(ctx context.Context, limit int) ([]EvalCaptureRecord, error)
}

// EvalBudgetStore counts evaluator calls, so that every process that shares the database shares one daily limit.
type EvalBudgetStore interface {
	// ReserveEvalCall counts one call of agent on day (YYYY-MM-DD, UTC) and reports false once limit is reached.
	ReserveEvalCall(ctx context.Context, agent, day string, limit int) (bool, error)
}

// HookExecutor runs ordered lifecycle hooks for a given phase.
type HookExecutor interface {
	RunPhase(ctx context.Context, req HookRequest) (HookResponse, error)
}

// HookPhaseCounter optionally reports how many hooks are registered for a lifecycle phase.
type HookPhaseCounter interface {
	HookCount(phase string) int
}

// sessionIDContextKey is the unexported context key carrying the active session identifier.
type sessionIDContextKey struct{}

// WithSessionID returns a derived context carrying sessionID for scoped credential and audit callbacks.
func WithSessionID(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, sessionIDContextKey{}, strings.TrimSpace(sessionID))
}

// SessionIDFromContext extracts the active session ID attached to ctx, or "" when absent.
func SessionIDFromContext(ctx context.Context) string {
	// Return empty safely when callers pass a nil context.
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(sessionIDContextKey{}).(string)
	return id
}

// runUserContextKey is the unexported context key carrying the user of the current run.
type runUserContextKey struct{}

// WithRunUser returns a derived context that says whose run this is, so skills of one user are never loaded for another.
func WithRunUser(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, runUserContextKey{}, strings.TrimSpace(userID))
}

// RunUserFromContext returns the user of the current run, or "" when absent.
func RunUserFromContext(ctx context.Context) string {
	// Return empty safely when callers pass a nil context.
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(runUserContextKey{}).(string)
	return id
}

// CredentialRevoker optionally revokes ephemeral credentials bound to a session when a turn or task ends.
type CredentialRevoker interface {
	RevokeSessionCredentials(ctx context.Context, sessionID string) error
}

// ScopedCredentialCallbacks resolves opaque credentials with explicit OAuth/provider scopes.
type ScopedCredentialCallbacks interface {
	ResolveCredentialWithScopes(ctx context.Context, name string, scopes []string) (Credential, error)
}

// UnitLogCallbacks receives parsed structured unit log lines (ctx.Log / ctx.log) for OTLP log export.
type UnitLogCallbacks interface {
	RecordUnitLog(ctx context.Context, severity, body string, attrs map[string]any)
}

// DecisionCallbacks lets units ask the decision model questions about an input. Answers are keyed by question name.
type DecisionCallbacks interface {
	EvaluateDecisions(ctx context.Context, input any, questions []DecisionRequest) (map[string]DecisionResult, error)
}

// TaskDispatcher enqueues deferred background tasks and inspects queued work/crons.
type TaskDispatcher interface {
	Enqueue(ctx context.Context, effect DeferTaskEffect) (string, error)
	ListTasks(ctx context.Context) []TaskResult
	ListCrons(ctx context.Context) []string
}

// SandboxExecutor executes isolated code inside a named sandbox profile.
type SandboxExecutor interface {
	Run(ctx context.Context, req SandboxRunRequest) (SandboxRunResult, error)
}

// TelemetryRecorder creates tracing spans and records privacy-safe audit events.
type TelemetryRecorder interface {
	StartSpan(ctx context.Context, name string, attrs map[string]any) (context.Context, TelemetrySpan)
	RecordAudit(event AuditEvent)
}

// CredentialProvider resolves scoped ephemeral credentials for authorized tool audiences without persisting secrets.
type CredentialProvider interface {
	ResolveCredential(ctx context.Context, audience string, scopes []string, principal Principal) (string, error)
}

// CredentialRequest carries scoped caller and runtime identity metadata for credential resolution.
type CredentialRequest struct {
	Name         string
	Audience     string
	Scopes       []string
	Framework    string
	AgentName    string
	InvocationID string
	SessionID    string
	Principal    Principal
}

// ScopedCredentialProvider resolves opaque Credentials using full runtime request identity metadata.
type ScopedCredentialProvider interface {
	ResolveScopedCredential(ctx context.Context, req CredentialRequest) (Credential, error)
}

// CredentialError is a sanitized credential resolution error safe to surface without leaking secret values.
type CredentialError struct {
	Code    string
	Message string
	Cause   error
}

// Error returns the sanitized credential error message.
func (e *CredentialError) Error() string {
	// Fall back to a generic message if callers leave Message blank.
	if e == nil || strings.TrimSpace(e.Message) == "" {
		return "credential resolution failed"
	}
	return e.Message
}

// Unwrap exposes the underlying cause for errors.Is / errors.As checks without printing it in Error().
func (e *CredentialError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CredentialUnavailableError signals that a requested credential could not be found or is unavailable.
type CredentialUnavailableError struct {
	CredentialError
}

// CredentialProviderError signals that the configured credential provider failed to resolve a credential.
type CredentialProviderError struct {
	CredentialError
}

// SkillDescriptor summarizes one progressive-disclosure skill returned by a SkillSource.
type SkillDescriptor struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Version     string   `json:"version,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Resources   []string `json:"resources,omitempty"`
}

// SkillPage holds a paginated slice of SkillDescriptors and an optional continuation cursor.
type SkillPage struct {
	Items      []SkillDescriptor `json:"items"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

// SkillDocument pairs a SkillDescriptor with its full SKILL.md markdown body.
type SkillDocument struct {
	Descriptor SkillDescriptor `json:"descriptor"`
	Content    string          `json:"content"`
}

// SkillResource carries one named supporting file belonging to a skill.
type SkillResource struct {
	SkillID string `json:"skill_id"`
	Version string `json:"version,omitempty"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

// SkillSource supplies dynamic or embedded progressive-disclosure skills alongside filesystem skills.
type SkillSource interface {
	ListSkills(ctx context.Context, query, cursor string, limit int) (SkillPage, error)
	LoadSkill(ctx context.Context, id, version string) (SkillDocument, error)
	LoadSkillResource(ctx context.Context, id, path, version string) (SkillResource, error)
}

// CustomStore exposes an application-defined host or storage service callable by tools via CallCustomStore.
type CustomStore interface {
	Call(ctx context.Context, method string, args map[string]any) (any, error)
}

// DurabilityCodec customizes serialization of checkpoint and durable journal payloads.
type DurabilityCodec interface {
	Encode(v any) ([]byte, error)
	Decode(data []byte, target any) error
}

// AgentMetadataMode selects whether agent execution metadata is suppressed, normalized, or raw.
type AgentMetadataMode string

const (
	// AgentMetadataModeUnset defers to the legacy boolean AgentMetadata field.
	AgentMetadataModeUnset AgentMetadataMode = ""
	// AgentMetadataModeNormalized surfaces normalized metadata (such as steps and token totals) without raw payloads.
	AgentMetadataModeNormalized AgentMetadataMode = "normalized"
	// AgentMetadataModeSuppress hides all agent metadata from emitted events and RunResult.Metadata.
	AgentMetadataModeSuppress AgentMetadataMode = "suppress"
	// AgentMetadataModeRaw surfaces agent metadata including raw metadata fields.
	AgentMetadataModeRaw AgentMetadataMode = "raw"
)

// OutputPolicy controls which internal execution signals and metadata are surfaced to callers.
type OutputPolicy struct {
	ToolActivity            bool              `json:"tool_activity"`
	SubagentMessages        bool              `json:"subagent_messages"`
	Thinking                bool              `json:"thinking"`
	DecisionResults         bool              `json:"decision_results"`
	AgentMetadata           bool              `json:"agent_metadata"`
	AgentMetadataMode       AgentMetadataMode `json:"agent_metadata_mode,omitempty"`
	PersistRawAgentMetadata bool              `json:"persist_raw_agent_metadata"`
}

// EffectiveAgentMetadataMode resolves AgentMetadataMode backward-compatibly with the legacy AgentMetadata bool.
func (p OutputPolicy) EffectiveAgentMetadataMode() AgentMetadataMode {
	switch AgentMetadataMode(strings.ToLower(strings.TrimSpace(string(p.AgentMetadataMode)))) {
	case AgentMetadataModeNormalized:
		return AgentMetadataModeNormalized
	case AgentMetadataModeSuppress:
		return AgentMetadataModeSuppress
	case AgentMetadataModeRaw:
		return AgentMetadataModeRaw
	default:
		// Fall back to the legacy boolean flag when no explicit mode is configured.
		if p.AgentMetadata {
			return AgentMetadataModeNormalized
		}
		return AgentMetadataModeSuppress
	}
}

// DefaultOutputPolicy returns the safe default policy with subagent narration, thinking, and raw metadata hidden.
func DefaultOutputPolicy() OutputPolicy {
	return OutputPolicy{
		ToolActivity:            true,
		SubagentMessages:        false,
		Thinking:                false,
		DecisionResults:         false,
		AgentMetadata:           false,
		AgentMetadataMode:       AgentMetadataModeUnset,
		PersistRawAgentMetadata: false,
	}
}

// FeedbackConfig configures user feedback eligibility, expiry, retention, and form metadata.
type FeedbackConfig struct {
	Enabled       bool           `json:"enabled"`
	TTLSeconds    float64        `json:"ttl_seconds,omitempty"`
	Playground    *bool          `json:"playground,omitempty"`
	Store         string         `json:"store,omitempty"`
	RetentionDays int            `json:"retention_days,omitempty"`
	Prompt        string         `json:"prompt,omitempty"`
	Form          map[string]any `json:"form,omitempty"`
}

// DefaultFeedbackRetentionDays is the Python default retention window for stored votes.
const DefaultFeedbackRetentionDays = 30

// PlaygroundEnabled reports whether votes are collectable from Playground, defaulting to true.
func (c *FeedbackConfig) PlaygroundEnabled() bool {
	if c == nil || c.Playground == nil {
		return true
	}
	return *c.Playground
}

// EffectiveRetentionDays returns the configured retention window or the 30-day default.
func (c *FeedbackConfig) EffectiveRetentionDays() int {
	if c == nil || c.RetentionDays <= 0 {
		return DefaultFeedbackRetentionDays
	}
	return c.RetentionDays
}

// EffectivePrompt returns the configured feedback prompt or the default question.
func (c *FeedbackConfig) EffectivePrompt() string {
	if c == nil || c.Prompt == "" {
		return "Was this helpful?"
	}
	return c.Prompt
}

// ManagedResource participates in deterministic runtime startup and graceful shutdown.
type ManagedResource interface {
	Start(ctx context.Context) error
	Close(ctx context.Context) error
}

// ExportedSpan represents one completed tracing span delivered to custom SpanExporters.
type ExportedSpan struct {
	TraceID    string         `json:"trace_id"`
	SpanID     string         `json:"span_id"`
	ParentID   string         `json:"parent_id,omitempty"`
	Name       string         `json:"name"`
	StartTime  time.Time      `json:"start_time"`
	EndTime    time.Time      `json:"end_time"`
	Attributes map[string]any `json:"attributes,omitempty"`
	Error      string         `json:"error,omitempty"`
}

// SpanExporter receives completed spans registered via @lifecycle.telemetry_exporter.
type SpanExporter interface {
	ExportSpans(ctx context.Context, spans []ExportedSpan) error
	Shutdown(ctx context.Context) error
}
