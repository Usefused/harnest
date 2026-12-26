// Tests native CLI developer experience parity: Playground serve defaults, reload generation tokens, clean init, smart add --lang, and demo bundle loading.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/agentscaffold"
)

// TestNativeServePlaygroundPrecedenceAndGeneration verifies Playground default/override policy and unique reload generation tokens.
func TestNativeServePlaygroundPrecedenceAndGeneration(t *testing.T) {
	gen1 := nextNativeReloadGeneration()
	gen2 := nextNativeReloadGeneration()
	// Consecutive calls must produce distinct non-empty tokens so Playground detects hot reloads.
	if gen1 == "" || gen2 == "" || gen1 == gen2 {
		t.Fatalf("expected distinct non-empty reload generations, got %q and %q", gen1, gen2)
	}

	assertPlaygroundOptionCase(t, "local_dev_default_on", nil, serveOptions{playground: true}, true)
	assertPlaygroundOptionCase(t, "cli_flag_disables", nil, serveOptions{playground: false, overrides: serveOverrides{playground: true}}, false)
	assertPlaygroundOptionCase(
		t, "config_yaml_disables_when_flag_unset",
		&engine.AgentServerSettings{Playground: &engine.AgentPlaygroundSettings{Enabled: false}},
		serveOptions{playground: true},
		false,
	)
	assertPlaygroundOptionCase(
		t, "cli_flag_overrides_config_yaml_false",
		&engine.AgentServerSettings{Playground: &engine.AgentPlaygroundSettings{Enabled: false}},
		serveOptions{playground: true, overrides: serveOverrides{playground: true}},
		true,
	)
}

// assertPlaygroundOptionCase evaluates one config.yaml + serveOptions combination against applyNativeServePlayground.
func assertPlaygroundOptionCase(
	t *testing.T,
	label string,
	srv *engine.AgentServerSettings,
	opts serveOptions,
	wantEnabled bool,
) {
	t.Helper()
	doc := &agentir.Document{}
	bundle := engine.Bundle{Config: engine.AgentConfig{Server: srv}}
	mergeServerSettingsIntoIR(&doc.Runtime.Server, bundle.Config.Server)
	pfs := applyNativeServePlayground(doc, bundle, opts)
	// Verify both the IR server toggle and PlaygroundFS presence match wantEnabled.
	if doc.Runtime.Server.Playground != wantEnabled || (pfs != nil) != wantEnabled {
		t.Fatalf("%s: playground=%t pfsNil=%t, want %t", label, doc.Runtime.Server.Playground, pfs == nil, wantEnabled)
	}
}

// TestNativeServeMountsPlaygroundByDefault runs `harnest serve` in-process and verifies /playground and banner output.
func TestNativeServeMountsPlaygroundByDefault(t *testing.T) {
	project := filepath.Join(t.TempDir(), "play-agent")
	runCLICommand(t, "init", project, "--framework", "harnest", "--minimal")

	port := reserveFreeTCPPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := newRootCommand(defaultSystem(), "test")
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"serve", project, "--host", "127.0.0.1", "--port", strconv.Itoa(port)})

	done := make(chan error, 1)
	go func() {
		done <- cmd.ExecuteContext(ctx)
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHTTPStatusOK(t, baseURL+"/healthz")
	assertLivePlaygroundServed(t, baseURL)

	cancel()
	// Ensure graceful shutdown completes cleanly when the serve context is canceled.
	if err := <-done; err != nil {
		t.Fatalf("harnest serve returned error on shutdown: %v", err)
	}
	// Verify the startup status banner advertises both the server URL and canonical v0.5.1 root Playground URL.
	if !strings.Contains(stderr.String(), baseURL) || !strings.Contains(stderr.String(), baseURL+"/") {
		t.Fatalf("expected stderr startup banner to include Playground URL, got:\n%s", stderr.String())
	}
}

// waitForHTTPStatusOK polls url until it returns HTTP 200 OK or fails the test after 5 seconds.
func waitForHTTPStatusOK(t *testing.T, url string) {
	t.Helper()
	client := &http.Client{Timeout: 250 * time.Millisecond}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		// Close response body and return once the server responds 200 OK.
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for 200 OK from %s", url)
}

// assertLivePlaygroundServed checks that GET / serves HTML, /agent advertises playground="/", and /_harnest/generation returns a plain-text token.
func assertLivePlaygroundServed(t *testing.T, baseURL string) {
	t.Helper()
	resp, err := http.Get(baseURL + "/")
	// Fail if root Playground is unreachable on default `harnest serve`.
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	// Confirm embedded Playground index.html is served with 200 OK at GET /.
	if resp.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(string(body)), "<html") {
		t.Fatalf("expected GET / 200 HTML, got status=%d body=%s", resp.StatusCode, string(body))
	}
	assertPlaygroundMetadataAndGeneration(t, baseURL)
}

// assertPlaygroundMetadataAndGeneration verifies /agent advertises playground and /_harnest/generation exposes a live token.
func assertPlaygroundMetadataAndGeneration(t *testing.T, baseURL string) {
	t.Helper()
	metaResp, err := http.Get(baseURL + "/agent")
	// Fail if /agent metadata endpoint is unreachable.
	if err != nil {
		t.Fatalf("GET /agent failed: %v", err)
	}
	defer metaResp.Body.Close()
	var meta struct {
		Endpoints map[string]string `json:"endpoints"`
	}
	// Decode /agent metadata to verify endpoint discovery includes playground.
	if err := json.NewDecoder(metaResp.Body).Decode(&meta); err != nil {
		t.Fatalf("decode /agent JSON: %v", err)
	}
	// Confirm playground route is advertised in endpoints map.
	if meta.Endpoints["playground"] == "" {
		t.Fatalf("expected endpoints.playground to be advertised, got %+v", meta.Endpoints)
	}

	genResp, err := http.Get(baseURL + "/_harnest/generation")
	// Fail if /_harnest/generation is unreachable when Playground is active.
	if err != nil {
		t.Fatalf("GET /_harnest/generation failed: %v", err)
	}
	defer genResp.Body.Close()
	genBytes, readErr := io.ReadAll(genResp.Body)
	genToken := strings.TrimSpace(string(genBytes))
	// Confirm /_harnest/generation returns a non-empty plain-text gen-* ReloadGeneration token.
	if readErr != nil || !strings.HasPrefix(genToken, "gen-") {
		t.Fatalf("expected non-empty gen-* ReloadGeneration token, got err=%v payload=%q", readErr, genToken)
	}
}

// TestNativeInitStarterCompilesOutOfTheBox verifies clean `harnest init --framework harnest` output, env hints, and zero-edit compile.
func TestNativeInitStarterCompilesOutOfTheBox(t *testing.T) {
	tmp := t.TempDir()
	project := filepath.Join(tmp, "clean-starter")
	stdout, _, err := executeForTest(t, defaultSystem(), "init", project, "--framework", "harnest")
	// Require native init to succeed cleanly.
	if err != nil {
		t.Fatalf("init --framework harnest failed: %v", err)
	}
	assertContainsAll(t, "native init setup guidance", stdout, []string{
		"Initialized native agent clean-starter",
		"OPENAI_BASE_URL",
		"OPENAI_MODEL",
	})

	cfgText := string(mustReadTestFile(t, filepath.Join(project, "config.yaml")))
	assertContainsAll(t, "native config.yaml placeholders", cfgText, []string{
		"OPENAI_MODEL: " + agentscaffold.ExampleModel,
		"OPENAI_BASE_URL: " + agentscaffold.ExampleBaseURL,
	})

	// Ensure starter scaffolds never write legacy agent.yaml or duplicate entrypoint declarations.
	if fileExists(filepath.Join(project, "agent.yaml")) || strings.Contains(cfgText, "entrypoint:") {
		t.Fatalf("expected zero-agent.yaml starter without entrypoint in config.yaml, got:\n%s", cfgText)
	}

	assertFreshNativeStarterLoadsAndCompiles(t, tmp, project)
}

// assertFreshNativeStarterLoadsAndCompiles verifies LoadDeclarativeBundle and `harnest compile` succeed on a fresh starter.
func assertFreshNativeStarterLoadsAndCompiles(t *testing.T, tmp, project string) {
	t.Helper()
	bundle, err := engine.LoadBundle(project)
	// Ensure engine.LoadBundle accepts the scaffolded config.yaml and agent-card.yaml.
	if err != nil {
		t.Fatalf("LoadBundle failed: %v", err)
	}
	doc, err := agentir.LoadDeclarativeBundle(project, bundle.Config.Metadata.Name)
	// Ensure declarative discovery inherits metadata.name and synthesizes the env-backed model.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle failed: %v", err)
	}
	assertStarterSynthesizedAgentAndModel(t, doc, "clean-starter")

	outDir := filepath.Join(tmp, "compiled-ir")
	runCLICommand(t, "compile", project, "--output", outDir)
	// Confirm agent-ir.json is emitted without any Python dependency.
	if !fileExists(filepath.Join(outDir, "agent-ir.json")) {
		t.Fatalf("expected compiled agent-ir.json in %s", outDir)
	}
}

// assertStarterSynthesizedAgentAndModel checks inherited metadata.name, session history, and env-backed model bindings.
func assertStarterSynthesizedAgentAndModel(t *testing.T, doc *agentir.Document, wantName string) {
	t.Helper()
	ag, ok := doc.Agents[wantName]
	// Confirm synthesized root agent inherits name and session history.
	if !ok || doc.Metadata.Name != wantName || ag.History != "session" {
		t.Fatalf("unexpected synthesized root agent: meta=%+v agents=%+v", doc.Metadata, doc.Agents)
	}
	defModel := doc.Models[ag.Model]
	// Confirm default model binds OPENAI_MODEL and OPENAI_BASE_URL environment variables.
	if defModel.ModelEnv == nil || *defModel.ModelEnv != "OPENAI_MODEL" {
		t.Fatalf("expected ModelEnv=OPENAI_MODEL, got %+v", defModel)
	}
	// Confirm default model also binds OPENAI_BASE_URL.
	if defModel.BaseURLEnv == nil || *defModel.BaseURLEnv != "OPENAI_BASE_URL" {
		t.Fatalf("expected BaseURLEnv=OPENAI_BASE_URL, got %+v", defModel)
	}
}

// TestAddUnitAutoDetectsLanguageForNativeProjects checks Go, TypeScript, and Python auto-detection when --lang is omitted.
func TestAddUnitAutoDetectsLanguageForNativeProjects(t *testing.T) {
	// Case 1: Pure native Go project defaults tool, task, and cron scaffolds to Go.
	goProj := filepath.Join(t.TempDir(), "pure-native")
	runCLICommand(t, "init", goProj, "--framework", "harnest", "--minimal")
	runCLICommand(t, "add", "tool", "lookup_order", "--project", goProj)
	runCLICommand(t, "add", "task", "sync_order", "--project", goProj)
	runCLICommand(t, "add", "cron", "hourly_audit", "--project", goProj)

	goTool := string(mustReadTestFile(t, filepath.Join(goProj, "tools", "lookup_order.go")))
	// Verify omitted --lang created a native harnest Go tool file and go.mod manifest without importing sdk/go/unit.
	if !strings.Contains(goTool, "var LookupOrder = harnest.NewTool(") || strings.Contains(goTool, "sdk/go/unit") || !fileExists(filepath.Join(goProj, "go.mod")) {
		t.Fatalf("expected native Go tool and go.mod, got:\n%s", goTool)
	}
	// Verify task and cron also defaulted to Go unit files.
	if !fileExists(filepath.Join(goProj, "tasks", "sync_order.go")) || !fileExists(filepath.Join(goProj, "cron", "hourly_audit.go")) {
		t.Fatalf("expected Go task and cron units in %s", goProj)
	}

	// Case 2: Native project with package.json (and no go.mod) defaults to TypeScript.
	tsProj := filepath.Join(t.TempDir(), "ts-native")
	runCLICommand(t, "init", tsProj, "--framework", "harnest", "--minimal")
	// Seed package.json before running `harnest add tool` without --lang.
	if err := os.WriteFile(filepath.Join(tsProj, "package.json"), []byte(`{"name":"ts-native","type":"module"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLICommand(t, "add", "tool", "lookup_order", "--project", tsProj)
	// Confirm TypeScript unit file was scaffolded.
	if !fileExists(filepath.Join(tsProj, "tools", "lookup_order.ts")) {
		t.Fatalf("expected TypeScript tool unit in %s", tsProj)
	}

	// Case 3: Native project with pyproject.toml defaults to Python.
	pyProj := filepath.Join(t.TempDir(), "py-native")
	runCLICommand(t, "init", pyProj, "--framework", "harnest", "--minimal")
	// Seed pyproject.toml before running `harnest add tool` without --lang.
	if err := os.WriteFile(filepath.Join(pyProj, "pyproject.toml"), []byte("[project]\nname = \"py-native\"\nversion = \"0.1.0\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLICommand(t, "add", "tool", "lookup_order", "--project", pyProj)
	// Confirm Python unit file was scaffolded.
	if !fileExists(filepath.Join(pyProj, "tools", "lookup_order.py")) {
		t.Fatalf("expected Python tool unit in %s", pyProj)
	}
}

// resolveDemoNativeAgentDir returns the sibling demo-native-agent path or skips when unavailable or missing explicit loop framework.
func resolveDemoNativeAgentDir(t *testing.T) string {
	t.Helper()
	root := sourceCheckoutRoot()
	// Skip when running outside a repository checkout.
	if root == "" {
		t.Skip("source checkout root unavailable")
	}
	demoDir := filepath.Clean(filepath.Join(root, "..", "demo-native-agent"))
	// Skip gracefully if the sibling demo-native-agent folder is absent in isolated CI builds.
	if !fileExists(filepath.Join(demoDir, "config.yaml")) {
		t.Skip("sibling demo-native-agent workspace not present")
	}
	// Confirm legacy agent.yaml has been retired from demo-native-agent.
	if fileExists(filepath.Join(demoDir, "agent.yaml")) {
		t.Fatalf("expected demo-native-agent to omit legacy agent.yaml")
	}
	rawCfg, err := os.ReadFile(filepath.Join(demoDir, "config.yaml"))
	// Skip cleanly if the external sibling demo still omits explicit spec.framework.name: harnest.
	if err == nil && !strings.Contains(string(rawCfg), "name: harnest") {
		t.Skip("external sibling demo-native-agent/config.yaml needs explicit spec.framework.name: harnest")
	}
	return demoDir
}

// TestDemoNativeAgentLoadsCleanly verifies the sibling demo-native-agent workspace bundle discovers without duplicate name fields.
func TestDemoNativeAgentLoadsCleanly(t *testing.T) {
	demoDir := resolveDemoNativeAgentDir(t)
	bundle, err := engine.LoadBundle(demoDir)
	// Ensure engine.LoadBundle validates demo-native-agent cleanly.
	if err != nil {
		t.Fatalf("LoadBundle(demo-native-agent) failed: %v", err)
	}
	doc, err := agentir.LoadDeclarativeBundle(demoDir, bundle.Config.Metadata.Name)
	// Ensure declarative folder discovery succeeds and binds OPENAI_MODEL from config.yaml environment.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle(demo-native-agent) failed: %v", err)
	}
	ag := doc.Agents["demo-native-agent"]
	defModel := doc.Models[ag.Model]
	// Verify inherited agent identity, env-backed model binding, and config.yaml OPENAI_MODEL setting.
	if doc.Metadata.Name != "demo-native-agent" || defModel.ModelEnv == nil || *defModel.ModelEnv != "OPENAI_MODEL" || bundle.Config.Spec.Environment["OPENAI_MODEL"] != "glm-5.3-flash:cloud" {
		t.Fatalf("unexpected demo-native-agent IR document: meta=%+v models=%+v env=%+v", doc.Metadata, doc.Models, bundle.Config.Spec.Environment)
	}
}
