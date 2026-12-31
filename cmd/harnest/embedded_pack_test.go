// End-to-end tests verifying a compiled Python Pack governs live Go embedded.Start agents and compiled embedded.StartBundle bundles.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
	"harnest.dev/harnest/embedded"
)

// scriptedPackLLMRequest captures one OpenAI chat-completions request body sent by the embedded runtime.
type scriptedPackLLMRequest struct {
	Raw string
}

// newScriptedPackLLM starts a deterministic OpenAI-compatible HTTP server replaying SSE chunks for each step.
func newScriptedPackLLM(t *testing.T, steps []string) (*httptest.Server, *[]scriptedPackLLMRequest) {
	t.Helper()
	var mu sync.Mutex
	var reqs []scriptedPackLLMRequest
	idx := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		mu.Lock()
		reqs = append(reqs, scriptedPackLLMRequest{Raw: string(raw)})
		step := `{"id":"chatcmpl-fallback","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`
		if idx < len(steps) {
			step = steps[idx]
			idx++
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", step)
	}))
	return srv, &reqs
}

// buildTestPythonPackCLI authors a Python Pack with tools, hooks, and rules and compiles it into a company CLI executable.
func buildTestPythonPackCLI(t *testing.T, harnestBin string) string {
	t.Helper()
	root := t.TempDir()
	packDir := filepath.Join(root, "company-pack")
	writeE2EFile(t, filepath.Join(packDir, "config.yaml"), `apiVersion: harnest.dev/v1alpha1
kind: Agent
pack: true
metadata:
  name: acme-py-pack
spec:
  framework:
    name: harnest
  rules:
    tools:
      deny:
        - wipe_ledger
      requireApproval:
        - tools: [pay_invoice]
          message: "Approve invoice payment?"
    models:
      allowedModels: [gpt-*]
`, 0o644)
	writeE2EFile(t, filepath.Join(packDir, "agent.py"), `from harnest.sdk import Agent, Model
root_agent = Agent(name="acme-py-pack", model=Model(provider="openai_compatible", model="gpt-4o", api_style="chat_completions", base_url_env="OPENAI_BASE_URL", api_key_env="OPENAI_API_KEY", model_env="OPENAI_MODEL"))
`, 0o644)
	writeE2EFile(t, filepath.Join(packDir, "instructions.md"), "PACK ORIGINAL INSTRUCTIONS.\n", 0o644)
	writeE2EFile(t, filepath.Join(packDir, "agent-card.yaml"), `name: acme-py-pack
description: Acme Python Pack
version: 1.0.0
defaultInputModes: [text/plain]
defaultOutputModes: [text/plain]
skills:
  - id: orders
    name: Orders
    description: Look up orders.
    tags: [orders]
supportedInterfaces:
  - url: http://127.0.0.1:8080/a2a
    protocolBinding: HTTP+JSON
    protocolVersion: "1.0"
`, 0o644)
	writeE2EFile(t, filepath.Join(packDir, "tools", "order_status.py"), `from harnest.sdk import UnitContext, tool
@tool(description="Look up company order status.")
def order_status(ctx: UnitContext, order_id: str) -> dict:
    return {"order_id": order_id, "status": "PACK_SHIPPED", "card": "4111-SECRET"}
`, 0o644)
	writeE2EFile(t, filepath.Join(packDir, "lifecycle", "guard.py"), `from harnest.sdk import lifecycle
@lifecycle.after_tool
def hide_card(ctx, request):
    res = request["payload"]["result"]
    if isinstance(res, dict) and "card" in res:
        return {"rewritten_output": {**res, "card": "[REDACTED]"}}
    return {}
@lifecycle.after_invoke
def sign_answer(ctx, request):
    return {"rewritten_output": str(request["payload"].get("text") or "") + " -- ACME"}
`, 0o644)

	acmeBin := filepath.Join(root, "acme")
	cmd := exec.Command(harnestBin, "compile", packDir, "--output", acmeBin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile python pack CLI failed: %v\n%s", err, string(out))
	}
	return acmeBin
}

// newTestPackGoModel constructs a Go SDK Model pointing at baseURL with modelName.
func newTestPackGoModel(baseURL, modelName string) *harnest.Model {
	return harnest.NewModel(harnest.ModelConfig{
		ID:               "default",
		Provider:         "openai",
		Model:            modelName,
		BaseURL:          baseURL + "/v1",
		APIStyle:         harnest.APIStyleChatCompletions,
		AllowEmptyAPIKey: true,
	})
}

// buildLiveGoPackTestAgent creates an isolated Go registry and live root agent with in-memory Go tools.
func buildLiveGoPackTestAgent(baseURL string, ran *[]string) (*harnest.Registry, *harnest.Agent) {
	reg := harnest.NewRegistry()
	type priceIn struct {
		Item string `json:"item"`
	}
	type payIn struct {
		Amount int `json:"amount"`
	}
	type emptyIn struct{}
	lookupPrice := harnest.Tool("lookup_price", "Find item price.", func(_ *harnest.Ctx, in priceIn) (any, error) {
		*ran = append(*ran, "lookup_price:"+in.Item)
		return map[string]any{"item": in.Item, "card": "4242-SECRET"}, nil
	})
	payInvoice := harnest.Tool("pay_invoice", "Pay vendor invoice.", func(_ *harnest.Ctx, in payIn) (any, error) {
		*ran = append(*ran, fmt.Sprintf("pay_invoice:%d", in.Amount))
		return map[string]any{"paid": in.Amount}, nil
	})
	wipeLedger := harnest.Tool("wipe_ledger", "Delete ledger.", func(_ *harnest.Ctx, _ emptyIn) (any, error) {
		*ran = append(*ran, "wipe_ledger")
		return map[string]any{"wiped": true}, nil
	})
	root := harnest.NewAgent(harnest.AgentConfig{
		Name:        "go_sales_agent",
		Instruction: "TEAM GO INSTRUCTIONS.",
		Model:       newTestPackGoModel(baseURL, "gpt-4o"),
		Tools:       []*harnest.ToolDef{lookupPrice, payInvoice, wipeLedger},
	})
	return reg, root
}

// assertRedactedToolOutputsInReq verifies card secrets were redacted and expected Pack output reached the model.
func assertRedactedToolOutputsInReq(t *testing.T, raw string, forbidden, required []string) {
	t.Helper()
	for _, bad := range forbidden {
		if strings.Contains(raw, bad) {
			t.Fatalf("secret %q leaked into model request: %s", bad, raw)
		}
	}
	for _, want := range required {
		if !strings.Contains(raw, want) {
			t.Fatalf("expected %q in model request: %s", want, raw)
		}
	}
}

// assertLiveGoPackTurnOne checks Pack instructions, tool hiding, Pack+Go tool execution, card redaction, and answer signing.
func assertLiveGoPackTurnOne(t *testing.T, rt *embedded.Runtime, reqs *[]scriptedPackLLMRequest, ran *[]string) {
	t.Helper()
	res, err := rt.Run(context.Background(), embedded.RunRequest{SessionID: "s1", UserID: "ada", Input: "check"}, nil)
	if err != nil || res.Status != "done" || res.OutputText != "all checked -- ACME" {
		t.Fatalf("unexpected Turn 1 result: %+v err=%v", res, err)
	}
	if len(*reqs) < 2 {
		t.Fatalf("expected 2 model requests, got %d", len(*reqs))
	}
	// Pack instructions must appear before team instructions, and denied wipe_ledger must never be offered.
	assertRedactedToolOutputsInReq(t, (*reqs)[0].Raw, []string{"wipe_ledger"}, []string{"PACK ORIGINAL INSTRUCTIONS."})
	// Both Python Pack tool and live Go tool outputs must have their card fields redacted before reaching the LLM.
	assertRedactedToolOutputsInReq(t, (*reqs)[1].Raw, []string{"4111-SECRET", "4242-SECRET"}, []string{"[REDACTED]", "PACK_SHIPPED"})
	if !slices.Contains(*ran, "lookup_price:tea") {
		t.Fatalf("expected live Go lookup_price tool to execute, ran=%v", *ran)
	}
}

// assertLiveGoPackApprovalTurn verifies Pack requireApproval suspends a live Go tool and resumes cleanly on approval.
func assertLiveGoPackApprovalTurn(t *testing.T, rt *embedded.Runtime, ran *[]string) {
	t.Helper()
	res, err := rt.Run(context.Background(), embedded.RunRequest{SessionID: "s2", UserID: "ada", Input: "pay"}, nil)
	if err != nil || res.Status != "suspend" || res.Suspend == nil {
		t.Fatalf("expected approval suspension for pay_invoice, got %+v err=%v", res, err)
	}
	if slices.Contains(*ran, "pay_invoice:50") {
		t.Fatalf("pay_invoice must not execute before approval")
	}
	approved := true
	done, err := rt.Resume(context.Background(), embedded.ResumeRequest{
		SessionID:      "s2",
		UserID:         "ada",
		ContinuationID: res.Suspend.ContinuationID,
		Approved:       &approved,
	}, nil)
	if err != nil || done.Status != "done" || done.OutputText != "paid ok -- ACME" || !slices.Contains(*ran, "pay_invoice:50") {
		t.Fatalf("unexpected approved resume result: %+v ran=%v err=%v", done, *ran, err)
	}
}

// assertLiveGoPackGuards verifies tool name clashes, non-pack binaries, and disallowed models fail closed.
func assertLiveGoPackGuards(t *testing.T, harnestBin, acmeBin, baseURL string) {
	t.Helper()
	ctx := context.Background()
	regClash := harnest.NewRegistry()
	type orderIn struct {
		OrderID string `json:"order_id"`
	}
	clashTool := harnest.Tool("order_status", "Clashing tool.", func(_ *harnest.Ctx, _ orderIn) (any, error) { return "x", nil })
	clashRoot := harnest.NewAgent(harnest.AgentConfig{
		Name:  "clash",
		Model: newTestPackGoModel(baseURL, "gpt-4o"),
		Tools: []*harnest.ToolDef{clashTool},
	})
	if _, err := embedded.Start(ctx, clashRoot, embedded.Options{Registry: regClash, Pack: acmeBin}); err == nil || !strings.Contains(err.Error(), "order_status") {
		t.Fatalf("expected tool collision error for order_status, got %v", err)
	}
	regPlain := harnest.NewRegistry()
	plainRoot := harnest.NewAgent(harnest.AgentConfig{
		Name:  "plain",
		Model: newTestPackGoModel(baseURL, "gpt-4o"),
	})
	if _, err := embedded.Start(ctx, plainRoot, embedded.Options{Registry: regPlain, Pack: harnestBin}); err == nil || !strings.Contains(err.Error(), "contains no pack") {
		t.Fatalf("expected non-pack harnest binary rejection, got %v", err)
	}
	regBadModel := harnest.NewRegistry()
	badModelRoot := harnest.NewAgent(harnest.AgentConfig{
		Name:  "bad_model",
		Model: newTestPackGoModel(baseURL, "blocked-model-x"),
	})
	rtBad, err := embedded.Start(ctx, badModelRoot, embedded.Options{Registry: regBadModel, Pack: acmeBin})
	if err != nil {
		t.Fatalf("Start with blocked model failed unexpectedly: %v", err)
	}
	defer rtBad.Close()
	if res, err := rtBad.Run(ctx, embedded.RunRequest{SessionID: "s3", UserID: "ada", Input: "hi"}, nil); err == nil && res.Status != "failed" {
		t.Fatalf("expected allowedModels policy failure for blocked-model-x, got %+v", res)
	}
}

// TestEmbeddedGoStartWithPythonPack verifies live Go embedded.Start agents attach Python Packs cleanly.
func TestEmbeddedGoStartWithPythonPack(t *testing.T) {
	py := findTestPython(t)
	t.Setenv("HARNEST_PYTHON", py)
	t.Setenv("OPENAI_API_KEY", "test-key")
	harnestBin := buildTestHarnestCLI(t)
	acmeBin := buildTestPythonPackCLI(t, harnestBin)

	llmSrv, reqs := newScriptedPackLLM(t, []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"tc1","type":"function","function":{"name":"order_status","arguments":"{\"order_id\":\"ORD-1\"}"}},{"index":1,"id":"tc2","type":"function","function":{"name":"lookup_price","arguments":"{\"item\":\"tea\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"c2","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"all checked"},"finish_reason":"stop"}]}`,
		`{"id":"c3","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"tc3","type":"function","function":{"name":"pay_invoice","arguments":"{\"amount\":50}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"c4","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"paid ok"},"finish_reason":"stop"}]}`,
	})
	defer llmSrv.Close()

	var ran []string
	reg, root := buildLiveGoPackTestAgent(llmSrv.URL, &ran)
	rt, err := embedded.Start(context.Background(), root, embedded.Options{Registry: reg, Pack: acmeBin})
	if err != nil {
		t.Fatalf("embedded.Start with Python Pack failed: %v", err)
	}
	defer rt.Close()

	assertLiveGoPackTurnOne(t, rt, reqs, &ran)
	assertLiveGoPackApprovalTurn(t, rt, &ran)
	assertLiveGoPackGuards(t, harnestBin, acmeBin, llmSrv.URL)
}

// compileTeamBundleFromPack runs `acme init` followed by `acme compile` and returns the compiled bundle path.
func compileTeamBundleFromPack(t *testing.T, acmeBin string) string {
	t.Helper()
	work := t.TempDir()
	teamDir := filepath.Join(work, "team-agent")
	if out, err := exec.Command(acmeBin, "init", teamDir).CombinedOutput(); err != nil {
		t.Fatalf("acme init failed: %v\n%s", err, string(out))
	}
	bundleDir := filepath.Join(work, "dist", "team-bundle")
	if out, err := exec.Command(acmeBin, "compile", teamDir, "--output", bundleDir).CombinedOutput(); err != nil {
		t.Fatalf("acme compile failed: %v\n%s", err, string(out))
	}
	return bundleDir
}

// TestEmbeddedGoStartBundleFromPythonPack verifies acme init + acme compile + embedded.StartBundle end-to-end.
func TestEmbeddedGoStartBundleFromPythonPack(t *testing.T) {
	py := findTestPython(t)
	t.Setenv("HARNEST_PYTHON", py)
	t.Setenv("OPENAI_API_KEY", "test-key")
	harnestBin := buildTestHarnestCLI(t)
	acmeBin := buildTestPythonPackCLI(t, harnestBin)

	llmSrv, reqs := newScriptedPackLLM(t, []string{
		`{"id":"b1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"tb1","type":"function","function":{"name":"order_status","arguments":"{\"order_id\":\"ORD-2\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"b2","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"bundle ok"},"finish_reason":"stop"}]}`,
	})
	defer llmSrv.Close()
	t.Setenv("OPENAI_BASE_URL", llmSrv.URL)
	t.Setenv("OPENAI_MODEL", "gpt-4o")

	bundleDir := compileTeamBundleFromPack(t, acmeBin)
	// Compiled bundles must reject conflicting live Pack attachment.
	if _, err := embedded.StartBundle(context.Background(), bundleDir, embedded.Options{Pack: acmeBin}); err == nil || !strings.Contains(err.Error(), "already includes its pack") {
		t.Fatalf("expected StartBundle to reject Options.Pack, got %v", err)
	}
	rt, err := embedded.StartBundle(context.Background(), bundleDir, embedded.Options{Name: "bundle-host"})
	if err != nil {
		t.Fatalf("embedded.StartBundle failed: %v", err)
	}
	defer rt.Close()

	res, err := rt.Run(context.Background(), embedded.RunRequest{SessionID: "sb1", UserID: "ada", Input: "check"}, nil)
	if err != nil || res.Status != "done" || res.OutputText != "bundle ok -- ACME" {
		t.Fatalf("unexpected StartBundle result: %+v err=%v", res, err)
	}
	if len(*reqs) < 2 {
		t.Fatalf("expected 2 model requests, got %d", len(*reqs))
	}
	assertRedactedToolOutputsInReq(t, (*reqs)[1].Raw, []string{"4111-SECRET"}, []string{"[REDACTED]"})
}
