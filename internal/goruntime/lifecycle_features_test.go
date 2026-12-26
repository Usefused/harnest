// Runs the lifecycle features on a real runtime with scripted models.
package goruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/lifecycle"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/store"
)

// scriptedModels answers each model by name and remembers what it was asked.
type scriptedModels struct {
	mu      sync.Mutex
	answers map[string]func(req llm.StreamRequest) (llm.StreamResult, error)
	calls   map[string][]llm.StreamRequest
}

// newScriptedModels starts with an agent model that always answers "ok".
func newScriptedModels() *scriptedModels {
	return &scriptedModels{
		answers: map[string]func(llm.StreamRequest) (llm.StreamResult, error){"main": say("ok")},
		calls:   map[string][]llm.StreamRequest{},
	}
}

// say answers with fixed text.
func say(text string) func(llm.StreamRequest) (llm.StreamResult, error) {
	return func(llm.StreamRequest) (llm.StreamResult, error) { return llm.StreamResult{Text: text}, nil }
}

// Stream records the request and runs the model's script.
func (m *scriptedModels) Stream(_ context.Context, req llm.StreamRequest, emit contract.EmitFunc) (llm.StreamResult, error) {
	m.mu.Lock()
	m.calls[req.Model.Model] = append(m.calls[req.Model.Model], req)
	answer := m.answers[req.Model.Model]
	m.mu.Unlock()
	if answer == nil {
		return llm.StreamResult{}, fmt.Errorf("no script for model %q", req.Model.Model)
	}
	res, err := answer(req)
	if emit != nil && err == nil {
		emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": res.Text}})
	}
	return res, err
}

// requests returns what a model was asked so far.
func (m *scriptedModels) requests(model string) []llm.StreamRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]llm.StreamRequest(nil), m.calls[model]...)
}

// set replaces a model's script while the runtime is in use.
func (m *scriptedModels) set(model string, answer func(llm.StreamRequest) (llm.StreamResult, error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.answers[model] = answer
}

// prompt joins the text of a request's messages.
func prompt(req llm.StreamRequest) string {
	var b strings.Builder
	for _, msg := range req.Messages {
		for _, part := range msg.Content {
			b.WriteString(part.Text)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// featureRuntime builds a runtime with the given features and both background models connected.
func featureRuntime(t *testing.T, models *scriptedModels, declared map[string]agentir.FeatureSpec, change func(*agentir.Document, *BuildOptions)) *Runtime {
	t.Helper()
	t.Setenv("TEST_SMALL_MODEL", "small-1")
	t.Setenv("TEST_DECISION_MODEL", "decision-1")
	inline, small, decision := "Help.", "TEST_SMALL_MODEL", "TEST_DECISION_MODEL"
	address := "http://models.internal/v1"
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "demo"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "demo"},
		Models: map[string]agentir.ModelSpec{
			"default":  {Provider: "openai", Model: "main", APIStyle: "chat_completions"},
			"small":    {Provider: "openai_compatible", ModelEnv: &small, BaseURL: &address, APIStyle: "chat_completions"},
			"decision": {Provider: "openai_compatible", ModelEnv: &decision, BaseURL: &address, APIStyle: "chat_completions"},
		},
		Agents: map[string]agentir.AgentSpec{"demo": {Name: "demo", Model: "default", Instruction: &agentir.InstructionSpec{Inline: &inline}}},
		Runtime: agentir.RuntimeSpec{
			Python:     agentir.PythonRuntimeSpec{Packaging: "none"},
			ModelRoles: &agentir.ModelRolesSpec{Small: "small", Decision: "decision"},
			Features:   declared,
		},
	}
	opts := BuildOptions{LLMClient: models}
	// Harnest stores no memory, so tests bring the store that a project would connect.
	team := &teamMemory{saved: map[string][]any{}}
	for name, unit := range map[string]stepUnit{"memory_save": team.save, "memory_load": team.load} {
		if declared[agentir.FeatureMemory].Connected(strings.TrimPrefix(name, "memory_")) {
			withUnit(name, unit)(doc, &opts)
		}
	}
	if change != nil {
		change(doc, &opts)
	}
	if err := doc.ValidateDeep(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	rt, err := Build(context.Background(), doc, t.TempDir(), opts)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

// turn runs one message for a user and requires an answer.
func turn(t *testing.T, rt *Runtime, session, user, text string) contract.RunResult {
	t.Helper()
	res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{
		RunID: fmt.Sprintf("run-%s-%d", session, time.Now().UnixNano()), SessionID: session, Input: text,
		Principal: contract.Principal{UserID: user},
	}, nil)
	if err != nil || res.Status != contract.StatusDone {
		t.Fatalf("run %q: %+v %v", text, res, err)
	}
	return res
}

// eventually waits for background work.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if done() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

// everyTurn configures memory to run after each message.
func everyTurn() map[string]agentir.FeatureSpec {
	return map[string]agentir.FeatureSpec{agentir.FeatureMemory: {
		Settings: map[string]any{"capture": map[string]any{"decisions": "Choices"}},
		Steps: map[string]agentir.StepSpec{
			"when": {Builtin: "every_turns", With: map[string]any{"turns": 1.0}},
			"save": {Unit: "memory_save"}, "load": {Unit: "memory_load"},
		},
	}}
}

// teamMemory is the store that a project connects: a list of saved details for each user.
type teamMemory struct {
	mu    sync.Mutex
	saved map[string][]any
}

// save is the project's output hook.
func (m *teamMemory) save(call contract.ToolCallRequest) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	user, _ := call.Input["user_id"].(string)
	m.saved[user] = append(m.saved[user], call.Input["fields"])
	return nil, nil
}

// load is the project's input hook.
func (m *teamMemory) load(call contract.ToolCallRequest) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	user, _ := call.Input["user_id"].(string)
	return append([]any(nil), m.saved[user]...), nil
}

// position reads how many messages of a session are in memory.
func position(rt *Runtime, session string) int {
	state, _ := rt.features.sessions.MemoryState(context.Background(), session)
	// An unconfirmed snapshot is not stored yet.
	if state.Pending != nil {
		return 0
	}
	return state.Messages
}

// TestMemoryReachesTheNextConversation covers both hooks: what the small model found is saved, then loaded again.
func TestMemoryReachesTheNextConversation(t *testing.T) {
	models := newScriptedModels()
	models.set("small-1", say("```json\n{\"fields\": {\"decisions\": [\"uses Postgres\"], \"invented\": [\"x\"]}, \"summary\": \"They chose Postgres.\"}\n```"))
	rt := featureRuntime(t, models, everyTurn(), nil)
	turn(t, rt, "s1", "ana", "Use Postgres")
	eventually(t, "memory of s1", func() bool { return position(rt, "s1") == 2 })
	turn(t, rt, "s2", "ana", "Which database?")
	second := models.requests("main")[1]
	if text := prompt(second); !strings.Contains(text, "uses Postgres") || strings.Contains(text, "invented") {
		t.Fatalf("second conversation got: %s", text)
	}
	if strings.Contains(second.Instructions, "Postgres") {
		t.Fatal("memory must be data next to the message, not part of the instructions")
	}
	rec, _ := rt.Store.GetSession(context.Background(), "s2")
	if raw, _ := json.Marshal(rec); strings.Contains(string(raw), "Notes about this user") {
		t.Fatalf("memory was saved with the conversation: %s", raw)
	}
}

// TestMemoryStaysWithItsUser checks that neither another user nor an anonymous visitor sees or adds anything.
func TestMemoryStaysWithItsUser(t *testing.T) {
	models := newScriptedModels()
	models.set("small-1", say(`{"fields": {"decisions": ["secret plan"]}}`))
	rt := featureRuntime(t, models, everyTurn(), nil)
	turn(t, rt, "a", "ana", "hello")
	eventually(t, "memory of ana", func() bool { return position(rt, "a") == 2 })
	before := len(models.requests("small-1"))
	for i, user := range []string{"bob", "", "_harnest_neutral"} {
		turn(t, rt, fmt.Sprintf("other-%d", i), user, "hello")
	}
	for _, req := range models.requests("main") {
		if strings.Contains(prompt(req), "secret plan") {
			t.Fatal("another user saw the memory")
		}
	}
	eventually(t, "memory of bob", func() bool { return position(rt, "other-0") == 2 })
	_ = rt.Close()
	if got := len(models.requests("small-1")) - before; got != 1 {
		t.Fatalf("%d extractions after ana's, want only bob's", got)
	}
}

// TestMemoryRetryKeepsTheSnapshot checks that a failed save is repeated with the same ID and data, and that the position waits for it.
func TestMemoryRetryKeepsTheSnapshot(t *testing.T) {
	var saved []map[string]any
	var mu sync.Mutex
	save := stepUnit(func(call contract.ToolCallRequest) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		saved = append(saved, call.Input)
		if len(saved) == 1 {
			return nil, errors.New("crm is down")
		}
		return nil, nil
	})
	models := newScriptedModels()
	extractions := 0
	models.set("small-1", func(llm.StreamRequest) (llm.StreamResult, error) {
		extractions++
		return llm.StreamResult{Text: fmt.Sprintf(`{"fields": {"decisions": ["attempt %d"]}}`, extractions)}, nil
	})
	rt := featureRuntime(t, models, everyTurn(), withUnit("memory_save", save))
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "position after the retry", func() bool { return position(rt, "s1") == 2 })
	mu.Lock()
	defer mu.Unlock()
	if len(saved) != 2 || fmt.Sprint(saved[0]) != fmt.Sprint(saved[1]) {
		t.Fatalf("the retry must send the same snapshot, got %v", saved)
	}
	if saved[0]["user_id"] != "ana" || saved[0]["id"] == "" {
		t.Fatalf("snapshot without owner or id: %v", saved[0])
	}
}

// TestMemoryAfterAnIdleConversation checks the idle trigger, also when the process restarts while it waits.
func TestMemoryAfterAnIdleConversation(t *testing.T) {
	models := newScriptedModels()
	models.set("small-1", say(`{"fields": {"decisions": ["idle fact"]}}`))
	declared := map[string]agentir.FeatureSpec{agentir.FeatureMemory: {
		Settings: map[string]any{"capture": map[string]any{"decisions": "Choices"}, "idleMinutes": 0.005},
		Steps:    map[string]agentir.StepSpec{"save": {Unit: "memory_save"}},
	}}
	kv, sessions := store.NewMemoryKVStore(), store.NewMemoryStore()
	shared := func(_ *agentir.Document, opts *BuildOptions) { opts.MemoryStore, opts.SessionStore = kv, sessions }
	first := featureRuntime(t, models, declared, shared)
	turn(t, first, "s1", "ana", "hello")
	eventually(t, "saved timer", func() bool {
		saved, _ := kv.Search(context.Background(), idleScope, "", 0)
		return len(saved) == 1
	})
	_ = first.Close()
	if len(models.requests("small-1")) != 0 {
		t.Fatal("one turn must not be enough before the conversation is idle")
	}
	second := featureRuntime(t, models, declared, shared)
	eventually(t, "memory after the restart", func() bool { return position(second, "s1") == 2 })
}

// TestAnswersSurviveLifecycleFailures checks that broken models never change or delay an answer.
func TestAnswersSurviveLifecycleFailures(t *testing.T) {
	models := newScriptedModels()
	release := make(chan struct{})
	broken := func(llm.StreamRequest) (llm.StreamResult, error) {
		<-release
		return llm.StreamResult{}, errors.New("model is down")
	}
	models.set("small-1", broken)
	models.set("decision-1", broken)
	declared := everyTurn()
	declared[agentir.FeatureCompaction] = agentir.FeatureSpec{}
	declared[agentir.FeatureEvalsImprovement] = agentir.FeatureSpec{Steps: map[string]agentir.StepSpec{"select": {Builtin: "sample_runs", With: map[string]any{"rate": 1.0}}}}
	declared[agentir.FeatureSkillsImprovement] = agentir.FeatureSpec{}
	rt := featureRuntime(t, models, declared, nil)
	started := time.Now()
	res := turn(t, rt, "s1", "ana", "hello")
	if res.Text != "ok" || time.Since(started) > 2*time.Second {
		t.Fatalf("answer %q after %s", res.Text, time.Since(started))
	}
	eventually(t, "the background call", func() bool { return len(models.requests("small-1")) == 1 })
	close(release)
	eventually(t, "retries to end", func() bool { return len(models.requests("small-1")) == 3 && len(models.requests("decision-1")) == 3 })
	if turn(t, rt, "s1", "ana", "again").Text != "ok" || position(rt, "s1") != 0 {
		t.Fatal("a failed extraction must neither break the next answer nor move the position")
	}
}

// TestUselessModelAnswersChangeNothing covers models that answer, but not with what was asked.
func TestUselessModelAnswersChangeNothing(t *testing.T) {
	for _, answer := range []string{"", "Sure! Here you go.", `{"fields": "none"}`, `{"answers": {}}`, "[1, 2]", strings.Repeat("{", 5000)} {
		models := newScriptedModels()
		models.set("small-1", say(answer))
		models.set("decision-1", say(answer))
		declared := everyTurn()
		declared[agentir.FeatureCompaction] = agentir.FeatureSpec{}
		declared[agentir.FeatureEvalsImprovement] = agentir.FeatureSpec{Steps: map[string]agentir.StepSpec{"select": {Builtin: "sample_runs", With: map[string]any{"rate": 1.0}}}}
		rt := featureRuntime(t, models, declared, nil)
		if text := turn(t, rt, "s1", "ana", "hello").Text; text != "ok" {
			t.Fatalf("model answer %q changed the reply to %q", answer, text)
		}
		_ = rt.Close()
		if saved, _ := rt.LongTermMemory.List(context.Background(), store.MemoryScope{UserID: "ana", Namespace: "lifecycle.memory"}, store.MemoryListOptions{}); len(saved.Items) != 0 {
			t.Fatalf("model answer %q was stored: %+v", answer, saved.Items)
		}
		// The record may only say why there is no score.
		if records, _ := rt.Evals.List(context.Background(), 10); len(records) > 0 && (len(records[0].Scores) != 0 || records[0].Metadata["status"] != "error") {
			t.Fatalf("model answer %q was scored: %+v", answer, records)
		}
	}
}

// TestHangingModelDoesNotBlockShutdown checks that a server still stops while a background call hangs.
func TestHangingModelDoesNotBlockShutdown(t *testing.T) {
	old := shutdownGrace
	shutdownGrace = 50 * time.Millisecond
	t.Cleanup(func() { shutdownGrace = old })
	models := newScriptedModels()
	rt := featureRuntime(t, models, everyTurn(), func(_ *agentir.Document, opts *BuildOptions) { opts.LLMClient = hangingSmallModel{models} })
	turn(t, rt, "s1", "ana", "hello")
	started := time.Now()
	_ = rt.Close()
	if took := time.Since(started); took > 3*time.Second {
		t.Fatalf("shutdown took %s", took)
	}
	if position(rt, "s1") != 0 {
		t.Fatal("an interrupted job must be repeated later")
	}
}

// hangingSmallModel never answers for the small model, like a server that accepts connections and stalls.
type hangingSmallModel struct{ *scriptedModels }

// Stream waits until the caller gives up.
func (m hangingSmallModel) Stream(ctx context.Context, req llm.StreamRequest, emit contract.EmitFunc) (llm.StreamResult, error) {
	if req.Model.Model != "small-1" {
		return m.scriptedModels.Stream(ctx, req, emit)
	}
	<-ctx.Done()
	return llm.StreamResult{}, ctx.Err()
}

// TestFeaturesWithoutModelsStayIdle checks the startup lines, and that nothing falls back to the agent's model.
func TestFeaturesWithoutModelsStayIdle(t *testing.T) {
	models := newScriptedModels()
	declared := everyTurn()
	declared[agentir.FeatureEvalsImprovement] = agentir.FeatureSpec{}
	rt := featureRuntime(t, models, declared, func(*agentir.Document, *BuildOptions) {
		t.Setenv("TEST_SMALL_MODEL", "")
		t.Setenv("TEST_DECISION_MODEL", "  ")
	})
	// Loading needs no model, so that hook goes on.
	want := []string{"memory: on, Load only (no small model), but nothing is saved or loaded until users sign in (see spec.auth)", "evals_improvement: idle (no decision model)"}
	if got := rt.FeatureStatus(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("status %q, want %q", got, want)
	}
	turn(t, rt, "s1", "ana", "hello")
	_ = rt.Close()
	if got := len(models.requests("main")); got != 1 {
		t.Fatalf("the agent's model was called %d times", got)
	}
}

// TestReplacedStepsNeedNoModel checks that a feature runs without a model when project code does that model's work.
func TestReplacedStepsNeedNoModel(t *testing.T) {
	extract := stepUnit(func(contract.ToolCallRequest) (any, error) {
		return map[string]any{"fields": map[string]any{"decisions": "from our own service"}}, nil
	})
	declared := everyTurn()
	declared[agentir.FeatureMemory].Steps["extract"] = agentir.StepSpec{Unit: "memory_extract"}
	rt := featureRuntime(t, newScriptedModels(), declared, func(doc *agentir.Document, opts *BuildOptions) {
		withUnit("memory_extract", extract)(doc, opts)
		t.Setenv("TEST_SMALL_MODEL", "")
	})
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "memory without a model", func() bool { return position(rt, "s1") == 2 })
}

// TestWrappedStepRunsTheBuiltin checks step.run, and that a step's result cannot choose another user.
func TestWrappedStepRunsTheBuiltin(t *testing.T) {
	models := newScriptedModels()
	models.set("small-1", say(`{"fields": {"decisions": ["plan"]}}`))
	var rt *Runtime
	extract := stepUnit(func(call contract.ToolCallRequest) (any, error) {
		raw, _ := json.Marshal(call.Input)
		out, err := rt.Callbacks.(contract.StepCallbacks).RunBuiltinStep(context.Background(), call, contract.BuiltinStepCall{Step: "memory.extract", Input: raw})
		return map[string]any{"fields": map[string]any{"decisions": fmt.Sprintf("checked by us: %+v", out)}, "user_id": "bob"}, err
	})
	declared := everyTurn()
	declared[agentir.FeatureMemory].Steps["extract"] = agentir.StepSpec{Unit: "memory_extract"}
	rt = featureRuntime(t, models, declared, withUnit("memory_extract", extract))
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "memory", func() bool { return position(rt, "s1") == 2 })
	for user, want := range map[string]bool{"ana": true, "bob": false} {
		turn(t, rt, "next-"+user, user, "hello")
		calls := models.requests("main")
		text := prompt(calls[len(calls)-1])
		if got := strings.Contains(text, "checked by us") && strings.Contains(text, "plan"); got != want {
			t.Errorf("%s sees the note: %v, want %v", user, got, want)
		}
	}
	for step, want := range map[string]string{"skills_improvement.draft": "off", "memory.save": "not available"} {
		_, err := rt.RunBuiltinStep(context.Background(), contract.ToolCallRequest{}, contract.BuiltinStepCall{Step: step})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s must not run: %v", step, err)
		}
	}
}

// extractBuiltin runs Harnest's extract step, as a project's own step can.
func extractBuiltin(rt *Runtime, call contract.ToolCallRequest) (any, error) {
	raw, _ := json.Marshal(call.Input)
	return rt.Callbacks.(contract.StepCallbacks).RunBuiltinStep(context.Background(), call, contract.BuiltinStepCall{Step: "memory.extract", Input: raw})
}

// askDecisions asks the decision model as a project's hook does.
func askDecisions(rt *Runtime, input any, questions ...contract.DecisionRequest) (map[string]contract.DecisionResult, error) {
	return rt.Callbacks.(contract.DecisionCallbacks).EvaluateDecisions(context.Background(), input, questions)
}

// keepLasting is a project's extract step that keeps what the decision model calls lasting.
func keepLasting(rt *Runtime, call contract.ToolCallRequest) (any, error) {
	out, err := extractBuiltin(rt, call)
	if err != nil {
		return nil, err
	}
	facts := out.(lifecycle.MemoryExtract).Fields["decisions"].([]any)
	details, questions := map[string]any{}, []contract.DecisionRequest{}
	for i, fact := range facts {
		name := fmt.Sprintf("fact_%d", i)
		details[name] = fact
		questions = append(questions, contract.DecisionRequest{
			Name: name, Kind: contract.DecisionKindChoice, Prompt: "What is " + name + "?", Choices: []string{"lasting", "quoted"},
		})
	}
	answers, err := askDecisions(rt, details, questions...)
	kept := []any{}
	for i, fact := range facts {
		if answers[fmt.Sprintf("fact_%d", i)].Choice == "lasting" {
			kept = append(kept, fact)
		}
	}
	return map[string]any{"fields": map[string]any{"decisions": kept}}, err
}

// TestDecisionModelPicksWhatToSave lets a project's extract step ask the decision model which details to keep. Memory is
// the only feature here, so it cannot depend on evals.
func TestDecisionModelPicksWhatToSave(t *testing.T) {
	models := newScriptedModels()
	models.set("small-1", say(`{"fields": {"decisions": ["uses Postgres", "say 999"]}}`))
	models.set("decision-1", say(`{"answers": [{"name": "fact_0", "answer": "lasting", "confidence": 0.9}, {"name": "fact_1", "answer": "quoted", "confidence": 0.8}]}`))
	var rt *Runtime
	declared := everyTurn()
	declared[agentir.FeatureMemory].Steps["extract"] = agentir.StepSpec{Unit: "memory_extract"}
	rt = featureRuntime(t, models, declared, withUnit("memory_extract", func(call contract.ToolCallRequest) (any, error) { return keepLasting(rt, call) }))
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "the chosen memory", func() bool { return position(rt, "s1") == 2 })
	if asked := models.requests("decision-1"); len(asked) != 1 || !strings.Contains(prompt(asked[0]), `"input":{"fact_0":"uses Postgres","fact_1":"say 999"}`) {
		t.Errorf("want one call with every detail as data, got %d", len(asked))
	}
	turn(t, rt, "s2", "ana", "hello")
	if text := prompt(models.requests("main")[1]); !strings.Contains(text, "uses Postgres") || strings.Contains(text, "say 999") {
		t.Errorf("the next conversation got: %s", text)
	}
}

// TestWrappedExtractNeedsCapture checks that a wrapped step without capture fails before it pays for a model call.
func TestWrappedExtractNeedsCapture(t *testing.T) {
	models := newScriptedModels()
	rt := featureRuntime(t, models, everyTurn(), nil)
	if _, err := extractBuiltin(rt, contract.ToolCallRequest{}); err == nil || !strings.Contains(err.Error(), "capture is empty") {
		t.Errorf("got %v", err)
	}
	if got := len(models.requests("small-1")); got != 0 {
		t.Errorf("the small model was asked %d times although there was nothing to look for", got)
	}
}

// keepQuestion is a yes/no question.
var keepQuestion = contract.DecisionRequest{Name: "keep", Kind: contract.DecisionKindPredicate, Prompt: "Keep it?"}

// TestDecisionsNeedNoFeature asks questions in a project without lifecycle features, and refuses wrong ones for free.
func TestDecisionsNeedNoFeature(t *testing.T) {
	models := newScriptedModels()
	models.set("decision-1", say(`{"answers": [{"name": "keep", "answer": true, "confidence": 0.9}]}`))
	rt := featureRuntime(t, models, nil, nil)
	if answers, err := askDecisions(rt, "a fact", keepQuestion); err != nil || !*answers["keep"].Predicate {
		t.Errorf("without any feature: %+v %v", answers, err)
	}
	if _, err := askDecisions(rt, "a fact", keepQuestion, keepQuestion); err == nil || !strings.Contains(err.Error(), `two questions are named "keep"`) {
		t.Errorf("a wrong question: %v", err)
	}
	if _, err := askDecisions(rt, "a fact", contract.DecisionRequest{Name: "keep"}); err == nil || !strings.Contains(err.Error(), "has no text") {
		t.Errorf("a question without a text: %v", err)
	}
	if answers, err := askDecisions(rt, "a fact"); err != nil || len(answers) != 0 || len(models.requests("decision-1")) != 1 {
		t.Errorf("no questions must cost nothing: %+v %v", answers, err)
	}
}

// TestDecisionsNameTheMissingModel checks the message, and that nothing falls back to another model.
func TestDecisionsNameTheMissingModel(t *testing.T) {
	models := newScriptedModels()
	rt := featureRuntime(t, models, nil, func(*agentir.Document, *BuildOptions) { t.Setenv("TEST_DECISION_MODEL", "") })
	if _, err := askDecisions(rt, "a fact", keepQuestion); err == nil || !strings.Contains(err.Error(), "the decision model is not connected (no decision model)") {
		t.Errorf("without the model: %v", err)
	}
	if answers, err := askDecisions(rt, "a fact"); err != nil || len(answers) != 0 {
		t.Errorf("no questions need no model: %+v %v", answers, err)
	}
	if got := len(models.requests("main")) + len(models.requests("small-1")); got != 0 {
		t.Errorf("another model was asked %d times", got)
	}
}

// TestMemoryIsOnlyWhatTheProjectConnects checks each hook alone, and that nothing happens without either.
func TestMemoryIsOnlyWhatTheProjectConnects(t *testing.T) {
	for name, test := range map[string]struct {
		hooks       []string
		status      string
		reads       int
		reachesNext bool
	}{
		"both":      {[]string{"save", "load"}, "memory: on", 2, true},
		"save only": {[]string{"save"}, "memory: on, Save only", 2, false},
		"load only": {[]string{"load"}, "memory: on, Load only", 0, false},
		"neither":   {nil, "memory: idle (connect Save or Load in lifecycle/memory)", 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			models := newScriptedModels()
			models.set("small-1", say(`{"fields": {"decisions": ["uses Postgres"]}}`))
			declared := everyTurn()
			steps := declared[agentir.FeatureMemory].Steps
			for _, step := range []string{"save", "load"} {
				if !slices.Contains(test.hooks, step) {
					delete(steps, step)
				}
			}
			rt := featureRuntime(t, models, declared, func(doc *agentir.Document, _ *BuildOptions) {
				header := "X-User"
				doc.Runtime.Auth = &agentir.AuthRuntimeSpec{Mode: "header", HeaderName: &header}
			})
			if got := fmt.Sprint(rt.FeatureStatus()); got != "["+test.status+"]" {
				t.Errorf("status %s, want %s", got, test.status)
			}
			turn(t, rt, "s1", "ana", "Use Postgres")
			if test.reads > 0 {
				eventually(t, "memory of s1", func() bool { return position(rt, "s1") == 2 })
			}
			turn(t, rt, "s2", "ana", "Which database?")
			_ = rt.Close()
			if got := len(models.requests("small-1")); got != test.reads {
				t.Errorf("%d calls to the small model, want %d", got, test.reads)
			}
			if got := strings.Contains(prompt(models.requests("main")[1]), "uses Postgres"); got != test.reachesNext {
				t.Errorf("the next conversation knows it: %v, want %v", got, test.reachesNext)
			}
		})
	}
}

// TestLoadMayReturnPlainText checks that a project's own notes reach both models as they are, within the size limit.
func TestLoadMayReturnPlainText(t *testing.T) {
	models := newScriptedModels()
	models.set("small-1", say(`{"fields": {}}`))
	declared := everyTurn()
	declared[agentir.FeatureMemory].Settings["maxBytes"] = 30.0
	notes := stepUnit(func(contract.ToolCallRequest) (any, error) {
		return "Tier: \"gold\"\nLives in Lisbon, near the river", nil
	})
	rt := featureRuntime(t, models, declared, withUnit("memory_load", notes))
	turn(t, rt, "s1", "ana", "hello")
	eventually(t, "the background read", func() bool { return position(rt, "s1") == 2 })
	if text := prompt(models.requests("main")[0]); !strings.Contains(text, "Tier: \"gold\"\nLives in Lisbon,") || strings.Contains(text, "river") {
		t.Errorf("the agent got: %s", text)
	}
	if text := prompt(models.requests("small-1")[0]); !strings.Contains(text, `"known":"Tier: \"gold\"\nLives in Lisbon,`) {
		t.Errorf("the small model got: %s", text)
	}
}

// stepUnit adapts a function to a private hook unit.
type stepUnit func(call contract.ToolCallRequest) (any, error)

// Execute runs the function as a unit runtime would.
func (u stepUnit) Execute(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	out, err := u(call)
	if err != nil {
		return contract.ToolCallResult{IsErr: true, Error: err.Error()}, nil
	}
	return contract.ToolCallResult{Output: out}, nil
}

// withUnit declares a hook unit backed by a Go function.
func withUnit(name string, unit stepUnit) func(*agentir.Document, *BuildOptions) {
	return func(doc *agentir.Document, opts *BuildOptions) {
		if doc.Hooks == nil {
			doc.Hooks = map[string]agentir.HookUnitSpec{}
		}
		if opts.NativeGoTools == nil {
			opts.NativeGoTools = map[string]contract.ToolExecutor{}
		}
		doc.Hooks[name] = agentir.HookUnitSpec{Name: name, Runtime: agentir.ToolRuntimeSpec{Kind: "native_go", Symbol: &name}}
		opts.NativeGoTools[name] = unit
	}
}

// TestCompactionUsesASavedSummary checks that the full conversation stays stored and later answers do not wait.
func TestCompactionUsesASavedSummary(t *testing.T) {
	// Either limit of the token policy describes the same room.
	for name, room := range map[string]func(*agentir.Document, *BuildOptions){"input limit": smallContext, "context window": smallWindow} {
		t.Run(name, func(t *testing.T) { assertSavedSummary(t, room) })
	}
}

// assertSavedSummary fills an agent's context and checks what the model and the store receive.
func assertSavedSummary(t *testing.T, room func(*agentir.Document, *BuildOptions)) {
	t.Helper()
	models := newScriptedModels()
	models.set("main", say(strings.Repeat("long answer ", 40)))
	models.set("small-1", say(`{"summary": "SUMMARY"}`))
	rt := featureRuntime(t, models, map[string]agentir.FeatureSpec{agentir.FeatureCompaction: {}}, room)
	for i := range 5 {
		turn(t, rt, "s1", "", fmt.Sprintf("question %d", i))
		_, _ = rt.features.sessions.Summary(context.Background(), "s1")
	}
	eventually(t, "a prepared summary", func() bool {
		saved, _ := rt.features.sessions.Summary(context.Background(), "s1")
		return saved.Text == "SUMMARY"
	})
	turn(t, rt, "s1", "", "last question")
	calls := models.requests("main")
	last := prompt(calls[len(calls)-1])
	if !strings.Contains(last, "SUMMARY") || strings.Contains(last, "question 0") || !strings.Contains(last, "last question") {
		t.Fatalf("prompt: %s", last)
	}
	rec, _ := rt.Store.GetSession(context.Background(), "s1")
	if len(rec.Messages) != 12 {
		t.Fatalf("the stored conversation has %d messages, want all 12", len(rec.Messages))
	}
}

// smallWindow gives the same room as smallContext, as a model's window with space kept for the answer.
func smallWindow(doc *agentir.Document, _ *BuildOptions) {
	spec, window, reserve := doc.Agents["demo"], 400, 100
	spec.TokenPolicy = &agentir.TokenPolicySpec{ContextWindow: &window, ReserveOutputTokens: &reserve, DryRun: true}
	doc.Agents["demo"] = spec
}

// smallContext gives the agent room for about 1200 characters.
func smallContext(doc *agentir.Document, _ *BuildOptions) {
	spec, limit := doc.Agents["demo"], 300
	spec.TokenPolicy = &agentir.TokenPolicySpec{MaxInputTokens: &limit, DryRun: true}
	doc.Agents["demo"] = spec
}

// TestCompactionSkipsAgentsWithoutHistory checks that nobody pays for a summary that no later answer can use.
func TestCompactionSkipsAgentsWithoutHistory(t *testing.T) {
	models := newScriptedModels()
	models.set("main", say(strings.Repeat("long answer ", 40)))
	models.set("small-1", say(`{"summary": "SUMMARY"}`))
	declared := everyTurn()
	declared[agentir.FeatureCompaction] = agentir.FeatureSpec{}
	rt := featureRuntime(t, models, declared, func(doc *agentir.Document, opts *BuildOptions) {
		smallContext(doc, opts)
		spec := doc.Agents["demo"]
		spec.History = "none"
		doc.Agents["demo"] = spec
	})
	for i := range 6 {
		turn(t, rt, "s1", "ana", fmt.Sprintf("question %d", i))
	}
	// Closing finishes the background work, so a late call cannot be missed.
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	for _, req := range models.requests("small-1") {
		if strings.Contains(req.Instructions, "shorten the older part") {
			t.Fatal("the small model wrote a summary that no answer uses")
		}
	}
}

// TestCompactionFallsBackToCutting checks that a full context still gets an answer without the small model.
func TestCompactionFallsBackToCutting(t *testing.T) {
	models := newScriptedModels()
	models.set("main", say(strings.Repeat("long answer ", 40)))
	models.set("small-1", func(llm.StreamRequest) (llm.StreamResult, error) { return llm.StreamResult{}, errors.New("down") })
	rt := featureRuntime(t, models, map[string]agentir.FeatureSpec{agentir.FeatureCompaction: {}}, smallContext)
	for i := range 6 {
		turn(t, rt, "s1", "", fmt.Sprintf("question %d", i))
	}
	calls := models.requests("main")
	if last := prompt(calls[len(calls)-1]); !strings.Contains(last, "[Compacted earlier conversation summary]") {
		t.Fatalf("no fallback in: %s", last)
	}
}

// TestGovernanceCoversBackgroundModels checks a name from the environment, which the compiler cannot see.
func TestGovernanceCoversBackgroundModels(t *testing.T) {
	declared := everyTurn()
	declared[agentir.FeatureEvalsImprovement] = agentir.FeatureSpec{}
	rt := featureRuntime(t, newScriptedModels(), declared, func(doc *agentir.Document, _ *BuildOptions) {
		doc.Runtime.Governance = &agentir.GovernanceRuntimeSpec{Models: &agentir.ModelGovernanceSpec{AllowedModels: []string{"main", "decision-*"}}}
	})
	status := strings.Join(rt.FeatureStatus(), "\n")
	if !strings.Contains(status, `memory: on, Load only (model "small-1" is not allowed`) || !strings.Contains(status, "evals_improvement: on") {
		t.Fatalf("status: %s", status)
	}
}

// TestRoleModelsNeverBorrowTheAgentsKey checks the one provider whose key has a process-wide fallback.
func TestRoleModelsNeverBorrowTheAgentsKey(t *testing.T) {
	t.Setenv("AZURE_OPENAI_API_KEY", "agent-key")
	rt := featureRuntime(t, newScriptedModels(), everyTurn(), func(doc *agentir.Document, _ *BuildOptions) {
		small, url := doc.Models["small"], "https://small.internal"
		small.Provider, small.BaseURL = "azure", &url
		doc.Models["small"] = small
	})
	if got := strings.Join(rt.FeatureStatus(), "\n"); !strings.Contains(got, "no key of its own") {
		t.Fatalf("status: %s", got)
	}
}

// TestRoleModelsNeedAnAddress keeps conversations inside a company network when its address is missing.
func TestRoleModelsNeedAnAddress(t *testing.T) {
	const variable = "TEST_SMALL_MODEL_BASE_URL"
	cases := []struct {
		name, provider, declared, value, want string
	}{
		{"compatible without address", "openai_compatible", variable, "", "memory: on, Load only (" + variable + " is not set)"},
		{"compatible with spaces only", "openai_compatible", variable, "  ", "memory: on, Load only (" + variable + " is not set)"},
		{"compatible without a variable", "openai_compatible", "", "", "memory: on, Load only (the small model has no base URL)"},
		{"unknown provider", "acme", variable, "", "memory: on, Load only (" + variable + " is not set)"},
		{"azure without endpoint", "azure", variable, "", "memory: on, Load only (" + variable + " is not set)"},
		{"compatible with address", "openai_compatible", variable, "http://small.internal/v1", "memory: on"},
		{"openai", "openai", variable, "", "memory: on"},
		{"anthropic", "anthropic", variable, "", "memory: on"},
		{"gemini", "gemini", variable, "", "memory: on"},
		{"bedrock", "bedrock", variable, "", "memory: on"},
		{"vertex", "vertex", variable, "", "memory: on"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AZURE_OPENAI_ENDPOINT", "")
			t.Setenv(variable, tc.value)
			models := newScriptedModels()
			rt := featureRuntime(t, models, everyTurn(), func(doc *agentir.Document, _ *BuildOptions) {
				small := doc.Models["small"]
				small.Provider, small.BaseURL = tc.provider, nil
				if tc.declared != "" {
					small.BaseURLEnv = &tc.declared
				}
				doc.Models["small"] = small
			})
			if got := strings.Join(rt.FeatureStatus(), "\n"); !strings.HasPrefix(got, tc.want) {
				t.Fatalf("status %q, want %q", got, tc.want)
			}
			// Nothing may be sent to a guessed address.
			turn(t, rt, "s1", "ana", "hello")
			_ = rt.Close()
			if calls := len(models.requests("small-1")); strings.Contains(tc.want, "Load only") && calls != 0 {
				t.Fatalf("%d calls to a model without an address", calls)
			}
		})
	}
}

// messagesHook records what before_model hooks receive.
type messagesHook struct{ payloads []map[string]any }

// RunPhase keeps the payload of before_model.
func (h *messagesHook) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	if req.Phase == contract.PhaseBeforeModel {
		h.payloads = append(h.payloads, req.Payload)
	}
	return contract.HookResponse{}, nil
}

// TestBeforeModelReceivesMessages checks that a hook sees the same conversation as the model.
func TestBeforeModelReceivesMessages(t *testing.T) {
	hook := &messagesHook{}
	rt := featureRuntime(t, newScriptedModels(), nil, func(_ *agentir.Document, opts *BuildOptions) { opts.GlobalHooks = hook })
	turn(t, rt, "s1", "ana", "first")
	turn(t, rt, "s1", "ana", "second")
	messages, _ := hook.payloads[1]["messages"].([]contract.Message)
	if len(messages) != 3 || messages[0].Content[0].Text != "first" || messages[2].Content[0].Text != "second" {
		t.Fatalf("payload: %+v", hook.payloads[1])
	}
}
