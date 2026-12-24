// Stores groups of similar runs and the skill drafts that a person still has to approve.
package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// maxWorkflowGroups bounds how many different workflows are tracked. The oldest unproposed one goes first.
const maxWorkflowGroups = 64

// WorkflowRecord is a set of runs that did the same job. It has tool names and run hashes, never conversation text.
type WorkflowRecord struct {
	ID       string         `json:"id"`
	Tools    []string       `json:"tools"`
	Steps    []WorkflowCall `json:"steps"`
	Evidence []string       `json:"evidence"`
	Proposed bool           `json:"proposed"`
}

// WorkflowCall is one tool call. Arguments are listed by name only.
type WorkflowCall struct {
	Tool      string   `json:"tool"`
	Arguments []string `json:"arguments,omitempty"`
}

// workflowKey keeps groups apart from the skill catalogue, whose format older versions read.
func (r *SkillReview) workflowKey() string {
	return r.key + ":workflows"
}

// Permitted reports whether a learned skill may use all of these tools.
func (r *SkillReview) Permitted(tools []string) bool {
	return r.store.allToolsPermitted(tools)
}

// Workflows returns every tracked group, oldest first.
func (r *SkillReview) Workflows(ctx context.Context) ([]WorkflowRecord, error) {
	groups, _, _, err := r.readWorkflows(ctx)
	return groups, err
}

// RecordWorkflow adds a run to a group, or starts a new group when groupID is empty. Repeating a run changes nothing.
func (r *SkillReview) RecordWorkflow(ctx context.Context, groupID, runID string, tools []string, steps []WorkflowCall) (WorkflowRecord, error) {
	run := digestParts(runID)
	var recorded WorkflowRecord
	err := r.updateWorkflows(ctx, func(groups []WorkflowRecord) ([]WorkflowRecord, error) {
		// A retried job may have been matched differently the first time.
		if i := slices.IndexFunc(groups, func(g WorkflowRecord) bool { return slices.Contains(g.Evidence, run) }); i >= 0 {
			recorded = groups[i]
			return nil, nil
		}
		if groupID == "" {
			recorded = WorkflowRecord{ID: "workflow-" + run[:12], Tools: tools, Steps: steps, Evidence: []string{run}}
			return append(dropOldestWorkflow(groups), recorded), nil
		}
		i := slices.IndexFunc(groups, func(g WorkflowRecord) bool { return g.ID == groupID })
		if i < 0 {
			return nil, fmt.Errorf("unknown workflow group %q", groupID)
		}
		// More runs than needed add no information, and the record must stay small.
		if len(groups[i].Evidence) < recentRunWindow {
			groups[i].Evidence = append(groups[i].Evidence, run)
		}
		recorded = groups[i]
		return groups, nil
	})
	return recorded, err
}

// MarkProposed stops a group from being drafted again, also after a person rejected the skill.
func (r *SkillReview) MarkProposed(ctx context.Context, groupID string) error {
	return r.updateWorkflows(ctx, func(groups []WorkflowRecord) ([]WorkflowRecord, error) {
		for i := range groups {
			if groups[i].ID == groupID {
				groups[i].Proposed = true
			}
		}
		return groups, nil
	})
}

// SaveProposal stores a draft for review. The version identifies it, so a retry never adds a second one.
func (r *SkillReview) SaveProposal(ctx context.Context, draft SkillCandidate) error {
	// Drafts come from a model or from project code.
	if draft.Name == "" || draft.Version == "" || draft.Instructions == "" || len(draft.Tools) == 0 {
		return errors.New("a skill proposal needs a name, version, instructions and tools")
	}
	if !r.store.spec.SkillsEnabled {
		return errors.New("skill learning is disabled")
	}
	draft.Status = CandidateDraft
	return r.update(ctx, func(cat *learnedCatalog) (bool, error) {
		// A person may already have reviewed the first attempt.
		if _, exists := cat.Versions[draft.Version]; exists {
			return false, nil
		}
		if len(cat.Versions) >= effectiveMaxVersions(r.store.spec) {
			return false, errors.New("skill catalog version limit reached")
		}
		cat.Versions[draft.Version] = draft
		return true, nil
	})
}

// dropOldestWorkflow makes room for one more group. Proposed groups stay, or they would be proposed again.
func dropOldestWorkflow(groups []WorkflowRecord) []WorkflowRecord {
	if len(groups) < maxWorkflowGroups {
		return groups
	}
	i := slices.IndexFunc(groups, func(g WorkflowRecord) bool { return !g.Proposed })
	// Every group led to a proposal, so forget the oldest one.
	if i < 0 {
		i = 0
	}
	return slices.Delete(groups, i, i+1)
}

// readWorkflows decodes the groups with the version that a write must match.
func (r *SkillReview) readWorkflows(ctx context.Context) ([]WorkflowRecord, int64, bool, error) {
	raw, version, found, err := r.store.persistenceSnapshot().Load(ctx, r.workflowKey())
	if err != nil || !found {
		return nil, 0, false, err
	}
	var groups []WorkflowRecord
	if err := json.Unmarshal(raw, &groups); err != nil {
		return nil, 0, false, fmt.Errorf("decode workflow groups: %w", err)
	}
	return groups, version, true, nil
}

// updateWorkflows applies a change and retries when another process wrote first. A nil result writes nothing.
func (r *SkillReview) updateWorkflows(ctx context.Context, change func([]WorkflowRecord) ([]WorkflowRecord, error)) error {
	for range maxCatalogUpdateRetries {
		groups, version, found, err := r.readWorkflows(ctx)
		if err != nil {
			return err
		}
		next, err := change(groups)
		if err != nil || next == nil {
			return err
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		written, err := r.store.persistenceSnapshot().Save(ctx, r.workflowKey(), raw, version, !found)
		if err != nil || written {
			return err
		}
	}
	return errors.New("concurrent workflow updates exceeded retry limit")
}
