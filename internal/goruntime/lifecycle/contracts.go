// Defines what each lifecycle step receives and returns. The JSON names are a public contract for every SDK.
package lifecycle

import (
	"time"

	"harnest.dev/harnest/internal/goruntime/skills"
)

// RoleSchedule is the role of a prompt that a schedule sent. Steps that look for the user's words skip it.
const RoleSchedule = "schedule"

// Message is one line of a conversation as a step sees it. Tool calls and results are rendered as text.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
	Tool string `json:"tool,omitempty"`
}

// MemoryProgress tells memory.when how much of a conversation is not in memory yet.
type MemoryProgress struct {
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
	// Turns counts what the user sent. Scheduled prompts are left out.
	Turns int  `json:"turns"`
	Idle  bool `json:"idle"`
}

// MemoryInput is the part of a conversation that memory.extract reads.
type MemoryInput struct {
	SessionID       string            `json:"session_id"`
	UserID          string            `json:"user_id"`
	Capture         map[string]string `json:"capture"`
	Messages        []Message         `json:"messages"`
	Known           any               `json:"known,omitempty"`
	PreviousSummary string            `json:"previous_summary,omitempty"`
}

// MemoryExtract is what memory.extract found. Empty fields mean nothing was worth keeping.
type MemoryExtract struct {
	Fields  map[string]any `json:"fields"`
	Summary string         `json:"summary,omitempty"`
}

// MemorySnapshot is what the project's memory.save receives. A retry repeats the same ID.
type MemorySnapshot struct {
	ID        string         `json:"id"`
	SessionID string         `json:"session_id"`
	UserID    string         `json:"user_id"`
	Fields    map[string]any `json:"fields"`
	CreatedAt time.Time      `json:"created_at"`
}

// MemoryQuery asks the project's memory.load for what it knows about the user of a run.
type MemoryQuery struct {
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
	Text      string `json:"text"`
	MaxBytes  int    `json:"max_bytes"`
}

// ContextUse tells compaction.when how full the model's context is.
type ContextUse struct {
	SessionID  string `json:"session_id"`
	Messages   int    `json:"messages"`
	Characters int    `json:"characters"`
	Limit      int    `json:"limit"`
}

// History is the older part of a conversation that compaction.summarize shortens.
type History struct {
	SessionID       string    `json:"session_id"`
	Messages        []Message `json:"messages"`
	PreviousSummary string    `json:"previous_summary,omitempty"`
}

// Summary is the result of compaction.summarize.
type Summary struct {
	Summary string `json:"summary"`
}

// FinishedRun identifies a completed answer for evals_improvement.select.
type FinishedRun struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
	Agent     string `json:"agent"`
	// Scheduled is true when a schedule started the run instead of a user.
	Scheduled bool `json:"scheduled"`
}

// RunToJudge is a finished run with its messages and the questions to answer about it.
type RunToJudge struct {
	FinishedRun
	// Source is SourceRun or SourceTest.
	Source  string `json:"source"`
	Request string `json:"request"`
	Answer  string `json:"answer"`
	// Expected is the reference answer of a test case. Live runs have none.
	Expected string            `json:"expected,omitempty"`
	Checks   map[string]string `json:"checks"`
	Messages []Message         `json:"messages"`
}

// Where a run to judge comes from.
const (
	SourceRun  = "run"
	SourceTest = "test"
)

// Judgement holds one score from 0 to 1 for each check.
type Judgement struct {
	Scores map[string]float64 `json:"scores"`
	// Reasons may quote the conversation, so they are shown for test cases and never stored for live runs.
	Reasons map[string]string `json:"reasons,omitempty"`
}

// EvalResult is what evals_improvement.on_result receives. It never contains conversation text.
type EvalResult struct {
	FinishedRun
	Scores map[string]float64 `json:"scores"`
	// Versions says which version of the evaluator produced each score.
	Versions map[string]string `json:"versions"`
	// PassScore is the project's lowest passing score.
	PassScore float64 `json:"pass_score"`
}

// Outcomes a tool can record for the run it belongs to.
const (
	OutcomeSucceeded = "succeeded"
	OutcomeFailed    = "failed"
)

// WorkflowRun is what skills_improvement.capture receives: one completed run, rebuilt from the agent's own record.
type WorkflowRun struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id,omitempty"`
	Agent     string `json:"agent"`
	Status    string `json:"status"`
	// Outcome is empty unless a tool recorded one.
	Outcome   string         `json:"outcome,omitempty"`
	Request   string         `json:"request"`
	Answer    string         `json:"answer"`
	ToolCalls []WorkflowCall `json:"tool_calls"`
}

// WorkflowCall is one tool the run used. Calls with the same step number ran in parallel.
type WorkflowCall struct {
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
	// Facts holds whatever the project wants to decide on. Harnest stores them with the run and never reads them.
	Facts map[string]any `json:"facts,omitempty"`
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

// SkillDecision is what the decide step returns. An empty group ignores the workflow.
type SkillDecision struct {
	Group  string `json:"group"`
	Create bool   `json:"create"`
	Reason string `json:"reason,omitempty"`
}

// DraftInput is what the draft step receives. Runs whose session was deleted are missing.
type DraftInput struct {
	Group  skills.WorkflowGroup `json:"group"`
	Reason string               `json:"reason,omitempty"`
	Runs   []WorkflowRun        `json:"runs"`
}

// SkillDraft is what the draft step returns.
type SkillDraft struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
}

// SkillProposal is what the on_proposal step receives. ID stays the same when the step is retried.
type SkillProposal struct {
	ID string `json:"id"`
	// UserID names the only user the skill is for. It is empty when everyone shares the agent's skills.
	UserID string `json:"user_id,omitempty"`
	SkillDraft
	Group  string   `json:"group"`
	Reason string   `json:"reason,omitempty"`
	Tools  []string `json:"tools"`
	Runs   []string `json:"runs"`
	// Requested is true when a tool asked for this skill instead of the decide step.
	Requested bool `json:"requested,omitempty"`
}
