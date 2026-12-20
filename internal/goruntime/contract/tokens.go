// File tokens.go defines token budgeting policies, enforcement reports, and budget-exceeded errors.
package contract

import (
	"context"
	"fmt"
)

// ToolSelectorFunc filters or ranks tool schemas before a model call to reduce prompt token usage.
type ToolSelectorFunc func(ctx context.Context, messages []Message, tools []ToolSchema) ([]ToolSchema, error)

// RequestTransformFunc rewrites outbound messages and tools prior to model execution under a TokenPolicy.
type RequestTransformFunc func(ctx context.Context, messages []Message, tools []ToolSchema) ([]Message, []ToolSchema, error)

// TokenPolicy configures input/output token limits, turn compaction, tool selection, and dry-run reporting.
type TokenPolicy struct {
	MaxInputTokens     int                  `json:"max_input_tokens,omitempty"`
	MaxOutputTokens    int                  `json:"max_output_tokens,omitempty"`
	MaxTotalTokens     int                  `json:"max_total_tokens,omitempty"`
	OnExceed           string               `json:"on_exceed,omitempty"`
	KeepRecentTurns    int                  `json:"keep_recent_turns,omitempty"`
	MaxToolResultChars int                  `json:"max_tool_result_chars,omitempty"`
	DryRun             bool                 `json:"dry_run,omitempty"`
	ToolSelector       ToolSelectorFunc     `json:"-"`
	RequestTransform   RequestTransformFunc `json:"-"`
}

// TokenReport records token budget estimates, compaction actions, and limit violations for a model turn.
type TokenReport struct {
	EstimatedInputTokens int      `json:"estimated_input_tokens"`
	MaxInputTokens       int      `json:"max_input_tokens,omitempty"`
	MaxOutputTokens      int      `json:"max_output_tokens,omitempty"`
	DroppedMessages      int      `json:"dropped_messages,omitempty"`
	TruncatedToolResults int      `json:"truncated_tool_results,omitempty"`
	SelectedTools        int      `json:"selected_tools,omitempty"`
	RemovedTools         int      `json:"removed_tools,omitempty"`
	DryRun               bool     `json:"dry_run,omitempty"`
	Exceeded             bool     `json:"exceeded,omitempty"`
	Actions              []string `json:"actions,omitempty"`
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
