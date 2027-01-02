// Harnest's own version of every lifecycle step, and the data that steps receive and return.
package harnest

import (
	"context"
	"errors"
	"time"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

// Message is one line of a conversation. Tool calls and results are rendered as text. The role "schedule" marks a
// prompt that a schedule sent instead of the user.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
	Tool string `json:"tool,omitempty"`
}

// MemoryProgress says how much of a conversation is not in memory yet.
type MemoryProgress struct {
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id"`
	// Turns counts what the user sent. Scheduled prompts are left out.
	Turns int  `json:"turns"`
	Idle  bool `json:"idle"`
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
	// Scheduled is true when a schedule started the run instead of a user.
	Scheduled bool `json:"scheduled"`
}

// RunToJudge is a finished run with its messages and the questions about it.
type RunToJudge struct {
	FinishedRun
	// Source is "run" for a finished conversation turn and "test" for a case of `harnest test --evals`.
	Source  string `json:"source"`
	Request string `json:"request"`
	Answer  string `json:"answer"`
	// Expected is the reference answer of a test case. Live runs have none.
	Expected string            `json:"expected,omitempty"`
	Checks   map[string]string `json:"checks"`
	Messages []Message         `json:"messages"`
}

// Judgement holds one score from 0 to 1 for each check.
type Judgement struct {
	Scores map[string]float64 `json:"scores"`
	// Reasons explains scores in the output of `harnest test --evals`. They are never stored for live runs.
	Reasons map[string]string `json:"reasons,omitempty"`
}

// EvalResult holds the scores of a run. It never contains conversation text.
type EvalResult struct {
	FinishedRun
	Scores map[string]float64 `json:"scores"`
	// Versions says which version of the evaluator produced each score.
	Versions map[string]string `json:"versions"`
	// PassScore is the project's lowest passing score.
	PassScore float64 `json:"pass_score"`
}

// WorkflowRun is one completed run, as the capture step sees it.
type WorkflowRun struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	UserID    string `json:"user_id,omitempty"`
	Agent     string `json:"agent"`
	Status    string `json:"status"`
	// Outcome is "succeeded" or "failed" when a tool called ctx.Skills().RecordOutcome, otherwise empty.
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

// Workflow is the shape of a run: the request and the tools, in order.
type Workflow struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	Request   string `json:"request"`
	// Steps lists tool names in order. Tools in the same step ran in parallel.
	Steps [][]string `json:"steps"`
	// Facts holds whatever your Decide wants to know about the run, up to 2000 bytes of JSON. Harnest stores them with
	// the run, also after its conversation is deleted, and never reads them.
	Facts map[string]any `json:"facts,omitempty"`
}

// WorkflowRef points at one run inside a stored session.
type WorkflowRef struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	// Facts is what your Capture recorded about the run.
	Facts map[string]any `json:"facts,omitempty"`
}

// WorkflowGroup counts the runs that did the same kind of work.
type WorkflowGroup struct {
	Name  string     `json:"name"`
	Steps [][]string `json:"steps"`
	// Runs holds the latest 20 runs. Count includes older ones.
	Runs  []WorkflowRef `json:"runs"`
	Count int           `json:"count"`
	// Status is open, proposed, published, rejected or retired.
	Status     string `json:"status"`
	ProposalID string `json:"proposal_id,omitempty"`
	LastSeen   int64  `json:"last_seen,omitempty"`
}

// ExistingSkill is a skill the agent already has.
type ExistingSkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// DecideInput is what the decide step receives.
type DecideInput struct {
	Workflow Workflow        `json:"workflow"`
	Groups   []WorkflowGroup `json:"groups"`
	Skills   []ExistingSkill `json:"skills"`
}

// SkillDecision places a workflow in a group. An empty group ignores the workflow.
type SkillDecision struct {
	Group  string `json:"group"`
	Create bool   `json:"create"`
	Reason string `json:"reason,omitempty"`
}

// DraftInput is what the draft step receives. Runs whose session was deleted are missing.
type DraftInput struct {
	Group  WorkflowGroup `json:"group"`
	Reason string        `json:"reason,omitempty"`
	Runs   []WorkflowRun `json:"runs"`
}

// SkillDraft is a skill that nobody has reviewed yet.
type SkillDraft struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
}

// SkillProposal is a draft with the runs behind it. OnProposal may run twice, so write by ID.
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
	return runStepWith(ctx, step, "", with, in, out)
}

// runStepWith does the same for a step that has more than one Harnest version.
func runStepWith(ctx context.Context, step, builtin string, with map[string]any, in, out any) error {
	c, ok := unit.FromContext(ctx)
	// The builtins need the runtime's models and stores, which exist only while an agent runs.
	if !ok {
		return errors.New("harnest: " + step + " can only run inside a lifecycle step; pass on the context that the step received")
	}
	return c.RunStepWith(ctx, step, builtin, with, in, out)
}

// EveryTurns looks for memories after n user messages, and when a conversation goes idle.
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

// CaptureWorkflow keeps completed runs that used at least two tools, all of which worked.
func CaptureWorkflow(ctx context.Context, run WorkflowRun) (out *Workflow, err error) {
	err = runStep(ctx, "skills_improvement.capture", nil, run, &out)
	return out, err
}

// DecideSkill asks the decision model which runs are alike and whether they are worth a skill after n of them.
//
//go:noinline
func DecideSkill(n int) func(context.Context, DecideInput) (SkillDecision, error) {
	with := map[string]any{"runs": n}
	return func(ctx context.Context, in DecideInput) (out SkillDecision, err error) {
		if describeOptions(ctx, with) {
			return out, nil
		}
		err = runStepWith(ctx, "skills_improvement.decide", "decide_skill", with, in, &out)
		return out, err
	}
}

// SameToolSequence groups runs that used the same tools in the same order. It needs no decision model.
//
//go:noinline
func SameToolSequence(n int) func(context.Context, DecideInput) (SkillDecision, error) {
	with := map[string]any{"runs": n}
	return func(ctx context.Context, in DecideInput) (out SkillDecision, err error) {
		if describeOptions(ctx, with) {
			return out, nil
		}
		err = runStepWith(ctx, "skills_improvement.decide", "same_tool_sequence", with, in, &out)
		return out, err
	}
}

// DraftSkill asks the small model to write the skill, without details of individual users.
func DraftSkill(ctx context.Context, in DraftInput) (out *SkillDraft, err error) {
	err = runStep(ctx, "skills_improvement.draft", nil, in, &out)
	return out, err
}

// SaveProposal stores the draft in the project's database, withheld from the agent until a person releases it.
func SaveProposal(ctx context.Context, p SkillProposal) error {
	return runStepWith(ctx, "skills_improvement.on_proposal", "save_proposal", nil, p, nil)
}

// ReleaseSkill stores the draft and gives it to the agent from the next turn, without waiting for a person. It
// replaces an earlier version of the same name. Call it from your own OnProposal to release only what your rule allows.
func ReleaseSkill(ctx context.Context, p SkillProposal) error {
	return runStepWith(ctx, "skills_improvement.on_proposal", "release_skill", nil, p, nil)
}
