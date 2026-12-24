// Defines what each lifecycle step receives and returns. The JSON names are a public contract for every SDK.
package lifecycle

import "time"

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
	Turns     int    `json:"turns"`
	Idle      bool   `json:"idle"`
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

// MemorySnapshot is what memory.save stores. A retry repeats the same ID.
type MemorySnapshot struct {
	ID        string         `json:"id"`
	SessionID string         `json:"session_id"`
	UserID    string         `json:"user_id"`
	Fields    map[string]any `json:"fields"`
	CreatedAt time.Time      `json:"created_at"`
}

// MemoryQuery asks memory.load for what is known about the user of a run.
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
}

// RunToJudge is a finished run with its messages and the questions to answer about it.
type RunToJudge struct {
	FinishedRun
	Checks   map[string]string `json:"checks"`
	Messages []Message         `json:"messages"`
}

// Judgement holds one score from 0 to 1 for each check.
type Judgement struct {
	Scores map[string]float64 `json:"scores"`
}

// EvalResult is what evals_improvement.on_result receives. It never contains conversation text.
type EvalResult struct {
	FinishedRun
	Scores map[string]float64 `json:"scores"`
}

// Workflow is the order in which a run used tools. Arguments are listed by name only.
type Workflow struct {
	Tools []string       `json:"tools"`
	Steps []WorkflowStep `json:"steps"`
}

// WorkflowStep is one tool call of a workflow.
type WorkflowStep struct {
	Tool      string   `json:"tool"`
	Arguments []string `json:"arguments,omitempty"`
}

// WorkflowGroup is a set of runs that did the same job.
type WorkflowGroup struct {
	ID       string         `json:"id"`
	Tools    []string       `json:"tools"`
	Steps    []WorkflowStep `json:"steps"`
	Runs     int            `json:"runs"`
	Proposed bool           `json:"proposed"`
}

// WorkflowToMatch asks skills_improvement.match which known group a run belongs to.
type WorkflowToMatch struct {
	Agent    string          `json:"agent"`
	Workflow Workflow        `json:"workflow"`
	Groups   []WorkflowGroup `json:"groups"`
}

// WorkflowMatch names the group, or is empty when the workflow is new.
type WorkflowMatch struct {
	Group string `json:"group"`
}

// SkillToDraft is a repeated workflow that skills_improvement.draft turns into a skill.
type SkillToDraft struct {
	Agent string            `json:"agent"`
	Group WorkflowGroup     `json:"group"`
	Tools map[string]string `json:"tools"`
}

// SkillDraft is a skill that a person has not reviewed yet.
type SkillDraft struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
}

// SkillProposal is a draft with the runs behind it. A retry repeats the same ID.
type SkillProposal struct {
	SkillDraft
	ID    string   `json:"id"`
	Agent string   `json:"agent"`
	Tools []string `json:"tools"`
	Runs  int      `json:"runs"`
}
