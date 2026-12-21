//go:build !harnest_slim || harnest_ExternalLoops

// Package goruntime tests pack governance wiring across native agents and stdio external loops.
package goruntime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/loopclient"
	"harnest.dev/harnest/internal/governance"
)

type stubExternalLoop struct {
	info *loopclient.InitializedInfo
	cb   contract.HarnessCallbacks
	run  func(context.Context, contract.RunRequest, contract.EmitFunc) (contract.RunResult, error)
}

// Info returns advertised external loop metadata.
func (s *stubExternalLoop) Info() *loopclient.InitializedInfo { return s.info }

// GovernanceHooks exposes advertised hooks for GovernanceHookReporter checks.
func (s *stubExternalLoop) GovernanceHooks() []string {
	if s.info == nil {
		return nil
	}
	return s.info.Capabilities.GovernanceHooks
}

// Health succeeds unconditionally for stub loops.
func (s *stubExternalLoop) Health(context.Context) error { return nil }

// Cancel succeeds unconditionally for stub loops.
func (s *stubExternalLoop) Cancel(context.Context, string) error { return nil }

// Close succeeds unconditionally for stub loops.
func (s *stubExternalLoop) Close() error { return nil }

// Run invokes the stub callback or emits a default completion.
func (s *stubExternalLoop) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	if s.run != nil {
		return s.run(ctx, req, emit)
	}
	return contract.RunResult{Status: contract.StatusDone, Text: "ok"}, nil
}

// Resume returns done for stub loops.
func (s *stubExternalLoop) Resume(context.Context, contract.ResumeRequest, contract.EmitFunc) (contract.RunResult, error) {
	return contract.RunResult{Status: contract.StatusDone, Text: "resumed"}, nil
}

// TestStrictExternalLoopCoverageFailsClosed verifies strict governance rejects wrappers missing required inner hooks.
func TestStrictExternalLoopCoverageFailsClosed(t *testing.T) {
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "adk-demo"},
		Entrypoint: agentir.Entrypoint{Kind: "external_loop", ID: "adk"},
		ExternalLoops: map[string]agentir.ExternalLoopSpec{
			"adk": {
				Name:      "adk",
				Framework: "adk",
				Transport: agentir.ExternalLoopTransportSpec{Kind: "stdio", Command: []string{"python3", "-m", "mock"}},
			},
		},
		Runtime: agentir.RuntimeSpec{
			Python: agentir.PythonRuntimeSpec{Packaging: "host"},
			Governance: &agentir.GovernanceRuntimeSpec{
				Enforcement: "strict",
				Tools:       &agentir.ToolGovernanceSpec{Deny: []string{"delete_*"}},
			},
		},
	}
	_, err := BuildFull(context.Background(), doc, t.TempDir(), BuildOptions{
		ExternalLoopFactory: func(_ context.Context, _ string, _ agentir.ExternalLoopSpec, cb contract.HarnessCallbacks) (contract.Runnable, error) {
			return &stubExternalLoop{
				cb:   cb,
				info: &loopclient.InitializedInfo{Name: "adk", Framework: "adk", Capabilities: loopclient.LoopCapabilities{GovernanceHooks: []string{"before_tool"}}},
			}, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "missing required governance hooks") {
		t.Fatalf("expected strict coverage error, got %v", err)
	}
}

// TestExternalLoopReverseGovernanceAndAgentMeta verifies policy.* RPCs, OutputPolicy filtering, and /agent metadata.
func TestExternalLoopReverseGovernanceAndAgentMeta(t *testing.T) {
	maxTokens := 50
	onExceed := "error"
	hideThinking := false
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "adk-governed"},
		Entrypoint: agentir.Entrypoint{Kind: "external_loop", ID: "adk"},
		ExternalLoops: map[string]agentir.ExternalLoopSpec{
			"adk": {
				Name:      "adk",
				Framework: "adk",
				Transport: agentir.ExternalLoopTransportSpec{Kind: "stdio", Command: []string{"python3", "-m", "mock"}},
			},
		},
		Runtime: agentir.RuntimeSpec{
			Python: agentir.PythonRuntimeSpec{Packaging: "host"},
			Governance: &agentir.GovernanceRuntimeSpec{
				Packs:       []agentir.GovernancePackRef{{Name: "acme", Version: "1.0.0"}},
				Enforcement: "strict",
				Tools: &agentir.ToolGovernanceSpec{
					Deny: []string{"delete_*"},
					RequireApproval: []agentir.GovernanceApprovalRule{
						{Tools: []string{"pay_*"}, Message: "Approve?", OnDeny: "end_run"},
					},
				},
				Models: &agentir.ModelGovernanceSpec{
					AllowedModels: []string{"gpt-4o*"},
					TokenPolicy:   &agentir.TokenPolicySpec{MaxTotalTokens: &maxTokens, OnExceed: &onExceed},
				},
				OutputPolicy: &agentir.OutputPolicySpec{Thinking: &hideThinking},
			},
		},
	}
	var gotBeforeTool, gotApprove, gotModelDeny, gotBudgetDeny string
	rt, err := BuildFull(context.Background(), doc, t.TempDir(), BuildOptions{
		OutputPolicy: &contract.OutputPolicy{Thinking: false, ToolActivity: true, SubagentMessages: true},
		ExternalLoopFactory: func(_ context.Context, _ string, _ agentir.ExternalLoopSpec, cb contract.HarnessCallbacks) (contract.Runnable, error) {
			gov := cb.(loopclient.GovernanceCallbacks)
			return &stubExternalLoop{
				cb:   cb,
				info: &loopclient.InitializedInfo{Name: "adk", Framework: "adk", Capabilities: loopclient.LoopCapabilities{GovernanceHooks: governance.RequiredBridgeHooks}},
				run: func(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
					r1, _ := gov.PolicyBeforeTool(ctx, loopclient.PolicyBeforeToolRequest{RunID: req.RunID, Tool: "delete_db"})
					gotBeforeTool = r1.Decision
					r2, _ := gov.PolicyBeforeTool(ctx, loopclient.PolicyBeforeToolRequest{RunID: req.RunID, Tool: "pay_vendor"})
					gotApprove = r2.Decision
					m1, _ := gov.PolicyBeforeModel(ctx, loopclient.PolicyBeforeModelRequest{RunID: req.RunID, Model: "claude-opus"})
					gotModelDeny = m1.Decision
					m2, _ := gov.PolicyAfterModel(ctx, loopclient.PolicyAfterModelRequest{RunID: req.RunID, InputTokens: 40, OutputTokens: 30})
					gotBudgetDeny = m2.Decision
					emit(contract.StreamEvent{Type: "reasoning.delta", Data: map[string]any{"text": "secret thought"}})
					emit(contract.StreamEvent{Type: "message.delta", Data: map[string]any{"text": "hello"}})
					return contract.RunResult{Status: contract.StatusDone, Text: "hello"}, nil
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("BuildFull failed: %v", err)
	}
	defer rt.Close()

	var seenEvents []string
	if _, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "hi"}, func(ev contract.StreamEvent) {
		seenEvents = append(seenEvents, ev.Type)
	}); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if gotBeforeTool != governance.DecisionDeny || gotApprove != governance.DecisionRequireApproval || gotModelDeny != governance.DecisionDeny || gotBudgetDeny != governance.DecisionDeny {
		t.Fatalf("unexpected decisions: deny=%q approve=%q model=%q budget=%q", gotBeforeTool, gotApprove, gotModelDeny, gotBudgetDeny)
	}
	if len(seenEvents) != 1 || seenEvents[0] != "message.delta" {
		t.Fatalf("expected reasoning.delta suppressed by OutputPolicy, got %+v", seenEvents)
	}

	// Verify /agent surfaces governance summary and wrapped framework name.
	assertGovernedAgentMeta(t, rt.Handler)
}

// assertGovernedAgentMeta verifies /agent reports the wrapped framework and bridge_intercepted coverage.
func assertGovernedAgentMeta(t *testing.T, handler http.Handler) {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agent", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /agent status %d: %s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /agent: %v", err)
	}
	if payload["framework"] != "adk" {
		t.Fatalf("expected framework=adk, got %v", payload["framework"])
	}
	govPayload, ok := payload["governance"].(map[string]any)
	if !ok || govPayload["coverage"] != governance.CoverageBridgeIntercepted {
		t.Fatalf("expected bridge_intercepted governance summary, got %+v", payload["governance"])
	}
}
