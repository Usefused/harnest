// File learning_review_test.go tests reviewing, publishing and storing learned skills, and the groups they come from.
package skills

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// draft returns a minimal valid proposal.
func draft(version string) SkillCandidate {
	return SkillCandidate{Name: "refund", Version: version, Tools: []string{"find", "refund"}, Instructions: "Find, then refund."}
}

// propose stores a draft and fails the test when it is refused.
func propose(t *testing.T, review *SkillReview, version string) {
	t.Helper()
	if _, err := review.ProposeDraft(context.Background(), draft(version)); err != nil {
		t.Fatal(err)
	}
}

// TestReviewLifecycle covers replacing, rolling back and retiring a published skill.
func TestReviewLifecycle(t *testing.T) {
	ctx := context.Background()
	allowed := true
	store := NewLearningStore(LearningOptions{AgentName: "a", Permitted: func(string) bool { return allowed }})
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

// TestSharedDatabase covers what the CLI relies on: it finds the only agent and its drafts, and a decision there is final.
func TestSharedDatabase(t *testing.T) {
	ctx := context.Background()
	file, err := NewSQLiteLearningPersistence(ctx, filepath.Join(t.TempDir(), "skills.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	propose(t, NewLearningStore(LearningOptions{AgentName: "a", Persistence: file}).Review(), "v1")
	owners, err := file.Owners(ctx)
	if err != nil || len(owners) != 1 {
		t.Fatalf("owners=%v err=%v", owners, err)
	}
	cli := NewLearningStore(LearningOptions{AgentName: owners[0].Agent, Persistence: file}).Review()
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
	review := NewLearningStore(LearningOptions{AgentName: "a"}).Review()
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
