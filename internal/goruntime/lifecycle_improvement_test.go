// Runs online evals and skill learning on a real runtime with scripted models.
package goruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/store"
)

// TestEvalsStoreScoresOnly checks the batched decision call and that no conversation text is stored or exported.
func TestEvalsStoreScoresOnly(t *testing.T) {
	models := newScriptedModels()
	models.set("main", say("the private answer"))
	models.set("decision-1", say(`{"answers": [{"name": "polite", "answer": true, "confidence": 0.9}, {"name": "resolved", "answer": false, "confidence": 0.8}]}`))
	exporter := &recordingExporter{}
	rt := featureRuntime(t, models, map[string]agentir.FeatureSpec{agentir.FeatureEvalsImprovement: {
		Settings: map[string]any{"checks": map[string]any{"resolved": "Solved?", "polite": "Polite?"}},
		Steps:    map[string]agentir.StepSpec{"select": {Builtin: "sample_runs", With: map[string]any{"rate": 1.0}}},
	}}, func(_ *agentir.Document, opts *BuildOptions) { opts.EvalExporter = exporter })
	turn(t, rt, "s1", "ana", "a private question")
	eventually(t, "the export", func() bool { return exporter.count() == 1 })
	if got := len(models.requests("decision-1")); got != 1 {
		t.Fatalf("%d decision calls for two checks, want 1", got)
	}
	records, _ := rt.Evals.List(context.Background(), 10)
	raw, _ := json.Marshal([]any{records, exporter.events})
	if len(records) != 1 || records[0].Scores["polite"] != 1.0 || records[0].Scores["resolved"] != 0.0 {
		t.Fatalf("records: %s", raw)
	}
	if strings.Contains(string(raw), "private") {
		t.Fatalf("conversation text left the conversation: %s", raw)
	}
}

// recordingExporter keeps exported events.
type recordingExporter struct {
	mu     sync.Mutex
	events []evals.ExportEvent
}

// Export keeps one event.
func (e *recordingExporter) Export(_ context.Context, ev evals.ExportEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, ev)
	return nil
}

// count returns how many events arrived.
func (e *recordingExporter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.events)
}

// orderTools lets the agent look up an order and refund it.
func orderTools(doc *agentir.Document, opts *BuildOptions) {
	doc.Tools = map[string]agentir.ToolSpec{}
	// The project's memory hooks may be connected already.
	if opts.NativeGoTools == nil {
		opts.NativeGoTools = map[string]contract.ToolExecutor{}
	}
	spec := doc.Agents["demo"]
	for _, name := range []string{"find_order", "check_policy", "refund"} {
		symbol := name
		doc.Tools[name] = agentir.ToolSpec{Name: name, Runtime: agentir.ToolRuntimeSpec{Kind: "native_go", Symbol: &symbol}}
		opts.NativeGoTools[name] = stepUnit(func(call contract.ToolCallRequest) (any, error) {
			if call.Input["order"] == "missing" {
				return nil, errors.New("not found")
			}
			return "done", nil
		})
		spec.Tools = append(spec.Tools, name)
	}
	doc.Agents["demo"] = spec
}

// callTools makes the agent's model call the tools named in the user's message, one step at a time.
func callTools(req llm.StreamRequest) (llm.StreamResult, error) {
	var plan, order string
	done := 0
	for _, msg := range req.Messages {
		if msg.Role == "user" {
			_, _ = fmt.Sscanf(msg.Content[len(msg.Content)-1].Text, "%s %s", &plan, &order)
			done = 0
		}
		if msg.Role == "tool" {
			done++
		}
	}
	tools := strings.Split(plan, ",")
	if done == len(tools) {
		return llm.StreamResult{Text: "ok"}, nil
	}
	return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: fmt.Sprintf("c%d", done), Name: tools[done], Arguments: map[string]any{"order": order}}}}, nil
}

// decideRepeats groups every new workflow with the first known one and finds it useful.
func decideRepeats(req llm.StreamRequest) (llm.StreamResult, error) {
	var input struct {
		Input struct{ Groups []struct{ Name string } }
	}
	_ = json.Unmarshal([]byte(prompt(req)), &input)
	group := "none of these"
	if len(input.Input.Groups) > 0 {
		group = input.Input.Groups[0].Name
	}
	answers := []map[string]any{{"name": "useful", "answer": true, "confidence": 1}}
	if strings.Contains(prompt(req), `"name":"group"`) {
		answers = append(answers, map[string]any{"name": "group", "answer": group, "confidence": 1})
	}
	raw, err := json.Marshal(map[string]any{"answers": answers})
	return llm.StreamResult{Text: string(raw)}, err
}

// learningRuntime builds an agent with a helper subagent that learns skills after three similar runs, stored in a database.
func learningRuntime(t *testing.T, models *scriptedModels, database string, changes ...func(*agentir.Document, *BuildOptions)) *Runtime {
	t.Helper()
	models.set("main", callTools)
	models.set("small-1", say(`{"name": "refund-order", "description": "Use when a customer wants a refund.", "instructions": "1. Use find_order.\n2. Use refund."}`))
	models.set("decision-1", decideRepeats)
	return featureRuntime(t, models, map[string]agentir.FeatureSpec{agentir.FeatureSkillsImprovement: {
		Steps: map[string]agentir.StepSpec{"decide": {Builtin: "decide_skill", With: map[string]any{"runs": 3.0}}},
	}}, func(doc *agentir.Document, opts *BuildOptions) {
		orderTools(doc, opts)
		inline := "You are the helper."
		doc.Agents["helper"] = agentir.AgentSpec{Name: "helper", Model: "default", Instruction: &agentir.InstructionSpec{Inline: &inline}}
		entry := doc.Agents["demo"]
		entry.Subagents = []string{"helper"}
		doc.Agents["demo"] = entry
		doc.Runtime.Storage.Skills = &agentir.StorageBackendSpec{Kind: "sqlite", Path: &database}
		for _, change := range changes {
			change(doc, opts)
		}
	})
}

// TestSkillsWaitForAPerson covers grouping, drafting, and that nobody is offered a skill until its flag is cleared.
func TestSkillsWaitForAPerson(t *testing.T) {
	models, database := newScriptedModels(), filepath.Join(t.TempDir(), "team.db")
	rt := learningRuntime(t, models, database)
	runs := []string{"find_order,refund order-1", "find_order,refund order-2", "find_order,refund missing", "refund order-3", "find_order,check_policy,refund order-4"}
	for i, text := range runs {
		turn(t, rt, fmt.Sprintf("s%d", i), "ana", text)
		eventually(t, "the skills job", func() bool { return settled(rt) })
	}
	drafts, err := rt.SkillReview().List(context.Background())
	if err != nil || len(drafts) != 1 || !drafts[0].Withheld || drafts[0].Name != "refund-order" {
		t.Fatalf("drafts: %+v %v", drafts, err)
	}
	if got := len(models.requests("decision-1")); got != 2 {
		t.Fatalf("%d decision calls, want one for each order of tools that was new", got)
	}
	assertOffered(t, rt, models, false)
	clearFlag(t, database)
	assertOffered(t, rt, models, true)
	turn(t, rt, "after", "ana", "find_order,refund order-9")
	eventually(t, "the last job", func() bool { return settled(rt) })
	if drafts, _ := rt.SkillReview().List(context.Background()); len(drafts) != 1 || drafts[0].Withheld {
		t.Fatalf("the workflow was proposed again or withdrawn: %+v", drafts)
	}
}

// releaseReadOnly is a project's last step. It releases what the decision model calls harmless and leaves the rest to a person.
func releaseReadOnly(rt *Runtime, call contract.ToolCallRequest) (any, error) {
	step := contract.BuiltinStepCall{Step: "skills_improvement.on_proposal", Builtin: "save_proposal"}
	answers, err := askDecisions(rt, call.Input, contract.DecisionRequest{Name: "read_only", Kind: contract.DecisionKindPredicate, Prompt: "Does it only read?"})
	if answer := answers["read_only"].Predicate; err == nil && answer != nil && *answer {
		step.Builtin = agentir.BuiltinReleaseSkill
	}
	step.Input, _ = json.Marshal(call.Input)
	return rt.Callbacks.(contract.StepCallbacks).RunBuiltinStep(context.Background(), call, step)
}

// TestProjectsReleaseSkillsByTheirOwnRule covers the release step on its own, and a rule that asks the decision model.
func TestProjectsReleaseSkillsByTheirOwnRule(t *testing.T) {
	for name, tc := range map[string]struct {
		step     agentir.StepSpec
		readOnly func(llm.StreamRequest) (llm.StreamResult, error)
		released bool
	}{
		"at once":         {agentir.StepSpec{Builtin: agentir.BuiltinReleaseSkill}, nil, true},
		"harmless":        {agentir.StepSpec{Unit: "release"}, say(`{"answers": [{"name": "read_only", "answer": true, "confidence": 1}]}`), true},
		"harmful":         {agentir.StepSpec{Unit: "release"}, say(`{"answers": [{"name": "read_only", "answer": false, "confidence": 1}]}`), false},
		"no clear answer": {agentir.StepSpec{Unit: "release"}, say("maybe"), false},
	} {
		t.Run(name, func(t *testing.T) {
			models := newScriptedModels()
			var rt *Runtime
			rt = learningRuntime(t, models, filepath.Join(t.TempDir(), "team.db"), withUnit("release", func(call contract.ToolCallRequest) (any, error) { return releaseReadOnly(rt, call) }),
				func(doc *agentir.Document, _ *BuildOptions) {
					doc.Runtime.Features[agentir.FeatureSkillsImprovement].Steps["on_proposal"] = tc.step
				})
			models.set("decision-1", func(req llm.StreamRequest) (llm.StreamResult, error) {
				if strings.Contains(prompt(req), "read_only") {
					return tc.readOnly(req)
				}
				return decideRepeats(req)
			})
			for i := range 3 {
				turn(t, rt, fmt.Sprintf("s%d", i), "ana", fmt.Sprintf("find_order,refund order-%d", i))
				eventually(t, "the skills job", func() bool { return settled(rt) })
			}
			items, err := rt.SkillReview().List(context.Background())
			if err != nil || len(items) != 1 || items[0].Withheld == tc.released {
				t.Fatalf("released %v, want %v: %+v %v", !tc.released, tc.released, items, err)
			}
			assertOffered(t, rt, models, tc.released)
		})
	}
}

// TestSkillsMayUseHarnestsOwnTools releases skills with tools that no agent lists, and refuses unknown ones.
func TestSkillsMayUseHarnestsOwnTools(t *testing.T) {
	rt := featureRuntime(t, newScriptedModels(), nil, nil)
	for tool, want := range map[string]bool{contract.CSVToolName: true, contract.CronToolName: true, "gone": false} {
		if got := rt.skillToolPermitted(tool); got != want {
			t.Errorf("%s permitted: %v, want %v", tool, got, want)
		}
	}
}

// clearFlag releases the skill without Harnest. The flag is an ordinary column, so any database tool can do this.
func clearFlag(t *testing.T, database string) {
	t.Helper()
	db, err := store.OpenSQLiteDB(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE harnest_learned_skills SET withheld = FALSE WHERE name = 'refund-order'"); err != nil {
		t.Fatal(err)
	}
}

// assertOffered checks what the agent and its subagent are told, and what both can load by name.
func assertOffered(t *testing.T, rt *Runtime, models *scriptedModels, want bool) {
	t.Helper()
	for _, id := range []string{"demo", "helper"} {
		_, err := rt.Agents[id].Run(context.Background(), contract.RunRequest{RunID: "ask-" + id + fmt.Sprint(want), SessionID: "ask-" + id + fmt.Sprint(want), Input: "refund order-5"}, nil)
		if err != nil && id == "demo" {
			t.Fatal(err)
		}
		sent := models.requests("main")
		last := sent[len(sent)-1]
		if got := strings.Contains(last.Instructions+prompt(last), "Use when a customer wants a refund."); got != want {
			t.Errorf("%s was offered the skill: %v, want %v", id, got, want)
		}
	}
	if _, err := rt.Skills.LoadSkill(context.Background(), "refund-order", ""); (err == nil) != want {
		t.Errorf("load by name: %v, want loaded %v", err, want)
	}
}

// TestTestRunsLeaveNoTrace keeps `harnest test --evals` out of scores and learned skills.
func TestTestRunsLeaveNoTrace(t *testing.T) {
	models := newScriptedModels()
	models.set("decision-1", decideRepeats)
	rt := featureRuntime(t, models, map[string]agentir.FeatureSpec{agentir.FeatureEvalsImprovement: {
		Steps: map[string]agentir.StepSpec{"select": {Builtin: "sample_runs", With: map[string]any{"rate": 1.0}}},
	}}, func(_ *agentir.Document, opts *BuildOptions) { opts.TestRun = true })
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "the background work", func() bool { return settled(rt) })
	if records, _ := rt.Evals.List(context.Background(), 10); len(records) != 0 || len(models.requests("decision-1")) != 0 {
		t.Fatalf("a test run was scored: %+v", records)
	}
	if rt.Evaluator() == nil {
		t.Fatal("the test command needs the evaluator itself")
	}
}

// settled reports whether every background job has finished.
func settled(rt *Runtime) bool {
	rt.features.sending.Wait()
	for _, result := range rt.Work.ListTasks(context.Background()) {
		if result.Status == "queued" || result.Status == "running" {
			return false
		}
	}
	return true
}

// TestDecisionServiceAnswersChecks connects a dedicated service with its own key and headers.
func TestDecisionServiceAnswersChecks(t *testing.T) {
	var got http.Header
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"jev_version": "1.0", "question_type": "predicate", "verdict": true}`))
	}))
	defer service.Close()
	t.Setenv("DECISION_KEY", "own-key")
	t.Setenv("DECISION_TEAM", "support")
	rt := featureRuntime(t, newScriptedModels(), map[string]agentir.FeatureSpec{agentir.FeatureEvalsImprovement: {
		Steps: map[string]agentir.StepSpec{"select": {Builtin: "sample_runs", With: map[string]any{"rate": 1.0}}},
	}}, func(doc *agentir.Document, _ *BuildOptions) {
		key, url := "DECISION_KEY", service.URL
		doc.Models["decision"] = agentir.ModelSpec{
			Provider: "jev", Model: "judge", APIStyle: agentir.APIStyleJEV, BaseURL: &url, APIKeyEnv: &key,
			HeadersEnv: map[string]string{"X-Team": "DECISION_TEAM"},
		}
	})
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "a stored score", func() bool {
		records, _ := rt.Evals.List(context.Background(), 1)
		return len(records) == 1 && records[0].Scores["resolved"] == 1.0
	})
	if got.Get("Authorization") != "Bearer own-key" || got.Get("X-Team") != "support" {
		t.Fatalf("headers: %v", got)
	}
}

// A slow skill draft must not delay memory, and the drafts behind it must still run afterwards.
func TestSlowSkillDraftsDoNotBlockOtherFeatures(t *testing.T) {
	models := newScriptedModels()
	models.set("main", callTools)
	hang := make(chan struct{})
	release := sync.OnceFunc(func() { close(hang) })
	var mu sync.Mutex
	drafted := map[string]bool{}
	drafts := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(drafted)
	}
	models.set("small-1", func(req llm.StreamRequest) (llm.StreamResult, error) {
		if !strings.Contains(req.Instructions, "You write a skill") {
			return llm.StreamResult{Text: `{"fields":{"decisions":["x"]}}`}, nil
		}
		var input struct{ Group string }
		_ = json.Unmarshal([]byte(prompt(req)), &input)
		// A retried draft counts once.
		mu.Lock()
		drafted[input.Group] = true
		mu.Unlock()
		<-hang
		return llm.StreamResult{Text: `{"name":"a","description":"b","instructions":"c"}`}, nil
	})
	declared := everyTurn()
	declared[agentir.FeatureSkillsImprovement] = agentir.FeatureSpec{Steps: map[string]agentir.StepSpec{
		"decide": {Builtin: agentir.BuiltinSameToolSequence, With: map[string]any{"runs": 1.0}},
	}}
	rt := featureRuntime(t, models, declared, func(doc *agentir.Document, opts *BuildOptions) {
		orderTools(doc, opts)
		path := filepath.Join(t.TempDir(), "skills.db")
		doc.Runtime.Storage.Skills = &agentir.StorageBackendSpec{Kind: "sqlite", Path: &path}
	})
	// A failing test must not leave the runtime waiting for the draft.
	t.Cleanup(release)
	// More jobs than a queue has workers, each with a workflow of its own.
	plans := []string{"find_order,refund", "refund,find_order", "find_order,check_policy", "check_policy,refund", "check_policy,find_order", "refund,check_policy"}
	for i, plan := range plans {
		turn(t, rt, fmt.Sprintf("s%d", i), "ana", plan+" A1")
	}
	eventually(t, "a draft that hangs", func() bool { return drafts() > 0 })
	turn(t, rt, "other", "ana", "find_order A1")
	eventually(t, "memory while a draft hangs", func() bool { return position(rt, "other") > 0 })
	release()
	eventually(t, "every waiting draft", func() bool { return drafts() == len(plans) })
}
