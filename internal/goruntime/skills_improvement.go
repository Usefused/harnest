// File skills_improvement.go connects the skills_improvement feature to one runtime: models, runs, user steps, and callbacks.
package goruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/improvement"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// LearnedSkillsPath returns where learned skills are stored below a project or working directory.
func LearnedSkillsPath(dir string) string {
	return filepath.Join(dir, ".harnest", "learning", "skills.json")
}

// Every function here that uses the skills packages checks features.Skills itself. The compiler removes
// code only within one function, and slim agents must not carry the packages.

// skillsFeature returns the feature's settings, or false when its lifecycle file is absent.
func (r *Runtime) skillsFeature() (agentir.FeatureSpec, bool) {
	spec, ok := r.Document.Runtime.Features[agentir.FeatureSkillsImprovement]
	return spec, ok && r.Document.Entrypoint.Kind == "agent"
}

// initSkillLearning opens the store of learned skills when the feature is on.
func (r *Runtime) initSkillLearning(opts BuildOptions) error {
	spec, on := r.skillsFeature()
	if !features.Skills || !on {
		return nil
	}
	path := strings.TrimSpace(opts.SkillLearningPersistencePath)
	if path == "" && strings.TrimSpace(r.BaseDir) != "" {
		path = LearnedSkillsPath(r.BaseDir)
	}
	learning := skills.LearningOptions{
		AgentName: r.entryAgentName(),
		Approval:  agentir.ApprovalPerson,
		Permitted: r.skillToolPermitted,
	}
	if mode, ok := spec.Settings["approval"].(string); ok {
		learning.Approval = mode
	}
	if path != "" {
		store, err := skills.NewJSONFileLearningPersistence(path)
		if err != nil {
			return fmt.Errorf("open learned skills: %w", err)
		}
		learning.Persistence = store
	}
	r.SkillLearning = skills.NewLearningStore(learning)
	return nil
}

// entryAgentName returns the name of the agent that answers requests.
func (r *Runtime) entryAgentName() string {
	id := r.Document.Entrypoint.ID
	return firstNonEmptyStr(r.Document.Agents[id].Name, id)
}

// skillToolPermitted reports whether the entry agent may still use a tool that a learned skill names.
func (r *Runtime) skillToolPermitted(tool string) bool {
	agent := r.Document.Agents[r.Document.Entrypoint.ID]
	if slices.Contains(agent.Tools, tool) {
		return true
	}
	// A declared tool that this agent was not given stays out of reach.
	if _, declared := r.Document.Tools[tool]; declared {
		return false
	}
	// MCP servers, subagents and sandboxes add tools whose names are only known while running.
	return len(agent.MCP)+len(agent.Subagents)+len(agent.Sandboxes) > 0
}

// SkillReview opens the learned skills for review, or returns nil when the feature is off.
func (r *Runtime) SkillReview() *skills.SkillReview {
	if r == nil || !features.Skills || r.SkillLearning == nil {
		return nil
	}
	return r.SkillLearning.Review()
}

// startSkillsImprovement starts the background steps and lets them see finished runs of the entry agent.
func (r *Runtime) startSkillsImprovement(opts BuildOptions, client llm.Client) {
	spec, on := r.skillsFeature()
	if !features.Skills || !on || r.SkillLearning == nil {
		return
	}
	logger := opts.Logger
	// Nobody waits for this work, so its messages must not depend on the host setting up a logger.
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	r.improvement = improvement.Start(improvement.Config{
		Agent:   r.entryAgentName(),
		Spec:    spec,
		Models:  r.backgroundModels(opts, client),
		Review:  r.SkillLearning.Review(),
		Skills:  r.entryAgentSkills,
		LoadRun: r.loadFinishedRun,
		RunUnit: r.runStepUnit,
		Logger:  logger,
	})
	if missing := r.improvement.MissingRoles(); len(missing) > 0 {
		logger.Info("skills_improvement is idle until its models are set", "set", r.modelSettings(missing))
	}
	r.Entrypoint = &finishedRunRecorder{inner: r.Entrypoint, worker: r.improvement}
}

// closeSkillsImprovement stops the background steps, if they were started.
func (r *Runtime) closeSkillsImprovement(firstErr error) error {
	if !features.Skills || r.improvement == nil {
		return firstErr
	}
	return closeAny(r.improvement, firstErr)
}

// backgroundModels connects every model role whose model name is set. The agent's own model is never used instead.
func (r *Runtime) backgroundModels(opts BuildOptions, client llm.Client) map[string]*improvement.Model {
	models := map[string]*improvement.Model{}
	for role, id := range r.Document.Runtime.ModelRoles {
		spec, ok := r.Document.Models[id]
		if !ok || !spec.IsSet(os.Getenv) {
			continue
		}
		cfg := r.resolveAgentModelConfig(id, opts.ModelLifecycles)
		models[role] = &improvement.Model{Client: client, Config: cfg}
	}
	return models
}

// modelSettings names what a person has to set for the missing roles.
func (r *Runtime) modelSettings(roles []string) string {
	names := make([]string, 0, len(roles))
	for _, role := range roles {
		id, declared := r.Document.Runtime.ModelRoles[role]
		spec := r.Document.Models[id]
		switch {
		case !declared:
			names = append(names, "a "+role+" model in lifecycle/")
		case spec.ModelEnv != nil && *spec.ModelEnv != "":
			names = append(names, *spec.ModelEnv)
		default:
			names = append(names, "the model of "+id)
		}
	}
	return strings.Join(names, ", ")
}

// entryAgentSkills lists what the agent already has, so a covered workflow is not proposed again.
func (r *Runtime) entryAgentSkills(ctx context.Context) []improvement.ExistingSkill {
	out := []improvement.ExistingSkill{}
	for _, item := range r.Skills.AgentSummaries(ctx, r.Document.Agents[r.Document.Entrypoint.ID].Skills) {
		out = append(out, improvement.ExistingSkill{Name: item.Name, Description: item.Description})
	}
	return out
}

// loadFinishedRun rebuilds a run from its session. A deleted session returns nil.
func (r *Runtime) loadFinishedRun(ctx context.Context, ref skills.WorkflowRun) (*improvement.FinishedRun, error) {
	rec, err := r.Store.GetSession(ctx, ref.SessionID)
	if err != nil || rec == nil {
		return nil, err
	}
	run := improvement.RunFromMessages(rec.Messages, ref.RunID)
	if run != nil {
		run.UserID = rec.UserID
	}
	return run, nil
}

// runStepUnit calls a step the user wrote and returns its plain result.
func (r *Runtime) runStepUnit(ctx context.Context, unit string, run skills.WorkflowRun, input map[string]any) (any, error) {
	hook, ok := r.hookUnits[unit].(contract.StepExecutor)
	if !ok {
		return nil, fmt.Errorf("hook unit %q cannot run as a step", unit)
	}
	ctx = contract.WithActiveRunTracker(ctx, &contract.ActiveRunTracker{InvocationID: run.RunID})
	ctx = contract.WithSessionID(ctx, run.SessionID)
	ctx = attachUnitCallMetadata(ctx, unitCallMeta{framework: "harnest", agentName: r.entryAgentName(), isRoot: true})
	userID := ""
	if data, ok := input["user_id"].(string); ok {
		userID = data
	}
	res, err := hook.ExecuteStep(ctx, contract.ToolCallRequest{
		InvocationID: run.RunID,
		CallID:       unit,
		SessionID:    run.SessionID,
		Name:         unit,
		Input:        input,
		Principal:    contract.Principal{UserID: userID},
	})
	if err != nil {
		return nil, err
	}
	if res.IsErr {
		return nil, errors.New(res.Error)
	}
	return res.Output, nil
}

// StepRun runs Harnest's version of a step for lifecycle code that wraps it.
func (w *wiredCallbacks) StepRun(ctx context.Context, req contract.StepRunRequest) (any, error) {
	if ext, ok := w.custom.(contract.StepCallbacks); ok {
		return ext.StepRun(ctx, req)
	}
	rt, err := w.runtime()
	if err != nil {
		return nil, err
	}
	if !features.Skills {
		return nil, fmt.Errorf("step %q is not in this build", req.Step)
	}
	feature, step, _ := strings.Cut(req.Step, ".")
	if feature != agentir.FeatureSkillsImprovement || rt.improvement == nil {
		return nil, fmt.Errorf("step %q is not available", req.Step)
	}
	spec := agentir.StepSpec{Builtin: req.Builtin, With: req.With}
	if err := agentir.ValidateBuiltinStep(feature, step, spec); err != nil {
		return nil, err
	}
	return rt.improvement.RunBuiltin(ctx, step, spec, req.Input)
}

// SkillRecordOutcome notes whether the current run did what the user needed. Without the feature it does nothing.
func (w *wiredCallbacks) SkillRecordOutcome(ctx context.Context, successful bool) error {
	if ext, ok := w.custom.(contract.SkillLearningCallbacks); ok {
		return ext.SkillRecordOutcome(ctx, successful)
	}
	rt, err := w.runtime()
	if !features.Skills || err != nil || rt.improvement == nil {
		return err
	}
	runID, _ := contract.ActiveRunTrackerFromContext(ctx).Snapshot()
	if runID == "" {
		return errors.New("an outcome can only be recorded during a run")
	}
	rt.improvement.RecordOutcome(runID, successful)
	return nil
}

// SkillPropose asks for a skill draft from the current run. It reports false when the feature is off or idle.
func (w *wiredCallbacks) SkillPropose(ctx context.Context, name, reason string) (bool, error) {
	if ext, ok := w.custom.(contract.SkillLearningCallbacks); ok {
		return ext.SkillPropose(ctx, name, reason)
	}
	rt, err := w.runtime()
	if !features.Skills || err != nil || rt.improvement == nil {
		return false, err
	}
	runID, _ := contract.ActiveRunTrackerFromContext(ctx).Snapshot()
	if runID == "" {
		return false, errors.New("a skill can only be proposed during a run")
	}
	return rt.improvement.RequestSkill(runID, strings.TrimSpace(name), strings.TrimSpace(reason)), nil
}

// finishedRunRecorder hands completed runs to the worker. It wraps only the entry agent, so subagent runs never reach it.
type finishedRunRecorder struct {
	inner  contract.Runnable
	worker *improvement.Worker
}

// Run passes the turn through and reports it once it is complete.
func (f *finishedRunRecorder) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	res, err := f.inner.Run(ctx, req, emit)
	f.finished(req.RunID, req.SessionID, res, err)
	return res, err
}

// Resume does the same for a run that waited for an approval or a client tool.
func (f *finishedRunRecorder) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	res, err := f.inner.Resume(ctx, req, emit)
	f.finished(req.RunID, req.SessionID, res, err)
	return res, err
}

// finished queues a completed run. Runs without a session leave no record to learn from.
func (f *finishedRunRecorder) finished(runID, sessionID string, res contract.RunResult, err error) {
	// A suspended run is not over; its notes are read when it resumes.
	if err == nil && res.Status == contract.StatusSuspended {
		return
	}
	if err != nil || res.Status != contract.StatusDone || runID == "" || sessionID == "" {
		f.worker.Forget(runID)
		return
	}
	f.worker.Submit(skills.WorkflowRun{RunID: runID, SessionID: sessionID})
}
