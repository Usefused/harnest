// File learning_review_test.go tests reviewing, publishing and storing learned skills, and the groups they come from.
package skills

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// draft returns a minimal valid proposal.
func draft(version string) SkillCandidate {
	return SkillCandidate{Name: "refund", Version: version, Tools: []string{"find", "refund"}, Instructions: "Find, then refund."}
}

// evaluate records a result in which the skill either helps or breaks the only case.
func evaluate(t *testing.T, review *SkillReview, version string, helps bool) {
	t.Helper()
	_, err := review.Evaluate(context.Background(), version, []string{"case"}, func(_ context.Context, _ string, doc *contract.SkillDocument) (bool, error) {
		return (doc != nil) == helps, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// propose stores a draft and fails the test when it is refused.
func propose(t *testing.T, review *SkillReview, version string) {
	t.Helper()
	if _, err := review.ProposeDraft(context.Background(), draft(version)); err != nil {
		t.Fatal(err)
	}
}

// TestApprovalModes covers who may publish a skill under each project setting.
func TestApprovalModes(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		mode      string
		evaluated string
		approved  bool
		status    string
	}{
		{agentir.ApprovalPerson, "", true, CandidateActive},
		{agentir.ApprovalPerson, "worse", false, CandidateDraft},
		{agentir.ApprovalEvaluated, "", false, CandidateDraft},
		{agentir.ApprovalEvaluated, "better", true, CandidateActive},
		{agentir.ApprovalAutomatic, "", false, CandidateDraft},
	} {
		review := NewLearningStore(LearningOptions{AgentName: "a", Approval: tc.mode}).Review()
		propose(t, review, "v1")
		if tc.evaluated != "" {
			evaluate(t, review, "v1", tc.evaluated == "better")
		}
		_, err := review.Approve(ctx, "v1")
		got, _, _ := review.Get(ctx, "v1")
		if (err == nil) != tc.approved || got.Status != tc.status {
			t.Errorf("%s/%s: err=%v status=%s", tc.mode, tc.evaluated, err, got.Status)
		}
	}
	automatic := NewLearningStore(LearningOptions{Approval: agentir.ApprovalAutomatic}).Review()
	propose(t, automatic, "v1")
	evaluate(t, automatic, "v1", true)
	if got, _, _ := automatic.Get(ctx, "v1"); got.Status != CandidateActive {
		t.Errorf("a passing evaluation must publish the skill, got %s", got.Status)
	}
}

// TestReviewLifecycle covers replacing, rolling back and retiring a published skill.
func TestReviewLifecycle(t *testing.T) {
	ctx := context.Background()
	allowed := true
	store := NewLearningStore(LearningOptions{AgentName: "a", Approval: agentir.ApprovalPerson, Permitted: func(string) bool { return allowed }})
	review := store.Review()
	for _, version := range []string{"v1", "v2"} {
		propose(t, review, version)
		if _, err := review.Approve(ctx, version); err != nil {
			t.Fatal(err)
		}
	}
	allowed = false
	if _, err := review.Rollback(ctx, "v1"); err == nil {
		t.Error("a skill that names a tool the agent lost must not be published")
	}
	allowed = true
	if got, err := review.Rollback(ctx, "v1"); err != nil || got.Status != CandidateActive {
		t.Errorf("rollback: %+v %v", got, err)
	}
	if _, err := store.ActivateOnLoader(nil).LoadSkill(ctx, "refund", ""); err != nil {
		t.Errorf("the published skill must load: %v", err)
	}
	if _, err := review.Retire(ctx, "v1"); err != nil {
		t.Error(err)
	}
	if page, _ := review.ActiveSource().ListSkills(ctx, "", "", 10); len(page.Items) != 0 {
		t.Errorf("a retired skill must disappear: %+v", page.Items)
	}
}

// TestSharedDatabase covers what the CLI relies on: it finds the only agent and applies the project's rule without knowing either.
func TestSharedDatabase(t *testing.T) {
	ctx := context.Background()
	file, err := NewSQLiteLearningPersistence(ctx, filepath.Join(t.TempDir(), "skills.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	propose(t, NewLearningStore(LearningOptions{AgentName: "a", Approval: agentir.ApprovalEvaluated, Persistence: file}).Review(), "v1")
	owners, err := file.Owners(ctx)
	if err != nil || len(owners) != 1 {
		t.Fatalf("owners=%v err=%v", owners, err)
	}
	cli := NewLearningStore(LearningOptions{AgentName: owners[0].Agent, Persistence: file}).Review()
	if _, err := cli.Approve(ctx, "v1"); err == nil {
		t.Error("the project asks for an evaluation, so the CLI must too")
	}
	if _, err := cli.Reject(ctx, "v1"); err != nil {
		t.Error(err)
	}
	// Proposing again after a retry must not reopen the decision.
	again, err := cli.ProposeDraft(ctx, draft("v1"))
	if err != nil || again.Status != CandidateRejected {
		t.Errorf("a rejected proposal came back: %+v %v", again, err)
	}
}

// TestGroupsFollowReview covers counting runs once and remembering what a person decided.
func TestGroupsFollowReview(t *testing.T) {
	ctx := context.Background()
	review := NewLearningStore(LearningOptions{AgentName: "a", Approval: agentir.ApprovalPerson}).Review()
	steps := [][]string{{"find"}, {"refund"}}
	for _, run := range []string{"r1", "r2", "r2"} {
		if _, err := review.AddRun(ctx, "refunds", steps, WorkflowRun{RunID: run, SessionID: "s"}); err != nil {
			t.Fatal(err)
		}
	}
	propose(t, review, "v1")
	if err := review.MarkProposed(ctx, "refunds", "v1"); err != nil {
		t.Fatal(err)
	}
	assertGroup(t, review, 2, GroupProposed)
	if _, err := review.Reject(ctx, "v1"); err != nil {
		t.Fatal(err)
	}
	assertGroup(t, review, 2, GroupRejected)
	// Many one-off workflows must not push out the rejection.
	for i := range maxOpenGroups + 5 {
		if _, err := review.AddRun(ctx, fmt.Sprintf("one-off-%d", i), steps, WorkflowRun{RunID: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	groups, _ := review.Groups(ctx)
	if len(groups) != maxOpenGroups+1 {
		t.Errorf("expected %d open groups and the rejected one, got %d", maxOpenGroups, len(groups))
	}
	if last := groups[len(groups)-1]; last.Name != "refunds" || last.Status != GroupRejected {
		t.Errorf("the rejection was forgotten: %+v", last)
	}
}

// assertGroup checks the only group.
func assertGroup(t *testing.T, review *SkillReview, count int, status string) {
	t.Helper()
	groups, err := review.Groups(context.Background())
	if err != nil || len(groups) != 1 || groups[0].Count != count || groups[0].Status != status {
		t.Errorf("expected %d runs and %s, got %+v %v", count, status, groups, err)
	}
}
