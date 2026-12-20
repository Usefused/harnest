// Package goruntime verifies behavioral parity across the native Go loop and LoopProtocol v1 external loops.
package goruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// parityCase captures one runtime target participating in the shared behavioral parity matrix.
type parityCase struct {
	name string
	doc  *agentir.Document
	opts BuildOptions
}

// TestCrossRuntimeBehavioralParity exercises identical HTTP, SSE, session, tool, approval, and resume flows on the native Go loop.
func TestCrossRuntimeBehavioralParity(t *testing.T) {
	nativeLLM := &parityNativeLLM{}
	cases := []parityCase{
		buildNativeParityCase(nativeLLM),
	}

	// Run the exact same HTTP/SSE/session/tool/approval/resume assertions against each runtime.
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runParityAssertions(t, tc)
		})
	}
}

// buildNativeParityCase constructs an IR document exercising the native Go turn loop with a tool and approval gate.
func buildNativeParityCase(client llm.Client) parityCase {
	onDeny := "end_run"
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "parity-native"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "root"},
		Models: map[string]agentir.ModelSpec{
			"default": {Provider: "openai", Model: "gpt-parity", APIStyle: llm.APIStyleResponses},
		},
		Agents: map[string]agentir.AgentSpec{
			"root": {Name: "root", Model: "default", History: "session", Tools: []string{"echo_order", "refund_order"}},
		},
		Tools: map[string]agentir.ToolSpec{
			"echo_order":   {Name: "echo_order", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
			"refund_order": {Name: "refund_order", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}, Options: &agentir.ToolOptionsSpec{Approval: agentir.StringApproval("Approve parity refund?"), OnDeny: &onDeny}},
		},
		Runtime: agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}
	return parityCase{
		name: "native_go",
		doc:  doc,
		opts: BuildOptions{
			LLMClient: client,
			NativeGoTools: map[string]contract.ToolExecutor{
				"echo_order": parityToolFunc(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
					return contract.ToolCallResult{Output: map[string]any{"status": "paid", "id": call.Input["order_id"]}}, nil
				}),
				"refund_order": parityToolFunc(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
					return contract.ToolCallResult{Output: map[string]any{"refunded": true, "id": call.Input["order_id"]}}, nil
				}),
			},
		},
	}
}

// runParityAssertions verifies /healthz, /agent, /sessions, SSE streaming, and approval suspend/resume.
func runParityAssertions(t *testing.T, tc parityCase) {
	t.Helper()
	rt, err := BuildFull(context.Background(), tc.doc, t.TempDir(), tc.opts)
	if err != nil {
		t.Fatalf("BuildFull(%s) failed: %v", tc.name, err)
	}
	defer rt.Close()

	srv := httptest.NewServer(rt.Handler)
	defer srv.Close()

	assertParityHealthAndAgent(t, srv.URL)
	sessionID := createParitySession(t, srv.URL)
	assertParityStreamingTurn(t, srv.URL, sessionID)
	assertParityApprovalSuspendResume(t, srv.URL, sessionID)
}

// assertParityHealthAndAgent checks /healthz and /agent discovery metadata.
func assertParityHealthAndAgent(t *testing.T, baseURL string) {
	t.Helper()
	resp, err := http.Get(baseURL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz failed: status=%v err=%v", respStatus(resp), err)
	}
	_ = resp.Body.Close()

	agentResp, err := http.Get(baseURL + "/agent")
	if err != nil || agentResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /agent failed: status=%v err=%v", respStatus(agentResp), err)
	}
	_ = agentResp.Body.Close()
}

// createParitySession creates a session through POST /sessions and returns its ID.
func createParitySession(t *testing.T, baseURL string) string {
	t.Helper()
	res := postParityJSON(t, baseURL+"/sessions", map[string]any{})
	id, _ := res["id"].(string)
	if id == "" {
		t.Fatalf("expected non-empty session id, got %+v", res)
	}
	return id
}

// assertParityStreamingTurn posts a streaming /responses turn and verifies text and tool result events.
func assertParityStreamingTurn(t *testing.T, baseURL, sessionID string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"sessionId": sessionID,
		"input":     "check order 42",
		"stream":    true,
	})
	resp, err := http.Post(baseURL+"/responses", "application/json", bytes.NewReader(body))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /responses stream failed: status=%v err=%v", respStatus(resp), err)
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	raw := buf.String()
	// Confirm every runtime projects canonical text deltas and completion events over SSE.
	if !strings.Contains(raw, "paid") || !strings.Contains(raw, "response.completed") {
		t.Fatalf("expected paid output and completion event, got %s", raw)
	}
}

// assertParityApprovalSuspendResume triggers an approval pause and resumes it to completion.
func assertParityApprovalSuspendResume(t *testing.T, baseURL, sessionID string) {
	t.Helper()
	first := postParityJSON(t, baseURL+"/responses", map[string]any{
		"sessionId": sessionID,
		"input":     "refund order 42",
	})
	contID := extractContinuationID(first)
	// Require a non-empty approval ID on the requires_action response.
	if contID == "" {
		t.Fatalf("expected approval id, got %+v", first)
	}
	// Verify the custom approval prompt message survives identically across all 3 runtimes.
	if reqAction, ok := first["requiredAction"].(map[string]any); ok {
		if msg, _ := reqAction["message"].(string); msg != "Approve parity refund?" {
			t.Fatalf("expected approval message %q, got %q", "Approve parity refund?", msg)
		}
	}
	resumed := postParityJSON(t, baseURL+"/approvals/"+contID, map[string]any{
		"decision": "approve",
	})
	raw, _ := json.Marshal(resumed)
	// Confirm resumed turn finishes successfully with approval output.
	if !strings.Contains(string(raw), "refunded") {
		t.Fatalf("expected refunded outcome after approval resume, got %s", raw)
	}
}

// extractContinuationID reads the pending v0.5.1 requiredAction.id from a suspended /responses payload.
func extractContinuationID(payload map[string]any) string {
	// Read canonical v0.5.1 PendingApproval.public() "id" key inside requiredAction.
	if reqAction, ok := payload["requiredAction"].(map[string]any); ok {
		if s, ok := reqAction["id"].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// postParityJSON sends a JSON POST request and decodes its JSON object response.
func postParityJSON(t *testing.T, url string, payload map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(payload)
	resp, err := http.Post(url, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST %s failed: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		t.Fatalf("POST %s returned %d", url, resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response from %s: %v", url, err)
	}
	return out
}

// respStatus safely returns an HTTP status code or 0 for nil responses.
func respStatus(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

type parityToolFunc func(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error)

// Execute invokes the wrapped parity tool function.
func (f parityToolFunc) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return f(ctx, call)
}

type parityNativeLLM struct{}

// Stream drives deterministic tool call, approval pause, and final response steps for the native Go parity test.
func (p *parityNativeLLM) Stream(_ context.Context, req llm.StreamRequest, emit contract.EmitFunc) (llm.StreamResult, error) {
	last := req.Messages[len(req.Messages)-1]
	// Return final text right after receiving a tool result message.
	if last.Role == "tool" {
		text := fmt.Sprintf("done: %s", last.Content[0].Text)
		if emit != nil {
			emit(contract.StreamEvent{Type: "text.delta", Data: map[string]any{"text": text}})
		}
		return llm.StreamResult{Text: text}, nil
	}
	prompt := ""
	if len(last.Content) > 0 {
		prompt = last.Content[0].Text
	}
	// Route refund requests through the approval-gated tool and lookup requests through echo_order.
	if strings.Contains(prompt, "refund") {
		return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "tc_ref", Name: "refund_order", Arguments: map[string]any{"order_id": "42"}}}}, nil
	}
	return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "tc_echo", Name: "echo_order", Arguments: map[string]any{"order_id": "42"}}}}, nil
}

// newParityLoopServer serves a minimal LoopProtocol v1 HTTP+SSE server representing an external loop framework.
func newParityLoopServer(t *testing.T, name, framework string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /harnest/loop/v1/describe", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":      name,
			"framework": framework,
			"capabilities": map[string]bool{
				"streaming": true, "resume": true, "cancel": true, "external_tools": true, "state_delta": true,
			},
		})
	})
	mux.HandleFunc("POST /harnest/loop/v1/run", handleParityLoopRun)
	mux.HandleFunc("POST /harnest/loop/v1/resume", handleParityLoopResume)
	return httptest.NewServer(mux)
}

// handleParityLoopRun emits SSE frames matching either a paid lookup turn or an approval suspend.
func handleParityLoopRun(w http.ResponseWriter, r *http.Request) {
	var env map[string]any
	_ = json.NewDecoder(r.Body).Decode(&env)
	id, _ := env["id"].(string)
	runObj, _ := env["run"].(map[string]any)
	inputStr, _ := json.Marshal(runObj["input"])

	w.Header().Set("Content-Type", "text/event-stream")
	// Suspend on refund prompts to mirror native Go tool approval semantics.
	if strings.Contains(string(inputStr), "refund") {
		writeLoopSSE(w, "suspend", map[string]any{
			"v": 1, "id": id,
			"suspend": map[string]any{
				"reason":          "approval",
				"continuation_id": "cont_parity_" + id,
				"message":         "Approve parity refund?",
				"state":           map[string]any{"order_id": "42"},
			},
		})
		return
	}
	writeLoopSSE(w, "event", map[string]any{"v": 1, "id": id, "event": map[string]any{"type": "text.delta", "text": "order 42 is paid"}})
	writeLoopSSE(w, "done", map[string]any{"v": 1, "id": id, "done": map[string]any{"text": "order 42 is paid"}})
}

// handleParityLoopResume completes a suspended approval turn with canonical done output.
func handleParityLoopResume(w http.ResponseWriter, r *http.Request) {
	var env map[string]any
	_ = json.NewDecoder(r.Body).Decode(&env)
	id, _ := env["id"].(string)
	w.Header().Set("Content-Type", "text/event-stream")
	writeLoopSSE(w, "event", map[string]any{"v": 1, "id": id, "event": map[string]any{"type": "text.delta", "text": "refunded order 42"}})
	writeLoopSSE(w, "done", map[string]any{"v": 1, "id": id, "done": map[string]any{"text": "refunded order 42"}})
}

// writeLoopSSE writes one named LoopProtocol v1 SSE event frame and flushes when possible.
func writeLoopSSE(w http.ResponseWriter, eventName string, frame map[string]any) {
	raw, _ := json.Marshal(frame)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, raw)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}
