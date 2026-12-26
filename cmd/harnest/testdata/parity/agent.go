// Package agent defines the Go version of the portable runtime fixture.
package agent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/usefused/harnest/sdk/go/harnest"
)

// RootAgent exercises explicit limits and false values at the IR boundary.
var RootAgent = harnest.NewAgent(harnest.AgentConfig{
	Name: "review", Instruction: "Review", History: "turn", MaxSteps: 3, MaxTokens: 500, MaxToolConcurrency: 2, DoomLoopThreshold: 2,
	Subagents:    []*harnest.Agent{harnest.NewAgent(harnest.AgentConfig{Name: "helper", Instruction: "Assist", Model: harnest.NewModel(harnest.ModelConfig{ID: "helper_model", Provider: "local", Model: "child"})})},
	Tools:        []*harnest.ToolDef{harnest.Tool("probe", "Check service callbacks", probe)},
	Model:        harnest.NewModel(harnest.ModelConfig{ID: "default", Provider: "local", Model: "echo", TopP: &topP, PromptCache: harnest.Bool(false)}),
	TokenPolicy:  &harnest.TokenPolicy{MaxModelCalls: 2, Enforce: harnest.Bool(false), CountTokens: countTokens},
	OutputPolicy: &harnest.OutputPolicy{ToolActivity: false},
})

var topP = 0.7

// TracePath is set by the test host for embedded execution.
var TracePath = "PARITY_TRACE"

// init supplies the same private services and custom steps as both external workers.
func init() {
	harnest.AgentTurnCron("reminder").AgentManaged(true).MaxRetries(0)
	harnest.ConfigureApp(harnest.AppConfig{Runtime: &harnest.AppRuntimeOptions{
		Auth:               map[string]any{"mode": "header", "headerName": "X-User"},
		Decisions:          map[string]harnest.DecisionTemplate{"safe": {Kind: "predicate", Prompt: "Safe?"}},
		ProtectedStateKeys: []string{"owner"}, OutputPolicy: &harnest.IROutputPolicySpec{Thinking: harnest.Bool(false)},
		FeedbackConfig: &harnest.AppFeedbackConfig{TTLSeconds: 25},
	}})
	harnest.RegisterMemory(harnest.MemoryConfig{Capture: map[string]string{"notes": "Notes"}, Load: load, Save: save, When: harnest.EveryTurns(1), Extract: extract})
	harnest.RegisterEvalsImprovement(harnest.EvalsImprovementConfig{Select: harnest.SampleRuns(1), Judge: judge})
	harnest.RegisterProvider("modelProvider", "local", provider)
	harnest.RegisterProvider("modelLifecycle", "default", provider)
	harnest.RegisterProvider("sessionStore", "default", provider)
	harnest.RegisterProvider("assetStore", "default", provider)
	harnest.RegisterProvider("memoryStore", "default", provider)
	harnest.RegisterProvider("durabilityStore", "default", provider)
	harnest.RegisterProvider("durabilityCodec", "default", provider)
	harnest.RegisterProvider("customStore", "records", provider)
	harnest.RegisterProvider("credentialProvider", "default", provider)
	harnest.RegisterProvider("skillSource", "library", provider)
	harnest.RegisterProvider("spanExporter", "default", provider)
	harnest.RegisterProvider("sandboxProvider", "box", provider)
	harnest.RegisterProvider("httpRoute", "/fixture", provider)
	harnest.RegisterProvider("onlineEvaluator", "default", provider)
	harnest.RegisterProvider("evalExporter", "default", provider)
	harnest.RegisterProvider("interaction", "default", provider)
	harnest.RegisterProvider("tokenScope", "review", provider)
	harnest.RegisterProvider("resource", "state", provider)
	harnest.RegisterProvider("tokenObserver", "review", provider)
	harnest.RegisterProvider("toolSelector", "review", provider)
	harnest.RegisterProvider("requestTransform", "review", provider)
}

// load marks the model request with the verified identity.
func load(_ context.Context, q harnest.MemoryQuery) (any, error) { return "remember-" + q.UserID, nil }

// extract provides deterministic memories without a second model.
func extract(context.Context, harnest.MemoryInput) (harnest.MemoryExtract, error) {
	return harnest.MemoryExtract{Fields: map[string]any{"notes": "fixture"}}, nil
}

// save records delivery of the extracted snapshot.
func save(context.Context, harnest.MemorySnapshot) error { return record("memory.save") }

// judge avoids an external evaluation model.
func judge(context.Context, harnest.RunToJudge) (harnest.Judgement, error) {
	return harnest.Judgement{Scores: map[string]float64{"ok": 1}}, record("evals_improvement.judge")
}

// countTokens checks that the native typed function field also lowers into a private binding.
func countTokens(_ context.Context, messages []harnest.ModelMessage, _ []harnest.ModelToolSchema) (harnest.TokenCount, error) {
	// Counting an empty request would hide a wire decoding problem.
	if len(messages) == 0 {
		return harnest.TokenCount{}, fmt.Errorf("missing token input")
	}
	return harnest.TokenCount{Tokens: 5}, record("token.count")
}

// record stores operation names alone, never payloads or credentials.
func record(op string) error {
	trace, err := os.OpenFile(TracePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	// Missing trace data invalidates the conformance check.
	if err != nil {
		return err
	}
	defer trace.Close()
	_, err = fmt.Fprintln(trace, op)
	return err
}

// ready tracks resource availability across provider callbacks.
var ready atomic.Bool

var probed atomic.Bool

// probe exercises live reverse callbacks in both compiled and embedded Go.
func probe(ctx *harnest.Ctx, _ struct{}) (any, error) {
	approval, err := ctx.RequestApprovalLive(ctx.Context, "check", nil, nil)
	// Check the decision and client response, not just delivery.
	if err != nil || !approval.Approved {
		return nil, fmt.Errorf("approval: %v", err)
	}
	answer, err := ctx.RequestClientTool(ctx.Context, "test", nil)
	if err != nil || answer != "done" {
		return nil, fmt.Errorf("client response: %v %v", answer, err)
	}
	catalog, err := ctx.Skills().List()
	// The same provider must remain available across the whole turn.
	if err != nil || len(catalog) != 1 {
		return nil, fmt.Errorf("skills: %v %v", catalog, err)
	}
	text, err := ctx.Skills().LoadResource("sample", "readme.txt")
	// A listed resource must resolve through the original SDK worker.
	if err != nil || text != "note" {
		return nil, fmt.Errorf("skill resource: %s %v", text, err)
	}
	resource, err := ctx.Resource("state")
	if err != nil || resource.(map[string]any)["ready"] != true {
		return nil, fmt.Errorf("resource: %v %v", resource, err)
	}
	// The UI event verifies that the original turn context survived the reverse call.
	if err := ctx.EmitUI(ctx.Context, map[string]any{"type": "probe"}); err != nil {
		return nil, err
	}
	// A successful probe also requires an isolated nested turn.
	if err := probeTurn(ctx); err != nil {
		return nil, err
	}
	return "verified", record("host.probe")
}

// probeTurn requires the original session lease and an authorized child call.
func probeTurn(ctx *harnest.Ctx) error {
	// Require unit metadata from both the in-process host and the packaged Go bridge.
	if ctx.AgentName() != "review" || !ctx.IsRoot() || ctx.Framework() != "harnest" {
		return fmt.Errorf("missing unit context")
	}
	snap, err := ctx.Lease().Snapshot()
	// A child may never replace the parent lease.
	if err != nil || snap.ID != ctx.SessionID() {
		return fmt.Errorf("lease: %v", err)
	}
	child, err := ctx.StartSubagentWithTimeout("helper", 10)
	// Reject missing context or a lost grant.
	if err != nil {
		return err
	}
	defer child.Close()
	result, err := child.Run("help", nil)
	// Require a response from the nested model.
	if err != nil || result["status"] != "done" {
		return fmt.Errorf("child: %v %v", result, err)
	}
	return record("child.done")
}

// stream needs both startup state and the outputs of model and memory callbacks.
func stream(ctx *harnest.Ctx, req harnest.ProviderRequest) (any, error) {
	// A resource belongs to the app and must be available to its model.
	if !ready.Load() {
		return nil, fmt.Errorf("missing app resource")
	}
	// A child turn does not load its parent’s memory.
	if req.Input["model_id"] == "child" {
		return map[string]any{"text": "child"}, record("child.stream")
	}
	// A response must incorporate both memory and the before-request callback.
	if req.Input["prepared"] != true || !strings.Contains(fmt.Sprint(req.Input["messages"]), "remember-ada") {
		return nil, fmt.Errorf("missing lifecycle input")
	}
	// Request a real tool once so failures in callbacks cannot pass the trace check.
	if !probed.Swap(true) {
		calls := []any{map[string]any{"id": "p", "name": "probe", "arguments": map[string]any{}}}
		// Bundle fixtures additionally supply a governed Python framework unit.
		if strings.Contains(fmt.Sprint(req.Input["tools"]), "governed") {
			calls = append(calls, map[string]any{"id": "g", "name": "governed", "arguments": map[string]any{"prompt": "check"}})
		}
		return map[string]any{"tool_calls": calls}, nil
	}
	return map[string]any{"text": "answer"}, ctx.ModelDelta("answer", "text.delta")
}

// provider responds deterministically to each service reached by the fixture.
func provider(ctx *harnest.Ctx, req harnest.ProviderRequest) (any, error) {
	// Fail on an incomplete trace.
	if err := record(req.Operation); err != nil {
		return nil, err
	}
	// Keep the final answer dependent on the entire request pipeline.
	switch req.Operation {
	// These operations must reach the same private provider in all six runtimes.
	case "eval.score":
		return map[string]any{"passed": 1}, nil
	case "token.scope":
		return map[string]any{"max_model_calls": 3}, nil
	case "approval.request":
		return map[string]any{"approved": true}, nil
	case "client_tool.request":
		return map[string]any{"output": "done"}, nil
	case "resource.get":
		return map[string]any{"ready": ready.Load()}, nil
	case "model.before":
		req.Input["prepared"] = true
	// Only an active resource is available to model requests.
	case "resource.start", "resource.close":
		ready.Store(req.Name == "state" && req.Operation == "resource.start")
		return nil, nil
	case "model.stream":
		return stream(ctx, req)
	case "model.after":
		return map[string]any{"text": "answer!"}, nil
	case "token.select":
		return req.Input["tools"], nil
	case "store.durability.encode":
		return map[string]any{"data": "b2s="}, nil
	case "store.durability.decode":
		return map[string]any{"value": map[string]any{"codec": req.Input["data"]}}, nil
	default:
		return service(req)
	}
	return req.Input, nil
}

// sessions retains reservations for scheduled turns across provider calls.
var sessions sync.Map

// session implements the read-after-write guarantee required by job ownership.
func session(req harnest.ProviderRequest) (any, error) {
	// Persist each write before the host verifies its reservation.
	if req.Operation == "store.session.put" {
		rec := req.Input["session"].(map[string]any)
		sessions.Store(rec["id"], rec)
		return nil, nil
	}
	record, _ := sessions.Load(req.Input["session_id"])
	return map[string]any{"session": record}, nil
}

// service covers the storage, skill and route interfaces with deterministic responses.
func service(req harnest.ProviderRequest) (any, error) {
	// Each distinct response validates the corresponding return-value decoder.
	switch req.Operation {
	case "store.session.get", "store.session.put":
		return session(req)
	case "store.memory.get":
		return map[string]any{"value": "note", "found": true}, nil
	case "store.asset.get":
		return map[string]any{"asset": map[string]any{"id": "asset"}}, nil
	case "sandbox.run":
		return map[string]any{"status": "ok", "stdout": "box"}, nil
	case "skill.resource":
		return map[string]any{"content": "note"}, nil
	case "skill.list":
		return map[string]any{"items": []any{map[string]any{"id": "sample", "name": "sample", "description": "Example"}}}, nil
	case "store.durability.acquire_lease":
		return map[string]any{"acquired": true}, nil
	case "store.custom":
		return map[string]any{"result": req.Input["method"]}, nil
	case "credential.resolve":
		return map[string]any{"credential": "fixture"}, nil
	case "http.request":
		return map[string]any{"status": 201, "body": "b2s="}, nil
	}
	return req.Input, nil
}
