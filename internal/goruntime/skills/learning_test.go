// File learning_test.go tests v0.5.1 skill learning lifecycle, persistence, tenant isolation, decision selection, caching, and remote sources.
package skills

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestAutomaticApprovalModeFix verifies that "automatic" auto-approves while legacy "auto" remains pending.
func TestAutomaticApprovalModeFix(t *testing.T) {
	autoStore := NewLearningStore(&agentir.LearningRuntimeSpec{SkillsEnabled: true, Approval: "automatic"})
	prop, err := autoStore.Propose(SkillProposal{Name: "s-auto"})
	if err != nil || prop.Status != ProposalApproved {
		t.Fatalf("expected automatic mode to approve proposal, got %+v err=%v", prop, err)
	}
	legacyStore := NewLearningStore(&agentir.LearningRuntimeSpec{SkillsEnabled: true, Approval: "auto"})
	legacyProp, err := legacyStore.Propose(SkillProposal{Name: "s-legacy"})
	if err != nil || legacyProp.Status != ProposalPending {
		t.Fatalf("expected legacy 'auto' not to auto-approve, got %+v err=%v", legacyProp, err)
	}
	// Automatic approval with optional evaluation must be rejected by ValidateSkillPolicy.
	if err := ValidateSkillPolicy(agentir.LearningRuntimeSpec{Approval: "automatic", Evaluation: "optional"}); err == nil {
		t.Fatalf("expected policy error for automatic approval without evaluation")
	}
}

// TestLearningLifecycleObserveEvaluateApproveRollbackRetire verifies the full v0.5.1 learning state machine.
func TestLearningLifecycleObserveEvaluateApproveRollbackRetire(t *testing.T) {
	ctx := context.Background()
	store := newTestLifecycleStore()
	review, err := store.Review("")
	if err != nil {
		t.Fatalf("Review failed: %v", err)
	}
	assertObservationGuards(t, ctx, review)
	v1 := recordTwoVerifiedRuns(t, ctx, review, []string{"search_logs", "restart_pod"}, "r1", "r2")
	approved := assertEvaluateAndActivate(t, ctx, store, review, v1)
	assertRollbackPermissionAndRetire(t, ctx, store, review, v1, approved)
}

// newTestLifecycleStore builds a LearningStore configured for lifecycle evaluation tests.
func newTestLifecycleStore() *LearningStore {
	store := NewLearningStore(&agentir.LearningRuntimeSpec{
		SkillsEnabled:     true,
		MinSuccessfulRuns: 2,
		RequireOutcome:    true,
		Scope:             ScopeAgent,
		Approval:          ApprovalRequired,
		Evaluation:        EvalRequired,
	})
	store.SetAgentName("ops-agent")
	store.SetAllowedTools([]string{"search_logs", "restart_pod"})
	return store
}

// assertEvaluateAndActivate checks pre-eval denial, regression blocking, passing approval, and live loader activation.
func assertEvaluateAndActivate(t *testing.T, ctx context.Context, store *LearningStore, review *SkillReview, v1 string) SkillCandidate {
	t.Helper()
	assertRegressionBlocksApproval(t, ctx, review, v1)
	passEval, err := review.Evaluate(ctx, v1, []string{"c1", "c2"}, func(_ context.Context, id string, doc *contract.SkillDocument) (bool, error) {
		return id == "c1" || doc != nil, nil
	})
	if err != nil || !passEval.Passed() {
		t.Fatalf("expected passing eval, got %+v err=%v", passEval, err)
	}
	approved, err := review.Approve(ctx, v1)
	if err != nil || approved.Status != CandidateActive {
		t.Fatalf("expected active candidate, got %+v err=%v", approved, err)
	}
	assertActiveLearnedSource(t, ctx, store, review)
	return approved
}

// assertRegressionBlocksApproval checks that missing or regressed evaluations block approval.
func assertRegressionBlocksApproval(t *testing.T, ctx context.Context, review *SkillReview, v1 string) {
	t.Helper()
	if _, err := review.Approve(ctx, v1); err == nil {
		t.Fatalf("expected approval to fail before evaluation")
	}
	regEval, err := review.Evaluate(ctx, v1, []string{"c1", "c2"}, func(_ context.Context, id string, doc *contract.SkillDocument) (bool, error) {
		if id == "c1" {
			return doc == nil, nil
		}
		return doc != nil, nil
	})
	if err != nil || regEval.Passed() || regEval.Regressions != 1 {
		t.Fatalf("expected failing regression eval, got %+v err=%v", regEval, err)
	}
	if _, err := review.Approve(ctx, v1); err == nil {
		t.Fatalf("expected regression evaluation to block approval")
	}
}

// assertActiveLearnedSource verifies live Loader activation and source="learned" descriptor tagging.
func assertActiveLearnedSource(t *testing.T, ctx context.Context, store *LearningStore, review *SkillReview) {
	t.Helper()
	loader, err := NewLoader(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewLoader: %v", err)
	}
	if _, err := store.ActivateOnLoader(loader, ""); err != nil {
		t.Fatalf("ActivateOnLoader: %v", err)
	}
	page, err := review.ActiveSource().ListSkills(ctx, "", "", 10)
	if err != nil || len(page.Items) != 1 || page.Items[0].Tags[0] != "source=learned" {
		t.Fatalf("expected active learned skill with source=learned tag, got %+v err=%v", page, err)
	}
	if len(loader.Summaries(nil)) != 1 {
		t.Fatalf("expected learned skill surfaced in Loader.Summaries")
	}
}

// assertRollbackPermissionAndRetire validates supersede, rollback, permission recheck, and retire withdrawal.
func assertRollbackPermissionAndRetire(t *testing.T, ctx context.Context, store *LearningStore, review *SkillReview, v1 string, approved SkillCandidate) {
	t.Helper()
	v2Cand, err := review.ProposeDraft(ctx, SkillCandidate{
		Name:         approved.Name,
		Tools:        approved.Tools,
		Evidence:     approved.Evidence,
		Verified:     true,
		Instructions: "v2 instructions",
	})
	if err != nil {
		t.Fatalf("ProposeDraft v2: %v", err)
	}
	_, _ = review.Evaluate(ctx, v2Cand.Version, []string{"c1"}, func(_ context.Context, _ string, doc *contract.SkillDocument) (bool, error) {
		return doc != nil, nil
	})
	if _, err := review.Approve(ctx, v2Cand.Version); err != nil {
		t.Fatalf("Approve v2: %v", err)
	}
	if rolled, err := review.Rollback(ctx, v1); err != nil || rolled.Status != CandidateActive {
		t.Fatalf("expected rollback to v1 active, got %+v err=%v", rolled, err)
	}
	store.SetPermissionChecker(func(tool string) bool { return tool != "restart_pod" })
	if _, err := review.Rollback(ctx, v2Cand.Version); err == nil {
		t.Fatalf("expected permission recheck to block rollback")
	}
	store.SetPermissionChecker(nil)
	if _, err := review.Retire(ctx, v1); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if page, _ := review.ActiveSource().ListSkills(ctx, "", "", 10); len(page.Items) != 0 {
		t.Fatalf("expected zero active skills after retire, got %+v", page.Items)
	}
}

// assertObservationGuards checks 16-step cap, subagent skip, parallel-overlap skip, tool errors, and replay dedup.
func assertObservationGuards(t *testing.T, ctx context.Context, review *SkillReview) {
	t.Helper()
	cases := []RunObservation{
		{InvocationID: "cap", Tools: make([]string, 17)},
		{InvocationID: "sub", Tools: []string{"search_logs"}, IsSubagent: true},
		{InvocationID: "par", Tools: []string{"search_logs"}, HasParallelOverlap: true},
		{InvocationID: "err", Tools: []string{"search_logs"}, ToolErrors: true},
		{InvocationID: "unverified", Tools: []string{"search_logs"}},
	}
	for i := range cases[0].Tools {
		cases[0].Tools[i] = "search_logs"
	}
	for _, obs := range cases {
		if ok, err := review.ObserveRun(ctx, obs); err != nil || ok {
			t.Fatalf("expected observation %q skipped, ok=%v err=%v", obs.InvocationID, ok, err)
		}
	}
}

// recordTwoVerifiedRuns records two successful verified runs and returns the resulting draft version ID.
func recordTwoVerifiedRuns(t *testing.T, ctx context.Context, review *SkillReview, tools []string, id1, id2 string) string {
	t.Helper()
	if ok, err := review.RecordOutcome(ctx, RunObservation{InvocationID: id1, Tools: tools, Status: "completed"}, true); err != nil || !ok {
		t.Fatalf("RecordOutcome %s failed: ok=%v err=%v", id1, ok, err)
	}
	// Replaying the same invocation must not double-count evidence.
	if ok, err := review.RecordOutcome(ctx, RunObservation{InvocationID: id1, Tools: tools, Status: "completed"}, true); err != nil || ok {
		t.Fatalf("expected duplicate invocation replay ignored, ok=%v err=%v", ok, err)
	}
	if ok, err := review.RecordOutcome(ctx, RunObservation{InvocationID: id2, Tools: tools, Status: "completed"}, true); err != nil || !ok {
		t.Fatalf("RecordOutcome %s failed: ok=%v err=%v", id2, ok, err)
	}
	list, err := review.List(ctx)
	if err != nil || len(list) != 1 || list[0].Status != CandidateDraft {
		t.Fatalf("expected one draft candidate, got %+v err=%v", list, err)
	}
	return list[0].Version
}

// TestLearningPersistenceIsolationAndAutoActivate verifies JSON persistence, tenant isolation, automatic eval activation, and version cap.
func TestLearningPersistenceIsolationAndAutoActivate(t *testing.T) {
	ctx := context.Background()
	persistPath := filepath.Join(t.TempDir(), "learned.json")
	store := newTeamPersistStore(t, persistPath)
	revA, vA := seedAndIsolateTenants(t, ctx, store)
	assertPersistedRestartAndCap(t, ctx, persistPath, revA, vA)
}

// newTeamPersistStore constructs a team-scoped automatic-approval LearningStore backed by JSON persistence.
func newTeamPersistStore(t *testing.T, persistPath string) *LearningStore {
	t.Helper()
	persist, err := NewJSONFileLearningPersistence(persistPath)
	if err != nil {
		t.Fatalf("NewJSONFileLearningPersistence: %v", err)
	}
	maxVer := 2
	store := NewLearningStore(&agentir.LearningRuntimeSpec{
		SkillsEnabled:     true,
		MinSuccessfulRuns: 2,
		Scope:             ScopeTeam,
		Approval:          ApprovalAutomatic,
		Evaluation:        EvalRequired,
		MaxVersions:       &maxVer,
	})
	store.SetPersistence(persist)
	return store
}

// seedAndIsolateTenants checks subject enforcement and verifies tenant isolation between alpha and beta.
func seedAndIsolateTenants(t *testing.T, ctx context.Context, store *LearningStore) (*SkillReview, string) {
	t.Helper()
	if _, err := store.Review(""); err == nil {
		t.Fatalf("expected team scope to require subject")
	}
	teamA, err := ResolveSubject(ScopeTeam, contract.Principal{Claims: map[string]any{"team_id": "alpha"}})
	if err != nil || teamA != "alpha" {
		t.Fatalf("ResolveSubject team alpha failed: %q err=%v", teamA, err)
	}
	revA, _ := store.Review(teamA)
	revB, _ := store.Review("beta")
	vA := recordTwoVerifiedRuns(t, ctx, revA, []string{"fetch", "summarize"}, "a1", "a2")
	if listB, _ := revB.List(ctx); len(listB) != 0 {
		t.Fatalf("expected tenant isolation between alpha and beta, got %+v", listB)
	}
	return revA, vA
}

// assertPersistedRestartAndCap checks automatic activation across restart and maxVersions enforcement.
func assertPersistedRestartAndCap(t *testing.T, ctx context.Context, persistPath string, revA *SkillReview, vA string) {
	t.Helper()
	if _, err := revA.Evaluate(ctx, vA, []string{"s1"}, func(_ context.Context, _ string, doc *contract.SkillDocument) (bool, error) {
		return doc != nil, nil
	}); err != nil {
		t.Fatalf("Evaluate auto-activate: %v", err)
	}
	restarted := NewLearningStore(&agentir.LearningRuntimeSpec{SkillsEnabled: true, Scope: ScopeTeam})
	persist2, _ := NewJSONFileLearningPersistence(persistPath)
	restarted.SetPersistence(persist2)
	revA2, _ := restarted.Review("alpha")
	items, err := revA2.List(ctx)
	if err != nil || len(items) != 1 || items[0].Status != CandidateActive {
		t.Fatalf("expected persisted active candidate after restart, got %+v err=%v", items, err)
	}
	_, _ = revA.ProposeDraft(ctx, SkillCandidate{Name: "second", Tools: []string{"t"}})
	if _, err := revA.ProposeDraft(ctx, SkillCandidate{Name: "third", Tools: []string{"t"}}); err == nil {
		t.Fatalf("expected max versions cap error")
	}
}

// stubDecisionProvider implements contract.DecisionProvider for DecisionSkillSelector tests.
type stubDecisionProvider struct {
	caps   contract.DecisionCapabilities
	scores map[string]float64
	err    error
}

// Capabilities reports stub capabilities.
func (s stubDecisionProvider) Capabilities() contract.DecisionCapabilities { return s.caps }

// Decide returns a scripted score for the candidate skill.
func (s stubDecisionProvider) Decide(_ context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
	if s.err != nil {
		return contract.DecisionResult{}, s.err
	}
	var name string
	if m, ok := req.Input.(map[string]any); ok {
		name, _ = m["skill"].(string)
	}
	val := s.scores[name]
	return contract.DecisionResult{Kind: contract.DecisionKindScore, Score: &val}, nil
}

// TestDecisionSkillSelectorExplicitErrorAndProvider verifies unconfigured errors, opt-in fallback, provider scoring, and $mentions.
func TestDecisionSkillSelectorExplicitErrorAndProvider(t *testing.T) {
	cands := []Summary{
		{Name: "sql", Description: "SQL tuning"},
		{Name: "k8s", Description: "Kubernetes ops"},
	}
	thresh := 0.5
	spec := &agentir.SkillSelectionSpec{Mode: "decision", Threshold: &thresh}

	// Unconfigured selector must return an explicit error by default.
	if _, err := (DecisionSkillSelector{}).Select(context.Background(), "sql query", cands, spec); !errors.Is(err, ErrDecisionProviderUnconfigured) {
		t.Fatalf("expected ErrDecisionProviderUnconfigured, got %v", err)
	}
	// Opt-in fallback returns explicit UsedFallback=true metadata.
	fbRes, err := (DecisionSkillSelector{FallbackToKeyword: true}).SelectWithMeta(context.Background(), "sql query", cands, spec)
	if err != nil || !fbRes.UsedFallback || len(fbRes.Skills) != 1 || fbRes.Skills[0].Name != "sql" {
		t.Fatalf("unexpected fallback result: %+v err=%v", fbRes, err)
	}
	// Injected DecisionProvider ranks skills and $mention forces inclusion.
	sel := DecisionSkillSelector{
		Provider: stubDecisionProvider{
			caps:   contract.DecisionCapabilities{Kinds: []contract.DecisionKind{contract.DecisionKindScore}, SupportsScores: true},
			scores: map[string]float64{"sql": 0.9, "k8s": 0.1},
		},
	}
	res, err := sel.SelectWithMeta(context.Background(), "slow join please use $k8s", cands, spec)
	if err != nil || res.UsedFallback || len(res.Skills) != 2 || res.Skills[0].Name != "k8s" {
		t.Fatalf("expected $k8s + sql from provider selection, got %+v err=%v", res, err)
	}
}

// TestSkillCacheAndHTTPSource verifies TTL caching, expiry invalidation, and remote HTTP SkillSource loading.
func TestSkillCacheAndHTTPSource(t *testing.T) {
	hits := 0
	srv := newMockSkillHTTPServer(t, &hits)
	defer srv.Close()
	httpSrc, err := NewHTTPSkillSource(srv.URL, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewHTTPSkillSource: %v", err)
	}
	assertSkillCacheHits(t, httpSrc, &hits)
	blocked, _ := NewHTTPSkillSource(srv.URL, WithURLChecker(func(string) error { return errors.New("denied") }))
	if _, err := blocked.ListSkills(context.Background(), "", "", 10); err == nil {
		t.Fatalf("expected URLChecker denial")
	}
}

// newMockSkillHTTPServer serves remote /skills endpoints while counting requests.
func newMockSkillHTTPServer(t *testing.T, hits *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		switch r.URL.Path {
		case "/skills":
			_ = json.NewEncoder(w).Encode(contract.SkillPage{Items: []contract.SkillDescriptor{{ID: "s1", Name: "s1", Description: "d"}}})
		case "/skills/s1":
			_ = json.NewEncoder(w).Encode(contract.SkillDocument{Descriptor: contract.SkillDescriptor{ID: "s1", Name: "s1"}, Content: "body"})
		case "/skills/s1/resources/ref.md":
			_ = json.NewEncoder(w).Encode(contract.SkillResource{SkillID: "s1", Path: "ref.md", Content: "res"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// assertSkillCacheHits verifies caching within TTL, refresh after expiry, and document/resource loads.
func assertSkillCacheHits(t *testing.T, httpSrc *HTTPSkillSource, hits *int) {
	t.Helper()
	now := time.Now()
	cache := NewSkillCache(httpSrc, 30*time.Second)
	cache.now = func() time.Time { return now }
	_, _ = cache.ListSkills(context.Background(), "", "", 10)
	_, _ = cache.ListSkills(context.Background(), "", "", 10)
	if *hits != 1 {
		t.Fatalf("expected 1 remote hit due to cache, got %d", *hits)
	}
	now = now.Add(31 * time.Second)
	_, _ = cache.ListSkills(context.Background(), "", "", 10)
	if *hits != 2 {
		t.Fatalf("expected cache miss after TTL expiry, got %d", *hits)
	}
	if doc, err := cache.LoadSkill(context.Background(), "s1", ""); err != nil || doc.Content != "body" {
		t.Fatalf("LoadSkill failed: %+v err=%v", doc, err)
	}
	if res, err := cache.LoadSkillResource(context.Background(), "s1", "ref.md", ""); err != nil || res.Content != "res" {
		t.Fatalf("LoadSkillResource failed: %+v err=%v", res, err)
	}
}
