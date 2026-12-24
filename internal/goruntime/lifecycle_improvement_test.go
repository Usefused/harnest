// Runs online evals and skill learning on a real runtime with scripted models.
package goruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/skills"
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
	doc.Tools, opts.NativeGoTools = map[string]agentir.ToolSpec{}, map[string]contract.ToolExecutor{}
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

// TestSkillsWaitForAPerson covers grouping, drafting and approval, and that no user's values reach the draft.
func TestSkillsWaitForAPerson(t *testing.T) {
	models := newScriptedModels()
	models.set("main", callTools)
	models.set("small-1", say(`{"name": "refund-order", "description": "Use when a customer wants a refund.", "instructions": "1. Use find_order.\n2. Use refund."}`))
	models.set("decision-1", func(req llm.StreamRequest) (llm.StreamResult, error) {
		var input struct {
			Input struct{ Groups []struct{ ID string } }
		}
		_ = json.Unmarshal([]byte(prompt(req)), &input)
		return llm.StreamResult{Text: fmt.Sprintf(`{"answers": [{"name": "group", "answer": %q, "confidence": 1}]}`, input.Input.Groups[0].ID)}, nil
	})
	rt := featureRuntime(t, models, map[string]agentir.FeatureSpec{
		agentir.FeatureSkillsImprovement: {Settings: map[string]any{"similarRuns": 3.0}},
	}, orderTools)
	runs := []string{"find_order,refund order-1", "find_order,refund order-2", "find_order,refund missing", "refund order-3", "find_order,check_policy,refund order-4"}
	for i, text := range runs {
		turn(t, rt, fmt.Sprintf("s%d", i), "ana", text)
		eventually(t, "the skills job", func() bool { return settled(rt) })
	}
	drafts, err := rt.SkillReviewList(context.Background(), "")
	if err != nil || len(drafts) != 1 || drafts[0].Status != skills.CandidateDraft || drafts[0].Name != "refund-order" {
		t.Fatalf("drafts: %+v %v", drafts, err)
	}
	if got := len(models.requests("decision-1")); got != 1 {
		t.Fatalf("%d decision calls, want one for the only run with a new order of tools", got)
	}
	if strings.Contains(prompt(models.requests("small-1")[0]), "order-") {
		t.Fatal("a user's value reached the draft")
	}
	if list := rt.Skills.AgentSummaries(context.Background(), nil); strings.Contains(fmt.Sprint(list), "refund-order") {
		t.Fatal("the agent can already see an unapproved skill")
	}
	approveDraft(t, rt, drafts[0].Version)
}

// approveDraft checks that a person's approval is enough, and that the workflow is not proposed again.
func approveDraft(t *testing.T, rt *Runtime, version string) {
	t.Helper()
	approved, err := rt.SkillReviewApprove(context.Background(), "", version)
	if err != nil || approved.Status != skills.CandidateActive {
		t.Fatalf("approve: %+v %v", approved, err)
	}
	turn(t, rt, "after", "ana", "find_order,refund order-9")
	eventually(t, "the last job", func() bool { return settled(rt) })
	if drafts, _ := rt.SkillReviewList(context.Background(), ""); len(drafts) != 1 {
		t.Fatalf("the workflow was proposed again: %+v", drafts)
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
