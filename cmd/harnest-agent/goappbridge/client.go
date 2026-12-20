// Spawns compiled .harnest/bin/agent-app --serve-app workers and populates goruntime.BuildOptions over authenticated loopback HTTP.
package goappbridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/httpserver"
	"harnest.dev/harnest/internal/goruntime/llm"
)

const (
	startupHandshakeTimeout = 15 * time.Second
	defaultRPCRequestTimout = 5 * time.Minute
	shutdownGraceTimeout    = 5 * time.Second
	maxBridgeResponseBytes  = 32 << 20
	maxStderrCaptureBytes   = 16 << 10
)

// Bridge manages a running `agent-app --serve-app` child process and its authenticated loopback HTTP client.
type Bridge struct {
	baseURL      string
	token        string
	httpClient   *http.Client
	streamClient *http.Client
	cmd          *exec.Cmd
	stdin        io.Closer
	doneCh       chan error
	stderr       *tailBuffer
	callbacks    func() contract.HarnessCallbacks
	cbServerOnce sync.Once
	cbServerURL  string
	cbServerTok  string
	cbServerStop func()
	inproc       bool
	inprocClose  func(context.Context) error
	closeOnce    sync.Once
	closeErr     error
}

// BuildRuntime attaches any compiled Go App sidecar in artifactDir to opts, invokes goruntime.BuildFull, and cleans up on build failure.
func BuildRuntime(
	ctx context.Context,
	doc *agentir.Document,
	artifactDir string,
	opts goruntime.BuildOptions,
) (*goruntime.WiredRuntime, error) {
	var rtHolder *goruntime.WiredRuntime
	bridge, err := Attach(ctx, doc, artifactDir, &opts, func() contract.HarnessCallbacks {
		// Return runtime-assembled HarnessCallbacks once BuildFull completes.
		if rtHolder != nil && rtHolder.Runtime != nil {
			return rtHolder.Callbacks
		}
		return nil
	})
	// Abort before runtime assembly if the Go App worker failed to start or handshake.
	if err != nil {
		return nil, err
	}
	rt, err := goruntime.BuildFull(ctx, doc, artifactDir, opts)
	// Shut down the spawned agent-app process immediately if goruntime assembly fails before taking ownership.
	if err != nil {
		if bridge != nil {
			_ = bridge.Close(context.Background())
		}
		return nil, err
	}
	rtHolder = rt
	return rt, nil
}

// Attach loads .harnest/go-app.json if present, starts `agent-app --serve-app`, and wires all advertised capabilities into opts.
func Attach(
	ctx context.Context,
	doc *agentir.Document,
	artifactDir string,
	opts *goruntime.BuildOptions,
	callbacksFn func() contract.HarnessCallbacks,
) (*Bridge, error) {
	inprocStarterMu.RLock()
	starter := inprocStarter
	inprocStarterMu.RUnlock()
	// Run single-process in memory with zero child binaries or TCP sockets when an in-process starter is linked.
	if starter != nil {
		return attachInProcess(ctx, starter, doc, opts, callbacksFn)
	}
	meta, ok, err := LoadMetadata(artifactDir)
	// Return early without spawning anything when no Go App metadata is present or when loading fails.
	if err != nil || !ok {
		return nil, err
	}
	bridge, err := startProcess(ctx, artifactDir, meta.Binary, callbacksFn)
	// Surface binary launch or handshake timeout failures before building goruntime.
	if err != nil {
		return nil, err
	}
	bridge.populateBuildOptions(doc, meta.Capabilities, opts)
	return bridge, nil
}

// startProcess spawns `<binary> --serve-app` with a random 32-byte hex token and reads its `{"addr": ...}` handshake line.
func startProcess(
	ctx context.Context,
	artifactDir, binaryRel string,
	callbacksFn func() contract.HarnessCallbacks,
) (*Bridge, error) {
	token, err := generateBridgeToken()
	// Fail closed if OS cryptographic randomness is unavailable.
	if err != nil {
		return nil, err
	}
	binPath := filepath.Join(artifactDir, filepath.FromSlash(binaryRel))
	// Use context.Background for the long-lived daemon so a short startup/request context does not kill the sidecar prematurely.
	cmd := exec.Command(binPath, "--serve-app")
	cmd.Dir = artifactDir
	cmd.Env = append(os.Environ(), AppBridgeTokenEnv+"="+token, "HARNEST_PARENT_LIFELINE=stdin")

	stdinPipe, err := cmd.StdinPipe()
	// Abort if stdin lifeline pipe allocation fails.
	if err != nil {
		return nil, fmt.Errorf("open agent-app stdin: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	// Abort if stdout pipe allocation fails.
	if err != nil {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("open agent-app stdout: %w", err)
	}
	stderr := &tailBuffer{limit: maxStderrCaptureBytes}
	cmd.Stderr = stderr
	// Surface missing binary or exec permission errors clearly.
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("start Go app worker %s: %w", binPath, err)
	}
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Wait()
	}()
	addr, err := awaitHandshakeAddr(ctx, stdoutPipe, doneCh, stderr)
	// Kill the child process if it failed to announce a valid listening address in time.
	if err != nil {
		_ = stdinPipe.Close()
		_ = killAndWait(cmd, doneCh)
		return nil, err
	}
	return &Bridge{
		baseURL:      "http://" + addr,
		token:        token,
		httpClient:   &http.Client{Timeout: defaultRPCRequestTimout},
		streamClient: &http.Client{},
		cmd:          cmd,
		stdin:        stdinPipe,
		doneCh:       doneCh,
		stderr:       stderr,
		callbacks:    callbacksFn,
	}, nil
}

// awaitHandshakeAddr reads the first stdout JSON line `{"addr": "127.0.0.1:<port>"}` and drains subsequent stdout asynchronously.
func awaitHandshakeAddr(ctx context.Context, stdout io.ReadCloser, doneCh <-chan error, stderr *tailBuffer) (string, error) {
	type handshakeResult struct {
		addr string
		err  error
	}
	resCh := make(chan handshakeResult, 1)
	go func() {
		reader := bufio.NewReader(stdout)
		line, readErr := reader.ReadBytes('\n')
		// Drain remaining stdout until EOF so future logs never block the worker pipe.
		go func() { _, _ = io.Copy(io.Discard, reader) }()
		// Report EOF or pipe errors before JSON decoding.
		if readErr != nil && len(bytes.TrimSpace(line)) == 0 {
			resCh <- handshakeResult{err: readErr}
			return
		}
		var payload struct {
			Addr string `json:"addr"`
		}
		// Reject non-JSON or blank-address first lines.
		if err := json.Unmarshal(bytes.TrimSpace(line), &payload); err != nil || strings.TrimSpace(payload.Addr) == "" {
			resCh <- handshakeResult{err: fmt.Errorf("invalid agent-app handshake %q", strings.TrimSpace(string(line)))}
			return
		}
		resCh <- handshakeResult{addr: strings.TrimSpace(payload.Addr)}
	}()

	timer := time.NewTimer(startupHandshakeTimeout)
	defer timer.Stop()
	select {
	case res := <-resCh:
		// Attach captured stderr tail whenever handshake fails.
		if res.err != nil {
			return "", fmt.Errorf("agent-app startup failed: %w (%s)", res.err, stderr.String())
		}
		return res.addr, nil
	case waitErr := <-doneCh:
		return "", fmt.Errorf("agent-app exited during startup (%v): %s", waitErr, stderr.String())
	case <-ctx.Done():
		return "", ctx.Err()
	case <-timer.C:
		return "", fmt.Errorf("timed out waiting for agent-app --serve-app handshake (%s)", stderr.String())
	}
}

// Start satisfies contract.ManagedResource (the worker process is already started and verified during Attach).
func (b *Bridge) Start(context.Context) error {
	return nil
}

// Close posts /shutdown to agent-app, tears down any reverse callback listener, and terminates the worker process cleanly.
func (b *Bridge) Close(ctx context.Context) error {
	// Guard against nil bridge receivers.
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		// Clean up in-process app resources directly without subprocess or HTTP /shutdown calls.
		if b.inproc {
			if b.inprocClose != nil {
				shutCtx, cancel := context.WithTimeout(nonNilContext(ctx), shutdownGraceTimeout)
				defer cancel()
				b.closeErr = b.inprocClose(shutCtx)
			}
			return
		}
		// Stop the reverse tool-callback HTTP server if one was lazily started.
		if b.cbServerStop != nil {
			b.cbServerStop()
		}
		shutCtx, cancel := context.WithTimeout(nonNilContext(ctx), shutdownGraceTimeout)
		defer cancel()
		var out map[string]any
		_ = b.postJSON(shutCtx, "/shutdown", map[string]any{}, &out)
		// Close stdin lifeline pipe so the worker exits even if HTTP /shutdown was unreachable.
		if b.stdin != nil {
			_ = b.stdin.Close()
		}
		b.closeErr = waitOrTerminate(b.cmd, b.doneCh, shutdownGraceTimeout)
	})
	return b.closeErr
}

// populateBuildOptions wires tools, hooks, model lifecycles, stores, skills, credentials, telemetry, sandboxes, routes, and teardown into opts.
func (b *Bridge) populateBuildOptions(doc *agentir.Document, caps Capabilities, opts *goruntime.BuildOptions) {
	b.populateToolsAndHooks(doc, caps, opts)
	b.populateModelsAndPolicies(caps, opts)
	b.populateStoresAndProviders(caps, opts)
	b.populateRoutesAndResources(caps, opts)
}

// populateToolsAndHooks wires native_go tool/task/cron executors and lifecycle phase hooks into opts.
func (b *Bridge) populateToolsAndHooks(doc *agentir.Document, caps Capabilities, opts *goruntime.BuildOptions) {
	b.wireNativeGoUnits(doc, opts)
	prevFactory := opts.ToolFactory
	opts.ToolFactory = func(ctx context.Context, id string, spec agentir.ToolSpec, baseDir string) (contract.ToolExecutor, error) {
		// Resolve native_go units directly to this bridge whenever NativeGoTools map did not pre-match.
		if spec.Runtime.Kind == "native_go" {
			return &toolProxy{bridge: b, symbol: resolveNativeSymbol(id, spec.Name, spec.Runtime.Symbol)}, nil
		}
		// Delegate non-native_go units to any pre-existing caller ToolFactory.
		if prevFactory != nil {
			return prevFactory(ctx, id, spec, baseDir)
		}
		return nil, nil
	}
	// Register GlobalHooks proxy only when the Go App advertised at least one lifecycle phase.
	if len(caps.Phases) > 0 {
		opts.GlobalHooks = newHookProxy(b, caps.Phases, caps.PhaseCounts)
	}
}

// populateModelsAndPolicies wires ModelLifecycle streaming tags, ModelProvider factories, LLMClient proxy, OutputPolicy, and FeedbackConfig.
func (b *Bridge) populateModelsAndPolicies(caps Capabilities, opts *goruntime.BuildOptions) {
	wireModelLifecycleTags(caps.ModelLifecycles, opts)
	providers := b.registerBridgeModelProviders(caps.ModelProviders)
	// Wrap LLMClient whenever the Go App advertises custom ModelLifecycles or ModelProviders.
	if len(caps.ModelLifecycles) > 0 || len(providers) > 0 {
		fallback := opts.LLMClient
		// Construct default stdlib LLM HTTPClient for models that do not route through agent-app.
		if fallback == nil {
			fallback = llm.NewHTTPClient(opts.HTTPClient)
		}
		opts.LLMClient = &llmStreamProxy{bridge: b, fallback: fallback, providers: providers}
	}
	applyBridgePolicyOverrides(caps, opts)
}

// wireModelLifecycleTags registers modelLifecycleTag entries for every advertised Go ModelLifecycle model ID.
func wireModelLifecycleTags(modelIDs []string, opts *goruntime.BuildOptions) {
	if len(modelIDs) == 0 {
		return
	}
	if opts.ModelLifecycles == nil {
		opts.ModelLifecycles = make(map[string]llm.ModelLifecycle, len(modelIDs))
	}
	for _, modelID := range modelIDs {
		opts.ModelLifecycles[modelID] = modelLifecycleTag{modelID: modelID}
	}
}

// applyBridgePolicyOverrides copies manifest OutputPolicy and FeedbackConfig when caller did not supply overrides.
func applyBridgePolicyOverrides(caps Capabilities, opts *goruntime.BuildOptions) {
	if opts.OutputPolicy == nil && caps.OutputPolicy != nil {
		cp := *caps.OutputPolicy
		opts.OutputPolicy = &cp
	}
	if opts.FeedbackConfig == nil && caps.FeedbackConfig != nil {
		cp := *caps.FeedbackConfig
		opts.FeedbackConfig = &cp
	}
}

// registerBridgeModelProviders registers bridge-backed llm.ProviderFactory entries for each advertised ModelProvider name.
func (b *Bridge) registerBridgeModelProviders(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	providers := make(map[string]struct{}, len(names))
	factory := func(_ llm.ModelConfig, _ *http.Client) (llm.Client, error) {
		return &providerStreamClient{bridge: b}, nil
	}
	for _, raw := range names {
		key := normalizeProviderKey(raw)
		// Skip blank entries so invalid manifest values cannot shadow provider resolution.
		if key == "" {
			continue
		}
		providers[key] = struct{}{}
		llm.RegisterModelProvider(key, factory)
	}
	return providers
}

// populateStoresAndProviders wires session, asset, memory, durability, custom stores, credentials, skills, telemetry, and sandboxes.
func (b *Bridge) populateStoresAndProviders(caps Capabilities, opts *goruntime.BuildOptions) {
	b.wireStorageProxies(caps, opts)
	// Proxy ResolveCredential calls when the Go App registered a CredentialProvider.
	if caps.CredentialProvider {
		opts.CredentialProvider = &credentialProxy{bridge: b}
	}
	// Proxy each named dynamic SkillSource advertised by the Go App.
	if len(caps.SkillSources) > 0 {
		if opts.SkillSources == nil {
			opts.SkillSources = make(map[string]contract.SkillSource, len(caps.SkillSources))
		}
		for _, srcName := range caps.SkillSources {
			opts.SkillSources[srcName] = &skillSourceProxy{bridge: b, source: srcName}
		}
	}
	// Proxy completed telemetry spans when the Go App registered a SpanExporter.
	if caps.TelemetryExporter {
		opts.SpanExporters = append(opts.SpanExporters, &spanExporterProxy{bridge: b})
	}
	// Proxy each custom SandboxProvider registered in the Go App.
	if len(caps.SandboxProviders) > 0 {
		if opts.SandboxProviders == nil {
			opts.SandboxProviders = make(map[string]contract.SandboxExecutor, len(caps.SandboxProviders))
		}
		for _, name := range caps.SandboxProviders {
			opts.SandboxProviders[name] = &sandboxProxy{bridge: b, name: name}
		}
	}
}

// populateRoutesAndResources appends custom HTTP route proxies alongside Playground routes and registers shutdown teardown.
func (b *Bridge) populateRoutesAndResources(caps Capabilities, opts *goruntime.BuildOptions) {
	routeHandler := b.customRouteHandler()
	for _, pattern := range caps.HTTPRoutes {
		opts.CustomRoutes = append(opts.CustomRoutes, httpserver.CustomRoute{
			Pattern: pattern,
			Handler: routeHandler,
		})
	}
	opts.Resources = append(opts.Resources, b)
}

// postJSON sends an authenticated JSON POST request to path on the agent-app loopback bridge and decodes target.
func (b *Bridge) postJSON(ctx context.Context, path string, body any, target any) error {
	payload, err := json.Marshal(body)
	// Fail fast if request payload serialization fails.
	if err != nil {
		return fmt.Errorf("marshal bridge request %s: %w", path, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+path, bytes.NewReader(payload))
	// Surface invalid request construction errors.
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.token)
	resp, err := b.httpClient.Do(req)
	// Propagate connection or context deadline failures.
	if err != nil {
		return fmt.Errorf("call Go app bridge %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBridgeResponseBytes))
	// Surface truncated or broken HTTP body reads.
	if err != nil {
		return fmt.Errorf("read Go app bridge %s: %w", path, err)
	}
	// Extract error text from non-2xx JSON responses before failing.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeBridgeHTTPError(path, resp.StatusCode, raw)
	}
	// Skip JSON unmarshaling when caller does not need the response body.
	if target == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, target)
}

// decodeBridgeHTTPError extracts {"error": "..."} from a non-2xx bridge reply or falls back to raw status text.
func decodeBridgeHTTPError(path string, status int, raw []byte) error {
	var parsed struct {
		Error string `json:"error"`
	}
	// Return clean authored error string when the worker returned a standard JSON error envelope.
	if json.Unmarshal(raw, &parsed) == nil && strings.TrimSpace(parsed.Error) != "" {
		return fmt.Errorf("%s", parsed.Error)
	}
	return fmt.Errorf("Go app bridge %s returned HTTP %d: %s", path, status, strings.TrimSpace(string(raw)))
}

// generateBridgeToken creates a 32-byte cryptographically random hex token for loopback bridge auth.
func generateBridgeToken() (string, error) {
	var buf [32]byte
	// Read 32 random bytes from the OS CSPRNG.
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate bridge token: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// waitOrTerminate waits up to grace for doneCh before sending Process.Kill.
func waitOrTerminate(cmd *exec.Cmd, doneCh <-chan error, grace time.Duration) error {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-doneCh:
		return nil
	case <-timer.C:
		return killAndWait(cmd, doneCh)
	}
}

// killAndWait terminates cmd forcefully and drains doneCh.
func killAndWait(cmd *exec.Cmd, doneCh <-chan error) error {
	// Kill process if OS handle exists.
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	<-doneCh
	return nil
}

// nonNilContext returns ctx when non-nil, falling back to context.Background().
func nonNilContext(ctx context.Context) context.Context {
	// Prevent nil-context panics during teardown.
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// tailBuffer retains up to limit trailing bytes written to stderr for startup diagnostics.
type tailBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

// Write appends p while bounding memory to b.limit trailing bytes.
func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	// Trim oldest bytes when captured stderr exceeds the configured cap.
	if b.limit > 0 && len(b.buf) > b.limit {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.limit:]...)
	}
	return len(p), nil
}

// String returns the trimmed stderr diagnostic text captured so far.
func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}
