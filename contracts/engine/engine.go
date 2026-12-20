// Package engine launches or attaches to a Harnest runtime engine for black-box contract tests.
package engine

import (
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"harnest.dev/harnest/contracts/fakellm"
)

const (
	// EnvEngine selects the target engine ("python", "loop", or "url").
	EnvEngine = "HARNEST_CONTRACT_ENGINE"
	// EnvCLI overrides the path to the harnest CLI binary.
	EnvCLI = "HARNEST_CONTRACT_CLI"
	// EnvPython overrides the Python executable used by the python engine.
	EnvPython = "HARNEST_CONTRACT_PYTHON"
	// EnvURL supplies a pre-started server base URL when EnvEngine is "url".
	EnvURL = "HARNEST_CONTRACT_URL"

	// NamePython identifies the v0.5.1 Python engine (ADK/LangGraph).
	NamePython = "python"
	// NameLoop identifies the Go native loop engine (beta).
	NameLoop = "loop"
	// NameURL attaches to an already-running engine URL without spawning a process.
	NameURL = "url"

	defaultStartupTimeout = 60 * time.Second
	defaultFakeModel      = "gpt-4o-mini"
	defaultFakeAPIKey     = "sk-fake-contract"
)

// Capabilities records the transport and feature surface discovered from GET /agent.
type Capabilities struct {
	// Framework is the reported runtime framework (e.g. "adk", "langgraph", "harnest").
	Framework string
	// Mode is the reported authoring mode (e.g. "managed", "advanced").
	Mode string
	// Endpoints maps advertised endpoint keys from /agent to their URL paths.
	Endpoints map[string]string
	// A2A reports whether agentCard is advertised.
	A2A bool
	// AGUI reports whether agui is advertised.
	AGUI bool
	// Live reports whether live WebSocket transport is advertised.
	Live bool
	// OpenAPI reports whether openapi is advertised.
	OpenAPI bool
	// Assets reports whether session asset endpoints are advertised.
	Assets bool
	// Feedback reports whether feedback endpoints are advertised.
	Feedback bool
	// OnlineEval reports whether online evaluation endpoints are advertised.
	OnlineEval bool
}

// Spec configures how Start launches or attaches to an engine instance.
type Spec struct {
	// Engine overrides EnvEngine when non-empty ("python", "loop", or "url").
	Engine string
	// Fixture names a subdirectory under contracts/fixtures/<engine>/.
	Fixture string
	// Env holds additional or overriding environment variables for the spawned server.
	Env map[string]string
	// FakeLLM points the engine's OpenAI-compatible model configuration at a scripted server.
	FakeLLM *fakellm.Server
	// Playground overrides the CLI --playground flag when non-nil.
	Playground *bool
	// ExtraArgs appends extra arguments to `harnest serve`.
	ExtraArgs []string
	// StartupTimeout bounds waiting for GET /healthz (defaults to 60s).
	StartupTimeout time.Duration
}

// Engine represents one running engine server under test.
type Engine struct {
	// Name is the active engine identifier ("python", "loop", or "url").
	Name string
	// BaseURL is the HTTP base URL without a trailing slash.
	BaseURL string
	// Dir is the temporary copy of the fixture directory (empty for NameURL).
	Dir string
	// Client is a preconfigured HTTP client for calling the server.
	Client *http.Client
	// Capabilities summarizes the surface discovered from GET /agent after startup.
	Capabilities Capabilities
	// FakeLLM is the attached scripted model server, if any.
	FakeLLM *fakellm.Server

	cmd  *exec.Cmd
	logs *syncBuffer
	done chan error
}

// Selected returns the configured engine name, defaulting to NamePython.
func Selected() string {
	val := strings.TrimSpace(strings.ToLower(os.Getenv(EnvEngine)))
	// Default to the stable v0.5.1 Python engine when no override is configured.
	if val == "" {
		return NamePython
	}
	return val
}

// Start launches a fixture under the selected engine (or attaches to EnvURL) and registers cleanup.
func Start(t testing.TB, spec Spec) *Engine {
	t.Helper()
	name := strings.TrimSpace(strings.ToLower(spec.Engine))
	// Fall back to the environment selector when the test did not pin an engine.
	if name == "" {
		name = Selected()
	}
	// External URL mode skips local process management altogether.
	if name == NameURL {
		return attachURL(t, spec)
	}
	// Validate supported local engine names early with a clear diagnostic.
	if name != NamePython && name != NameLoop {
		t.Fatalf("engine: unsupported engine %q (expected %q, %q, or %q)", name, NamePython, NameLoop, NameURL)
	}
	return spawnLocal(t, name, spec)
}

// Logs returns the captured stdout and stderr emitted by a spawned engine process.
func (e *Engine) Logs() string {
	// Attached URL targets have no local process output buffer.
	if e.logs == nil {
		return ""
	}
	return e.logs.String()
}

// URL joins a path (with or without leading slash) onto BaseURL.
func (e *Engine) URL(path string) string {
	// Ensure a single slash separates the base URL and relative route path.
	if !strings.HasPrefix(path, "/") {
		return e.BaseURL + "/" + path
	}
	return e.BaseURL + path
}

// attachURL connects to an already-running server specified by EnvURL.
func attachURL(t testing.TB, spec Spec) *Engine {
	t.Helper()
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv(EnvURL)), "/")
	// Reject URL mode without an explicit target endpoint.
	if baseURL == "" {
		t.Fatalf("engine: %s=%s requires %s to be set", EnvEngine, NameURL, EnvURL)
	}
	client := newHTTPClient()
	timeout := effectiveTimeout(spec.StartupTimeout)
	// Confirm the external server is reachable before running conformance assertions.
	if err := waitForHealthz(client, baseURL, nil, timeout); err != nil {
		t.Fatalf("engine: external server %s failed healthz: %v", baseURL, err)
	}
	return &Engine{
		Name:         NameURL,
		BaseURL:      baseURL,
		Client:       client,
		Capabilities: probeCapabilities(client, baseURL),
		FakeLLM:      spec.FakeLLM,
	}
}

// spawnLocal copies the fixture, starts `harnest serve`, waits for healthz, and wires teardown.
func spawnLocal(t testing.TB, name string, spec Spec) *Engine {
	t.Helper()
	cli := resolveCLI(t)
	fixtureName := spec.Fixture
	// Default to the shared "core" fixture when callers omit a specific variant.
	if fixtureName == "" {
		fixtureName = "core"
	}
	srcDir, err := fixturePath(name, fixtureName)
	// Fail clearly if the requested fixture directory does not exist.
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	workDir := filepath.Join(t.TempDir(), fixtureName)
	// Copy the fixture so runtime artifacts (SQLite DBs, .harnest cache) never pollute the repo.
	if err := copyDir(srcDir, workDir); err != nil {
		t.Fatalf("engine: copy fixture %s: %v", srcDir, err)
	}
	port, err := freePort()
	// Fail early if loopback port allocation fails.
	if err != nil {
		t.Fatalf("engine: reserve port: %v", err)
	}
	args := buildServeArgs(name, workDir, port, spec)
	cmd := exec.Command(cli, args...)
	cmd.Dir = workDir
	cmd.Env = buildEnv(name, spec)
	// Place the server in its own process group so cleanup terminates child workers cleanly.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	logs := &syncBuffer{max: 256 * 1024}
	cmd.Stdout = logs
	cmd.Stderr = logs
	// Abort immediately if the CLI binary cannot be spawned.
	if err := cmd.Start(); err != nil {
		t.Fatalf("engine: start %s %v: %v", cli, args, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { stopProcess(cmd, done) })

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := newHTTPClient()
	timeout := effectiveTimeout(spec.StartupTimeout)
	// Poll /healthz and include captured server logs on startup failure or early exit.
	if err := waitForHealthz(client, baseURL, done, timeout); err != nil {
		t.Fatalf("engine: %s (%s) failed to become healthy at %s: %v\n--- server logs ---\n%s",
			name, fixtureName, baseURL, err, logs.String())
	}
	return &Engine{
		Name:         name,
		BaseURL:      baseURL,
		Dir:          workDir,
		Client:       client,
		Capabilities: probeCapabilities(client, baseURL),
		FakeLLM:      spec.FakeLLM,
		cmd:          cmd,
		logs:         logs,
		done:         done,
	}
}

// newHTTPClient constructs a cookie-aware HTTP client matching real browser and SDK sessions.
func newHTTPClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Timeout: 30 * time.Second, Jar: jar}
}

// buildServeArgs constructs the CLI argument list for `harnest serve`.
func buildServeArgs(name, workDir string, port int, spec Spec) []string {
	args := []string{"serve", workDir, "--host", "127.0.0.1", "--port", fmt.Sprintf("%d", port)}
	// Pass the configured Python interpreter explicitly for python-engine runs.
	if name == NamePython {
		if py := resolvePython(); py != "" {
			args = append(args, "--python", py)
		}
	}
	// Honor an explicit playground toggle so tests can verify both enabled and disabled modes.
	if spec.Playground != nil {
		args = append(args, fmt.Sprintf("--playground=%t", *spec.Playground))
	}
	return append(args, spec.ExtraArgs...)
}

// buildEnv merges inherited environment variables, fake LLM settings, and test overrides.
func buildEnv(name string, spec Spec) []string {
	overrides := map[string]string{
		"OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT": "NO_CONTENT",
		"ADK_CAPTURE_MESSAGE_CONTENT_IN_SPANS":               "false",
	}
	// Point OpenAI-compatible SDKs and LiteLLM at the deterministic fake model server.
	if spec.FakeLLM != nil {
		overrides["OPENAI_BASE_URL"] = spec.FakeLLM.URL()
		overrides["OPENAI_API_BASE"] = spec.FakeLLM.URL()
		overrides["OPENAI_API_KEY"] = defaultFakeAPIKey
		overrides["OPENAI_MODEL"] = defaultFakeModel
	}
	// Ensure python-engine subprocesses inherit the resolved interpreter path.
	if name == NamePython {
		if py := resolvePython(); py != "" {
			overrides["HARNEST_PYTHON"] = py
		}
	}
	// Let per-test environment variables win over harness defaults.
	for k, v := range spec.Env {
		overrides[k] = v
	}
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		// Drop inherited entries that are replaced by overrides to avoid duplicate keys.
		if ok {
			if _, replaced := overrides[key]; replaced {
				continue
			}
		}
		env = append(env, entry)
	}
	for k, v := range overrides {
		env = append(env, k+"="+v)
	}
	return env
}

// resolveCLI locates the harnest CLI binary from EnvCLI or PATH.
func resolveCLI(t testing.TB) string {
	t.Helper()
	// Prefer an explicit CLI override so CI and local runs can pin a built binary.
	if explicit := strings.TrimSpace(os.Getenv(EnvCLI)); explicit != "" {
		return explicit
	}
	path, err := exec.LookPath("harnest")
	// Fail with actionable guidance when no CLI binary is configured or installed.
	if err != nil {
		t.Fatalf("engine: %s not set and 'harnest' not found on PATH: %v", EnvCLI, err)
	}
	return path
}

// resolvePython locates the Python interpreter from EnvPython or the repository .venv.
func resolvePython() string {
	// Respect an explicit interpreter override first.
	if explicit := strings.TrimSpace(os.Getenv(EnvPython)); explicit != "" {
		return explicit
	}
	root, err := repoRoot()
	// Skip fallback lookup when running outside the source repository.
	if err != nil {
		return ""
	}
	candidate := filepath.Join(root, ".venv", "bin", "python")
	// Use the repository virtualenv when present so editable harnest packages load directly.
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate
	}
	return ""
}

// effectiveTimeout returns d when positive, otherwise defaultStartupTimeout.
func effectiveTimeout(d time.Duration) time.Duration {
	// Apply the harness default when callers leave the timeout unset.
	if d > 0 {
		return d
	}
	return defaultStartupTimeout
}

// stopProcess sends SIGTERM to the engine process group and falls back to SIGKILL after 5s.
func stopProcess(cmd *exec.Cmd, done <-chan error) {
	// Nothing to stop if the command never launched.
	if cmd == nil || cmd.Process == nil {
		return
	}
	pgid := cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-done:
		return
	case <-time.After(5 * time.Second):
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}
