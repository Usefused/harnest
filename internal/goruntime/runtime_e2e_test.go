// Package goruntime assembles the native Go runtime (store, MCP, skills, tools, loops, graphs, and HTTP server) from agent-ir.
package goruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestE2EFullRuntimeOverRealTCP exercises the full compiled Fused Go runtime over a real TCP socket.
func TestE2EFullRuntimeOverRealTCP(t *testing.T) {
	tmp := t.TempDir()
	writeE2ESkillBundle(t, tmp)

	// Start real HTTP SSE mock LLM servers for all 4 upstream provider protocols.
	respLLM := newE2EResponsesLLM(t)
	defer respLLM.Close()
	chatLLM := newE2EChatLLM(t)
	defer chatLLM.Close()
	anthLLM := newE2EAnthropicLLM(t)
	defer anthLLM.Close()
	gemLLM := newE2EGeminiLLM(t)
	defer gemLLM.Close()

	// Start real HTTP MCP server and spawn real stdio MCP subprocess via TestHelperE2EStdioMCP.
	httpMCP := newE2EHTTPMCPServer(t)
	defer httpMCP.Close()

	doc := buildE2EDocument(t, respLLM.URL, chatLLM.URL, anthLLM.URL, gemLLM.URL, httpMCP.URL, true, true)
	rt, err := Build(context.Background(), doc, tmp, BuildOptions{
		NativeGoTools: buildE2ENativeTools(),
	})
	if err != nil {
		t.Fatalf("goruntime.Build failed: %v", err)
	}
	defer rt.Close()

	baseURL, shutdown := startRealTCPServer(t, rt.Handler)
	defer shutdown()
	hc := &http.Client{}

	assertE2ECoreEndpoints(t, hc, baseURL)
	assertE2EGraphSuspendResumeAndStreaming(t, hc, baseURL)
	assertE2EAllProviderStreams(t, tmp, doc, rt, hc, baseURL)
	assertE2EOptInAndDisabledProtocols(t, tmp, hc, baseURL, respLLM.URL)
}

// writeE2ESkillBundle creates an on-disk SKILL.md and auxiliary resource file for load_skill E2E checks.
func writeE2ESkillBundle(t *testing.T, dir string) {
	t.Helper()
	skillDir := filepath.Join(dir, "skills", "incident")
	if err := os.MkdirAll(filepath.Join(skillDir, "refs"), 0o755); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	md := "---\nname: incident\ndescription: Handle outages\n---\n\nAlways inspect refs/checklist.txt before finalizing.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "refs", "checklist.txt"), []byte("CHECKLIST_VERIFIED"), 0o644); err != nil {
		t.Fatalf("write checklist: %v", err)
	}
}

// buildE2ENativeTools creates the Go unit and approval-gated tool executors used in E2E tests.
func buildE2ENativeTools() map[string]contract.ToolExecutor {
	return map[string]contract.ToolExecutor{
		"preflight_unit": funcTool(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
			return contract.ToolCallResult{
				Output: map[string]any{
					"state_delta": map[string]any{"preflight": "ok", "input_seen": call.Input["input"]},
					"route":       "proceed",
				},
			}, nil
		}),
		"approve_action": funcTool(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
			return contract.ToolCallResult{Output: fmt.Sprintf("approved:%v", call.Input["ticket"])}, nil
		}),
	}
}

// buildE2EDocument constructs a multi-node Graph IR document wiring skills, HTTP/stdio MCP, subagent, and approval.
func buildE2EDocument(t *testing.T, respURL, chatURL, anthURL, gemURL, mcpURL string, a2a, agui bool) *agentir.Document {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	always := agentir.StringApproval("always")
	routeProceed := "proceed"
	desc := "E2E Fused Agent"
	instr := "Coordinate triage using skills, MCP tools, subagent, and structured JSON output."
	subInstr := "Return specialist check using Gemini."

	return &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "e2e_fused", Description: &desc},
		Entrypoint: agentir.Entrypoint{Kind: "graph", ID: "workflow"},
		Models: map[string]agentir.ModelSpec{
			"responses_model": {Provider: "openai", Model: "gpt-4.1", BaseURL: &respURL, APIStyle: "responses"},
			"chat_model":      {Provider: "openai", Model: "gpt-4o", BaseURL: &chatURL, APIStyle: "chat_completions"},
			"anthropic_model": {Provider: "anthropic", Model: "claude-sonnet", BaseURL: &anthURL, APIStyle: "anthropic_messages"},
			"gemini_model":    {Provider: "gemini", Model: "gemini-2.5-flash", BaseURL: &gemURL, APIStyle: "gemini"},
		},
		Agents: map[string]agentir.AgentSpec{
			"coordinator": {
				Name:        "coordinator",
				Model:       "responses_model",
				Instruction: &agentir.InstructionSpec{Inline: &instr},
				Tools:       []string{"approve_action"},
				MCP:         []string{"http_mcp", "stdio_mcp"},
				Skills:      []string{"incident"},
				Subagents:   []string{"specialist"},
				OutputSchema: map[string]any{
					"type":     "object",
					"required": []string{"status", "summary"},
					"properties": map[string]any{
						"status":  map[string]any{"type": "string", "enum": []any{"resolved"}},
						"summary": map[string]any{"type": "string"},
					},
				},
			},
			"specialist": {
				Name:        "specialist",
				Model:       "gemini_model",
				Instruction: &agentir.InstructionSpec{Inline: &subInstr},
			},
			"chat_agent":      {Name: "chat_agent", Model: "chat_model"},
			"anthropic_agent": {Name: "anthropic_agent", Model: "anthropic_model"},
		},
		Graphs: map[string]agentir.GraphSpec{
			"workflow": {
				Name: "workflow",
				Nodes: map[string]agentir.GraphNodeSpec{
					"preflight": {Kind: "unit", Ref: strPtr("preflight_unit")},
					"triage":    {Kind: "agent", Ref: strPtr("coordinator")},
					"done_join": {Kind: "join"},
				},
				Edges: []agentir.GraphEdgeSpec{
					{Source: "START", Target: "preflight"},
					{Source: "preflight", Target: "triage", Route: &routeProceed},
					{Source: "triage", Target: "done_join"},
					{Source: "done_join", Target: "END"},
				},
			},
		},
		Tools: map[string]agentir.ToolSpec{
			"preflight_unit": {Name: "preflight_unit", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
			"approve_action": {
				Name:    "approve_action",
				Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"},
				Options: &agentir.ToolOptionsSpec{Approval: always, Durable: true},
			},
		},
		MCPServers: map[string]agentir.MCPServerSpec{
			"http_mcp": {
				Transport:  "streamable_http",
				URL:        &mcpURL,
				AllowTools: []string{"kb_lookup", "blocked_tool"},
				DenyTools:  []string{"blocked_tool"},
			},
			"stdio_mcp": {
				Transport: "stdio",
				Command:   []string{exe, "-test.run=TestHelperE2EStdioMCP"},
				Env:       map[string]string{"GO_WANT_E2E_STDIO_MCP": "1"},
			},
		},
		Skills: map[string]agentir.SkillSpec{
			"incident": {
				Name:        "incident",
				Description: "Incident response runbook",
				Path:        "skills/incident",
				Resources:   []string{"refs/checklist.txt"},
			},
		},
		Runtime: agentir.RuntimeSpec{
			Server:    agentir.ServerRuntimeSpec{A2A: a2a, AGUI: agui},
			AgentCard: buildE2EAgentCard(a2a),
			Telemetry: agentir.TelemetryRuntimeSpec{Enabled: true},
			Python:    agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}
}

// buildE2EAgentCard returns a card declaring JSONRPC at /a2a when A2A is enabled.
func buildE2EAgentCard(a2a bool) map[string]any {
	// Return nil card when A2A protocol serving is disabled.
	if !a2a {
		return nil
	}
	return map[string]any{
		"version": "1.0.0",
		"supportedInterfaces": []map[string]any{{
			"url":             "http://127.0.0.1:1907/a2a",
			"protocolBinding": "JSONRPC",
			"protocolVersion": "1.0",
		}},
	}
}

// startRealTCPServer binds a real ephemeral localhost TCP listener and serves handler until shutdown.
func startRealTCPServer(t *testing.T, handler http.Handler) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() {
		_ = srv.Serve(ln)
	}()
	return "http://" + ln.Addr().String(), func() {
		_ = srv.Shutdown(context.Background())
		_ = ln.Close()
	}
}

// assertE2ECoreEndpoints verifies /healthz, /agent, and /sessions over real TCP HTTP.
func assertE2ECoreEndpoints(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	resp, err := hc.Get(baseURL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz failed: %v", err)
	}
	_ = resp.Body.Close()

	agentResp, err := hc.Get(baseURL + "/agent")
	if err != nil || agentResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /agent failed: %v", err)
	}
	defer agentResp.Body.Close()
	var info map[string]any
	_ = json.NewDecoder(agentResp.Body).Decode(&info)
	if info["id"] != "e2e_fused" {
		t.Fatalf("unexpected /agent id: %+v", info)
	}

	sessRes := doE2EJSON(t, hc, http.MethodPost, baseURL+"/sessions", map[string]any{"id": "e2e-sess", "state": map[string]any{"env": "prod"}}, http.StatusCreated)
	if sessRes["id"] != "e2e-sess" {
		t.Fatalf("unexpected session response: %+v", sessRes)
	}
}

// assertE2EGraphSuspendResumeAndStreaming runs the full Graph -> Skill -> HTTP/Stdio MCP -> Subagent -> Approval Suspend -> HTTP Resume -> Structured Output flow.
func assertE2EGraphSuspendResumeAndStreaming(t *testing.T, hc *http.Client, baseURL string) {
	t.Helper()
	// Step 1: stream /responses over SSE until approval suspension.
	sseText := postE2ESSE(t, hc, baseURL+"/responses", map[string]any{
		"sessionId": "e2e-sess",
		"input":     "Triage outage #99",
		"stream":    true,
	})
	if !strings.Contains(sseText, "response.tool_call") || !strings.Contains(sseText, "approval.requested") || !strings.Contains(sseText, "requires_action") {
		t.Fatalf("expected tool calls and approval.requested in SSE stream, got:\n%s", sseText)
	}
	contID := extractContinuationFromSSE(t, sseText)

	// Step 2: resume via POST /approvals/{id} with v0.5.1 {"decision": "approve"} and verify structured output and session state.
	resumed := doE2EJSON(t, hc, http.MethodPost, baseURL+"/approvals/"+contID, map[string]any{"decision": "approve"}, http.StatusOK)
	// Require completed status after human approval resume.
	if resumed["status"] != "completed" {
		t.Fatalf("expected completed after approval resume, got: %+v", resumed)
	}
	resultMap, _ := resumed["result"].(map[string]any)
	// Support both direct structured output and Join branch-keyed maps emitted by graph joins.
	triageMap, ok := resultMap["triage"].(map[string]any)
	if !ok {
		triageMap = resultMap
	}
	// Require schema-validated structured output status="resolved".
	if triageMap["status"] != "resolved" {
		t.Fatalf("expected validated structured output status=resolved, got: %+v", resumed)
	}
	sessAfter := doE2EJSON(t, hc, http.MethodGet, baseURL+"/sessions/e2e-sess", nil, http.StatusOK)
	sessState, _ := sessAfter["state"].(map[string]any)
	// Confirm preflight stateDelta propagated through graph join into persisted session state.
	if sessState["preflight"] != "ok" {
		t.Fatalf("expected preflight stateDelta persisted into session state, got: %+v", sessAfter)
	}

	// Step 3: verify synchronous JSON /responses also succeeds cleanly.
	syncRes := doE2EJSON(t, hc, http.MethodPost, baseURL+"/responses", map[string]any{
		"sessionId": "e2e-sess-sync",
		"input":     "Quick check",
		"stream":    false,
	}, http.StatusOK)
	if syncRes["status"] != "requires_action" {
		t.Fatalf("expected sync requires_action before approval, got: %+v", syncRes)
	}
}

// assertE2EAllProviderStreams verifies OpenAI Chat Completions and Anthropic Messages agents also stream cleanly via the built Runtime.
func assertE2EAllProviderStreams(t *testing.T, _ string, _ *agentir.Document, rt *Runtime, _ *http.Client, _ string) {
	t.Helper()
	for _, agentID := range []string{"chat_agent", "anthropic_agent"} {
		res, err := rt.Agents[agentID].Run(context.Background(), contract.RunRequest{
			RunID:     "run-" + agentID,
			SessionID: "sess-" + agentID,
			Input:     "hello",
		}, nil)
		if err != nil || res.Status != contract.StatusDone || res.Text == "" {
			t.Fatalf("agent %s failed: %+v err=%v", agentID, res, err)
		}
	}
}

// assertE2EOptInAndDisabledProtocols verifies A2A + AG-UI succeed when enabled and return 404 when disabled.
func assertE2EOptInAndDisabledProtocols(t *testing.T, tmp string, hc *http.Client, enabledBaseURL, respLLMURL string) {
	t.Helper()
	assertE2EOptInProtocols(t, hc, enabledBaseURL)
	assertE2EDisabledProtocols(t, tmp, hc, respLLMURL)
}

// assertE2EOptInProtocols exercises enabled A2A and AG-UI endpoints over real TCP HTTP.
func assertE2EOptInProtocols(t *testing.T, hc *http.Client, enabledBaseURL string) {
	t.Helper()
	cardResp, err := hc.Get(enabledBaseURL + "/.well-known/agent-card.json")
	if err != nil || cardResp.StatusCode != http.StatusOK {
		t.Fatalf("GET agent-card failed: %v", err)
	}
	_ = cardResp.Body.Close()

	a2aOut := doE2EJSON(t, hc, http.MethodPost, enabledBaseURL+"/a2a", map[string]any{
		"jsonrpc": "2.0",
		"id":      "a1",
		"method":  "message/send",
		"params":  map[string]any{"message": map[string]any{"parts": []map[string]any{{"text": "hi a2a"}}}},
	}, http.StatusOK)
	if a2aOut["result"] == nil {
		t.Fatalf("expected A2A result envelope: %+v", a2aOut)
	}

	aguiSSE := postE2ESSE(t, hc, enabledBaseURL+"/agui", map[string]any{
		"threadId": "agui-t1",
		"runId":    "agui-r1",
		"messages": []map[string]any{{"role": "user", "content": "hi agui"}},
	})
	if !strings.Contains(aguiSSE, "RUN_STARTED") || !strings.Contains(aguiSSE, "RUN_FINISHED") {
		t.Fatalf("unexpected AG-UI SSE output: %s", aguiSSE)
	}
}

// assertE2EDisabledProtocols confirms A2A and AG-UI return 404 when not opted in.
func assertE2EDisabledProtocols(t *testing.T, tmp string, hc *http.Client, respLLMURL string) {
	t.Helper()
	disabledDoc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "disabled_proto"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4.1", BaseURL: &respLLMURL, APIStyle: "responses"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "m"}},
		Runtime:    agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}
	disabledRT, err := Build(context.Background(), disabledDoc, tmp, BuildOptions{})
	if err != nil {
		t.Fatalf("Build disabled runtime: %v", err)
	}
	defer disabledRT.Close()
	disabledURL, stopDisabled := startRealTCPServer(t, disabledRT.Handler)
	defer stopDisabled()

	assertGetOrPost404(t, hc, http.MethodGet, disabledURL+"/.well-known/agent-card.json", nil)
	assertGetOrPost404(t, hc, http.MethodPost, disabledURL+"/agui", strings.NewReader(`{"input":"hi"}`))
}

// assertGetOrPost404 verifies an endpoint responds with HTTP 404.
func assertGetOrPost404(t *testing.T, hc *http.Client, method, url string, body io.Reader) {
	t.Helper()
	req, _ := http.NewRequest(method, url, body)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for %s %s, got %d", method, url, resp.StatusCode)
	}
}

// newE2EResponsesLLM scripts an OpenAI Responses SSE server exercising load_skill, HTTP MCP, stdio MCP, subagent, approval, and structured JSON output.
func newE2EResponsesLLM(t *testing.T) *httptest.Server {
	t.Helper()
	var step atomic.Int32
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "text/event-stream")
		// Step based on last tool message or monotonic sequence per session.
		rawReq, _ := json.Marshal(req)
		s := string(rawReq)
		writeE2EResponsesStep(w, s, step.Add(1))
	}))
}

// writeE2EResponsesStep emits deterministic OpenAI Responses SSE frames based on conversation state.
func writeE2EResponsesStep(w http.ResponseWriter, reqJSON string, _ int32) {
	switch {
	case !strings.Contains(reqJSON, `"c_skill"`):
		emitResponsesToolSSE(w, "fc1", "c_skill", "load_skill", `{"skill_name":"incident","resource":"refs/checklist.txt"}`)
	case !strings.Contains(reqJSON, `"c_hmcp"`):
		emitResponsesToolSSE(w, "fc2", "c_hmcp", "kb_lookup", `{"q":"auth"}`)
	case !strings.Contains(reqJSON, `"c_smcp"`):
		emitResponsesToolSSE(w, "fc3", "c_smcp", "stdio_ping", `{}`)
	case !strings.Contains(reqJSON, `"c_sub"`):
		emitResponsesToolSSE(w, "fc4", "c_sub", "specialist", `{"input":"verify db"}`)
	case !strings.Contains(reqJSON, `"c_apr"`):
		emitResponsesToolSSE(w, "fc5", "c_apr", "approve_action", `{"ticket":"99"}`)
	default:
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"{\\\"status\\\":\\\"resolved\\\",\\\"summary\\\":\\\"all checks passed\\\"}\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":20,\"output_tokens\":10}}}\n\n")
	}
}

// emitResponsesToolSSE writes OpenAI Responses SSE frames for one tool call.
func emitResponsesToolSSE(w http.ResponseWriter, itemID, callID, name, args string) {
	_, _ = fmt.Fprintf(w, "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":%q,\"type\":\"function_call\",\"call_id\":%q,\"name\":%q}}\n\n", itemID, callID, name)
	_, _ = fmt.Fprintf(w, "event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":%q,\"arguments\":%q}\n\n", itemID, args)
	_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n")
}

// newE2EChatLLM serves OpenAI Chat Completions SSE frames for E2E verification.
func newE2EChatLLM(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"chat ok\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

// newE2EAnthropicLLM serves Anthropic Messages SSE frames for E2E verification.
func newE2EAnthropicLLM(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"anthropic ok\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":2}}\n\n")
	}))
}

// newE2EGeminiLLM serves Gemini streamGenerateContent SSE frames for E2E verification.
func newE2EGeminiLLM(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"gemini specialist ok\"}]}}]}\n\n")
	}))
}

// newE2EHTTPMCPServer serves a real HTTP MCP JSON-RPC 2.0 server with filtered and allowed tools.
func newE2EHTTPMCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2024-11-05"}})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"tools": []map[string]any{
					{"name": "kb_lookup", "description": "Lookup KB"},
					{"name": "blocked_tool", "description": "Denied by filter"},
				},
			}})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": "kb:auth_ok"}},
			}})
		}
	}))
}

// TestHelperE2EStdioMCP acts as a real spawned stdio MCP subprocess when GO_WANT_E2E_STDIO_MCP=1.
func TestHelperE2EStdioMCP(t *testing.T) {
	if os.Getenv("GO_WANT_E2E_STDIO_MCP") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal([]byte(line), &req)
		if req.ID == nil {
			continue
		}
		var res any
		switch req.Method {
		case "initialize":
			res = map[string]any{"protocolVersion": "2024-11-05"}
		case "tools/list":
			res = map[string]any{"tools": []map[string]any{{"name": "stdio_ping", "description": "Stdio health check"}}}
		default:
			res = map[string]any{"content": []map[string]any{{"type": "text", "text": "stdio_pong"}}}
		}
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		fmt.Println(string(raw))
	}
	os.Exit(0)
}

// doE2EJSON executes a real HTTP JSON request and asserts expected HTTP status code.
func doE2EJSON(t *testing.T, hc *http.Client, method, url string, body any, wantStatus int) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, url, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s %s status=%d want=%d body=%s", method, url, resp.StatusCode, wantStatus, b)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

// postE2ESSE executes a real HTTP POST expecting text/event-stream and returns the full SSE body.
func postE2ESSE(t *testing.T, hc *http.Client, url string, body any) string {
	t.Helper()
	raw, _ := json.Marshal(body)
	resp, err := hc.Post(url, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST SSE %s: %v", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST SSE %s status=%d", url, resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// extractContinuationFromSSE parses the approval ID emitted by approval.requested in a v0.5.1 SSE stream.
func extractContinuationFromSSE(t *testing.T, sseBody string) string {
	t.Helper()
	for _, line := range strings.Split(sseBody, "\n") {
		// Inspect only SSE JSON data payloads.
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		// Skip lines that do not decode into a JSON object.
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			continue
		}
		// Extract nested approval.id from v0.5.1 approval.requested frames.
		if apr, ok := ev["approval"].(map[string]any); ok {
			if cid, ok := apr["id"].(string); ok && cid != "" {
				return cid
			}
		}
	}
	t.Fatalf("missing approval.id in SSE stream:\n%s", sseBody)
	return ""
}

// strPtr returns a pointer to a literal string for IR construction.
func strPtr(s string) *string {
	return &s
}
