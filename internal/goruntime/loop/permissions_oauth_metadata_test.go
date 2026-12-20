// Package loop tests client-tool permission rejection, OAuth2 space-delimited scope claims, and structured RunResult.Metadata emission.
package loop

import (
	"context"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/store"
)

// countingClientToolCallbacks tracks whether RequestClientTool was invoked during client-tool dispatch.
type countingClientToolCallbacks struct {
	syncClientToolCallbacks
	calls int
}

// RequestClientTool increments calls and asks the loop to suspend if unexpectedly reached.
func (c *countingClientToolCallbacks) RequestClientTool(_ context.Context, _ contract.ClientToolRequest) (contract.ToolCallResult, error) {
	c.calls++
	return contract.ToolCallResult{}, ErrSuspendPending
}

// TestUnauthorizedClientToolRejectedWithoutSuspend verifies trySyncClientTool blocks unauthorized client tools before suspending.
func TestUnauthorizedClientToolRejectedWithoutSuspend(t *testing.T) {
	perm := "client:write"
	cb := &countingClientToolCallbacks{}
	cfg := Config{
		Agent:     agentir.AgentSpec{Name: "ct-sec", Model: "m"},
		Callbacks: cb,
		Tools: map[string]ToolBinding{
			"write_local": {
				Schema:  contract.ToolSchema{Name: "write_local"},
				Options: &agentir.ToolOptionsSpec{ClientTool: true, Permission: &perm},
			},
		},
	}
	st := &turnState{
		runID:     "r-sec",
		sessionID: "s-sec",
		principal: contract.Principal{UserID: "u1", Claims: map[string]any{"scope": "client:read"}},
	}
	tc := llm.ToolCall{ID: "call-1", Name: "write_local", Arguments: map[string]any{"k": "v"}}
	resolved, out, suspend, failCode, _ := trySyncClientTool(context.Background(), cfg, st, tc)
	// Unauthorized client tools must resolve immediately as tool errors with no suspension or host callback call.
	if !resolved || suspend != nil || failCode != "" || !out.Result.IsErr || cb.calls != 0 {
		t.Fatalf("expected immediate rejection without suspend/callback, got resolved=%v suspend=%+v failCode=%q out=%+v calls=%d", resolved, suspend, failCode, out, cb.calls)
	}
}

// TestOAuth2SpaceDelimitedScopeClaim verifies "scope" strings satisfy agent and tool permission checks.
func TestOAuth2SpaceDelimitedScopeClaim(t *testing.T) {
	principal := contract.Principal{
		UserID: "oauth-user",
		Claims: map[string]any{"scope": "openid tools:read client:write"},
	}
	// Agent permission check must honor space-delimited OAuth2 scope tokens.
	if err := checkAgentPermissions([]string{"tools:read", "client:write"}, principal); err != nil {
		t.Fatalf("expected OAuth2 scope claim to satisfy checkAgentPermissions: %v", err)
	}
	if err := checkAgentPermissions([]string{"admin:delete"}, principal); err == nil {
		t.Fatalf("expected missing scope token to fail checkAgentPermissions")
	}
	// Client-tool authorization must also allow calls granted via space-delimited scope claim.
	perm := "client:write"
	cb := &countingClientToolCallbacks{}
	cfg := Config{
		Agent:     agentir.AgentSpec{Name: "ct-allow", Model: "m"},
		Callbacks: cb,
		Tools: map[string]ToolBinding{
			"write_local": {
				Schema:  contract.ToolSchema{Name: "write_local"},
				Options: &agentir.ToolOptionsSpec{ClientTool: true, Permission: &perm},
			},
		},
	}
	st := &turnState{runID: "r-ok", sessionID: "s-ok", principal: principal}
	resolved, _, suspend, _, _ := trySyncClientTool(context.Background(), cfg, st, llm.ToolCall{ID: "call-2", Name: "write_local"})
	if resolved || suspend == nil || suspend.Reason != "client_tool" || cb.calls != 1 {
		t.Fatalf("expected authorized client tool to suspend via callback, got resolved=%v suspend=%+v calls=%d", resolved, suspend, cb.calls)
	}
}

// TestStructuredRunResultMetadataModes verifies model/provider/finish_reason/steps/total_tokens and raw gating.
func TestStructuredRunResultMetadataModes(t *testing.T) {
	mem := store.NewMemoryStore()
	normRes := runMetadataModeCase(t, mem, "md-1", "rn1", contract.AgentMetadataModeNormalized, 7, 3)
	assertStructuredMetadata(t, normRes.Metadata, "llama3", "ollama", "stop", 1, 10)
	if _, hasRaw := normRes.Metadata["raw"]; hasRaw {
		t.Fatalf("normalized mode must omit raw metadata, got %+v", normRes.Metadata)
	}
	// Raw mode runs on a fresh session so normalized saveSession does not strip raw_agent_metadata beforehand.
	rawRes := runMetadataModeCase(t, mem, "md-2", "rr1", contract.AgentMetadataModeRaw, 2, 4)
	if rawRes.Metadata["raw"] != "opaque-raw" {
		t.Fatalf("expected raw metadata exposed in raw mode, got %+v", rawRes.Metadata)
	}
	assertStructuredMetadata(t, rawRes.Metadata, "llama3", "ollama", "stop", 1, 6)
}

// runMetadataModeCase seeds a session with raw metadata and executes one single-step agent run under mode.
func runMetadataModeCase(t *testing.T, mem *store.MemoryStore, sessionID, runID string, mode contract.AgentMetadataMode, inTok, outTok int) contract.RunResult {
	t.Helper()
	if err := mem.PutSession(context.Background(), &contract.SessionRecord{ID: sessionID, Metadata: map[string]any{"raw_agent_metadata": "opaque-raw"}}); err != nil {
		t.Fatalf("PutSession %s: %v", sessionID, err)
	}
	ag, err := NewAgent(Config{
		Agent:        agentir.AgentSpec{Name: "meta-" + string(mode), Model: "m"},
		Model:        llm.ModelConfig{Provider: "ollama", Model: "llama3"},
		Store:        mem,
		LLM:          &scriptedLLM{steps: []llm.StreamResult{{Text: "ok", Usage: llm.Usage{InputTokens: inTok, OutputTokens: outTok}}}},
		OutputPolicy: &contract.OutputPolicy{AgentMetadataMode: mode},
	})
	if err != nil {
		t.Fatalf("NewAgent %s: %v", mode, err)
	}
	res, err := ag.Run(context.Background(), contract.RunRequest{RunID: runID, SessionID: sessionID, Input: "hi"}, nil)
	if err != nil || res.Metadata == nil {
		t.Fatalf("expected metadata in %s mode, got res=%+v err=%v", mode, res, err)
	}
	return res
}

// assertStructuredMetadata checks all canonical normalized metadata keys on RunResult.Metadata.
func assertStructuredMetadata(t *testing.T, meta map[string]any, model, provider, finishReason string, steps, tokens int) {
	t.Helper()
	if meta["model"] != model || meta["provider"] != provider || meta["finish_reason"] != finishReason {
		t.Fatalf("unexpected model/provider/finish_reason in %+v", meta)
	}
	if meta["steps"] != steps || meta["total_tokens"] != tokens {
		t.Fatalf("unexpected steps/total_tokens in %+v", meta)
	}
}
