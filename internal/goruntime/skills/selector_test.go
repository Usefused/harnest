// Package skills tests SkillSource, Selector implementations, and LearningStore lifecycle rules.
package skills

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"harnest.dev/harnest/internal/agentir"
)

// TestSkillSourceAndSelectors verifies FilesystemSource, AllSelector, KeywordSelector, and DecisionSelector behavior.
func TestSkillSourceAndSelectors(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "k8s")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: k8s\n---\nPod restart guide."), 0o644)
	src, err := NewFilesystemSource(tmp, map[string]agentir.SkillSpec{
		"k8s": {Name: "k8s", Description: "Kubernetes pod debugging", Path: "k8s"},
		"sql": {Name: "sql", Description: "SQL query tuning", Path: "k8s"},
	})
	if err != nil {
		t.Fatalf("NewFilesystemSource: %v", err)
	}
	cands := src.Summaries(nil)
	if len(cands) != 2 {
		t.Fatalf("expected 2 summaries, got %+v", cands)
	}
	assertSelectorModes(t, cands)
}

// assertSelectorModes checks maxSkills, threshold filtering, and DecisionSelector fallback.
func assertSelectorModes(t *testing.T, cands []Summary) {
	t.Helper()
	assertAllAndKeywordSelectors(t, cands)
	assertDecisionSelector(t, cands)
}

// assertAllAndKeywordSelectors validates MaxSkills capping and keyword threshold scoring.
func assertAllAndKeywordSelectors(t *testing.T, cands []Summary) {
	t.Helper()
	one := 1
	allSel := NewSelectorForSpec(&agentir.SkillSelectionSpec{Mode: "all", MaxSkills: &one}, nil)
	gotAll, err := allSel.Select(context.Background(), "anything", cands, &agentir.SkillSelectionSpec{MaxSkills: &one})
	if err != nil || len(gotAll) != 1 {
		t.Fatalf("expected capped AllSelector result, got %+v err=%v", gotAll, err)
	}
	thresh := 0.5
	kwSpec := &agentir.SkillSelectionSpec{Mode: "keyword", Threshold: &thresh}
	kwSel := NewSelectorForSpec(kwSpec, nil)
	gotKW, err := kwSel.Select(context.Background(), "kubernetes pod", cands, kwSpec)
	if err != nil || len(gotKW) != 1 || gotKW[0].Name != "k8s" {
		t.Fatalf("expected k8s keyword hit, got %+v err=%v", gotKW, err)
	}
}

// assertDecisionSelector validates custom DecisionFunc scoring and nil fallback to keyword matching.
func assertDecisionSelector(t *testing.T, cands []Summary) {
	t.Helper()
	thresh := 0.5
	decSpec := &agentir.SkillSelectionSpec{Mode: "decision", Threshold: &thresh}
	decSel := NewSelectorForSpec(decSpec, func(_ context.Context, _ string, _ []Summary) (map[string]float64, error) {
		return map[string]float64{"sql": 0.9, "k8s": 0.1}, nil
	})
	gotDec, err := decSel.Select(context.Background(), "slow join", cands, decSpec)
	if err != nil || len(gotDec) != 1 || gotDec[0].Name != "sql" {
		t.Fatalf("expected sql decision hit, got %+v err=%v", gotDec, err)
	}
	// Nil DecisionFunc must fall back cleanly to keyword scoring.
	fallback, err := (DecisionSelector{}).Select(context.Background(), "sql query", cands, decSpec)
	if err != nil || len(fallback) != 1 || fallback[0].Name != "sql" {
		t.Fatalf("expected DecisionSelector fallback hit on sql, got %+v err=%v", fallback, err)
	}
}

// TestLearningStorePolicyAndLifecycle verifies enablement, outcome, run-count gates, and approve/reject transitions.
func TestLearningStorePolicyAndLifecycle(t *testing.T) {
	disabled := NewLearningStore(&agentir.LearningRuntimeSpec{SkillsEnabled: false})
	if _, err := disabled.Propose(SkillProposal{Name: "x"}); err == nil {
		t.Fatalf("expected error when skill learning disabled")
	}
	store := NewLearningStore(&agentir.LearningRuntimeSpec{
		SkillsEnabled:     true,
		RequireOutcome:    true,
		MinSuccessfulRuns: 2,
		Scope:             "workspace",
		Approval:          "manual",
	})
	assertProposalValidationAndApproval(t, store)
}

// assertProposalValidationAndApproval checks outcome/run-count rejections and approval state transitions.
func assertProposalValidationAndApproval(t *testing.T, store *LearningStore) {
	t.Helper()
	if _, err := store.Propose(SkillProposal{Name: "s1", SuccessCount: 2}); err == nil {
		t.Fatalf("expected outcome required error")
	}
	if _, err := store.Propose(SkillProposal{Name: "s1", Outcome: "ok", SuccessCount: 1}); err == nil {
		t.Fatalf("expected minSuccessfulRuns error")
	}
	prop, err := store.Propose(SkillProposal{Name: "s1", Description: "d", Body: "b", Outcome: "ok", SuccessCount: 2})
	if err != nil || prop.Status != ProposalPending || prop.Scope != "workspace" {
		t.Fatalf("unexpected pending proposal: %+v err=%v", prop, err)
	}
	assertProposalApproved(t, store, prop.ID)
}

// assertProposalApproved transitions a proposal to approved and checks filtered List queries.
func assertProposalApproved(t *testing.T, store *LearningStore, id string) {
	t.Helper()
	approved, err := store.Approve(id, "looks good")
	if err != nil || approved.Status != ProposalApproved || approved.Reason != "looks good" {
		t.Fatalf("unexpected approved proposal: %+v err=%v", approved, err)
	}
	if len(store.List(ProposalApproved)) != 1 || len(store.List(ProposalPending)) != 0 {
		t.Fatalf("unexpected filtered proposal lists")
	}
}
