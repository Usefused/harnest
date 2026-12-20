// Package wasm owns the pure-Go wazero WebAssembly executor for Fused tools.
package wasm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// defaultMemoryLimitPages caps guest linear memory at 16 MiB (256 * 64 KiB) when unspecified.
	defaultMemoryLimitPages uint32 = 256
	// maxWasmPages is the 32-bit WebAssembly architectural ceiling (4 GiB).
	maxWasmPages uint32 = 65536
	// defaultMaxOutputBytes bounds captured WASI stdout/stderr to match the 4 MiB protocol cap.
	defaultMaxOutputBytes = 4 * 1024 * 1024
	// defaultTimeout bounds single-call WASM execution when no per-tool timeout is configured.
	defaultTimeout = 30 * time.Second
)

// Config configures a compiled WebAssembly tool executor.
type Config struct {
	ModuleBytes      []byte
	ModuleName       string
	MemoryLimitPages uint32
	Timeout          time.Duration
	Callbacks        contract.HarnessCallbacks
	Env              map[string]string
	Args             []string
	MaxOutputBytes   int
	AllowedPaths     []string
	AllowedOps       []string
}

// Executor runs a compiled WebAssembly module per tool call using wazero and WASI.
type Executor struct {
	runtime        wazero.Runtime
	compiled       wazero.CompiledModule
	cfg            Config
	timeout        time.Duration
	maxOutputBytes int
}

// NewExecutor compiles module bytes, applies memory limits, and registers WASI and Fused host modules.
func NewExecutor(ctx context.Context, cfg Config) (*Executor, error) {
	// Reject empty module payloads before initializing a runtime.
	if len(cfg.ModuleBytes) == 0 {
		return nil, fmt.Errorf("wasm module bytes must be non-empty")
	}
	limitPages, err := resolveMemoryLimit(cfg.MemoryLimitPages)
	// Fail fast on out-of-range memory caps so wazero never panics on invalid config.
	if err != nil {
		return nil, err
	}
	// Enable context cancellation checks so infinite guest loops abort cleanly on timeout.
	rCfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(limitPages).
		WithCloseOnContextDone(true)
	rt := wazero.NewRuntimeWithConfig(ctx, rCfg)

	// Clean up the runtime if host-module setup or compilation fails.
	if err := setupRuntimeModules(ctx, rt); err != nil {
		_ = rt.Close(ctx)
		return nil, err
	}
	compiled, err := rt.CompileModule(ctx, cfg.ModuleBytes)
	// Surface invalid WASM binary bytes at construction time instead of per-call.
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("compile wasm module: %w", err)
	}
	return &Executor{
		runtime:        rt,
		compiled:       compiled,
		cfg:            cfg,
		timeout:        resolveTimeout(cfg.Timeout),
		maxOutputBytes: resolveMaxOutput(cfg.MaxOutputBytes),
	}, nil
}

// NewExecutorFromToolSpec loads a compiled .wasm entrypoint declared in agentir.ToolSpec into an Executor.
func NewExecutorFromToolSpec(
	ctx context.Context,
	tool agentir.ToolSpec,
	baseDir string,
	callbacks contract.HarnessCallbacks,
	memoryLimitPages uint32,
) (*Executor, error) {
	// Ensure only wasm-kind tools are wired to the wazero executor.
	if tool.Runtime.Kind != "wasm" {
		return nil, fmt.Errorf("tool %q runtime.kind is %q, expected %q", tool.Name, tool.Runtime.Kind, "wasm")
	}
	wasmPath, err := resolveWasmPath(tool, baseDir)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(wasmPath)
	if err != nil {
		return nil, fmt.Errorf("read wasm entrypoint %s: %w", wasmPath, err)
	}
	return NewExecutor(ctx, Config{
		ModuleBytes:      raw,
		ModuleName:       tool.Name,
		MemoryLimitPages: memoryLimitPages,
		Timeout:          resolveSpecTimeout(tool.Options),
		Callbacks:        callbacks,
	})
}

// resolveWasmPath resolves the configured .wasm module or legacy entrypoint path and enforces baseDir containment.
func resolveWasmPath(tool agentir.ToolSpec, baseDir string) (string, error) {
	wasmPath := ""
	// Prefer canonical runtime.module path and fall back to runtime.entrypoint for legacy callers.
	if tool.Runtime.Module != nil && *tool.Runtime.Module != "" {
		wasmPath = *tool.Runtime.Module
	} else if tool.Runtime.Entrypoint != nil && *tool.Runtime.Entrypoint != "" {
		wasmPath = *tool.Runtime.Entrypoint
	}
	if wasmPath == "" {
		return "", fmt.Errorf("wasm tool %q requires runtime.module", tool.Name)
	}
	// Resolve relative .wasm paths against baseDir when provided.
	if !filepath.IsAbs(wasmPath) && baseDir != "" {
		wasmPath = filepath.Join(baseDir, wasmPath)
	}
	// Enforce canonical containment whenever a baseDir boundary is supplied.
	if baseDir != "" {
		return ensureContainedInBase(tool.Name, baseDir, wasmPath)
	}
	return wasmPath, nil
}

// ensureContainedInBase canonicalizes baseDir and target via Abs+EvalSymlinks and rejects escapes.
func ensureContainedInBase(toolName, baseDir, target string) (string, error) {
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve wasm base dir %q: %w", baseDir, err)
	}
	realBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		return "", fmt.Errorf("canonicalize wasm base dir %q: %w", baseDir, err)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("resolve wasm path %q for tool %q: %w", target, toolName, err)
	}
	realTarget, err := filepath.EvalSymlinks(absTarget)
	if err != nil {
		return "", fmt.Errorf("canonicalize wasm path %q for tool %q: %w", target, toolName, err)
	}
	rel, err := filepath.Rel(realBase, realTarget)
	// Reject relative escapes ("..", "../...") and cross-volume absolute paths.
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("wasm tool %q path %q escapes base directory %q", toolName, target, baseDir)
	}
	return realTarget, nil
}

// resolveSpecTimeout extracts a positive per-tool timeout from ToolOptionsSpec when present.
func resolveSpecTimeout(opts *agentir.ToolOptionsSpec) time.Duration {
	if opts != nil && opts.TimeoutSeconds != nil && *opts.TimeoutSeconds > 0 {
		return time.Duration(*opts.TimeoutSeconds) * time.Second
	}
	return 0
}

// resolveMemoryLimit normalizes and bounds the WASM linear-memory page ceiling.
func resolveMemoryLimit(pages uint32) (uint32, error) {
	// Use the default 16 MiB bound when callers omit an explicit limit.
	if pages == 0 {
		return defaultMemoryLimitPages, nil
	}
	// Reject values above the 32-bit WebAssembly maximum to avoid wazero config panics.
	if pages > maxWasmPages {
		return 0, fmt.Errorf("wasm memory limit %d pages exceeds maximum %d", pages, maxWasmPages)
	}
	return pages, nil
}

// resolveTimeout picks the per-call deadline, falling back to the default when non-positive.
func resolveTimeout(timeout time.Duration) time.Duration {
	// Fall back to a bounded default so misbehaving modules cannot hang indefinitely.
	if timeout <= 0 {
		return defaultTimeout
	}
	return timeout
}

// resolveMaxOutput picks the stdout/stderr byte limit for WASI buffers.
func resolveMaxOutput(limit int) int {
	// Enforce the 4 MiB output ceiling unless callers explicitly specify another positive cap.
	if limit <= 0 {
		return defaultMaxOutputBytes
	}
	return limit
}

// setupRuntimeModules instantiates WASI snapshot preview1 and the Fused host module.
func setupRuntimeModules(ctx context.Context, rt wazero.Runtime) error {
	// Provide standard WASI streams, clocks, and exit semantics expected by Go/Rust/JS WASM toolchains.
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		return fmt.Errorf("instantiate wasi_snapshot_preview1: %w", err)
	}
	// Register Fused reverse-call host functions so guests can invoke harness callbacks.
	if err := instantiateHostModule(ctx, rt); err != nil {
		return fmt.Errorf("instantiate harnest host module: %w", err)
	}
	return nil
}

// Close releases the compiled module and underlying wazero runtime.
func (e *Executor) Close(ctx context.Context) error {
	// Guard against nil receivers when callers defer Close defensively.
	if e == nil || e.runtime == nil {
		return nil
	}
	return e.runtime.Close(ctx)
}

// Execute invokes the compiled WASM module over WASI stdin/stdout with per-call timeout and callbacks.
func (e *Executor) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	// Guard against invoking a closed or uninitialized executor.
	if e == nil || e.runtime == nil || e.compiled == nil {
		return contract.ToolCallResult{}, fmt.Errorf("wasm executor is not initialized")
	}
	execCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	payload, err := encodeCallInput(execCtx, call)
	// Return serialization errors immediately without spawning a guest instance.
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	// Attach per-call callbacks, request metadata, and op bounds so host_call enforces policy.
	execCtx = withCallContext(execCtx, call, e.cfg.Callbacks, e.cfg.AllowedOps...)

	stdoutBuf := &boundedBuffer{max: e.maxOutputBytes}
	stderrBuf := &boundedBuffer{max: e.maxOutputBytes}
	modCfg := e.buildModuleConfig(payload, stdoutBuf, stderrBuf)

	exitErr := e.runModule(execCtx, modCfg)
	// Surface context timeouts and cancellations as runtime errors rather than tool failures.
	if ctxErr := execCtx.Err(); ctxErr != nil {
		return contract.ToolCallResult{}, fmt.Errorf("wasm tool %q aborted: %w", call.Name, ctxErr)
	}
	// Reject truncated stdout instead of parsing a partial JSON payload as text success.
	if stdoutBuf.truncated {
		return errorResult(fmt.Sprintf("wasm tool %q stdout exceeded %d byte limit", call.Name, e.maxOutputBytes)), nil
	}
	return interpretOutcome(call.Name, call.CallID, exitErr, stdoutBuf.Bytes(), stderrBuf.Bytes())
}

// buildModuleConfig constructs an isolated anonymous module configuration for a single call.
func (e *Executor) buildModuleConfig(stdin []byte, stdout, stderr *boundedBuffer) wazero.ModuleConfig {
	// Use an empty name so concurrent calls can instantiate the same CompiledModule safely.
	modCfg := wazero.NewModuleConfig().
		WithName("").
		WithStdin(bytes.NewReader(stdin)).
		WithStdout(stdout).
		WithStderr(stderr).
		WithSysWalltime().
		WithSysNanotime()
	// Deny host filesystem mounts by default; only mount explicitly granted read-only paths.
	if len(e.cfg.AllowedPaths) > 0 {
		modCfg = modCfg.WithFSConfig(buildAllowedFSConfig(e.cfg.AllowedPaths))
	}
	// Forward configured WASI argv only when explicitly supplied.
	if len(e.cfg.Args) > 0 {
		modCfg = modCfg.WithArgs(e.cfg.Args...)
	}
	// Forward explicit environment variables while keeping host process secrets isolated.
	for k, v := range e.cfg.Env {
		modCfg = modCfg.WithEnv(k, v)
	}
	return modCfg
}

// buildAllowedFSConfig mounts each explicitly permitted directory read-only into WASI.
func buildAllowedFSConfig(paths []string) wazero.FSConfig {
	fsCfg := wazero.NewFSConfig()
	for _, spec := range paths {
		hostDir, guestDir := splitMountSpec(spec)
		if hostDir == "" {
			continue
		}
		fsCfg = fsCfg.WithReadOnlyDirMount(hostDir, guestDir)
	}
	return fsCfg
}

// splitMountSpec parses "hostDir:guestDir" or maps "dir" to the same guest path.
func splitMountSpec(spec string) (string, string) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return "", ""
	}
	if host, guest, ok := strings.Cut(trimmed, ":"); ok && host != "" && guest != "" {
		return host, guest
	}
	return trimmed, trimmed
}

// runModule instantiates the guest module (running _start) and executes fallback run() for reactor modules.
func (e *Executor) runModule(ctx context.Context, modCfg wazero.ModuleConfig) error {
	mod, err := e.runtime.InstantiateModule(ctx, e.compiled, modCfg)
	// Close the per-call module instance with an uncanceled background context so cleanup always succeeds.
	if mod != nil {
		defer func() { _ = mod.Close(context.Background()) }()
	}
	// Return startup or _start failure immediately; callers inspect sys.ExitError codes.
	if err != nil {
		return err
	}
	// Support reactor-style modules that export "run" instead of WASI "_start".
	if _, hasStart := e.compiled.ExportedFunctions()["_start"]; !hasStart {
		if runFn := mod.ExportedFunction("run"); runFn != nil {
			_, runErr := runFn.Call(ctx)
			return runErr
		}
	}
	return nil
}

// encodeCallInput builds the JSON stdin envelope expected by WASI tools including extended ctx metadata.
func encodeCallInput(ctx context.Context, call contract.ToolCallRequest) ([]byte, error) {
	input := call.Input
	// Normalize nil input maps to an empty JSON object for consistent guest parsing.
	if input == nil {
		input = map[string]any{}
	}
	ctxObj := map[string]any{
		"invocation_id": call.InvocationID,
		"call_id":       call.CallID,
		"session_id":    call.SessionID,
		"tool_name":     call.Name,
		"principal":     nonEmptyOrNil(call.Principal.UserID),
		"deadline_ms":   remainingDeadlineMS(ctx),
	}
	populateExtendedWireCtx(ctx, call, ctxObj)
	envelope := map[string]any{
		"input": input,
		"ctx":   ctxObj,
	}
	raw, err := json.Marshal(envelope)
	// Wrap encoding failures with context about the failing tool call.
	if err != nil {
		return nil, fmt.Errorf("encode wasm input for %q: %w", call.Name, err)
	}
	return append(raw, '\n'), nil
}

// nonEmptyOrNil returns nil for empty strings so principal serializes as JSON null per PROTOCOL.md.
func nonEmptyOrNil(val string) any {
	trimmed := strings.TrimSpace(val)
	// Preserve JSON null when no caller principal identifier is set.
	if trimmed == "" {
		return nil
	}
	return trimmed
}

// remainingDeadlineMS computes the positive millisecond budget remaining on ctx, or nil if unbounded.
func remainingDeadlineMS(ctx context.Context) any {
	// Return nil cleanly when callers pass a nil context.
	if ctx == nil {
		return nil
	}
	deadline, ok := ctx.Deadline()
	// Emit JSON null when no deadline is attached to ctx.
	if !ok {
		return nil
	}
	remaining := time.Until(deadline).Milliseconds()
	// Clamp expired or sub-millisecond deadlines to 0 so wire budgets stay non-negative.
	if remaining < 0 {
		return int64(0)
	}
	return remaining
}

// interpretOutcome translates WASI exit status and stdout/stderr payloads into a ToolCallResult.
func interpretOutcome(toolName, callID string, runErr error, stdout, stderr []byte) (contract.ToolCallResult, error) {
	exitCode, nonZero := extractExitCode(runErr)
	// Treat runtime/trap errors unrelated to a zero proc_exit as tool execution failures.
	if runErr != nil && !nonZero && exitCode != 0 {
		return contract.ToolCallResult{}, fmt.Errorf("execute wasm tool %q: %w", toolName, runErr)
	}
	trimmed := bytes.TrimSpace(stdout)
	// Handle empty stdout: non-zero exit yields an error result; zero exit returns nil output.
	if len(trimmed) == 0 {
		if nonZero {
			return errorResult(formatExitError(toolName, exitCode, stderr)), nil
		}
		return contract.ToolCallResult{Output: nil}, nil
	}
	return parseStdoutOutcome(toolName, callID, trimmed, nonZero, exitCode, stderr), nil
}

// extractExitCode distinguishes WASI proc_exit codes from hard WASM runtime traps.
func extractExitCode(err error) (uint32, bool) {
	if err == nil {
		return 0, false
	}
	var exitErr *sys.ExitError
	// Unwrap sys.ExitError to inspect whether the module exited with 0 (success) or non-zero.
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		return code, code != 0
	}
	return 1, false
}

// parseStdoutOutcome decodes the WASI stdout JSON envelope or falls back to text/exit diagnostics.
func parseStdoutOutcome(toolName, callID string, trimmed []byte, nonZero bool, exitCode uint32, stderr []byte) contract.ToolCallResult {
	var envelope map[string]any
	// Parse structured JSON envelopes first so {"output": ...}, {"error": ...}, {"suspend": ...}, and {"effects": ...} work uniformly.
	if err := json.Unmarshal(trimmed, &envelope); err == nil && envelope != nil {
		return interpretJSONEnvelope(toolName, callID, envelope, nonZero, exitCode, stderr)
	}
	// Non-JSON stdout is a failure on non-zero exit and plain text output on exit 0.
	if nonZero {
		return errorResult(formatExitError(toolName, exitCode, stderr))
	}
	return contract.ToolCallResult{Output: string(trimmed)}
}

// interpretJSONEnvelope extracts error, suspend, effects, and output fields from a decoded WASM JSON result.
func interpretJSONEnvelope(toolName, callID string, envelope map[string]any, nonZero bool, exitCode uint32, stderr []byte) contract.ToolCallResult {
	if errVal, hasErr := envelope["error"]; hasErr && errVal != nil {
		return errorResult(formatErrorValue(errVal))
	}
	// Reject non-zero exits unless the guest explicitly returned a structured error payload.
	if nonZero {
		return errorResult(formatExitError(toolName, exitCode, stderr))
	}
	effects := parseWasmEffects(envelope["effects"])
	if suspendRaw, ok := envelope["suspend"].(map[string]any); ok && suspendRaw != nil {
		return contract.ToolCallResult{
			Suspend: parseWasmSuspend(suspendRaw, callID),
			Effects: effects,
		}
	}
	if outVal, hasOut := envelope["output"]; hasOut {
		return contract.ToolCallResult{Output: outVal, Effects: effects}
	}
	return contract.ToolCallResult{Output: envelope, Effects: effects}
}

// parseWasmSuspend converts a JSON suspend map emitted by a WASM tool into contract.SuspendInfo.
func parseWasmSuspend(m map[string]any, callID string) *contract.SuspendInfo {
	reason := firstString(m, "reason")
	if reason == "" {
		reason = "approval"
	}
	contID := firstString(m, "continuation_id")
	if contID == "" {
		contID = callID
	}
	info := &contract.SuspendInfo{
		Reason:         reason,
		ContinuationID: contID,
		Message:        firstString(m, "message"),
	}
	if payload, ok := m["payload"].(map[string]any); ok {
		info.Payload = payload
	}
	if state, ok := m["state"].(map[string]any); ok {
		info.State = state
	} else if m["state"] != nil {
		info.State = map[string]any{"value": m["state"]}
	}
	return info
}

// parseWasmEffects converts either object-shaped or array-shaped effects into contract.ToolEffects.
func parseWasmEffects(raw any) *contract.ToolEffects {
	if raw == nil {
		return nil
	}
	if arr, ok := raw.([]any); ok {
		return parseWasmEffectArray(arr)
	}
	if obj, ok := raw.(map[string]any); ok {
		return parseWasmEffectObject(obj)
	}
	return nil
}

// parseWasmEffectArray converts protocol v1 array effects into contract.ToolEffects.
func parseWasmEffectArray(items []any) *contract.ToolEffects {
	out := &contract.ToolEffects{}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if dt, ok := m["defer_task"].(map[string]any); ok {
			out.DeferTasks = append(out.DeferTasks, decodeDeferTask(dt))
		}
		if ui, ok := m["ui_event"].(map[string]any); ok {
			out.UIEvents = append(out.UIEvents, ui)
		}
	}
	if len(out.DeferTasks) == 0 && len(out.UIEvents) == 0 {
		return nil
	}
	return out
}

// parseWasmEffectObject converts canonical {"tasks": [...], "ui_events": [...]} into contract.ToolEffects.
func parseWasmEffectObject(obj map[string]any) *contract.ToolEffects {
	out := &contract.ToolEffects{}
	if tasks, ok := obj["tasks"].([]any); ok {
		for _, item := range tasks {
			if dt, ok := item.(map[string]any); ok {
				out.DeferTasks = append(out.DeferTasks, decodeDeferTask(dt))
			}
		}
	}
	if events, ok := obj["ui_events"].([]any); ok {
		for _, item := range events {
			if ev, ok := item.(map[string]any); ok {
				out.UIEvents = append(out.UIEvents, ev)
			}
		}
	}
	if len(out.DeferTasks) == 0 && len(out.UIEvents) == 0 {
		return nil
	}
	return out
}

// decodeDeferTask converts a JSON defer-task object into contract.DeferTaskEffect.
func decodeDeferTask(m map[string]any) contract.DeferTaskEffect {
	input, _ := m["input"].(map[string]any)
	return contract.DeferTaskEffect{
		Task:   firstString(m, "task"),
		Queue:  firstString(m, "queue"),
		Input:  input,
		Delay:  extractDelay(m),
		RunID:  firstString(m, "run_id"),
		CallID: firstString(m, "call_id"),
	}
}

// formatErrorValue turns a JSON "error" field into a readable error string.
func formatErrorValue(val any) string {
	// Return string error messages directly without extra JSON quoting.
	if s, ok := val.(string); ok {
		return s
	}
	encoded, err := json.Marshal(val)
	// Fall back to fmt formatting if re-marshaling unexpectedly fails.
	if err != nil {
		return fmt.Sprintf("%v", val)
	}
	return string(encoded)
}

// formatExitError formats a non-zero WASI exit status along with any captured stderr text.
func formatExitError(toolName string, code uint32, stderr []byte) string {
	errText := strings.TrimSpace(string(stderr))
	// Include captured stderr when available so guests' panic or failure messages reach callers.
	if errText != "" {
		return fmt.Sprintf("wasm tool %q exited with code %d: %s", toolName, code, errText)
	}
	return fmt.Sprintf("wasm tool %q exited with code %d", toolName, code)
}

// errorResult constructs a structured tool-level error result.
func errorResult(msg string) contract.ToolCallResult {
	return contract.ToolCallResult{IsErr: true, Error: msg}
}

// boundedBuffer captures WASI stream output up to a hard byte ceiling.
type boundedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

// Write appends up to the configured byte limit without failing the WASI write call.
func (b *boundedBuffer) Write(p []byte) (int, error) {
	remaining := b.max - b.buf.Len()
	// Discard excess bytes after reaching the cap while recording truncation for callers.
	if remaining <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

// Bytes returns the captured output slice.
func (b *boundedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}
