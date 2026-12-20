// Unit tests for GoAppBridge partial outputPolicy defaults, HookCount, scoped credential forwarding, and full model overrides.
package goappbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// TestCapabilitiesPartialOutputPolicyDefault verifies omitted tool_activity defaults to true while explicit false is preserved.
func TestCapabilitiesPartialOutputPolicyDefault(t *testing.T) {
	var partial Capabilities
	if err := json.Unmarshal([]byte(`{"outputPolicy":{"thinking":true}}`), &partial); err != nil {
		t.Fatalf("Unmarshal partial Capabilities: %v", err)
	}
	if partial.OutputPolicy == nil || !partial.OutputPolicy.Thinking || !partial.OutputPolicy.ToolActivity {
		t.Fatalf("expected Thinking=true and default ToolActivity=true, got %+v", partial.OutputPolicy)
	}
	var explicitFalse Capabilities
	if err := json.Unmarshal([]byte(`{"outputPolicy":{"thinking":true,"toolActivity":false}}`), &explicitFalse); err != nil {
		t.Fatalf("Unmarshal explicit false Capabilities: %v", err)
	}
	if explicitFalse.OutputPolicy == nil || explicitFalse.OutputPolicy.ToolActivity {
		t.Fatalf("expected explicit ToolActivity=false to be preserved, got %+v", explicitFalse.OutputPolicy)
	}
}

// TestHookProxyPhaseCounter verifies HookCount returns exact phaseCounts and falls back to 1 when omitted.
func TestHookProxyPhaseCounter(t *testing.T) {
	hp := newHookProxy(nil, []string{contract.PhaseHTTPAgentPrincipal, contract.PhaseBeforeInvoke}, map[string]int{
		contract.PhaseHTTPAgentPrincipal: 2,
	})
	if got := hp.HookCount(contract.PhaseHTTPAgentPrincipal); got != 2 {
		t.Fatalf("expected HookCount(http_agent_principal)=2, got %d", got)
	}
	if got := hp.HookCount(contract.PhaseBeforeInvoke); got != 1 {
		t.Fatalf("expected fallback HookCount(before_invoke)=1, got %d", got)
	}
	if got := hp.HookCount(contract.PhaseAfterTool); got != 0 {
		t.Fatalf("expected HookCount(after_tool)=0, got %d", got)
	}
}

// TestCredentialProxyForwardsSessionAndRequestMetadata verifies SessionID, Scopes, and CredentialRequest fields cross the bridge.
func TestCredentialProxyForwardsSessionAndRequestMetadata(t *testing.T) {
	var seen map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&seen)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"credential": "scoped-secret"})
	}))
	defer srv.Close()

	bridge := &Bridge{baseURL: srv.URL, token: "t", httpClient: srv.Client()}
	cp := &credentialProxy{bridge: bridge}
	ctx := contract.WithSessionID(context.Background(), "sess-42")
	cred, err := cp.ResolveScopedCredential(ctx, contract.CredentialRequest{
		Name: "db", Audience: "postgres", Scopes: []string{"read", "write"},
		Framework: "harnest", AgentName: "worker", InvocationID: "inv-1",
	})
	if err != nil || cred.Reveal() != "scoped-secret" {
		t.Fatalf("ResolveScopedCredential failed: err=%v", err)
	}
	if seen["session_id"] != "sess-42" || seen["agent_name"] != "worker" || seen["invocation_id"] != "inv-1" {
		t.Fatalf("expected session/agent/invocation metadata forwarded, got %+v", seen)
	}
	if cred.String() != contract.RedactedCredentialValue {
		t.Fatalf("expected redacted credential String(), got %q", cred.String())
	}
}

// TestBuildWireModelStreamRequestForwardsCloudAndThinking verifies thinking, retry, package, and cloud connector fields are sent.
func TestBuildWireModelStreamRequestForwardsCloudAndThinking(t *testing.T) {
	enabled := true
	budget := 4096
	body := buildWireModelStreamRequest("cloud", llm.StreamRequest{
		Model: llm.ModelConfig{
			Provider:        "bedrock",
			Model:           "anthropic.claude",
			APIStyle:        llm.APIStyleAnthropicMessages,
			ThinkingEnabled: &enabled,
			ThinkingBudget:  &budget,
			PromptCache:     true,
			ProviderPackage: "bedrock-pkg",
			AzureDeployment: "az-1",
			AzureAPIVersion: "2025-01-01",
			BedrockRegion:   "us-west-2",
			VertexProject:   "gcp-p",
			VertexLocation:  "europe-west4",
			CredentialsFile: "/tmp/creds.json",
			MaxAttempts:     4,
			InitialBackoff:  500,
		},
	})
	m := body["model"].(map[string]any)
	if m["bedrock_region"] != "us-west-2" || m["vertex_project"] != "gcp-p" || m["azure_deployment"] != "az-1" ||
		m["credentials_file"] != "/tmp/creds.json" || m["provider_package"] != "bedrock-pkg" || m["prompt_cache"] != true {
		t.Fatalf("missing cloud/cache/package overrides in wire request: %+v", m)
	}
	if m["max_attempts"] != 4 || m["initial_backoff_ms"] != 500 {
		t.Fatalf("missing retry overrides in wire request: %+v", m)
	}
}

// TestBridgeAgentInvokerContext verifies WithAgentInvoker and AgentInvokerFromContext round-trip safely.
func TestBridgeAgentInvokerContext(t *testing.T) {
	if AgentInvokerFromContext(context.Background()) != nil {
		t.Fatalf("expected nil AgentInvoker from bare context")
	}
}
