// Tests the skill-learning steps with scripted models and stored conversations.
package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
)

// scriptedSmall answers every request with the same text and keeps the requests.
type scriptedSmall struct {
	reply string
	sent  []string
}

// Stream returns the scripted reply.
func (m *scriptedSmall) Stream(_ context.Context, req llm.StreamRequest, _ contract.EmitFunc) (llm.StreamResult, error) {
	m.sent = append(m.sent, req.Messages[0].Content[0].Text)
	return llm.StreamResult{Text: m.reply}, nil
}

// scriptedDecider answers every question and counts them.
type scriptedDecider struct {
	useful bool
	group  string
	asked  []string
}

// Capabilities reports what the steps need.
func (d *scriptedDecider) Capabilities() contract.DecisionCapabilities {
	return contract.DecisionCapabilities{}
}

// Decide returns the scripted answer.
func (d *scriptedDecider) Decide(_ context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
	d.asked = append(d.asked, req.Name)
	return contract.DecisionResult{Kind: req.Kind, Predicate: &d.useful, Choice: d.group}, nil
}

// finishedRun builds a run that used the tools one after another.
func finishedRun(tools ...string) WorkflowRun {
	run := WorkflowRun{RunID: "r", SessionID: "s", Status: "done", Request: "Refund order A1"}
	for i, tool := range tools {
		run.ToolCalls = append(run.ToolCalls, WorkflowCall{Step: i + 1, Name: tool, OK: true})
	}
	return run
}

// text builds a message with one text part.
func text(role, run, body string) contract.Message {
	return contract.Message{Role: role, RunID: run, Content: []contract.ContentPart{{Type: "text", Text: body}}}
}

// calls builds an assistant message that asks for tools in parallel.
func calls(run string, names ...string) contract.Message {
	msg := contract.Message{Role: "assistant", RunID: run}
	for _, name := range names {
		msg.Content = append(msg.Content, contract.ContentPart{Type: "tool_call", Data: map[string]any{
			"id": run + name, "name": name, "arguments": map[string]any{"id": "A1"},
		}})
	}
	return msg
}

// result builds the tool message that answers a call.
func result(run, name string, failed bool) contract.Message {
	msg := text("tool", run, name+" result")
	msg.ToolCallID, msg.IsError = run+name, failed
	return msg
}

// TestRunFromMessages finds one run between others and keeps parallel calls together.
func TestRunFromMessages(t *testing.T) {
	messages := []contract.Message{
		text("user", "r1", "first"), text("assistant", "r1", "ok"),
		text("user", "r2", "second"), calls("r2", "find", "check"), result("r2", "check", true), result("r2", "find", false),
		calls("r2", "refund"), text("assistant", "r2", "done"),
		text("user", "r3", "third"),
	}
	run := RunFromMessages(messages, "r2")
	if run == nil || run.Request != "second" || run.Answer != "done" || len(run.ToolCalls) != 3 {
		t.Fatalf("unexpected run: %+v", run)
	}
	if run.ToolCalls[0].Step != run.ToolCalls[1].Step || run.ToolCalls[2].Step == run.ToolCalls[1].Step {
		t.Errorf("parallel calls must share a step: %+v", run.ToolCalls)
	}
	if ok := []bool{run.ToolCalls[0].OK, run.ToolCalls[1].OK, run.ToolCalls[2].OK}; !reflect.DeepEqual(ok, []bool{true, false, false}) {
		t.Errorf("a failed call and a call without a result must not count as successful: %+v", run.ToolCalls)
	}
	if RunFromMessages(messages, "gone") != nil {
		t.Error("an unknown run must return nothing")
	}
}

// TestRunFromMessagesAfterResume keeps the request when an approval resumes a run.
func TestRunFromMessagesAfterResume(t *testing.T) {
	// An approval can resume a run under a new id. The request still belongs to it.
	resumed := RunFromMessages([]contract.Message{text("user", "a", "pay"), calls("a", "pay"), result("a", "pay", false), text("assistant", "b", "paid")}, "b")
	if resumed == nil || resumed.Request != "pay" || len(resumed.ToolCalls) != 1 {
		t.Errorf("unexpected resumed run: %+v", resumed)
	}
}

// TestCaptureWorkflow covers each reason a run does not count.
func TestCaptureWorkflow(t *testing.T) {
	failed := finishedRun("find", "refund")
	failed.ToolCalls[1].OK = false
	unsuccessful := finishedRun("find", "refund")
	unsuccessful.Outcome = OutcomeFailed
	for name, run := range map[string]WorkflowRun{
		"one tool":            finishedRun("find"),
		"only reads a skill":  finishedRun("load_skill", "find"),
		"a tool failed":       failed,
		"marked unsuccessful": unsuccessful,
	} {
		if flow := captureWorkflow(run); flow != nil {
			t.Errorf("%s: expected nothing, got %+v", name, flow)
		}
	}
	flow := captureWorkflow(finishedRun("load_skill", "find", "refund"))
	if flow == nil || !reflect.DeepEqual(flow.Steps, [][]string{{"find"}, {"refund"}}) {
		t.Errorf("unexpected workflow: %+v", flow)
	}
}

// decideInput places the same workflow next to a known group.
func decideInput(count int, status string) DecideInput {
	steps := [][]string{{"find"}, {"refund"}}
	return DecideInput{Workflow: Workflow{Steps: steps}, Groups: []skills.WorkflowGroup{{Name: "refunds", Steps: steps, Count: count, Status: status}}}
}

// TestDecideSkillAsksOnlyWhenNeeded keeps identical workflows from costing a model call each time.
func TestDecideSkillAsksOnlyWhenNeeded(t *testing.T) {
	for _, tc := range []struct {
		count  int
		status string
		asked  bool
	}{
		{2, skills.GroupOpen, false},
		{4, skills.GroupOpen, true},
		{5, skills.GroupOpen, false},
		{9, skills.GroupOpen, true},
		{4, skills.GroupRejected, false},
	} {
		decider := &scriptedDecider{useful: true}
		got, err := decideSkill(context.Background(), decider, decideInput(tc.count, tc.status), 5)
		if err != nil || got.Group != "refunds" || got.Create != tc.asked || (len(decider.asked) == 1) != tc.asked {
			t.Errorf("%d runs, %s: %+v asked=%v err=%v", tc.count, tc.status, got, decider.asked, err)
		}
	}
}

// TestDecideSkillPlacesNewWorkflows covers each answer to the question of where a new workflow belongs.
func TestDecideSkillPlacesNewWorkflows(t *testing.T) {
	in := decideInput(4, skills.GroupOpen)
	in.Workflow.Steps = [][]string{{"search"}, {"refund"}}
	for answer, want := range map[string]SkillDecision{
		"refunds":       {Group: "refunds", Create: true},
		newWorkflow:     {Group: sequenceName(in.Workflow.Steps)},
		coveredWorkflow: {},
	} {
		got, err := decideSkill(context.Background(), &scriptedDecider{useful: true, group: answer}, in, 5)
		if err != nil || got.Group != want.Group || got.Create != want.Create {
			t.Errorf("%s: %+v %v", answer, got, err)
		}
	}
	if got, _ := decideSkill(context.Background(), &scriptedDecider{group: "refunds"}, in, 5); got.Create {
		t.Error("the model said that instructions would not help")
	}
}

// TestSameToolSequence counts identical sequences without a model.
func TestSameToolSequence(t *testing.T) {
	if got := sameToolSequence(decideInput(3, skills.GroupOpen), 5); got.Create || got.Group != "refunds" {
		t.Errorf("four runs are not five: %+v", got)
	}
	if got := sameToolSequence(decideInput(4, skills.GroupOpen), 5); !got.Create {
		t.Errorf("the fifth run must create: %+v", got)
	}
	if a, b := sequenceName([][]string{{"a", "b"}}), sequenceName([][]string{{"a"}, {"b"}}); a == b {
		t.Errorf("parallel and ordered calls must not share the group %q", a)
	}
}

// TestDraftLeavesOutOutputs keeps tool results, which often hold customer data, away from the model.
func TestDraftLeavesOutOutputs(t *testing.T) {
	run := finishedRun("find", "refund")
	run.UserID, run.ToolCalls[0].Output = "user-7", "card 4242"
	run.Request = strings.Repeat("é", maxTextChars+10)
	data := trimForDraft(DraftInput{Runs: []WorkflowRun{run}})
	raw, _ := json.Marshal(data)
	sent := data["runs"].([]map[string]any)[0]
	if len([]rune(sent["request"].(string))) != maxTextChars {
		t.Error("long requests must be shortened")
	}
	if _, ok := sent["user_id"]; ok || strings.Contains(string(raw), "4242") {
		t.Errorf("the draft request holds more than it needs: %v", sent)
	}
}

// skillsFixture learns from conversations that all used the same two tools.
type skillsFixture struct {
	*Skills
	store *store.MemoryStore
	small *scriptedSmall
}

// newSkillsFixture replaces steps with the given units.
func newSkillsFixture(t *testing.T, units map[string]contract.ToolExecutor) skillsFixture {
	t.Helper()
	return newScopedFixture(t, units, "")
}

// newScopedFixture also chooses who shares the skills.
func newScopedFixture(t *testing.T, units map[string]contract.ToolExecutor, scope string) skillsFixture {
	t.Helper()
	spec := agentir.FeatureSpec{Steps: map[string]agentir.StepSpec{"decide": {Builtin: agentir.BuiltinSameToolSequence, With: map[string]any{"runs": 2}}}}
	for step := range units {
		spec.Steps[step] = agentir.StepSpec{Unit: step}
	}
	doc := &agentir.Document{Runtime: agentir.RuntimeSpec{Features: map[string]agentir.FeatureSpec{agentir.FeatureSkillsImprovement: spec}}}
	steps := NewSteps(doc)
	for step, unit := range units {
		steps.AddUnit(step, unit)
	}
	f := skillsFixture{store: store.NewMemoryStore(), small: &scriptedSmall{reply: `{"name":"Refund It!","description":"d","instructions":"i"}`}}
	f.Skills = NewSkills(SkillsConfig{
		Agent: "agent", Steps: steps, Sessions: NewSessions(f.store), Small: &Model{Client: f.small},
		Review: skills.NewLearningStore(skills.LearningOptions{Scope: scope}).ReviewFor,
		Known:  func(context.Context) []ExistingSkill { return nil },
	})
	return f
}

// learn stores a finished conversation and hands its run to the feature.
func (f skillsFixture) learn(t *testing.T, job Job) error {
	t.Helper()
	return f.learnFrom(t, "ana", job)
}

// learnFrom does the same for a conversation of the given user.
func (f skillsFixture) learnFrom(t *testing.T, user string, job Job) error {
	t.Helper()
	ctx := context.Background()
	job.SessionID = "s-" + job.RunID
	err := f.store.PutSession(ctx, &contract.SessionRecord{ID: job.SessionID, UserID: user, Messages: []contract.Message{
		text("user", job.RunID, "refund"), calls(job.RunID, "find"), result(job.RunID, "find", false),
		calls(job.RunID, "refund"), result(job.RunID, "refund", false), text("assistant", job.RunID, "done"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return f.Learn(ctx, job)
}

// drafts returns the stored proposals.
func (f skillsFixture) drafts(t *testing.T) []skills.SkillCandidate {
	t.Helper()
	items, err := f.cfg.Review("").List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return items
}

// TestLearnDraftsOnce covers the count, the outcome a tool reported, and that a group is drafted only once.
func TestLearnDraftsOnce(t *testing.T) {
	f := newSkillsFixture(t, nil)
	for i, job := range []Job{{RunID: "r1"}, {RunID: "r2", Outcome: OutcomeFailed}, {RunID: "r1"}} {
		if err := f.learn(t, job); err != nil || len(f.drafts(t)) != 0 {
			t.Fatalf("job %d: only one good run was seen: %+v %v", i, f.drafts(t), err)
		}
	}
	for _, id := range []string{"r3", "r4", "r5"} {
		if err := f.learn(t, Job{RunID: id}); err != nil {
			t.Fatal(err)
		}
	}
	items := f.drafts(t)
	if len(items) != 1 || items[0].Name != "refund-it" || !items[0].Withheld || !reflect.DeepEqual(items[0].Evidence, []string{"r1", "r3"}) {
		t.Fatalf("drafts: %+v", items)
	}
}

// TestRequestedSkillSkipsTheCount drafts at once, and again when a later run asks for a new version.
func TestRequestedSkillSkipsTheCount(t *testing.T) {
	f := newSkillsFixture(t, nil)
	for _, id := range []string{"r1", "r2"} {
		if err := f.learn(t, Job{RunID: id, SkillName: "refunds", SkillReason: "asked by the tool"}); err != nil {
			t.Fatal(err)
		}
	}
	if items := f.drafts(t); len(items) != 2 || !items[0].Nominated {
		t.Errorf("expected one draft for each request: %+v", items)
	}
}

// failingOnce fails its first call and records the IDs it was given.
type failingOnce struct{ ids []string }

// Execute plays a project's own on_proposal step.
func (f *failingOnce) Execute(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	f.ids = append(f.ids, call.Input["id"].(string))
	return contract.ToolCallResult{IsErr: len(f.ids) == 1, Error: "the CRM is down"}, nil
}

// TestFailedProposalIsRetriedWithTheSameID keeps the group open until the last step worked.
func TestFailedProposalIsRetriedWithTheSameID(t *testing.T) {
	save := &failingOnce{}
	f := newSkillsFixture(t, map[string]contract.ToolExecutor{"on_proposal": save})
	_ = f.learn(t, Job{RunID: "r1"})
	if err := f.learn(t, Job{RunID: "r2"}); err == nil || !strings.Contains(err.Error(), "the CRM is down") {
		t.Fatalf("expected the step's error, got %v", err)
	}
	// The scheduler repeats the job. The run is known by now and must not count twice.
	if err := f.learn(t, Job{RunID: "r2"}); err != nil {
		t.Fatal(err)
	}
	if err := f.learn(t, Job{RunID: "r3"}); err != nil {
		t.Fatal(err)
	}
	if len(save.ids) != 2 || save.ids[0] != save.ids[1] {
		t.Errorf("expected one retry with the same id: %v", save.ids)
	}
}

// recordedProposals keeps what a project's own on_proposal step receives.
type recordedProposals struct{ inputs []map[string]any }

// Execute records the proposal.
func (r *recordedProposals) Execute(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	r.inputs = append(r.inputs, call.Input)
	return contract.ToolCallResult{}, nil
}

// TestProposalsNameTheirUser covers the scope user, and that a shared proposal names nobody.
func TestProposalsNameTheirUser(t *testing.T) {
	for scope, want := range map[string][]any{agentir.ScopeUser: {"ana", "ben"}, agentir.ScopeAgent: {nil}} {
		save := &recordedProposals{}
		f := newScopedFixture(t, map[string]contract.ToolExecutor{"on_proposal": save}, scope)
		for _, run := range []string{"ana 1", "ben 1", "ana 2", "ben 2"} {
			if err := f.learnFrom(t, run[:3], Job{RunID: run}); err != nil {
				t.Fatal(err)
			}
		}
		var users []any
		ids := map[any]bool{}
		for _, input := range save.inputs {
			users, ids[input["id"]] = append(users, input["user_id"]), true
		}
		if !reflect.DeepEqual(users, want) || len(ids) != len(want) {
			t.Errorf("%s: proposals for %v with ids %v, want %v", scope, users, ids, want)
		}
	}
}

// TestDraftSkipsSessionsOfOthers leaves out a run whose session ID now belongs to somebody else.
func TestDraftSkipsSessionsOfOthers(t *testing.T) {
	f := newScopedFixture(t, nil, agentir.ScopeUser)
	if err := f.learn(t, Job{RunID: "r1"}); err != nil {
		t.Fatal(err)
	}
	rec, err := f.store.GetSession(context.Background(), "s-r1")
	if err != nil {
		t.Fatal(err)
	}
	rec.UserID, rec.Messages[0] = "ben", text("user", "r1", "ben's request")
	if err := errors.Join(f.store.DeleteSession(context.Background(), "s-r1"), f.store.PutSession(context.Background(), rec), f.learn(t, Job{RunID: "r2"})); err != nil {
		t.Fatal(err)
	}
	if len(f.small.sent) != 1 || strings.Contains(f.small.sent[0], "ben") {
		t.Errorf("ana's draft read ben's session: %v", f.small.sent)
	}
}

// releaseWith runs the release step on a catalog as a job of the given user would.
func releaseWith(store *skills.LearningStore, user string, p SkillProposal) error {
	raw, _ := json.Marshal(p)
	_, err := withProposal(store.ReviewFor, releaseSkill)(context.Background(), Call{Principal: contract.Principal{UserID: user}}, nil, raw)
	return err
}

// TestReleaseSkill gives a draft to the agent at once, and keeps what a person decided when the job runs again.
func TestReleaseSkill(t *testing.T) {
	ctx, open := context.Background(), true
	store := skills.NewLearningStore(skills.LearningOptions{AgentName: "a", Permitted: func(string) bool { return open }})
	release := func(id string) error {
		return releaseWith(store, "ana", SkillProposal{ID: id, SkillDraft: SkillDraft{Name: "Refund", Instructions: "i"}, Tools: []string{"find"}})
	}
	status := func(id string) string {
		item, _, _ := store.Review().Get(ctx, id)
		return item.Status
	}
	if err := errors.Join(release("v1"), release("v1"), release("v2")); err != nil || status("v1") != skills.CandidateSuperseded || status("v2") != skills.CandidateActive {
		t.Fatalf("the newer version must replace the first: %s %s %v", status("v1"), status("v2"), err)
	}
	if _, err := store.Review().Retire(ctx, "v2"); err != nil {
		t.Fatal(err)
	}
	if err := release("v2"); err != nil || status("v2") != skills.CandidateRetired {
		t.Errorf("a retry brought back a skill that a person withdrew: %s %v", status("v2"), err)
	}
	open = false
	if err := release("v3"); err == nil || status("v3") != skills.CandidateDraft {
		t.Errorf("a skill with a lost tool must wait for a person: %s %v", status("v3"), err)
	}
}

// TestReleaseSkillStaysWithItsUser ignores the user that a proposal names, and refuses a caller without a name.
func TestReleaseSkillStaysWithItsUser(t *testing.T) {
	store := skills.NewLearningStore(skills.LearningOptions{AgentName: "a", Scope: agentir.ScopeUser})
	p := SkillProposal{ID: "v1", UserID: "ben", SkillDraft: SkillDraft{Name: "refund", Instructions: "i"}}
	if err := releaseWith(store, "ana", p); err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string]bool{"ana": true, "ben": false} {
		if _, found, err := store.ReviewFor(user).Get(context.Background(), "v1"); found != want || err != nil {
			t.Errorf("%s has the skill: %v, want %v (%v)", user, found, want, err)
		}
	}
	if err := releaseWith(store, "anonymous", p); err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Errorf("nobody owns this skill, got %v", err)
	}
}

// stepFunc plays a step that the project wrote.
type stepFunc func(input map[string]any) any

// Execute runs the step.
func (f stepFunc) Execute(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: f(call.Input)}, nil
}

// recordFacts is a capture step that adds facts to the run.
func recordFacts(facts func(user string) map[string]any) stepFunc {
	return func(run map[string]any) any {
		return Workflow{Request: "refund", Steps: [][]string{{"find"}, {"refund"}}, Facts: facts(run["user_id"].(string))}
	}
}

// twoTeams is a decide step that ignores how often the work repeats and waits for a second team.
func twoTeams(raw map[string]any) any {
	var in DecideInput
	text, _ := json.Marshal(raw)
	_ = json.Unmarshal(text, &in)
	teams := map[any]bool{in.Workflow.Facts["team"]: true}
	for _, group := range in.Groups {
		for _, run := range group.Runs {
			teams[run.Facts["team"]] = true
		}
	}
	return SkillDecision{Group: "refunds", Create: len(teams) > 1, Reason: "two teams"}
}

// TestProjectsDecideByTheirOwnFacts creates a skill when a second team needs the work, however often the first one did it.
func TestProjectsDecideByTheirOwnFacts(t *testing.T) {
	team := func(user string) map[string]any { return map[string]any{"team": strings.Split(user, "-")[0]} }
	f := newSkillsFixture(t, map[string]contract.ToolExecutor{"capture": recordFacts(team), "decide": stepFunc(twoTeams)})
	for i := range 6 {
		if err := f.learnFrom(t, fmt.Sprintf("north-%d", i), Job{RunID: fmt.Sprintf("n%d", i)}); err != nil || len(f.drafts(t)) != 0 {
			t.Fatalf("one team is no reason for a skill: %+v %v", f.drafts(t), err)
		}
	}
	if err := f.learnFrom(t, "south-1", Job{RunID: "s1"}); err != nil {
		t.Fatal(err)
	}
	if items := f.drafts(t); len(items) != 1 || !items[0].Withheld {
		t.Fatalf("the second team must lead to a draft: %+v", items)
	}
	if sent := f.small.sent[0]; strings.Contains(sent, "north") || strings.Contains(sent, "south") {
		t.Errorf("the facts reached the model that writes the skill: %s", sent)
	}
}

// TestFactsAreLimited refuses facts that would fill the database, and names the limit.
func TestFactsAreLimited(t *testing.T) {
	large := func(string) map[string]any { return map[string]any{"answer": strings.Repeat("x", maxFactsBytes)} }
	f := newSkillsFixture(t, map[string]contract.ToolExecutor{"capture": recordFacts(large)})
	if err := f.learn(t, Job{RunID: "r1"}); err == nil || !strings.Contains(err.Error(), "at most 2000 bytes") {
		t.Errorf("got %v", err)
	}
	if groups, err := f.cfg.Review("").Groups(context.Background()); err != nil || len(groups) != 0 {
		t.Errorf("the run was stored: %+v %v", groups, err)
	}
}
