// Verifies Wave 3C-2 server config/TLS merge, 413 limits, compile outputs, eval runner, doctor, reload, and custom routes.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/evals"
	"harnest.dev/harnest/internal/goruntime/procunit"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/work"
)

// TestMergeServerConfigExtendedFieldsIntoIR verifies TLS, principal, host, port, and concurrency merge into IR.
func TestMergeServerConfigExtendedFieldsIntoIR(t *testing.T) {
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "ext-cfg"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "ext-cfg"},
	}
	bundle := engine.Bundle{
		Config: engine.AgentConfig{
			Server: &engine.AgentServerSettings{
				Host:                  "0.0.0.0",
				Port:                  8443,
				AllowRemote:           true,
				MaxConcurrentRequests: 16,
				AgentPrincipal:        "spiffe://fused.dev/demo",
				TLS: &engine.ServerTLSSpec{
					CertFile:   "/tmp/cert.pem",
					KeyFile:    "/tmp/key.pem",
					CACerts:    "/tmp/ca.pem",
					ClientAuth: "required",
				},
			},
		},
	}
	mergeBundleConfigIntoIR(doc, bundle)
	assertExtendedServerIR(t, doc.Runtime.Server)
}

// assertExtendedServerIR checks bind, concurrency, principal, and TLS fields copied into agent-ir.
func assertExtendedServerIR(t *testing.T, srv agentir.ServerRuntimeSpec) {
	t.Helper()
	// Ensure bind, principal, and mTLS settings are retained verbatim in agent-ir.
	if srv.Host == nil || *srv.Host != "0.0.0.0" || srv.Port == nil || *srv.Port != 8443 || !srv.AllowRemote {
		t.Fatalf("unexpected bind fields: %+v", srv)
	}
	if srv.MaxConcurrentRequests == nil || *srv.MaxConcurrentRequests != 16 || srv.AgentPrincipal == nil || *srv.AgentPrincipal != "spiffe://fused.dev/demo" {
		t.Fatalf("unexpected concurrency/principal fields: %+v", srv)
	}
	assertExtendedServerTLS(t, srv.TLS)
}

// assertExtendedServerTLS verifies certFile, caCerts, and clientAuth fields on the merged TLS spec.
func assertExtendedServerTLS(t *testing.T, tls *agentir.TLSRuntimeSpec) {
	t.Helper()
	if tls == nil || tls.CertFile != "/tmp/cert.pem" || tls.CACerts == nil || *tls.CACerts != "/tmp/ca.pem" || tls.ClientAuth != "required" {
		t.Fatalf("unexpected TLS fields: %+v", tls)
	}
}

// TestMapDescriptorToolOptionsClientTool verifies client_tool and extended metadata propagate into IR ToolOptionsSpec.
func TestMapDescriptorToolOptionsClientTool(t *testing.T) {
	desc := procunit.UnitDescriptor{
		Name: "pick_color",
		Kind: "tool",
		Options: map[string]any{
			"client_tool":                 true,
			"permission":                  "ui:pick",
			"private_input":               true,
			"approval_timeout_seconds":    float64(120),
			"client_tool_timeout_seconds": float64(90),
		},
	}
	opts := mapDescriptorToolOptions(desc, 30)
	if opts == nil || !opts.ClientTool || !opts.PrivateInput || opts.Permission == nil || *opts.Permission != "ui:pick" {
		t.Fatalf("unexpected mapped tool options: %+v", opts)
	}
	if opts.ApprovalTimeoutSeconds == nil || *opts.ApprovalTimeoutSeconds != 120 || opts.ClientToolTimeoutSeconds == nil || *opts.ClientToolTimeoutSeconds != 90 {
		t.Fatalf("unexpected mapped TTL options: %+v", opts)
	}
}

// TestWrapNativeServeMiddleware413 verifies oversized POST /responses returns HTTP 413 JSON detail.
func TestWrapNativeServeMiddleware413(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	wrapped := wrapNativeServeMiddleware(inner, 0, 32)
	req := httptest.NewRequest(http.MethodPost, "/responses", bytes.NewReader([]byte(strings.Repeat("a", 64))))
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "detail") {
		t.Fatalf("expected 413 JSON detail, got code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestNativeCompileDirectoryEmitsReportAndServerYAML verifies native directory compile emits build report and server.yaml.
func TestNativeCompileDirectoryEmitsReportAndServerYAML(t *testing.T) {
	project := filepath.Join(t.TempDir(), "loop-agent")
	out := filepath.Join(t.TempDir(), "compiled")
	if _, _, err := executeForTest(t, defaultSystem(), "init", project, "--framework", "harnest", "--minimal"); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if _, _, err := executeForTest(t, defaultSystem(), "compile", project, "--output", out); err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	assertCompiledFilesExist(t, out, []string{"agent-ir.json", "harnest-build-report.json", "server.yaml"})
	reportBytes := mustReadTestFile(t, filepath.Join(out, "harnest-build-report.json"))
	if !strings.Contains(string(reportBytes), `"format": "native_go"`) {
		t.Fatalf("unexpected build report: %s", string(reportBytes))
	}
	serverBytes := mustReadTestFile(t, filepath.Join(out, "server.yaml"))
	if !strings.Contains(string(serverBytes), "kind: Server") {
		t.Fatalf("unexpected server.yaml: %s", string(serverBytes))
	}
}

// assertCompiledFilesExist checks that every listed filename exists inside dir.
func assertCompiledFilesExist(t *testing.T, dir string, names []string) {
	t.Helper()
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("expected compiled artifact %s: %v", name, err)
		}
	}
}

// TestNativeEvalRunnerUsesEvalsPackage verifies runNativeEvalSetFiles scores metrics into EvalRunResult schema JSON.
func TestNativeEvalRunnerUsesEvalsPackage(t *testing.T) {
	setPath := filepath.Join(t.TempDir(), "smoke.evalset.json")
	payload := `{
  "evalSetId": "smoke",
  "evalCases": [{
    "evalId": "c1",
    "conversation": [{
      "userContent": {"parts": [{"text": "sum 2 and 3"}]},
      "finalResponse": {"parts": [{"text": "the answer is 5"}]},
      "intermediateData": {"toolUses": [{"name": "add_numbers", "args": {"a": 2, "b": 3}}]}
    }]
  }]
}`
	if err := os.WriteFile(setPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("write evalset: %v", err)
	}
	runner := &evals.Runner{
		Framework:  nativeFrameworkName,
		AppName:    "test-app",
		Trajectory: "business",
		Registry:   evals.NewMetricRegistry(),
		Executor: func(_ context.Context, req evals.TurnRequest) (evals.Invocation, error) {
			return evals.Invocation{
				UserContent:   req.Invocation.UserContent,
				FinalResponse: &evals.Content{Role: "model", Parts: []evals.ContentPart{{Text: "the answer is 5"}}},
				IntermediateData: &evals.IntermediateData{
					ToolUses: []evals.ToolUse{{Name: "add_numbers", Args: map[string]any{"a": float64(2), "b": float64(3)}}},
				},
			}, nil
		},
	}
	sets, err := runNativeEvalSetFiles(context.Background(), runner, []string{setPath})
	if err != nil {
		t.Fatalf("runNativeEvalSetFiles failed: %v", err)
	}
	result := runner.BuildRunResult(sets, nil)
	if result.Kind != evals.KindEvalRunResult || result.Status != evals.MetricPassed || result.Summary.PassedCases != 1 {
		t.Fatalf("unexpected eval result: %+v", result)
	}
}

// TestNativeDoctorChecksLoopProject verifies loop doctor validates Go, embedded SDKs, config, and IR.
func TestNativeDoctorChecksLoopProject(t *testing.T) {
	project := filepath.Join(t.TempDir(), "doc-agent")
	if _, _, err := executeForTest(t, defaultSystem(), "init", project, "--framework", "harnest", "--minimal"); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	stdout, _, err := executeForTest(t, defaultSystem(), "doctor", project)
	if err != nil {
		t.Fatalf("doctor failed: %v output=%s", err, stdout)
	}
	assertContainsAll(t, "doctor output", stdout, []string{
		"Go toolchain",
		"Embedded Go unit SDK",
		"Embedded Python unit SDK",
		"Agent IR: valid declarative bundle",
		"Fused is ready.",
	})
}

// TestNativeReloadBuildBeforeSwapKeepsPreviousRunning verifies failed rebuilds leave the previous server generation live.
func TestNativeReloadBuildBeforeSwapKeepsPreviousRunning(t *testing.T) {
	project := filepath.Join(t.TempDir(), "reload-keep")
	if _, _, err := executeForTest(t, defaultSystem(), "init", project, "--framework", "harnest", "--minimal"); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	app := &application{system: defaultSystem()}
	cmd := app.newServeCommand()
	cmd.SetContext(context.Background())
	cmd.SetErr(io.Discard)
	cmd.SetOut(io.Discard)
	opts := serveOptions{host: "127.0.0.1", port: reserveFreeTCPPort(t), playground: false}
	built, err := app.buildNativeGeneration(cmd, project, opts)
	if err != nil {
		t.Fatalf("initial build failed: %v", err)
	}
	gen, err := bindNativeGeneration(cmd, built)
	if err != nil {
		built.closeResources()
		t.Fatalf("initial bind failed: %v", err)
	}
	defer gen.stop()
	// Break config.yaml so the reload build fails before swap.
	if err := os.WriteFile(filepath.Join(project, "config.yaml"), []byte(":::bad-yaml:::\n"), 0o600); err != nil {
		t.Fatalf("corrupt config: %v", err)
	}
	after := app.reloadNativeGeneration(cmd, project, opts, gen)
	if after != gen {
		t.Fatalf("expected reload failure to keep previous generation running")
	}
	rec := httptest.NewRecorder()
	gen.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected previous generation to stay healthy with 200, got %d", rec.Code)
	}
}

// TestNativePlaygroundDynamicCronAndSkillRoutes verifies dynamic cron and full SkillReview HTTP lifecycle routes.
func TestNativePlaygroundDynamicCronAndSkillRoutes(t *testing.T) {
	rt := buildSkillReviewTestRuntime(t, map[string]any{"approval": agentir.ApprovalEvaluated})
	defer rt.Close()
	rt.Work = work.NewScheduler(work.Config{})
	holder := &nativeRuntimeHolder{}
	holder.set(&goruntime.WiredRuntime{Runtime: rt})
	mux := http.NewServeMux()
	for _, cr := range append(buildDynamicCronRoutes(holder), buildSkillLearningRoutes(holder)...) {
		mux.Handle(cr.Pattern, cr.Handler)
	}
	verifyDynamicCronRouteCRUD(t, mux)
	verifySkillReviewLifecycleRoutes(t, mux, rt)
}

// TestSkillRoutesChooseUsers verifies the user query of the review routes, with and without separate skills.
func TestSkillRoutesChooseUsers(t *testing.T) {
	const base, body = "/_harnest/skills/learning", `{"name":"triage","version":"v1","tools":["search"],"instructions":"Search."}`
	serve := func(scope string) *http.ServeMux {
		rt := buildSkillReviewTestRuntime(t, map[string]any{"scope": scope})
		t.Cleanup(func() { _ = rt.Close() })
		holder, mux := &nativeRuntimeHolder{}, http.NewServeMux()
		holder.set(&goruntime.WiredRuntime{Runtime: rt})
		for _, cr := range buildSkillLearningRoutes(holder) {
			mux.Handle(cr.Pattern, cr.Handler)
		}
		return mux
	}
	users := serve(agentir.ScopeUser)
	for _, user := range []string{"ana", "ben"} {
		doSkillReq(t, users, http.MethodPost, base+"?user="+user, body, http.StatusCreated)
	}
	doSkillReq(t, users, http.MethodPost, base+"?user=anonymous", body, http.StatusBadRequest)
	if list := doSkillReq(t, users, http.MethodGet, base, "", http.StatusOK); !strings.Contains(list, `"user_id":"ana"`) || !strings.Contains(list, `"user_id":"ben"`) {
		t.Errorf("the list must name every user: %s", list)
	}
	doSkillReq(t, users, http.MethodPost, base+"/v1/approve", "", http.StatusBadRequest)
	doSkillReq(t, users, http.MethodPost, base+"/v1/approve?user=ben", "", http.StatusOK)
	if got := doSkillReq(t, users, http.MethodGet, base+"/v1?user=ana", "", http.StatusOK); !strings.Contains(got, `"draft"`) {
		t.Errorf("approving ben's skill released ana's: %s", got)
	}
	// Storing it for everyone instead would be worse than refusing.
	doSkillReq(t, serve(agentir.ScopeAgent), http.MethodPost, base+"?user=ana", body, http.StatusBadRequest)
}

// buildSkillReviewTestRuntime constructs a real goruntime.Runtime with the skills_improvement feature on and registered tools.
func buildSkillReviewTestRuntime(t *testing.T, settings map[string]any) *goruntime.Runtime {
	t.Helper()
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "skill-route-agent"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Agents: map[string]agentir.AgentSpec{
			"main": {
				Name:  "main",
				Model: "mock-gpt",
				Tools: []string{"search", "summarize"},
			},
		},
		Models: map[string]agentir.ModelSpec{
			"mock-gpt": {Provider: "openai", Model: "mock-gpt", APIStyle: "chat_completions"},
		},
		Tools: map[string]agentir.ToolSpec{
			"search":    {Name: "search", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
			"summarize": {Name: "summarize", Runtime: agentir.ToolRuntimeSpec{Kind: "native_go"}},
		},
		Runtime: agentir.RuntimeSpec{
			Python:   agentir.PythonRuntimeSpec{Packaging: "none"},
			Features: map[string]agentir.FeatureSpec{agentir.FeatureSkillsImprovement: {Settings: settings}},
		},
	}
	rt, err := goruntime.Build(context.Background(), doc, t.TempDir(), goruntime.BuildOptions{
		NativeGoTools: map[string]contract.ToolExecutor{
			"search":    stubSkillTestTool{},
			"summarize": stubSkillTestTool{},
		},
	})
	if err != nil {
		t.Fatalf("goruntime.Build failed: %v", err)
	}
	return rt
}

// stubSkillTestTool satisfies contract.ToolExecutor for SkillReview HTTP route tests.
type stubSkillTestTool struct{}

// Execute returns an empty successful tool output.
func (stubSkillTestTool) Execute(context.Context, contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return contract.ToolCallResult{Output: map[string]any{"ok": true}}, nil
}

// verifyDynamicCronRouteCRUD exercises POST/GET/pause/resume/DELETE on /_harnest/work/dynamic-crons.
func verifyDynamicCronRouteCRUD(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	createReq := httptest.NewRequest(http.MethodPost, "/_harnest/work/dynamic-crons", strings.NewReader(`{"id":"c1","schedule":"* * * * *","task":"ping"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, createReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST dynamic-crons status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/_harnest/work/dynamic-crons", http.StatusOK},
		{http.MethodPost, "/_harnest/work/dynamic-crons/c1/pause", http.StatusOK},
		{http.MethodPost, "/_harnest/work/dynamic-crons/c1/resume", http.StatusOK},
		{http.MethodDelete, "/_harnest/work/dynamic-crons/c1", http.StatusNoContent},
	} {
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, httptest.NewRequest(tc.method, tc.path, nil))
		if r.Code != tc.want {
			t.Fatalf("%s %s status=%d want %d body=%s", tc.method, tc.path, r.Code, tc.want, r.Body.String())
		}
	}
}

// verifySkillReviewLifecycleRoutes exercises propose, list, get, evaluate, approve, reject, rollback, and retire.
func verifySkillReviewLifecycleRoutes(t *testing.T, mux *http.ServeMux, rt *goruntime.Runtime) {
	t.Helper()
	doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning", `{"name":"triage","version":"v1","tools":["search","summarize"],"evidence":["inv-1"],"verified":true,"instructions":"Search then summarize."}`, http.StatusCreated)
	verifySkillListAndGet(t, mux, "v1")
	doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning/v1/evaluate", `{"cases":["c1"]}`, http.StatusBadRequest)
	doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning/v1/evaluate", `{"cases":["c1","c2"],"baseline":{"c1":false,"c2":false},"assisted":{"c1":true,"c2":true}}`, http.StatusOK)
	appBody := doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning/v1/approve", `{}`, http.StatusOK)
	if !strings.Contains(appBody, `"active"`) {
		t.Fatalf("expected active candidate after approve, got %s", appBody)
	}
	assertSkillLoadedOnRuntime(t, rt, "triage", "Search then summarize.")
	verifySkillRejectRollbackRetire(t, mux)
}

// verifySkillListAndGet verifies GET list, status filtering, GET by version, and 404 for unknown versions.
func verifySkillListAndGet(t *testing.T, mux *http.ServeMux, version string) {
	t.Helper()
	listBody := doSkillReq(t, mux, http.MethodGet, "/_harnest/skills/learning?status=draft", "", http.StatusOK)
	var decoded map[string][]skills.SkillCandidate
	if err := json.Unmarshal([]byte(listBody), &decoded); err != nil || len(decoded["items"]) != 1 {
		t.Fatalf("unexpected candidates list: body=%s err=%v", listBody, err)
	}
	getBody := doSkillReq(t, mux, http.MethodGet, "/_harnest/skills/learning/"+version, "", http.StatusOK)
	if !strings.Contains(getBody, `"triage"`) {
		t.Fatalf("unexpected candidate get body: %s", getBody)
	}
	doSkillReq(t, mux, http.MethodGet, "/_harnest/skills/learning/missing", "", http.StatusNotFound)
}

// verifySkillRejectRollbackRetire verifies reject, superseding approve, rollback, and retire endpoints.
func verifySkillRejectRollbackRetire(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning", `{"name":"triage","version":"v2","tools":["search"],"evidence":["inv-2"],"instructions":"draft"}`, http.StatusCreated)
	rejBody := doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning/v2/reject", `{}`, http.StatusOK)
	if !strings.Contains(rejBody, `"rejected"`) {
		t.Fatalf("expected rejected status, got %s", rejBody)
	}
	doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning", `{"name":"triage","version":"v3","tools":["search","summarize"],"evidence":["inv-3"],"verified":true,"instructions":"v3 flow"}`, http.StatusCreated)
	doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning/v3/evaluate", `{"cases":["c1"],"baseline":{"c1":false},"assisted":{"c1":true}}`, http.StatusOK)
	doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning/v3/approve", `{}`, http.StatusOK)
	rbBody := doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning/v1/rollback", `{}`, http.StatusOK)
	if !strings.Contains(rbBody, `"active"`) {
		t.Fatalf("expected active status after rollback, got %s", rbBody)
	}
	retBody := doSkillReq(t, mux, http.MethodPost, "/_harnest/skills/learning/v1/retire", `{}`, http.StatusOK)
	if !strings.Contains(retBody, `"retired"`) {
		t.Fatalf("expected retired status after retire, got %s", retBody)
	}
}

// assertSkillLoadedOnRuntime verifies approval activated the learned skill onto rt.Skills.
func assertSkillLoadedOnRuntime(t *testing.T, rt *goruntime.Runtime, name, wantText string) {
	t.Helper()
	doc, err := rt.Skills.LoadSkill(context.Background(), name, "")
	if err != nil || !strings.Contains(doc.Content, wantText) {
		t.Fatalf("expected activated skill %q containing %q, got doc=%+v err=%v", name, wantText, doc, err)
	}
}

// doSkillReq executes an HTTP request against mux and asserts the expected status code.
func doSkillReq(t *testing.T, mux *http.ServeMux, method, path, body string, wantCode int) string {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != wantCode {
		t.Fatalf("%s %s status=%d want %d body=%s", method, path, rec.Code, wantCode, rec.Body.String())
	}
	return rec.Body.String()
}

// TestMergeProtectedStatePrefixesIntoIR verifies config.yaml and server.yaml protectedStatePrefixes flow into IR and server.yaml emission.
func TestMergeProtectedStatePrefixesIntoIR(t *testing.T) {
	dir := t.TempDir()
	cfgYAML := "server:\n  protectedStatePrefixes:\n    - auth_\n    - secret_\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	doc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "prefix-agent"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "prefix-agent"},
	}
	mergeBundleConfigIntoIR(doc, engine.Bundle{Directory: dir})
	if len(doc.Runtime.Server.ProtectedStatePrefixes) != 2 || doc.Runtime.Server.ProtectedStatePrefixes[0] != "auth_" {
		t.Fatalf("unexpected ProtectedStatePrefixes from config.yaml: %+v", doc.Runtime.Server.ProtectedStatePrefixes)
	}
	// Verify legacy server.yaml snake_case fallback when config.yaml omits the field.
	legacyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(legacyDir, "server.yaml"), []byte("protected_state_prefixes:\n  - internal_\n"), 0o600); err != nil {
		t.Fatalf("write server.yaml: %v", err)
	}
	legacyDoc := &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "legacy-prefix"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "legacy-prefix"},
	}
	mergeBundleConfigIntoIR(legacyDoc, engine.Bundle{Directory: legacyDir})
	if len(legacyDoc.Runtime.Server.ProtectedStatePrefixes) != 1 || legacyDoc.Runtime.Server.ProtectedStatePrefixes[0] != "internal_" {
		t.Fatalf("unexpected ProtectedStatePrefixes from server.yaml: %+v", legacyDoc.Runtime.Server.ProtectedStatePrefixes)
	}
}
