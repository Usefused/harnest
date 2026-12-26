// Opens the project's learned skills and keeps what tools report about a run until it ends.
package goruntime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/lifecycle"
	"harnest.dev/harnest/internal/goruntime/skills"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// Every function here that uses the skills package checks features.Skills itself. The compiler removes
// code only within one function, and slim agents must not carry the package.

// initSkillLearning opens the database of learned skills when the feature is on.
func (r *Runtime) initSkillLearning(ctx context.Context, opts BuildOptions) error {
	spec, on := r.Document.Feature(agentir.FeatureSkillsImprovement)
	if !features.Skills || !on || r.Document.Entrypoint.Kind != "agent" {
		return nil
	}
	persistence, err := skills.OpenLearningPersistence(ctx, r.Document.Runtime.Storage, firstNonEmptyStr(opts.StateDir, r.BaseDir))
	if err != nil {
		return fmt.Errorf("open learned skills: %w", err)
	}
	learning := skills.LearningOptions{
		AgentName: r.entryAgentName(), Approval: agentir.ApprovalPerson, Persistence: persistence, Permitted: r.skillToolPermitted,
	}
	if mode, ok := spec.Settings["approval"].(string); ok {
		learning.Approval = mode
	}
	learning.Scope, _ = spec.Settings["scope"].(string)
	r.SkillLearning = skills.NewLearningStore(learning)
	return nil
}

// closeSkillLearning releases the database after the last background job.
func (r *Runtime) closeSkillLearning(firstErr error) error {
	if !features.Skills || r.SkillLearning == nil {
		return firstErr
	}
	if err := r.SkillLearning.Release(); err != nil && firstErr == nil {
		return err
	}
	return firstErr
}

// skillStorageNote warns when learned skills would be lost with the process.
func (r *Runtime) skillStorageNote() string {
	if !features.Skills {
		return ""
	}
	spec, _ := skills.StoreFor(r.Document.Runtime.Storage)
	if spec == nil || spec.Kind == "" || spec.Kind == "memory" {
		return ", but drafts are lost on restart until spec.storage.skills names a database"
	}
	return ""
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
	// Harnest adds these itself, so no agent lists them.
	if tool == contract.CronToolName || tool == contract.CSVToolName {
		return true
	}
	// MCP servers, subagents and sandboxes add tools whose names are only known while running.
	return len(agent.MCP)+len(agent.Subagents)+len(agent.Sandboxes) > 0
}

// SkillReview opens the learned skills that everyone shares for review, or returns nil when the feature is off.
func (r *Runtime) SkillReview() *skills.SkillReview {
	if r == nil || !features.Skills || r.SkillLearning == nil {
		return nil
	}
	return r.SkillLearning.Review()
}

// skillReviewFor opens the catalog that learns from a user's runs, or returns nil when there is none.
func (r *Runtime) skillReviewFor(userID string) *skills.SkillReview {
	if !features.Skills || r.SkillLearning == nil {
		return nil
	}
	return r.SkillLearning.ReviewFor(userID)
}

// entryAgentSkills lists what the agent already has, so a covered workflow is not proposed again.
func (r *Runtime) entryAgentSkills(ctx context.Context) []lifecycle.ExistingSkill {
	out := []lifecycle.ExistingSkill{}
	if !features.Skills {
		return out
	}
	for _, item := range r.Skills.AgentSummaries(ctx, r.Document.Agents[r.Document.Entrypoint.ID].Skills) {
		out = append(out, lifecycle.ExistingSkill{Name: item.Name, Description: item.Description})
	}
	return out
}

// runNotes holds what tools reported about runs that have not ended yet.
type runNotes struct {
	mu    sync.Mutex
	notes map[string]runNote
}

// runNote is what the tools of one run reported.
type runNote struct {
	outcome     string
	skillName   string
	skillReason string
	at          time.Time
}

// Runs that fail never collect their notes, so old ones are dropped once there are many.
const (
	maxRunNotes = 1000
	runNoteAge  = 24 * time.Hour
)

// update changes the note of a run.
func (n *runNotes) update(runID string, change func(note *runNote)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.notes == nil {
		n.notes = map[string]runNote{}
	}
	if len(n.notes) >= maxRunNotes {
		for id, note := range n.notes {
			if time.Since(note.at) > runNoteAge {
				delete(n.notes, id)
			}
		}
	}
	note := n.notes[runID]
	note.at = time.Now()
	change(&note)
	n.notes[runID] = note
}

// attach moves the notes of a run into its job. Subagent runs add "_<call>" to their parent's id.
func (n *runNotes) attach(job *lifecycle.Job) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, note := range n.notes {
		if id != job.RunID && !strings.HasPrefix(id, job.RunID+"_") {
			continue
		}
		delete(n.notes, id)
		// One failure is enough: a success from another tool must not hide it.
		if note.outcome != "" && job.Outcome != lifecycle.OutcomeFailed {
			job.Outcome = note.outcome
		}
		if note.skillName != "" {
			job.SkillName, job.SkillReason = note.skillName, note.skillReason
		}
	}
}

// learning returns the running features when they learn skills.
func (r *Runtime) learning() (*lifecycleFeatures, bool) {
	return r.features, r.features != nil && r.features.learnsSkills
}

// SkillRecordOutcome notes whether the current run did what the user needed. Without the feature it does nothing.
func (w *wiredCallbacks) SkillRecordOutcome(ctx context.Context, successful bool) error {
	if ext, ok := w.custom.(contract.SkillLearningCallbacks); ok {
		return ext.SkillRecordOutcome(ctx, successful)
	}
	rt, err := w.runtime()
	if err != nil {
		return err
	}
	running, on := rt.learning()
	if !on {
		return nil
	}
	runID, _ := contract.ActiveRunTrackerFromContext(ctx).Snapshot()
	if runID == "" {
		return errors.New("an outcome can only be recorded during a run")
	}
	running.notes.update(runID, func(note *runNote) {
		if !successful {
			note.outcome = lifecycle.OutcomeFailed
		} else if note.outcome == "" {
			note.outcome = lifecycle.OutcomeSucceeded
		}
	})
	return nil
}

// SkillPropose asks for a skill draft from the current run. It reports false when the feature is off or idle, or
// when nothing is learned from the run's user or from the run, because a schedule started it.
func (w *wiredCallbacks) SkillPropose(ctx context.Context, name, reason string) (bool, error) {
	if ext, ok := w.custom.(contract.SkillLearningCallbacks); ok {
		return ext.SkillPropose(ctx, name, reason)
	}
	rt, err := w.runtime()
	if err != nil {
		return false, err
	}
	running, on := rt.learning()
	if !on || contract.IsScheduledRun(ctx) || rt.skillReviewFor(contract.RunUserFromContext(ctx)) == nil {
		return false, nil
	}
	runID, _ := contract.ActiveRunTrackerFromContext(ctx).Snapshot()
	if runID == "" {
		return false, errors.New("a skill can only be proposed during a run")
	}
	running.notes.update(runID, func(note *runNote) {
		note.skillName, note.skillReason = strings.TrimSpace(name), strings.TrimSpace(reason)
	})
	return true, nil
}
