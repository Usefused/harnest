// File workflow_groups.go owns the groups of similar workflows seen so far. It stores run references, never conversation text.
package skills

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// Group states. The state of a proposed group follows the review of its proposal.
const (
	GroupOpen      = "open"
	GroupProposed  = "proposed"
	GroupPublished = "published"
	GroupRejected  = "rejected"
	GroupRetired   = "retired"
)

const (
	maxOpenGroups = 64
	maxGroupRuns  = 20
)

// WorkflowRun points at one run inside a stored session.
type WorkflowRun struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	// Facts is what the project's capture step recorded about the run.
	Facts map[string]any `json:"facts,omitempty"`
}

// WorkflowGroup counts the runs that did the same kind of work.
type WorkflowGroup struct {
	Name string `json:"name"`
	// Steps lists tool names in order. Tools in the same step ran in parallel.
	Steps [][]string `json:"steps"`
	// Runs holds the most recent runs; Count includes older ones.
	Runs       []WorkflowRun `json:"runs"`
	Count      int           `json:"count"`
	Status     string        `json:"status"`
	ProposalID string        `json:"proposal_id,omitempty"`
	LastSeen   int64         `json:"last_seen,omitempty"`
}

// Groups returns every group with its current state, most recently seen first.
func (r *SkillReview) Groups(ctx context.Context) ([]WorkflowGroup, error) {
	cat, _, _, err := r.read(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]WorkflowGroup, 0, len(cat.Groups))
	for _, group := range cat.Groups {
		out = append(out, group.withStatus(&cat))
	}
	slices.SortFunc(out, func(a, b WorkflowGroup) int {
		// Names break ties so the order is the same on every call.
		if a.LastSeen == b.LastSeen {
			return strings.Compare(a.Name, b.Name)
		}
		return int(b.LastSeen - a.LastSeen)
	})
	return out, nil
}

// AddRun records a run under a group and creates the group when it is new. A run counts once.
func (r *SkillReview) AddRun(ctx context.Context, name string, steps [][]string, run WorkflowRun) (WorkflowGroup, error) {
	name = strings.TrimSpace(name)
	if name == "" || run.RunID == "" {
		return WorkflowGroup{}, errors.New("a workflow group needs a name and a run")
	}
	var out WorkflowGroup
	err := r.update(ctx, func(cat *learnedCatalog) (bool, error) {
		group, exists := cat.Groups[name]
		if !exists {
			group = WorkflowGroup{Name: name, Steps: steps}
			dropOldestOpenGroup(cat)
		}
		// A retried job must not count the same run twice.
		if slices.ContainsFunc(group.Runs, func(seen WorkflowRun) bool { return seen.RunID == run.RunID }) {
			out = group.withStatus(cat)
			return false, nil
		}
		group.Count++
		group.LastSeen = time.Now().UnixMilli()
		group.Runs = append(group.Runs, run)
		group.Runs = group.Runs[max(0, len(group.Runs)-maxGroupRuns):]
		cat.Groups[name] = group
		out = group.withStatus(cat)
		return true, nil
	})
	return out, err
}

// MarkProposed links a group to its proposal so it is not drafted again.
func (r *SkillReview) MarkProposed(ctx context.Context, name, proposalID string) error {
	return r.update(ctx, func(cat *learnedCatalog) (bool, error) {
		group, ok := cat.Groups[name]
		// The group may have been dropped while the draft was written.
		if !ok {
			return false, nil
		}
		group.ProposalID = proposalID
		cat.Groups[name] = group
		return true, nil
	})
}

// withStatus derives the state from the proposal, so a review decision needs no second write.
func (g WorkflowGroup) withStatus(cat *learnedCatalog) WorkflowGroup {
	g.Status = GroupOpen
	if g.ProposalID == "" {
		return g
	}
	g.Status = GroupProposed
	switch cat.Versions[g.ProposalID].Status {
	case CandidateActive, CandidateSuperseded:
		g.Status = GroupPublished
	case CandidateRejected:
		g.Status = GroupRejected
	case CandidateRetired:
		g.Status = GroupRetired
	}
	return g
}

// dropOldestOpenGroup keeps the catalog small. Groups with a proposal stay, so a rejection is remembered.
func dropOldestOpenGroup(cat *learnedCatalog) {
	open, oldest := 0, ""
	for name, group := range cat.Groups {
		if group.ProposalID != "" {
			continue
		}
		open++
		if oldest == "" || group.LastSeen < cat.Groups[oldest].LastSeen {
			oldest = name
		}
	}
	if open >= maxOpenGroups {
		delete(cat.Groups, oldest)
	}
}
