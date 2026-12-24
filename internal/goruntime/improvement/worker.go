// File worker.go runs the four steps for each finished run, one run at a time, after the user has their answer.
package improvement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/skills"
)

const (
	maxQueuedRuns = 64
	jobTimeout    = 5 * time.Minute
)

// drainTimeout bounds how long shutdown waits for runs that already finished. Tests shorten it.
var drainTimeout = 10 * time.Second

// UnitRunner calls a step written by the user.
type UnitRunner func(ctx context.Context, unit string, run skills.WorkflowRun, input map[string]any) (any, error)

// Config connects the worker to one agent.
type Config struct {
	Agent string
	Spec  agentir.FeatureSpec
	// Models holds the connections that are set, by role.
	Models map[string]*Model
	Review *skills.SkillReview
	// Skills lists what the agent can already do.
	Skills func(ctx context.Context) []ExistingSkill
	// LoadRun rebuilds a run from the session store. It returns nil when the session is gone.
	LoadRun func(ctx context.Context, run skills.WorkflowRun) (*FinishedRun, error)
	RunUnit UnitRunner
	Logger  *slog.Logger
}

// Worker runs the steps in the background.
type Worker struct {
	cfg     Config
	missing []string
	jobs    chan skills.WorkflowRun
	done    chan struct{}
	cancel  context.CancelFunc
	ctx     context.Context

	mu       sync.Mutex
	closed   bool
	outcomes map[string]bool
	requests map[string]request
}

// request is a skill a tool asked for during its run.
type request struct {
	name, reason string
}

// Start begins processing finished runs. It stays idle when a model that a built-in step needs is not set.
func Start(cfg Config) *Worker {
	ctx, cancel := context.WithCancel(context.Background())
	w := &Worker{
		cfg:      cfg,
		jobs:     make(chan skills.WorkflowRun, maxQueuedRuns),
		done:     make(chan struct{}),
		ctx:      ctx,
		cancel:   cancel,
		outcomes: map[string]bool{},
		requests: map[string]request{},
	}
	w.missing = w.missingRoles()
	go w.loop()
	return w
}

// MissingRoles lists the model roles that must be set before the feature runs.
func (w *Worker) MissingRoles() []string {
	return w.missing
}

// missingRoles checks only built-in steps; a user's step brings its own way to decide or write.
func (w *Worker) missingRoles() []string {
	var missing []string
	for _, step := range []string{agentir.StepDecide, agentir.StepDraft} {
		role := neededRole(w.step(step).Builtin)
		if role != "" && w.cfg.Models[role] == nil {
			missing = append(missing, role)
		}
	}
	return missing
}

// step returns the function configured for a step.
func (w *Worker) step(name string) agentir.StepSpec {
	return w.cfg.Spec.ResolveStep(agentir.FeatureSkillsImprovement, name)
}

// RecordOutcome remembers whether a run did what the user needed. It is read when the run ends.
func (w *Worker) RecordOutcome(runID string, successful bool) {
	// Nothing reads the note while the feature is idle.
	if len(w.missing) > 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	// One failure is enough: a later success from another tool must not hide it.
	if previous, ok := w.outcomes[runID]; ok && !previous {
		return
	}
	w.outcomes[runID] = successful
}

// RequestSkill asks for a draft from the current run. It reports false when the feature is idle.
func (w *Worker) RequestSkill(runID, name, reason string) bool {
	if len(w.missing) > 0 {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.requests[runID] = request{name: name, reason: reason}
	return true
}

// Forget drops what tools recorded for a run that did not finish.
func (w *Worker) Forget(runID string) {
	w.takeNotes(runID)
}

// Submit queues a finished run. It never blocks the agent.
func (w *Worker) Submit(run skills.WorkflowRun) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || len(w.missing) > 0 {
		return
	}
	select {
	case w.jobs <- run:
	default:
		// Losing one example of a repeated workflow is better than slowing the agent down.
		w.cfg.Logger.Warn("skills_improvement skipped a run because too many are waiting", "run_id", run.RunID)
	}
}

// Close finishes the queued runs within a short limit, then stops.
func (w *Worker) Close() error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.jobs)
	}
	w.mu.Unlock()
	select {
	case <-w.done:
	case <-time.After(drainTimeout):
		w.cancel()
		<-w.done
	}
	w.cancel()
	return nil
}

// loop handles one run at a time so two runs never race to propose the same skill.
func (w *Worker) loop() {
	defer close(w.done)
	for run := range w.jobs {
		w.handle(run)
	}
}

// handle keeps every failure away from the user, including a panic in a step.
func (w *Worker) handle(run skills.WorkflowRun) {
	ctx, cancel := context.WithTimeout(w.ctx, jobTimeout)
	defer cancel()
	defer func() {
		if cause := recover(); cause != nil {
			w.cfg.Logger.Error("skills_improvement stopped on a run", "run_id", run.RunID, "error", fmt.Sprint(cause))
		}
	}()
	if err := w.process(ctx, run); err != nil {
		w.cfg.Logger.Error("skills_improvement failed on a run", "run_id", run.RunID, "error", err.Error())
	}
}

// process takes one run from capture to proposal.
func (w *Worker) process(ctx context.Context, ref skills.WorkflowRun) error {
	outcome, asked := w.takeNotes(ref.RunID)
	run, err := w.load(ctx, ref)
	if err != nil || run == nil {
		return err
	}
	run.Outcome = outcome
	if asked != nil {
		return w.draftRequested(ctx, *run, *asked)
	}
	var flow *Workflow
	if err := w.call(ctx, agentir.StepCapture, ref, run, &flow); err != nil || flow == nil {
		return err
	}
	return w.decide(ctx, ref, *flow)
}

// decide counts the workflow in its group and proposes a skill once the group is ready.
func (w *Worker) decide(ctx context.Context, ref skills.WorkflowRun, flow Workflow) error {
	groups, err := w.cfg.Review.Groups(ctx)
	if err != nil {
		return err
	}
	var decision Decision
	in := DecideInput{Workflow: flow, Groups: groups, Skills: w.cfg.Skills(ctx)}
	if err := w.call(ctx, agentir.StepDecide, ref, in, &decision); err != nil || strings.TrimSpace(decision.Group) == "" {
		return err
	}
	group, err := w.cfg.Review.AddRun(ctx, decision.Group, flow.Steps, ref)
	// A group that already has a proposal is never drafted twice, whatever the step says.
	if err != nil || !decision.Create || group.Status != skills.GroupOpen {
		return err
	}
	return w.propose(ctx, ref, group, decision.Reason, proposalID(w.cfg.Agent, group.Name, ""), false)
}

// draftRequested handles a skill a tool asked for by name. The tool already decided, so capture and decide are skipped.
func (w *Worker) draftRequested(ctx context.Context, run FinishedRun, asked request) error {
	// The tool also reported that this run did not work.
	if run.Outcome == OutcomeFailed {
		return nil
	}
	ref := skills.WorkflowRun{RunID: run.RunID, SessionID: run.SessionID}
	group, err := w.cfg.Review.AddRun(ctx, asked.name, workflowOf(run).Steps, ref)
	if err != nil {
		return err
	}
	return w.propose(ctx, ref, group, asked.reason, proposalID(w.cfg.Agent, group.Name, run.RunID), true)
}

// propose drafts the skill and hands it to the last step.
func (w *Worker) propose(ctx context.Context, ref skills.WorkflowRun, group skills.WorkflowGroup, reason, id string, requested bool) error {
	runs, err := w.recentRuns(ctx, group)
	if err != nil {
		return err
	}
	in := DraftInput{Group: group, Reason: reason, Runs: runs}
	var draft *SkillDraft
	if err := w.call(ctx, agentir.StepDraft, ref, in, &draft); err != nil || draft == nil {
		return err
	}
	if strings.TrimSpace(draft.Name) == "" || strings.TrimSpace(draft.Instructions) == "" {
		return errors.New("the draft step returned a skill without a name or instructions")
	}
	proposal := Proposal{ID: id, SkillDraft: *draft, Group: group.Name, Reason: reason, Requested: requested}
	for _, step := range group.Steps {
		proposal.Tools = append(proposal.Tools, step...)
	}
	for _, member := range group.Runs {
		proposal.Runs = append(proposal.Runs, member.RunID)
	}
	if err := w.call(ctx, agentir.StepOnProposal, ref, proposal, nil); err != nil {
		return err
	}
	return w.cfg.Review.MarkProposed(ctx, group.Name, id)
}

// recentRuns loads the group's latest runs. Runs whose session was deleted are left out.
func (w *Worker) recentRuns(ctx context.Context, group skills.WorkflowGroup) ([]FinishedRun, error) {
	runs := []FinishedRun{}
	for _, member := range group.Runs[max(0, len(group.Runs)-maxDraftRuns):] {
		run, err := w.load(ctx, member)
		if err != nil {
			return nil, err
		}
		if run != nil {
			runs = append(runs, *run)
		}
	}
	return runs, nil
}

// load rebuilds a run and fills in what the session record does not hold.
func (w *Worker) load(ctx context.Context, ref skills.WorkflowRun) (*FinishedRun, error) {
	run, err := w.cfg.LoadRun(ctx, ref)
	if err != nil || run == nil {
		return nil, err
	}
	run.Agent = w.cfg.Agent
	run.SessionID = ref.SessionID
	return run, nil
}

// call runs a step, either the user's unit or the built-in, and decodes its result into out.
func (w *Worker) call(ctx context.Context, step string, ref skills.WorkflowRun, input, out any) error {
	spec := w.step(step)
	var result any
	var err error
	if spec.Unit != "" {
		data := map[string]any{}
		if err = convert(input, &data); err == nil {
			result, err = w.cfg.RunUnit(ctx, spec.Unit, ref, data)
		}
	} else {
		result, err = w.builtin(ctx, spec, input)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", step, err)
	}
	// The last step has no result, and "nothing" is a valid answer from the others.
	if out == nil || result == nil {
		return nil
	}
	if err := convert(result, out); err != nil {
		return fmt.Errorf("%s returned an %w", step, err)
	}
	return nil
}

// RunBuiltin runs Harnest's version of a step for user code that wraps it. It never calls the user's unit.
func (w *Worker) RunBuiltin(ctx context.Context, step string, spec agentir.StepSpec, input any) (any, error) {
	// Without a named built-in, use the default for the step.
	if spec.Builtin == "" {
		spec = agentir.FeatureSpec{}.ResolveStep(agentir.FeatureSkillsImprovement, step)
	}
	return w.builtin(ctx, spec, input)
}

// builtin decodes the input for one built-in and runs it.
func (w *Worker) builtin(ctx context.Context, spec agentir.StepSpec, input any) (any, error) {
	switch spec.Builtin {
	case agentir.BuiltinCaptureWorkflow:
		return withInput(input, func(run FinishedRun) (any, error) {
			// Return a plain nil so callers in every language see "nothing".
			if flow := captureWorkflow(run); flow != nil {
				return flow, nil
			}
			return nil, nil
		})
	case agentir.BuiltinDecideSkill:
		return withInput(input, func(in DecideInput) (any, error) {
			return decideSkill(ctx, w.cfg.Models[agentir.ModelRoleDecision], in, spec.RunsOption())
		})
	case agentir.BuiltinSameToolSequence:
		return withInput(input, func(in DecideInput) (any, error) {
			return sameToolSequence(in, spec.RunsOption()), nil
		})
	case agentir.BuiltinDraftSkill:
		return withInput(input, func(in DraftInput) (any, error) {
			return draftSkill(ctx, w.cfg.Models[agentir.ModelRoleSmall], in)
		})
	case agentir.BuiltinSaveProposal:
		return withInput(input, func(p Proposal) (any, error) {
			return nil, saveProposal(ctx, w.cfg.Review, p)
		})
	default:
		return nil, fmt.Errorf("unknown built-in step %q", spec.Builtin)
	}
}

// withInput decodes a step's input and passes it on.
func withInput[In any](input any, run func(In) (any, error)) (any, error) {
	var in In
	if err := convert(input, &in); err != nil {
		return nil, fmt.Errorf("the input has an %w", err)
	}
	return run(in)
}

// takeNotes returns and clears what tools recorded for a run. Subagent runs add "_<call>" to their parent's id.
func (w *Worker) takeNotes(runID string) (string, *request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	outcome := ""
	for id, successful := range w.outcomes {
		if id != runID && !strings.HasPrefix(id, runID+"_") {
			continue
		}
		delete(w.outcomes, id)
		if !successful {
			outcome = OutcomeFailed
		} else if outcome == "" {
			outcome = OutcomeSucceeded
		}
	}
	var asked *request
	for id, req := range w.requests {
		if id == runID || strings.HasPrefix(id, runID+"_") {
			delete(w.requests, id)
			asked = &req
		}
	}
	return outcome, asked
}

// proposalID gives a retried proposal the same id. Requests include the run, so a tool can ask for a new version.
func proposalID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:12])
}
