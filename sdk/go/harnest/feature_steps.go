// Harnest's own version of every lifecycle step, and the data that steps receive and return.
package harnest

import (
	"context"
	"errors"
	"time"

	"github.com/usefused/harnest/sdk/go/unit"
)

// Message is one line of a conversation. Tool calls and results are rendered as text.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
	Tool string `json:"tool,omitempty"`
}

// MemoryProgress says how much of a conversation is not in memory yet.
type MemoryProgress struct {
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
	Turns     int    `json:"turns"`
	Idle      bool   `json:"idle"`
}

// MemoryInput is the part of a conversation to extract details from.
type MemoryInput struct {
	SessionID       string            `json:"session_id"`
	UserID          string            `json:"user_id"`
	Capture         map[string]string `json:"capture"`
	Messages        []Message         `json:"messages"`
	Known           any               `json:"known,omitempty"`
	PreviousSummary string            `json:"previous_summary,omitempty"`
}

// MemoryExtract holds the details that were found. Empty fields mean nothing was worth keeping.
type MemoryExtract struct {
	Fields  map[string]any `json:"fields"`
	Summary string         `json:"summary,omitempty"`
}

// MemorySnapshot is what Save stores. Save may run twice, so write by ID.
type MemorySnapshot struct {
	ID        string         `json:"id"`
	SessionID string         `json:"session_id"`
	UserID    string         `json:"user_id"`
	Fields    map[string]any `json:"fields"`
	CreatedAt time.Time      `json:"created_at"`
}

// MemoryQuery asks for what is known about the user of a run.
type MemoryQuery struct {
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
	Text      string `json:"text"`
	MaxBytes  int    `json:"max_bytes"`
}

// ContextUse says how full the model's context is. Characters and Limit use the same unit.
type ContextUse struct {
	SessionID  string `json:"session_id"`
	Messages   int    `json:"messages"`
	Characters int    `json:"characters"`
	Limit      int    `json:"limit"`
}

// History is the older part of a conversation to shorten.
type History struct {
	SessionID       string    `json:"session_id"`
	Messages        []Message `json:"messages"`
	PreviousSummary string    `json:"previous_summary,omitempty"`
}

// Summary replaces older messages in the model's context. The conversation itself stays stored.
type Summary struct {
	Summary string `json:"summary"`
}

// FinishedRun identifies a completed answer.
type FinishedRun struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
	Agent     string `json:"agent"`
}

// RunToJudge is a finished run with its messages and the questions about it.
type RunToJudge struct {
	FinishedRun
	Checks   map[string]string `json:"checks"`
	Messages []Message         `json:"messages"`
}

// Judgement holds one score from 0 to 1 for each check.
type Judgement struct {
	Scores map[string]float64 `json:"scores"`
}

// EvalResult holds the scores of a run. It never contains conversation text.
type EvalResult struct {
	FinishedRun
	Scores map[string]float64 `json:"scores"`
}

// WorkflowStep is one tool call. Arguments are listed by name only.
type WorkflowStep struct {
	Tool      string   `json:"tool"`
	Arguments []string `json:"arguments,omitempty"`
}

// Workflow is the order in which a run used tools.
type Workflow struct {
	Tools []string       `json:"tools"`
	Steps []WorkflowStep `json:"steps"`
}

// WorkflowGroup is a set of runs that did the same job.
type WorkflowGroup struct {
	ID       string         `json:"id"`
	Tools    []string       `json:"tools"`
	Steps    []WorkflowStep `json:"steps"`
	Runs     int            `json:"runs"`
	Proposed bool           `json:"proposed"`
}

// WorkflowToMatch asks which known group a run belongs to.
type WorkflowToMatch struct {
	Agent    string          `json:"agent"`
	Workflow Workflow        `json:"workflow"`
	Groups   []WorkflowGroup `json:"groups"`
}

// WorkflowMatch names the group, or is empty when the workflow is new.
type WorkflowMatch struct {
	Group string `json:"group"`
}

// SkillToDraft is a repeated workflow with the descriptions of its tools.
type SkillToDraft struct {
	Agent string            `json:"agent"`
	Group WorkflowGroup     `json:"group"`
	Tools map[string]string `json:"tools"`
}

// SkillDraft is a skill that nobody has reviewed yet.
type SkillDraft struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
}

// SkillProposal is a draft with the runs behind it. OnProposal may run twice, so write by ID.
type SkillProposal struct {
	SkillDraft
	ID    string   `json:"id"`
	Agent string   `json:"agent"`
	Tools []string `json:"tools"`
	Runs  int      `json:"runs"`
}

// optionsKey asks a trigger for its options.
type optionsKey struct{}

// describeOptions answers the registry's question and reports whether it was asked.
func describeOptions(ctx context.Context, with map[string]any) bool {
	out, asked := ctx.Value(optionsKey{}).(*map[string]any)
	if asked {
		*out = with
	}
	return asked
}

// runStep asks the runtime for Harnest's version of a step.
func runStep(ctx context.Context, step string, with map[string]any, in, out any) error {
	c, ok := unit.FromContext(ctx)
	// The builtins need the runtime's models and stores, which exist only while an agent runs.
	if !ok {
		return errors.New("harnest: " + step + " can only run inside a lifecycle step; pass on the context that the step received")
	}
	return c.RunStep(ctx, step, with, in, out)
}

// EveryTurns stores memory after n user messages, and when a conversation goes idle.
//
//go:noinline
func EveryTurns(n int) func(context.Context, MemoryProgress) (bool, error) {
	with := map[string]any{"turns": n}
	return func(ctx context.Context, p MemoryProgress) (due bool, err error) {
		if describeOptions(ctx, with) {
			return false, nil
		}
		err = runStep(ctx, "memory.when", with, p, &due)
		return due, err
	}
}

// ExtractMemory asks the small model for the captured details and an updated summary.
func ExtractMemory(ctx context.Context, in MemoryInput) (out MemoryExtract, err error) {
	err = runStep(ctx, "memory.extract", nil, in, &out)
	return out, err
}

// SaveMemory writes a snapshot to Harnest's memory store for the user of the current run.
func SaveMemory(ctx context.Context, s MemorySnapshot) error {
	return runStep(ctx, "memory.save", nil, s, nil)
}

// LoadMemory reads the newest details about the user of the current run.
func LoadMemory(ctx context.Context, q MemoryQuery) (out any, err error) {
	err = runStep(ctx, "memory.load", nil, q, &out)
	return out, err
}

// NearContextLimit shortens a conversation once it fills this part of the context, such as 0.8.
//
//go:noinline
func NearContextLimit(ratio float64) func(context.Context, ContextUse) (bool, error) {
	with := map[string]any{"ratio": ratio}
	return func(ctx context.Context, use ContextUse) (due bool, err error) {
		if describeOptions(ctx, with) {
			return false, nil
		}
		err = runStep(ctx, "compaction.when", with, use, &due)
		return due, err
	}
}

// SummarizeHistory asks the small model to update the summary with older messages.
func SummarizeHistory(ctx context.Context, h History) (out Summary, err error) {
	err = runStep(ctx, "compaction.summarize", nil, h, &out)
	return out, err
}

// SampleRuns scores this part of all finished runs, such as 0.1 for one in ten.
//
//go:noinline
func SampleRuns(rate float64) func(context.Context, FinishedRun) (bool, error) {
	with := map[string]any{"rate": rate}
	return func(ctx context.Context, run FinishedRun) (chosen bool, err error) {
		if describeOptions(ctx, with) {
			return false, nil
		}
		err = runStep(ctx, "evals_improvement.select", with, run, &chosen)
		return chosen, err
	}
}

// JudgeRun asks the decision model every check in one call.
func JudgeRun(ctx context.Context, run RunToJudge) (out Judgement, err error) {
	err = runStep(ctx, "evals_improvement.judge", nil, run, &out)
	return out, err
}

// RecordScores stores the scores and sends them to the evaluation exporter, when there is one.
func RecordScores(ctx context.Context, result EvalResult) error {
	return runStep(ctx, "evals_improvement.on_result", nil, result, nil)
}

// MatchWorkflow asks the decision model which known group does the same job. An identical order of tools needs no model.
func MatchWorkflow(ctx context.Context, w WorkflowToMatch) (out WorkflowMatch, err error) {
	err = runStep(ctx, "skills_improvement.match", nil, w, &out)
	return out, err
}

// DraftSkill asks the small model to write a skill for a repeated workflow.
func DraftSkill(ctx context.Context, s SkillToDraft) (out SkillDraft, err error) {
	err = runStep(ctx, "skills_improvement.draft", nil, s, &out)
	return out, err
}

// SaveProposal stores a draft until a person approves it with `harnest skills learning approve`.
func SaveProposal(ctx context.Context, p SkillProposal) error {
	return runStep(ctx, "skills_improvement.on_proposal", nil, p, nil)
}
