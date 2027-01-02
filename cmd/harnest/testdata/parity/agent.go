// Package agent defines the Go version of the portable runtime fixture using harnest.Lifecycle.
package agent

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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

// init supplies the same private services and custom steps as both external workers via harnest.Lifecycle.
func init() {
	harnest.AgentTurnCron("reminder").AgentManaged(true).MaxRetries(0)
	harnest.ConfigureApp(harnest.AppConfig{Runtime: &harnest.AppRuntimeOptions{
		Auth:               map[string]any{"mode": "header", "headerName": "X-User"},
		Decisions:          map[string]harnest.DecisionTemplate{"safe": {Kind: "predicate", Prompt: "Safe?"}},
		ProtectedStateKeys: []string{"owner"}, OutputPolicy: &harnest.IROutputPolicySpec{Thinking: harnest.Bool(false)},
		FeedbackConfig: &harnest.AppFeedbackConfig{TTLSeconds: 25},
	}})
	harnest.Lifecycle.Memory(harnest.MemoryConfig{Capture: map[string]string{"notes": "Notes"}, Load: load, Save: save, When: harnest.EveryTurns(1), Extract: extract})
	harnest.Lifecycle.EvalsImprovement(harnest.EvalsImprovementConfig{Select: harnest.SampleRuns(1), Judge: judge})
	registerModelAndStoreFixtures()
	registerServiceAndTokenFixtures()
}

// registerModelAndStoreFixtures binds the model, store, durability, and custom store providers on harnest.Lifecycle.
func registerModelAndStoreFixtures() {
	harnest.Lifecycle.ModelProvider("local", streamLocal)
	harnest.Lifecycle.ModelLifecycle("default", harnest.ModelLifecycleHooks{
		Before: func(_ *harnest.Ctx, body map[string]any) (map[string]any, error) {
			if err := record("model.before"); err != nil {
				return nil, err
			}
			body["prepared"] = true
			return body, nil
		},
		After: func(*harnest.Ctx, harnest.ModelStreamResult) (harnest.ModelStreamResult, error) {
			return harnest.ModelStreamResult{Text: "answer!"}, record("model.after")
		},
		OnError: func(*harnest.Ctx) error { return record("model.error") },
		Close:   func(*harnest.Ctx) error { return record("model.close") },
	})
	harnest.Lifecycle.SessionStore(harnest.SessionStoreHooks{
		Put: func(_ *harnest.Ctx, rec *harnest.SessionRecord) error {
			sessions.Store(rec.ID, rec)
			return record("store.session.put")
		},
		Get: func(_ *harnest.Ctx, sessionID string) (*harnest.SessionRecord, error) {
			if err := record("store.session.get"); err != nil {
				return nil, err
			}
			raw, ok := sessions.Load(sessionID)
			if !ok {
				return nil, nil
			}
			return raw.(*harnest.SessionRecord), nil
		},
	})
	harnest.Lifecycle.AssetStore(harnest.AssetStoreHooks{
		Get: func(*harnest.Ctx, string) (*harnest.AssetRecord, error) {
			return &harnest.AssetRecord{ID: "asset"}, record("store.asset.get")
		},
	})
	harnest.Lifecycle.MemoryStore(harnest.MemoryStoreHooks{
		Get: func(*harnest.Ctx, string, string) (any, bool, error) {
			return "note", true, record("store.memory.get")
		},
	})
	harnest.Lifecycle.DurabilityStore(harnest.DurabilityStoreHooks{
		AcquireLease: func(*harnest.Ctx, string, string, time.Duration) (bool, error) {
			return true, record("store.durability.acquire_lease")
		},
	})
	harnest.Lifecycle.DurabilityCodec(harnest.DurabilityCodecHooks{
		Encode: func(*harnest.Ctx, any) ([]byte, error) {
			return []byte("ok"), record("store.durability.encode")
		},
		Decode: func(_ *harnest.Ctx, data []byte) (any, error) {
			return map[string]any{"codec": base64.StdEncoding.EncodeToString(data)}, record("store.durability.decode")
		},
	})
	harnest.Lifecycle.CustomStore("records", func(_ *harnest.Ctx, req harnest.CustomStoreRequest) (any, error) {
		return req.Method, record("store.custom")
	})
}

// registerServiceAndTokenFixtures binds credentials, skills, telemetry, sandbox, HTTP, resources, evals, interaction, and token hooks.
func registerServiceAndTokenFixtures() {
	harnest.Lifecycle.Credentials(func(*harnest.Ctx, harnest.CredentialRequest) (string, error) {
		return "fixture", record("credential.resolve")
	})
	harnest.Lifecycle.SkillSource("library", harnest.SkillSourceHooks{
		List: func(*harnest.Ctx, string, string, int) (harnest.SkillPage, error) {
			return harnest.SkillPage{Items: []harnest.SkillDescriptor{{ID: "sample", Name: "sample", Description: "Example"}}}, record("skill.list")
		},
		Resource: func(*harnest.Ctx, string, string, string) (harnest.SkillResource, error) {
			return harnest.SkillResource{Content: "note"}, record("skill.resource")
		},
	})
	harnest.Lifecycle.Telemetry(harnest.TelemetryHooks{
		Export:   func(*harnest.Ctx, []harnest.ExportedSpan) error { return record("telemetry.export") },
		Shutdown: func(*harnest.Ctx) error { return record("telemetry.shutdown") },
	})
	harnest.Lifecycle.SandboxProvider("box", func(*harnest.Ctx, harnest.SandboxRequest) (harnest.SandboxResult, error) {
		return harnest.SandboxResult{Status: "ok", Stdout: "box"}, record("sandbox.run")
	})
	harnest.Lifecycle.HTTPRoute("/fixture", func(*harnest.Ctx, harnest.HTTPRouteRequest) (harnest.HTTPRouteResponse, error) {
		return harnest.HTTPRouteResponse{Status: 201, Body: []byte("ok")}, record("http.request")
	})
	harnest.Lifecycle.OnlineEvaluator(func(*harnest.Ctx, map[string]any) (map[string]any, error) {
		return map[string]any{"passed": 1}, record("eval.score")
	})
	harnest.Lifecycle.EvalExporter(func(*harnest.Ctx, map[string]any) error {
		return record("eval.export")
	})
	harnest.Lifecycle.Interaction(harnest.InteractionHooks{
		Approve: func(*harnest.Ctx, harnest.ApprovalRequest) (harnest.ApprovalDecision, error) {
			return harnest.ApprovalDecision{Approved: true}, record("approval.request")
		},
		ClientTool: func(*harnest.Ctx, harnest.ClientToolRequest) (harnest.ClientToolResult, error) {
			return harnest.ClientToolResult{Output: "done"}, record("client_tool.request")
		},
	})
	harnest.Lifecycle.TokenScope("review", func(*harnest.Ctx, harnest.TokenScopeRequest) (harnest.TokenPolicy, error) {
		return harnest.TokenPolicy{MaxModelCalls: 3}, record("token.scope")
	})
	harnest.Lifecycle.Resource("state", harnest.ResourceHooks{
		Start: func(*harnest.Ctx) error { ready.Store(true); return record("resource.start") },
		Close: func(*harnest.Ctx) error { ready.Store(false); return record("resource.close") },
		Get:   func(*harnest.Ctx) (any, error) { return map[string]any{"ready": ready.Load()}, record("resource.get") },
	})
	harnest.Lifecycle.TokenObserver("review", func(*harnest.Ctx, harnest.TokenReport) error {
		return record("token.observe")
	})
	harnest.Lifecycle.ToolSelector("review", func(_ *harnest.Ctx, _ []harnest.ModelMessage, tools []harnest.ModelToolSchema) ([]harnest.ModelToolSchema, error) {
		return tools, record("token.select")
	})
	harnest.Lifecycle.RequestTransform("review", func(_ *harnest.Ctx, msgs []harnest.ModelMessage, tools []harnest.ModelToolSchema) ([]harnest.ModelMessage, []harnest.ModelToolSchema, error) {
		return msgs, tools, record("token.transform")
	})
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

// sessions retains reservations for scheduled turns across provider calls.
var sessions sync.Map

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

// streamLocal needs both startup state and the outputs of model and memory callbacks.
func streamLocal(ctx *harnest.Ctx, req harnest.ModelProviderRequest) (harnest.ModelStreamResult, error) {
	// Fail on an incomplete trace.
	if err := record("model.stream"); err != nil {
		return harnest.ModelStreamResult{}, err
	}
	// A resource belongs to the app and must be available to its model.
	if !ready.Load() {
		return harnest.ModelStreamResult{}, fmt.Errorf("missing app resource")
	}
	// A child turn does not load its parent’s memory.
	if req.ModelID == "child" {
		return harnest.ModelStreamResult{Text: "child"}, record("child.stream")
	}
	// A response must incorporate both memory and the before-request callback.
	if req.Raw["prepared"] != true || !strings.Contains(fmt.Sprint(req.Raw["messages"]), "remember-ada") {
		return harnest.ModelStreamResult{}, fmt.Errorf("missing lifecycle input")
	}
	// Request a real tool once so failures in callbacks cannot pass the trace check.
	if !probed.Swap(true) {
		calls := []harnest.ModelToolCall{{ID: "p", Name: "probe", Arguments: map[string]any{}}}
		// Bundle fixtures also have a Python tool that uses a company's pack.
		if strings.Contains(fmt.Sprint(req.Raw["tools"]), "governed") {
			calls = append(calls, harnest.ModelToolCall{ID: "g", Name: "governed", Arguments: map[string]any{"prompt": "check"}})
		}
		return harnest.ModelStreamResult{ToolCalls: calls}, nil
	}
	return harnest.ModelStreamResult{Text: "answer"}, ctx.ModelDelta("answer", "text.delta")
}
