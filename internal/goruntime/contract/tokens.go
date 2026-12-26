// File tokens.go defines token budgeting policies, enforcement reports, and budget-exceeded errors.
package contract

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// ToolSelectorFunc filters or ranks tool schemas before a model call to reduce prompt token usage.
type ToolSelectorFunc func(ctx context.Context, messages []Message, tools []ToolSchema) ([]ToolSchema, error)

// RequestTransformFunc rewrites outbound messages and tools prior to model execution under a TokenPolicy.
type RequestTransformFunc func(ctx context.Context, messages []Message, tools []ToolSchema) ([]Message, []ToolSchema, error)

// TokenCount pairs a token count with explicit provenance; estimates are never provider usage.
type TokenCount struct {
	Tokens    int  `json:"tokens"`
	Estimated bool `json:"estimated"`
}

// CountTokensFunc estimates token usage for outbound prompt messages and tool schemas.
type CountTokensFunc func(ctx context.Context, messages []Message, tools []ToolSchema) (TokenCount, error)

// TokenObserverFunc receives content-free TokenReport observations for policy checks and model calls.
type TokenObserverFunc func(ctx context.Context, report TokenReport)

// Supported values for TokenPolicy.OutputTokenParameter.
const (
	OutputTokenParameterMaxTokens           = "max_tokens"
	OutputTokenParameterMaxCompletionTokens = "max_completion_tokens"
	OutputTokenParameterMaxOutputTokens     = "max_output_tokens"
)

// TokenPolicy configures input/output token limits, turn compaction, tool selection, callbacks, and dry-run reporting.
type TokenPolicy struct {
	Enabled              *bool                `json:"enabled,omitempty"`
	Observe              *bool                `json:"observe,omitempty"`
	Enforce              *bool                `json:"enforce,omitempty"`
	MaxInputTokens       int                  `json:"max_input_tokens,omitempty"`
	MaxOutputTokens      int                  `json:"max_output_tokens,omitempty"`
	MaxTotalTokens       int                  `json:"max_total_tokens,omitempty"`
	MaxModelCalls        int                  `json:"max_model_calls,omitempty"`
	ContextWindow        int                  `json:"context_window,omitempty"`
	ReserveOutputTokens  int                  `json:"reserve_output_tokens,omitempty"`
	OutputTokenParameter string               `json:"output_token_parameter,omitempty"`
	OnExceed             string               `json:"on_exceed,omitempty"`
	KeepRecentTurns      int                  `json:"keep_recent_turns,omitempty"`
	MaxToolResultChars   int                  `json:"max_tool_result_chars,omitempty"`
	DryRun               bool                 `json:"dry_run,omitempty"`
	ToolSelector         ToolSelectorFunc     `json:"-"`
	RequestTransform     RequestTransformFunc `json:"-"`
	CountTokens          CountTokensFunc      `json:"-"`
	Observer             TokenObserverFunc    `json:"-"`
}

// Bool returns a pointer to v for optional TokenPolicy control fields.
func Bool(v bool) *bool { return &v }

// IsEnabled reports whether the policy is active; an unset Enabled field defaults to true.
func (p *TokenPolicy) IsEnabled() bool {
	if p == nil {
		return false
	}
	return p.Enabled == nil || *p.Enabled
}

// ObservationEnabled reports whether observer callbacks and reports should run; unset defaults to true.
func (p *TokenPolicy) ObservationEnabled() bool {
	if p == nil {
		return false
	}
	return p.Observe == nil || *p.Observe
}

// EnforcementEnabled reports whether configured limits stop calls; unset defaults to legacy always-on enforcement.
func (p *TokenPolicy) EnforcementEnabled() bool {
	if p == nil {
		return false
	}
	return p.Enforce == nil || *p.Enforce
}

// EffectiveReserveOutputTokens returns max(reserve_output_tokens, max_output_tokens), matching Python admission checks.
func (p *TokenPolicy) EffectiveReserveOutputTokens() int {
	if p == nil {
		return 0
	}
	reserve := p.ReserveOutputTokens
	if p.MaxOutputTokens > reserve {
		reserve = p.MaxOutputTokens
	}
	if reserve < 0 {
		return 0
	}
	return reserve
}

// Validate rejects malformed policy controls before they reach model dispatch.
func (p *TokenPolicy) Validate() error {
	if p == nil {
		return nil
	}
	if p.ReserveOutputTokens < 0 {
		return &TokenPolicyError{Message: "reserve_output_tokens must be >= 0"}
	}
	if p.MaxModelCalls < 0 {
		return &TokenPolicyError{Message: "max_model_calls must be >= 0"}
	}
	if p.ContextWindow < 0 {
		return &TokenPolicyError{Message: "context_window must be >= 0"}
	}
	switch strings.TrimSpace(p.OutputTokenParameter) {
	case "", OutputTokenParameterMaxTokens, OutputTokenParameterMaxCompletionTokens, OutputTokenParameterMaxOutputTokens:
		return nil
	default:
		return &TokenPolicyError{Message: "output_token_parameter must name a supported output token parameter"}
	}
}

// TokenReport records token budget estimates, compaction actions, call counts, usage, and violations.
type TokenReport struct {
	AgentName            string   `json:"agent_name,omitempty"`
	Phase                string   `json:"phase,omitempty"`
	ModelCalls           int      `json:"model_calls,omitempty"`
	EstimatedInputTokens int      `json:"estimated_input_tokens"`
	InputTokensEstimated bool     `json:"input_tokens_estimated,omitempty"`
	MaxInputTokens       int      `json:"max_input_tokens,omitempty"`
	MaxOutputTokens      int      `json:"max_output_tokens,omitempty"`
	ContextWindow        int      `json:"context_window,omitempty"`
	ReserveOutputTokens  int      `json:"reserve_output_tokens,omitempty"`
	InputTokens          int      `json:"input_tokens,omitempty"`
	OutputTokens         int      `json:"output_tokens,omitempty"`
	TotalTokens          int      `json:"total_tokens,omitempty"`
	CachedInputTokens    int      `json:"cached_input_tokens,omitempty"`
	DroppedMessages      int      `json:"dropped_messages,omitempty"`
	TruncatedToolResults int      `json:"truncated_tool_results,omitempty"`
	SelectedTools        int      `json:"selected_tools,omitempty"`
	RemovedTools         int      `json:"removed_tools,omitempty"`
	DryRun               bool     `json:"dry_run,omitempty"`
	Exceeded             bool     `json:"exceeded,omitempty"`
	Actions              []string `json:"actions,omitempty"`
}

// TokenPolicyError reports a token strategy or scoped policy configuration error.
type TokenPolicyError struct {
	Message string `json:"message"`
}

// Error returns the configured token policy failure message.
func (e *TokenPolicyError) Error() string {
	if e == nil || e.Message == "" {
		return "token policy error"
	}
	return e.Message
}

// TokenBudgetExceededError reports that a turn exceeded its configured input or output token budget.
type TokenBudgetExceededError struct {
	Kind      string      `json:"kind"`
	Limit     int         `json:"limit"`
	Actual    int         `json:"actual"`
	SessionID string      `json:"session_id,omitempty"`
	Report    TokenReport `json:"report,omitempty"`
}

// Error formats a concise summary of the token budget violation.
func (e *TokenBudgetExceededError) Error() string {
	// Guard against nil receiver formatting so error logging never panics.
	if e == nil {
		return "token budget exceeded"
	}
	// Include the violation kind when set to distinguish input and output caps.
	if e.Kind != "" {
		return fmt.Sprintf("token budget exceeded (%s): actual=%d limit=%d", e.Kind, e.Actual, e.Limit)
	}
	return fmt.Sprintf("token budget exceeded: actual=%d limit=%d", e.Actual, e.Limit)
}

// TokenBudgetState tracks per-agent model call counts across one invocation or scoped policy.
type TokenBudgetState struct {
	mu    sync.Mutex
	calls map[string]int
}

// NewTokenBudgetState constructs an empty invocation-scoped call budget state.
func NewTokenBudgetState() *TokenBudgetState {
	return &TokenBudgetState{calls: make(map[string]int)}
}

// Calls returns the recorded model call count for agentName.
func (s *TokenBudgetState) Calls(agentName string) int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[agentName]
}

// SetCalls restores a recorded model call count for agentName, such as from a checkpoint.
func (s *TokenBudgetState) SetCalls(agentName string, count int) {
	if s == nil || count < 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = make(map[string]int)
	}
	if count == 0 {
		delete(s.calls, agentName)
		return
	}
	s.calls[agentName] = count
}

// ReserveModelCall counts one model attempt, rejecting without consuming when enforce and limit are exceeded.
func (s *TokenBudgetState) ReserveModelCall(agentName string, limit int, enforce bool) (int, bool) {
	if s == nil {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = make(map[string]int)
	}
	next := s.calls[agentName] + 1
	if enforce && limit > 0 && next > limit {
		// Rejected attempts must not consume reservations so retries keep the same count.
		return next, true
	}
	s.calls[agentName] = next
	return next, false
}

// tokenPolicyScopeEntry links scoped override entries newest-first in a context-derived stack.
type tokenPolicyScopeEntry struct {
	parent    *tokenPolicyScopeEntry
	agentName string
	policy    *TokenPolicy
}

type tokenPolicyScopeContextKey struct{}
type tokenBudgetStateContextKey struct{}

// WithTokenPolicyScope returns a derived context that overrides the token policy for trusted code.
// An empty agentName applies scope-wide; a non-empty agentName targets one agent and takes precedence.
// Passing a nil policy explicitly disables policy for that scope, matching Python token_policy_scope.
func WithTokenPolicyScope(ctx context.Context, policy *TokenPolicy, agentName string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	entry := &tokenPolicyScopeEntry{
		parent:    tokenPolicyScopeFromContext(ctx),
		agentName: agentName,
		policy:    policy,
	}
	ctx = context.WithValue(ctx, tokenPolicyScopeContextKey{}, entry)
	if TokenBudgetStateFromContext(ctx) == nil {
		ctx = WithTokenBudgetState(ctx, NewTokenBudgetState())
	}
	return ctx
}

// ResolveTokenPolicy resolves scoped overrides and enabled state against a configured default policy.
func ResolveTokenPolicy(ctx context.Context, defaultPolicy *TokenPolicy, agentName string) *TokenPolicy {
	// Native agents need a configured base policy before scoped overrides can activate one.
	if defaultPolicy == nil {
		return nil
	}
	resolved := resolveScopedTokenPolicy(tokenPolicyScopeFromContext(ctx), agentName, defaultPolicy)
	if resolved == nil || !resolved.IsEnabled() {
		return nil
	}
	return resolved
}

// resolveScopedTokenPolicy picks the nearest agent override, then scope-wide override, else fallback.
func resolveScopedTokenPolicy(entry *tokenPolicyScopeEntry, agentName string, fallback *TokenPolicy) *TokenPolicy {
	if entry == nil {
		return fallback
	}
	if agentName != "" {
		if policy, ok := findTokenPolicyScope(entry, func(e *tokenPolicyScopeEntry) bool { return e.agentName == agentName }); ok {
			return policy
		}
	}
	if policy, ok := findTokenPolicyScope(entry, func(e *tokenPolicyScopeEntry) bool { return e.agentName == "" }); ok {
		return policy
	}
	return fallback
}

// findTokenPolicyScope walks the scope chain for the nearest entry matching match.
func findTokenPolicyScope(entry *tokenPolicyScopeEntry, match func(*tokenPolicyScopeEntry) bool) (*TokenPolicy, bool) {
	for current := entry; current != nil; current = current.parent {
		if match(current) {
			return current.policy, true
		}
	}
	return nil, false
}

// WithTokenBudgetState returns a derived context carrying an explicit invocation call budget state.
func WithTokenBudgetState(ctx context.Context, state *TokenBudgetState) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, tokenBudgetStateContextKey{}, state)
}

// TokenBudgetStateFromContext extracts the invocation call budget state from ctx, or nil when absent.
func TokenBudgetStateFromContext(ctx context.Context) *TokenBudgetState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(tokenBudgetStateContextKey{}).(*TokenBudgetState)
	return state
}

// tokenPolicyScopeFromContext returns the newest scoped override entry on ctx, or nil when absent.
func tokenPolicyScopeFromContext(ctx context.Context) *tokenPolicyScopeEntry {
	if ctx == nil {
		return nil
	}
	entry, _ := ctx.Value(tokenPolicyScopeContextKey{}).(*tokenPolicyScopeEntry)
	return entry
}
