// Package improvement turns workflows an agent keeps repeating into skill proposals.
// It owns the inputs and outputs of the four steps, the built-in version of each, and the worker that runs them.
package improvement

import (
	"encoding/json"
	"fmt"

	"harnest.dev/harnest/internal/goruntime/skills"
)

// Outcomes a tool can record for the run it belongs to.
const (
	OutcomeSucceeded = "succeeded"
	OutcomeFailed    = "failed"
)

// FinishedRun is what the capture step receives: one completed run, rebuilt from the agent's own record.
type FinishedRun struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id,omitempty"`
	Agent     string `json:"agent"`
	Status    string `json:"status"`
	// Outcome is empty unless a tool recorded one.
	Outcome   string     `json:"outcome,omitempty"`
	Request   string     `json:"request"`
	Answer    string     `json:"answer"`
	ToolCalls []ToolCall `json:"tool_calls"`
}

// ToolCall is one tool the run used. Calls with the same step number ran in parallel.
type ToolCall struct {
	Step      int            `json:"step"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
	Output    string         `json:"output,omitempty"`
	OK        bool           `json:"ok"`
}

// Workflow is what the capture step returns: the shape of the work, without its results.
type Workflow struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	Request   string `json:"request"`
	// Steps lists tool names in order. Tools in the same step ran in parallel.
	Steps [][]string `json:"steps"`
}

// DecideInput is what the decide step receives.
type DecideInput struct {
	Workflow Workflow               `json:"workflow"`
	Groups   []skills.WorkflowGroup `json:"groups"`
	Skills   []ExistingSkill        `json:"skills"`
}

// ExistingSkill is a skill the agent already has.
type ExistingSkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Decision is what the decide step returns. An empty group ignores the workflow.
type Decision struct {
	Group  string `json:"group"`
	Create bool   `json:"create"`
	Reason string `json:"reason,omitempty"`
}

// DraftInput is what the draft step receives. Runs whose session was deleted are missing.
type DraftInput struct {
	Group  skills.WorkflowGroup `json:"group"`
	Reason string               `json:"reason,omitempty"`
	Runs   []FinishedRun        `json:"runs"`
}

// SkillDraft is what the draft step returns.
type SkillDraft struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
}

// Proposal is what the on_proposal step receives. ID stays the same when the step is retried.
type Proposal struct {
	ID string `json:"id"`
	SkillDraft
	Group  string   `json:"group"`
	Reason string   `json:"reason,omitempty"`
	Tools  []string `json:"tools"`
	Runs   []string `json:"runs"`
	// Requested is true when a tool asked for this skill instead of the decide step.
	Requested bool `json:"requested,omitempty"`
}

// convert copies a value into another shape through JSON, which is also how steps in other languages see it.
func convert(from, to any) error {
	raw, err := json.Marshal(from)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, to); err != nil {
		return fmt.Errorf("unexpected shape: %w", err)
	}
	return nil
}
