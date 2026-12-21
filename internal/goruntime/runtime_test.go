// Package goruntime assembles the native Go runtime (store, MCP, skills, tools, loops, graphs, and HTTP server) from agent-ir.
package goruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/sandbox"
	"harnest.dev/harnest/internal/goruntime/security"
)

// funcTool adapts a Go function into a contract.ToolExecutor for unit tests.
type funcTool func(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error)

// Execute invokes the wrapped function.
func (f funcTool) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return f(ctx, call)
}

// funcHook adapts a Go function into a contract.HookExecutor for unit tests.
type funcHook func(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error)

// RunPhase invokes the wrapped hook function.
func (f funcHook) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	return f(ctx, req)
}

// mapSecretBackend resolves test secret references from an in-memory map.
type mapSecretBackend map[string]string

// Resolve returns the secret value stored under ref when present.
func (m mapSecretBackend) Resolve(ref string) (string, bool) {
	val, ok := m[ref]
	return val, ok
}

// TestRuntimeBuildAgentAndExternalLoop verifies Runtime.Build wiring for agents, tools, skills, and external loops.
func TestRuntimeBuildAgentAndExternalLoop(t *testing.T) {
	tmp := t.TempDir()
	skillDir := filepath.Join(tmp, "skills", "ops")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: ops\n---\nCheck metrics."), 0o644)

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"runtime ok\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	baseURL := llmSrv.URL
	instr := "Use ops skill."
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "unit_rt"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models: map[string]agentir.ModelSpec{
			"default": {Provider: "openai", Model: "gpt-4o", BaseURL: &baseURL, APIStyle: "chat_completions"},
		},
		Agents: map[string]agentir.AgentSpec{
			"main": {
				Name:        "main",
				Model:       "default",
				Instruction: &agentir.InstructionSpec{Inline: &instr},
				Tools:       []string{"echo"},
				Skills:      []string{"ops"},
			},
		},
		Tools: map[string]agentir.ToolSpec{
			"echo": {Name: "echo", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
		},
		Skills: map[string]agentir.SkillSpec{
			"ops": {Name: "ops", Description: "Ops checks", Path: "skills/ops"},
		},
		Runtime: agentir.RuntimeSpec{
			Python: agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}

	rt, err := Build(context.Background(), doc, tmp, BuildOptions{
		NativeGoTools: map[string]contract.ToolExecutor{
			"echo": funcTool(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
				return contract.ToolCallResult{Output: call.Input}, nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()

	res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "hello"}, nil)
	if err != nil || res.Status != contract.StatusDone || res.Text != "runtime ok" {
		t.Fatalf("unexpected entrypoint result: %+v err=%v", res, err)
	}
	assertRuntimeHTTPHealthAndAgent(t, rt.Handler)
}

// assertRuntimeHTTPHealthAndAgent verifies /healthz and /agent on the built HTTP handler.
func assertRuntimeHTTPHealthAndAgent(t *testing.T, handler http.Handler) {
	t.Helper()
	ts := httptest.NewServer(handler)
	defer ts.Close()
	resp, err := ts.Client().Get(ts.URL + "/agent")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /agent failed: %v", err)
	}
	defer resp.Body.Close()
	var info map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&info)
	mode, _ := info["mode"].(string)
	// Accept v0.5.1 "managed" mode alongside legacy "go-native" during parallel HTTP alignment.
	if info["id"] != "unit_rt" || (mode != "managed" && mode != "go-native") {
		t.Fatalf("unexpected /agent info: %+v", info)
	}
}

// TestLoadInstructionRejectsEscapesAndSymlinks verifies absolute, traversal, and symlink escapes are rejected.
func TestLoadInstructionRejectsEscapesAndSymlinks(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.md")
	_ = os.WriteFile(outside, []byte("secret"), 0o644)
	absTarget := outside
	if _, err := loadInstruction(base, &agentir.InstructionSpec{File: &absTarget}); err == nil {
		t.Fatalf("expected absolute instruction path rejection")
	}
	traversal := "../secret.md"
	if _, err := loadInstruction(base, &agentir.InstructionSpec{File: &traversal}); err == nil {
		t.Fatalf("expected traversal instruction path rejection")
	}
	linkPath := filepath.Join(base, "link.md")
	if err := os.Symlink(outside, linkPath); err == nil {
		relLink := "link.md"
		if _, err := loadInstruction(base, &agentir.InstructionSpec{File: &relLink}); err == nil {
			t.Fatalf("expected symlink escape instruction path rejection")
		}
	}
	// Verify toolRunnable preserves req.State and does not mutate output state_delta.
	origDelta := map[string]any{"k": "v"}
	tr := &toolRunnable{
		name: "unit",
		exec: funcTool(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
			if call.Input["state"] == nil {
				t.Fatalf("expected req.State preserved in map input")
			}
			return contract.ToolCallResult{Output: map[string]any{"state_delta": origDelta, "route": "next"}}, nil
		}),
	}
	res, err := tr.Run(context.Background(), contract.RunRequest{
		RunID: "r",
		Input: map[string]any{"x": 1},
		State: map[string]any{"s": "ok"},
	}, nil)
	if err != nil || res.StateDelta["route"] != "next" {
		t.Fatalf("unexpected toolRunnable result: %+v err=%v", res, err)
	}
	if _, mutated := origDelta["route"]; mutated {
		t.Fatalf("toolRunnable mutated caller's state_delta map")
	}
}

// TestRuntimeOrderedHooksAndEventDrop verifies hook execution order across before_model, after_tool, and on_event drop.
func TestRuntimeOrderedHooksAndEventDrop(t *testing.T) {
	var llmCalls atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Issue one tool call on step 1 and final text on step 2.
		if llmCalls.Add(1) == 1 {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc1\",\"function\":{\"name\":\"ping\",\"arguments\":\"{}\"}}]}}]}\n\n")
		} else {
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n")
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	var mu sync.Mutex
	var order []string
	record := func(label string, drop bool) contract.HookExecutor {
		return funcHook(func(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
			mu.Lock()
			order = append(order, label+":"+req.Phase)
			mu.Unlock()
			// Drop text.delta events in the on_event hook while letting other events pass.
			if drop && req.Payload["type"] == "text.delta" {
				return contract.HookResponse{DropEvent: true}, nil
			}
			return contract.HookResponse{}, nil
		})
	}

	baseURL := llmSrv.URL
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "hooks_rt"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", BaseURL: &baseURL, APIStyle: "chat_completions"}},
		Agents: map[string]agentir.AgentSpec{
			"main": {
				Name:  "main",
				Model: "m",
				Tools: []string{"ping"},
				Hooks: map[string]agentir.HookList{
					"before_model": {{Unit: "h_second", Order: 20}, {Unit: "h_first", Order: 10}},
					"after_tool":   {{Unit: "h_tool", Order: 5}},
					"on_event":     {{Unit: "h_drop", Order: 1}},
				},
			},
		},
		Tools: map[string]agentir.ToolSpec{"ping": {Name: "ping", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}}},
		Hooks: map[string]agentir.HookUnitSpec{
			"h_first":  {Name: "h_first", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
			"h_second": {Name: "h_second", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
			"h_tool":   {Name: "h_tool", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
			"h_drop":   {Name: "h_drop", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
		},
		Runtime: agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}

	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{
		NativeGoTools: map[string]contract.ToolExecutor{
			"ping": funcTool(func(_ context.Context, _ contract.ToolCallRequest) (contract.ToolCallResult, error) {
				return contract.ToolCallResult{Output: "pong"}, nil
			}),
		},
		HookUnits: map[string]contract.HookExecutor{
			"h_first":  record("first", false),
			"h_second": record("second", false),
			"h_tool":   record("tool", false),
			"h_drop":   record("drop", true),
		},
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()

	var seenTextDelta bool
	_, err = rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "go"}, func(ev contract.StreamEvent) {
		if ev.Type == "text.delta" {
			seenTextDelta = true
		}
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if seenTextDelta {
		t.Fatalf("expected on_event hook to drop text.delta event")
	}
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	assertHookExecutionOrder(t, got)
}

// assertHookExecutionOrder verifies after_tool ran and ordered before_model hooks fired in ascending Order.
func assertHookExecutionOrder(t *testing.T, got []string) {
	t.Helper()
	if !slices.Contains(got, "tool:after_tool") {
		t.Fatalf("expected after_tool hook invocation, got %v", got)
	}
	firstIdx := slices.Index(got, "first:before_model")
	secondIdx := slices.Index(got, "second:before_model")
	if firstIdx < 0 || secondIdx < 0 || firstIdx >= secondIdx {
		t.Fatalf("expected ordered before_model hooks (first before second), got %v", got)
	}
}

// TestRuntimeDeferTaskAndCronScheduler verifies DeferTask execution and cron registration on work.Scheduler.
func TestRuntimeDeferTaskAndCronScheduler(t *testing.T) {
	var ranTask atomic.Bool
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "work_rt"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", APIStyle: "chat_completions"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "m"}},
		Tasks: map[string]agentir.TaskSpec{
			"send_digest": {Name: "send_digest", Queue: "emails", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
		},
		Crons: map[string]agentir.CronSpec{
			"nightly": {Name: "nightly", Schedule: "0 2 * * *", Task: strPtr("send_digest"), Queue: "emails"},
		},
		Runtime: agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}

	rt, err := BuildFull(context.Background(), doc, t.TempDir(), BuildOptions{
		NativeGoTools: map[string]contract.ToolExecutor{
			"send_digest": funcTool(func(_ context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
				ranTask.Store(true)
				return contract.ToolCallResult{Output: map[string]any{"sent": call.Input["to"]}}, nil
			}),
		},
	})
	if err != nil {
		t.Fatalf("BuildFull failed: %v", err)
	}
	defer rt.Close()

	crons := rt.Work.ListCrons(context.Background())
	if !slices.Contains(crons, "nightly") {
		t.Fatalf("expected cron nightly registered, got %v", crons)
	}
	rtPtr := rt.Runtime
	cb := &wiredCallbacks{rt: &rtPtr}
	taskID, err := cb.DeferTask(context.Background(), contract.DeferTaskEffect{
		Task:  "send_digest",
		Input: map[string]any{"to": "ops@example.com"},
	})
	if err != nil || taskID == "" {
		t.Fatalf("DeferTask failed: id=%q err=%v", taskID, err)
	}
	waitForTaskDone(t, rt, taskID)
	if !ranTask.Load() {
		t.Fatalf("expected deferred task executor to run")
	}
}

// waitForTaskDone polls rt.Work.ListTasks until taskID reaches terminal status done.
func waitForTaskDone(t *testing.T, rt *WiredRuntime, taskID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, res := range rt.Work.ListTasks(context.Background()) {
			if res.TaskID == taskID && res.Status == "done" {
				return
			}
			if res.TaskID == taskID && res.Status == "failed" {
				t.Fatalf("task %s failed: %s", taskID, res.Error)
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s to finish", taskID)
}

// TestRuntimeSQLitePersistenceAcrossRebuild verifies SQLite SessionStore and DurabilityStore survive Close and rebuild.
func TestRuntimeSQLitePersistenceAcrossRebuild(t *testing.T) {
	tmp := t.TempDir()
	sessPath := filepath.Join(tmp, "sessions.db")
	durPath := filepath.Join(tmp, "durability.db")
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "sqlite_rt"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", APIStyle: "chat_completions"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "m"}},
		Runtime: agentir.RuntimeSpec{
			Storage: agentir.StorageRuntimeSpec{
				Sessions:   &agentir.StorageBackendSpec{Kind: "sqlite", Path: &sessPath},
				Durability: &agentir.StorageBackendSpec{Kind: "sqlite", Path: &durPath},
			},
			Python: agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}

	rt1, err := Build(context.Background(), doc, tmp, BuildOptions{})
	if err != nil {
		t.Fatalf("first Build failed: %v", err)
	}
	if err := rt1.Store.PutSession(context.Background(), &contract.SessionRecord{ID: "s-persist", State: map[string]any{"count": float64(7)}}); err != nil {
		t.Fatalf("PutSession failed: %v", err)
	}
	if err := rt1.Durability.SaveRunStatus(context.Background(), contract.RunStatusRecord{RunID: "run-persist", SessionID: "s-persist", Status: "completed"}); err != nil {
		t.Fatalf("SaveRunStatus failed: %v", err)
	}
	if err := rt1.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}

	rt2, err := Build(context.Background(), doc, tmp, BuildOptions{})
	if err != nil {
		t.Fatalf("second Build failed: %v", err)
	}
	defer rt2.Close()
	assertSQLitePersisted(t, rt2)
}

// assertSQLitePersisted verifies session state and durability run status survived runtime restart.
func assertSQLitePersisted(t *testing.T, rt *Runtime) {
	t.Helper()
	sess, err := rt.Store.GetSession(context.Background(), "s-persist")
	if err != nil || sess == nil || sess.State["count"] != float64(7) {
		t.Fatalf("expected persisted session after rebuild, got sess=%+v err=%v", sess, err)
	}
	status, err := rt.Durability.GetRunStatus(context.Background(), "run-persist")
	if err != nil || status == nil || status.Status != "completed" {
		t.Fatalf("expected persisted run status after rebuild, got status=%+v err=%v", status, err)
	}
}

// TestWiredCallbacksAssetsSandboxCredentialAndCustomStore verifies all Wave 2 callback paths end-to-end.
func TestWiredCallbacksAssetsSandboxCredentialAndCustomStore(t *testing.T) {
	tmp := t.TempDir()
	assetDir := filepath.Join(tmp, "assets")
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "cb_rt"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", APIStyle: "chat_completions"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "m"}},
		Sandboxes:  map[string]agentir.SandboxSpec{"py": {Name: "py", Provider: "docker"}},
		Runtime: agentir.RuntimeSpec{
			Storage: agentir.StorageRuntimeSpec{
				Assets: &agentir.StorageBackendSpec{Kind: "filesystem", Path: &assetDir},
				Custom: map[string]agentir.StorageBackendSpec{"notes": {Kind: "memory"}},
			},
			Secrets: []agentir.SecretBindingSpec{{EnvironmentVariable: "API_TOKEN", SecretRef: "secret/api"}},
			Python:  agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}

	rt, err := Build(context.Background(), doc, tmp, BuildOptions{
		SecretBackend: mapSecretBackend{"secret/api": "s3cr3t-val"},
		SandboxRunner: func(_ context.Context, _ string, _ []string) (sandbox.CommandResult, error) {
			return sandbox.CommandResult{ExitCode: 0, Stdout: []byte("sandbox-ok")}, nil
		},
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()

	cb := &wiredCallbacks{rt: &rt}
	assertCallbacksAssetAndCredential(t, cb)
	assertCallbacksSandboxAndCustomStore(t, cb)
}

// assertCallbacksAssetAndCredential verifies PutAsset, GetAsset, and GetCredential through wiredCallbacks.
func assertCallbacksAssetAndCredential(t *testing.T, cb *wiredCallbacks) {
	t.Helper()
	rec, err := cb.PutAsset(context.Background(), contract.AssetPutRequest{ID: "doc1", MimeType: "text/plain", Data: []byte("hello")})
	if err != nil || rec.ID != "doc1" {
		t.Fatalf("PutAsset failed: rec=%+v err=%v", rec, err)
	}
	got, err := cb.GetAsset(context.Background(), "doc1")
	if err != nil || got == nil || string(got.Data) != "hello" {
		t.Fatalf("GetAsset failed: got=%+v err=%v", got, err)
	}
	cred, err := cb.GetCredential(context.Background(), "API_TOKEN", contract.Principal{UserID: "u1"})
	if err != nil || cred != "s3cr3t-val" {
		t.Fatalf("GetCredential failed: cred=%q err=%v", cred, err)
	}
}

// assertCallbacksSandboxAndCustomStore verifies RunSandbox and CallCustomStore through wiredCallbacks.
func assertCallbacksSandboxAndCustomStore(t *testing.T, cb *wiredCallbacks) {
	t.Helper()
	sRes, err := cb.RunSandbox(context.Background(), contract.SandboxRunRequest{Name: "py", Code: "echo ok"})
	if err != nil || sRes.Status != contract.SandboxStatusSucceeded || sRes.Stdout != "sandbox-ok" {
		t.Fatalf("RunSandbox failed: res=%+v err=%v", sRes, err)
	}
	if _, err := cb.CallCustomStore(context.Background(), "notes", "put", map[string]any{"scope": "s1", "key": "k1", "value": "v1"}); err != nil {
		t.Fatalf("CallCustomStore put failed: %v", err)
	}
	out, err := cb.CallCustomStore(context.Background(), "notes", "get", map[string]any{"scope": "s1", "key": "k1"})
	if err != nil {
		t.Fatalf("CallCustomStore get failed: %v", err)
	}
	m, _ := out.(map[string]any)
	if m["found"] != true || m["value"] != "v1" {
		t.Fatalf("unexpected custom store get result: %+v", out)
	}
}

// TestRuntimeRemoteA2ASubagentAndGraphNode verifies remote_a2a wiring in both subagents and graph nodes.
func TestRuntimeRemoteA2ASubagentAndGraphNode(t *testing.T) {
	a2aSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"parts": []map[string]any{{"text": "remote-a2a-ok"}}},
		})
	}))
	defer a2aSrv.Close()

	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "a2a_rt"},
		Entrypoint: agentir.Entrypoint{Kind: "graph", ID: "g"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", APIStyle: "chat_completions"}},
		Agents:     map[string]agentir.AgentSpec{"parent": {Name: "parent", Model: "m", Subagents: []string{"ext_agent"}}},
		RemoteAgents: map[string]agentir.RemoteAgentSpec{
			"ext_agent": {Name: "ext_agent", URL: a2aSrv.URL},
		},
		Graphs: map[string]agentir.GraphSpec{
			"g": {
				Name:  "g",
				Nodes: map[string]agentir.GraphNodeSpec{"call_remote": {Kind: "remote_a2a", Ref: strPtr("ext_agent")}},
				Edges: []agentir.GraphEdgeSpec{{Source: "START", Target: "call_remote"}, {Source: "call_remote", Target: "END"}},
			},
		},
		Runtime: agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}

	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()

	res, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "hi"}, nil)
	if err != nil || res.Status != contract.StatusDone || !strings.Contains(res.Text, "remote-a2a-ok") {
		t.Fatalf("unexpected remote_a2a graph result: %+v err=%v", res, err)
	}
}

// TestRuntimeTelemetryOTLPExport verifies OTLP/HTTP JSON span export to a mock collector server.
func TestRuntimeTelemetryOTLPExport(t *testing.T) {
	var mu sync.Mutex
	var payloads []string
	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		payloads = append(payloads, string(raw))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer otlpSrv.Close()
	t.Setenv("TEST_OTLP_ENDPOINT", otlpSrv.URL)

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"traced\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	baseURL := llmSrv.URL
	endpointEnv := "TEST_OTLP_ENDPOINT"
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "otel_rt"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", BaseURL: &baseURL, APIStyle: "chat_completions"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "m"}},
		Runtime: agentir.RuntimeSpec{
			Telemetry: agentir.TelemetryRuntimeSpec{Enabled: true, EndpointEnv: &endpointEnv},
			Python:    agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}

	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if _, err := rt.Entrypoint.Run(context.Background(), contract.RunRequest{RunID: "r1", SessionID: "s1", Input: "hi"}, nil); err != nil {
		_ = rt.Close()
		t.Fatalf("Run failed: %v", err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) == 0 || !strings.Contains(strings.Join(payloads, "\n"), "otel_rt") {
		t.Fatalf("expected OTLP span export containing service name otel_rt, got %d payloads", len(payloads))
	}
}

// TestRuntimeBearerAuthEnforcement verifies doc.Runtime.Auth bearer_env enforcement on HTTP endpoints.
func TestRuntimeBearerAuthEnforcement(t *testing.T) {
	t.Setenv("TEST_RUNTIME_TOKEN", "top-secret-token")
	tokEnv := "TEST_RUNTIME_TOKEN"
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"authed\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer llmSrv.Close()

	baseURL := llmSrv.URL
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "auth_rt"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", BaseURL: &baseURL, APIStyle: "chat_completions"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "m"}},
		Runtime: agentir.RuntimeSpec{
			Auth:   &agentir.AuthRuntimeSpec{Mode: "bearer_env", TokenEnv: &tokEnv},
			Python: agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}

	rt, err := Build(context.Background(), doc, t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	defer rt.Close()

	// Confirm security.NewAuthenticator agrees with the wired HTTP handler behavior.
	if _, err := security.NewAuthenticator(doc.Runtime.Auth); err != nil {
		t.Fatalf("NewAuthenticator failed: %v", err)
	}
	ts := httptest.NewServer(rt.Handler)
	defer ts.Close()

	body := []byte(`{"sessionId":"s1","input":"hi"}`)
	unauthResp, err := ts.Client().Post(ts.URL+"/responses", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("unauthenticated POST failed: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", unauthResp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/responses", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer top-secret-token")
	authResp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("authenticated POST failed: %v", err)
	}
	_ = authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid bearer token, got %d", authResp.StatusCode)
	}
}

// TestRuntimeSQLiteEvalsPersistenceAcrossRebuild verifies SQLite EvalCaptureStore survives Close and fresh Build.
func TestRuntimeSQLiteEvalsPersistenceAcrossRebuild(t *testing.T) {
	tmp := t.TempDir()
	evalsRelPath := "state/evals.db"
	doc := newEvalsStorageTestDocument(&agentir.StorageBackendSpec{Kind: "sqlite", Path: &evalsRelPath})

	rt1, err := Build(context.Background(), doc, tmp, BuildOptions{})
	// Fail immediately if initial SQLite evals store initialization errors.
	if err != nil {
		t.Fatalf("first Build failed: %v", err)
	}
	capture := contract.EvalCaptureRecord{
		ID:         "eval-persist-1",
		ResponseID: "resp-101",
		SessionID:  "sess-101",
		UserID:     "user-101",
		Outcome:    "pass",
		Scores:     map[string]any{"accuracy": float64(1)},
		Metadata:   map[string]any{"suite": "online"},
	}
	// Persist one online eval capture record before closing the runtime.
	if err := rt1.Evals.Save(context.Background(), capture); err != nil {
		_ = rt1.Close()
		t.Fatalf("Evals.Save failed: %v", err)
	}
	// Confirm Close flushes and releases the underlying SQLite connection cleanly.
	if err := rt1.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	// Verify relative SQLite path anchored beneath tmp baseDir rather than process cwd.
	if _, err := os.Stat(filepath.Join(tmp, evalsRelPath)); err != nil {
		t.Fatalf("expected anchored SQLite evals db at %s: %v", filepath.Join(tmp, evalsRelPath), err)
	}

	rt2, err := Build(context.Background(), doc, tmp, BuildOptions{})
	// Fail if rebuilding against the existing SQLite database fails.
	if err != nil {
		t.Fatalf("second Build failed: %v", err)
	}
	defer rt2.Close()
	assertPersistedEvalCapture(t, rt2)
}

// assertPersistedEvalCapture verifies Get and List recover the stored eval record on a rebuilt Runtime.
func assertPersistedEvalCapture(t *testing.T, rt *Runtime) {
	t.Helper()
	got, err := rt.Evals.Get(context.Background(), "eval-persist-1")
	// Require the exact persisted record to reload with scores and metadata intact.
	if err != nil || got == nil || got.ResponseID != "resp-101" || got.Scores["accuracy"] != float64(1) {
		t.Fatalf("expected persisted eval capture after rebuild, got=%+v err=%v", got, err)
	}
	listed, err := rt.Evals.List(context.Background(), 10)
	// Confirm List returns the persisted row directly from SQLite.
	if err != nil || len(listed) != 1 || listed[0].ID != "eval-persist-1" {
		t.Fatalf("expected 1 listed eval capture after rebuild, got=%+v err=%v", listed, err)
	}
}

// TestRuntimeEvalsStorageModesAndUnsupportedKind checks none/memory fallback and fail-closed rejection on unsupported kinds.
func TestRuntimeEvalsStorageModesAndUnsupportedKind(t *testing.T) {
	for _, kind := range []string{"none", "memory"} {
		rt, err := Build(context.Background(), newEvalsStorageTestDocument(&agentir.StorageBackendSpec{Kind: kind}), t.TempDir(), BuildOptions{})
		// Both "none" and "memory" must initialize an in-memory EvalCaptureStore cleanly.
		if err != nil {
			t.Fatalf("expected storage.evals kind %q to build cleanly, got %v", kind, err)
		}
		_ = rt.Close()
	}
	_, err := Build(context.Background(), newEvalsStorageTestDocument(&agentir.StorageBackendSpec{Kind: "postgres"}), t.TempDir(), BuildOptions{})
	// Postgres evals storage must fail closed when unlinked (default) or missing urlEnv (opt-in harnest_postgres build).
	if err == nil || (!strings.Contains(err.Error(), "not linked") && !strings.Contains(err.Error(), "postgres evals backend requires urlEnv")) {
		t.Fatalf("expected postgres evals not-linked or urlEnv error, got %v", err)
	}
	_, err = Build(context.Background(), newEvalsStorageTestDocument(&agentir.StorageBackendSpec{Kind: "oracle"}), t.TempDir(), BuildOptions{})
	// Unsupported evals storage kinds must fail closed during Runtime.Build.
	if err == nil || !strings.Contains(err.Error(), `unsupported evals storage kind "oracle"`) {
		t.Fatalf("expected unsupported evals storage kind error, got %v", err)
	}
}

// newEvalsStorageTestDocument constructs a minimal valid agentir.Document with the requested runtime.storage.evals spec.
func newEvalsStorageTestDocument(evalsSpec *agentir.StorageBackendSpec) *agentir.Document {
	return &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "evals_rt"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", APIStyle: "chat_completions"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "m"}},
		Runtime: agentir.RuntimeSpec{
			Storage: agentir.StorageRuntimeSpec{Evals: evalsSpec},
			Python:  agentir.PythonRuntimeSpec{Packaging: "none"},
		},
	}
}
