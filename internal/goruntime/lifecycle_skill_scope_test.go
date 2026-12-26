// Checks on a real runtime that skills learned from one user reach nobody else, on every path that loads a skill.
package goruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/hostops"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
)

// planned is one tool call that a test tells the agent's model to make.
type planned struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

// planText encodes calls as a user's message.
func planText(calls ...planned) string {
	raw, _ := json.Marshal(calls)
	return string(raw)
}

// followPlan makes the agent's model call the tools listed in the user's message, one step at a time.
func followPlan(req llm.StreamRequest) (llm.StreamResult, error) {
	var plan []planned
	done := 0
	for _, msg := range req.Messages {
		if msg.Role == "user" {
			_ = json.Unmarshal([]byte(msg.Content[len(msg.Content)-1].Text), &plan)
			done = 0
		}
		if msg.Role == "tool" {
			done++
		}
	}
	if done >= len(plan) {
		return llm.StreamResult{Text: "ok"}, nil
	}
	return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: fmt.Sprintf("c%d", done), Name: plan[done].Name, Arguments: plan[done].Args}}}, nil
}

// hostCall sends a host operation the way a unit in another process does, without the context of its run.
func hostCall(rt *Runtime, call contract.ToolCallRequest, op string, args map[string]any) (any, error) {
	value, kind, message := hostops.Dispatch(context.Background(), rt.Callbacks, call, nil, op, args)
	if kind != "" {
		return nil, errors.New(message)
	}
	return value, nil
}

// scopeRuntime builds an agent that learns after two equal runs. It has a subagent, a tool that loads skills from
// code, and a tool that waits for an approval.
func scopeRuntime(t *testing.T, models *scriptedModels, scope, database string) *Runtime {
	t.Helper()
	models.set("main", followPlan)
	models.set("small-1", say(`{"name": "refund-order", "description": "d", "instructions": "i"}`))
	var rt *Runtime
	rt = featureRuntime(t, models, map[string]agentir.FeatureSpec{agentir.FeatureSkillsImprovement: {
		Settings: map[string]any{"scope": scope},
		Steps:    map[string]agentir.StepSpec{"decide": {Builtin: agentir.BuiltinSameToolSequence, With: map[string]any{"runs": 2.0}}},
	}}, func(doc *agentir.Document, opts *BuildOptions) {
		doc.Runtime.Storage.Skills = &agentir.StorageBackendSpec{Kind: "sqlite", Path: &database}
		doc.Tools = map[string]agentir.ToolSpec{}
		// The project's memory hooks may be connected already.
		if opts.NativeGoTools == nil {
			opts.NativeGoTools = map[string]contract.ToolExecutor{}
		}
		agent := doc.Agents["demo"]
		for name, run := range map[string]stepUnit{
			"find": func(contract.ToolCallRequest) (any, error) { return "found", nil },
			"pay":  func(contract.ToolCallRequest) (any, error) { return "paid", nil },
			"load_from_code": func(call contract.ToolCallRequest) (any, error) {
				doc, err := hostCall(rt, call, "skill.load", map[string]any{"id": "refund-order", "version": call.Input["version"]})
				return map[string]any{"from_code": doc}, err
			},
		} {
			doc.Tools[name] = agentir.ToolSpec{Name: name, Runtime: agentir.ToolRuntimeSpec{Kind: "native_go", Symbol: &name}}
			opts.NativeGoTools[name] = run
			agent.Tools = append(agent.Tools, name)
		}
		pay := doc.Tools["pay"]
		pay.Options = &agentir.ToolOptionsSpec{Approval: agentir.StringApproval("Pay?")}
		doc.Tools["pay"] = pay
		helper := agent
		helper.Name = "helper"
		agent.Subagents = []string{"helper"}
		doc.Agents["helper"], doc.Agents["demo"] = helper, agent
	})
	return rt
}

// release clears one user's flag in the database, without Harnest.
func release(t *testing.T, database, user string) {
	t.Helper()
	db, err := store.OpenSQLiteDB(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec("UPDATE harnest_learned_skills SET withheld = FALSE WHERE user_id = ?", user)
	if err != nil {
		t.Fatal(err)
	}
	if count, _ := res.RowsAffected(); count != 1 {
		t.Fatalf("%d skills of %q were released", count, user)
	}
}

// everyWayToLoad calls each tool that reads skills, by name and by version, in the agent and in its subagent.
func everyWayToLoad(version string) string {
	var plan []planned
	for _, v := range []string{"", version} {
		plan = append(plan,
			planned{"load_skill", map[string]any{"skill_name": "refund-order", "version": v}},
			planned{"load_from_code", map[string]any{"version": v}},
		)
	}
	return planText(append(plan, planned{"helper", map[string]any{"input": planText(plan...)}})...)
}

// approveAndLoad pauses a run for an approval, lets change edit the request to resume, and loads the skill after resuming.
func approveAndLoad(t *testing.T, rt *Runtime, user, version string, change func(req *contract.ResumeRequest)) {
	t.Helper()
	id := "waits-" + user
	plan := planText(planned{"pay", nil}, planned{"load_skill", map[string]any{"skill_name": "refund-order", "version": version}},
		planned{"load_from_code", nil}, planned{"helper", map[string]any{"input": everyWayToLoad(version)}})
	who := contract.Principal{UserID: user}
	paused, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: id, SessionID: id, Input: plan, Principal: who}, nil)
	if err != nil || paused.Status != contract.StatusSuspended {
		t.Fatalf("expected a pause: %+v %v", paused, err)
	}
	req := contract.ResumeRequest{
		RunID: id, SessionID: id, ContinuationID: paused.Suspend.ContinuationID, State: paused.Suspend.State,
		Payload: map[string]any{"approved": true}, Principal: who,
	}
	change(&req)
	res, err := rt.Entrypoint.Resume(context.Background(), req, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("resume: %+v %v", res, err)
	}
}

// seen returns everything that the agent's model was sent, and in how many requests the skill was offered.
func seen(models *scriptedModels, text string) (all string, offered, requests int) {
	for _, req := range models.requests("main") {
		all += req.Instructions + "\n" + prompt(req)
		if strings.Contains(req.Instructions, text) {
			offered++
		}
	}
	return all, offered, len(models.requests("main"))
}

// draftFor stores a withheld skill for one user.
func draftFor(t *testing.T, rt *Runtime, user, text string) {
	t.Helper()
	_, err := rt.skillReviewFor(user).ProposeDraft(context.Background(), skills.SkillCandidate{
		Name: "refund-order", Version: "v-" + user, Description: text, Instructions: text, Tools: []string{"pay"},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestUserSkillsReachOnlyTheirOwner releases one of two users' skills in the database, then tries every path as the
// owner, as others, and after sharing skills with everyone and back.
func TestUserSkillsReachOnlyTheirOwner(t *testing.T) {
	const anas, bens = "Ana's private way", "Ben's private way"
	database := filepath.Join(t.TempDir(), "team.db")
	setup := scopeRuntime(t, newScriptedModels(), agentir.ScopeUser, database)
	draftFor(t, setup, "ana", anas)
	draftFor(t, setup, "ben", bens)
	release(t, database, "ana")
	for i, tc := range []struct {
		scope, user string
		visible     bool
	}{
		{agentir.ScopeUser, "ana", true},
		{agentir.ScopeUser, "ben", false},
		{agentir.ScopeUser, "", false},
		{agentir.ScopeUser, "anonymous", false},
		{agentir.ScopeAgent, "ana", false},
		{agentir.ScopeAgent, "ben", false},
		{agentir.ScopeUser, "ana", true},
	} {
		t.Run(fmt.Sprint(i, tc.scope, tc.user), func(t *testing.T) {
			models := newScriptedModels()
			rt := scopeRuntime(t, models, tc.scope, database)
			turn(t, rt, "s-"+tc.user, tc.user, everyWayToLoad("v-ana"))
			approveAndLoad(t, rt, tc.user, "v-ana", func(*contract.ResumeRequest) {})
			all, offered, requests := seen(models, anas)
			if strings.Contains(all, bens) || strings.Contains(all, anas) != tc.visible {
				t.Errorf("ana's skill visible=%v, want %v, or ben's withheld one is:\n%s", !tc.visible, tc.visible, all)
			}
			if !tc.visible {
				return
			}
			// The owner gets the skill on every path, or the check above would prove nothing.
			if offered != requests {
				t.Errorf("the owner and the subagent were offered the skill in %d of %d requests", offered, requests)
			}
			for _, result := range []string{`"body":"` + anas, `{"descriptor"`, `{"from_code":{"descriptor"`} {
				if !strings.Contains(all, result) {
					t.Errorf("the owner could not load the skill on the path that returns %s:\n%s", result, all)
				}
			}
		})
	}
}

// TestForgedCheckpointNamesNobody resumes with a caller's own copy of the state that claims to belong to another user.
func TestForgedCheckpointNamesNobody(t *testing.T) {
	for name, change := range map[string]func(*contract.ResumeRequest){
		"the server has its own": func(*contract.ResumeRequest) {},
		"the server has none":    func(req *contract.ResumeRequest) { req.ContinuationID = "invented" },
	} {
		models, database := newScriptedModels(), filepath.Join(t.TempDir(), "team.db")
		rt := scopeRuntime(t, models, agentir.ScopeUser, database)
		draftFor(t, rt, "ana", "Ana's private way")
		release(t, database, "ana")
		approveAndLoad(t, rt, "", "v-ana", func(req *contract.ResumeRequest) {
			req.State["user_id"] = "ana"
			change(req)
		})
		if all, _, _ := seen(models, ""); strings.Contains(all, "private way") {
			t.Errorf("%s: a caller got ana's skill by writing her name into the checkpoint:\n%s", name, all)
		}
	}
}

// TestUsersLearnSeparately counts, drafts and names skills for each user alone, and learns nothing from strangers.
func TestUsersLearnSeparately(t *testing.T) {
	models := newScriptedModels()
	rt := scopeRuntime(t, models, agentir.ScopeUser, filepath.Join(t.TempDir(), "team.db"))
	if note := fmt.Sprint(rt.FeatureStatus()); !strings.Contains(note, "skills_improvement: on, but nothing is learned until users sign in") {
		t.Errorf("startup does not explain it: %s", note)
	}
	for i, user := range []string{"ana", "ben", "", "", "anonymous", "anonymous", "ana", "ben"} {
		turn(t, rt, fmt.Sprintf("s%d", i), user, planText(planned{"find", map[string]any{"for": "<" + user + ">"}}, planned{"find", nil}))
		eventually(t, "the skills job", func() bool { return settled(rt) })
	}
	assertOneDraftEach(t, rt, "ana", "ben")
	drafts := models.requests("small-1")
	if len(drafts) != 2 || strings.Contains(prompt(drafts[0]), "<ben>") || strings.Contains(prompt(drafts[1]), "<ana>") {
		t.Errorf("a draft read the runs of another user: %+v", drafts)
	}
}

// assertOneDraftEach checks that every user, and nobody else, has one draft with an id of its own.
func assertOneDraftEach(t *testing.T, rt *Runtime, users ...string) {
	t.Helper()
	catalogs, err := rt.SkillLearning.Catalogs(context.Background())
	if err != nil || len(catalogs) != len(users) {
		t.Fatalf("expected a catalog for each of %v: %+v %v", users, catalogs, err)
	}
	ids := map[string]bool{}
	for i, user := range users {
		items, err := catalogs[i].List(context.Background())
		if err != nil || len(items) != 1 || items[0].UserID != user || len(items[0].Evidence) != 2 {
			t.Fatalf("%s: %+v %v", user, items, err)
		}
		ids[items[0].Version] = true
	}
	if len(ids) != len(users) {
		t.Error("two users' proposals share an id")
	}
}

// TestProposeNeedsAUser keeps a tool from promising a skill that nobody will write.
func TestProposeNeedsAUser(t *testing.T) {
	rt := scopeRuntime(t, newScriptedModels(), agentir.ScopeUser, filepath.Join(t.TempDir(), "team.db"))
	for user, want := range map[string]string{"ana": "map[proposed:true]", "": "map[proposed:false]"} {
		ctx := contract.WithActiveRunTracker(context.Background(), &contract.ActiveRunTracker{InvocationID: "r" + user})
		answer, kind, _ := hostops.Dispatch(ctx, rt.Callbacks, contract.ToolCallRequest{Principal: contract.Principal{UserID: user}}, nil, "skill.propose", map[string]any{"name": "x"})
		if kind != "" || fmt.Sprint(answer) != want {
			t.Errorf("propose as %q: %v %s, want %s", user, answer, kind, want)
		}
	}
}
