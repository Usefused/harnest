// In-process unit.Run NDJSON pipe runner for executing Go tools, tasks, and crons inside --serve-app.
package harnest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

const scalarApprovalStateKey = "__harnest_scalar_state__"

// BridgeDeferTaskEffect captures a deferred task enqueue requested by ctx.DeferTask.
type BridgeDeferTaskEffect struct {
	Task    string         `json:"task"`
	Queue   string         `json:"queue,omitempty"`
	Input   map[string]any `json:"input,omitempty"`
	DelayMs int64          `json:"delay_ms,omitempty"`
	Delay   time.Duration  `json:"delay,omitempty"`
	RunID   string         `json:"run_id,omitempty"`
	CallID  string         `json:"call_id,omitempty"`
}

// BridgeToolEffects bundles deferred side effects emitted by a Go tool or unit.
type BridgeToolEffects struct {
	DeferTasks []BridgeDeferTaskEffect `json:"tasks,omitempty"`
	UIEvents   []map[string]any        `json:"ui_events,omitempty"`
}

// BridgeToolExecuteRequest carries parameters for POST /tool/execute.
type BridgeToolExecuteRequest struct {
	UnitContext      map[string]any `json:"unit_context,omitempty"`
	InvocationID     string         `json:"invocation_id"`
	CallID           string         `json:"call_id"`
	SessionID        string         `json:"session_id,omitempty"`
	Name             string         `json:"name"`
	Input            map[string]any `json:"input"`
	Principal        AuthPrincipal  `json:"principal,omitempty"`
	DeadlineMs       int64          `json:"deadline_ms,omitempty"`
	CallbackURL      string         `json:"callbackUrl,omitempty"`
	CallbackURLAlt   string         `json:"callback_url,omitempty"`
	CallbackToken    string         `json:"callbackToken,omitempty"`
	CallbackTokenAlt string         `json:"callback_token,omitempty"`
}

// effectiveCallback returns the resolved reverse-callback URL and Bearer token when provided.
func (r BridgeToolExecuteRequest) effectiveCallback() (string, string) {
	return firstString(r.CallbackURL, r.CallbackURLAlt), firstString(r.CallbackToken, r.CallbackTokenAlt)
}

// BridgeToolResumeRequest carries parameters for POST /tool/resume after mid-call RequestApproval.
type BridgeToolResumeRequest struct {
	UnitContext      map[string]any `json:"unit_context,omitempty"`
	InvocationID     string         `json:"invocation_id"`
	CallID           string         `json:"call_id"`
	SessionID        string         `json:"session_id,omitempty"`
	Name             string         `json:"name"`
	Input            map[string]any `json:"input,omitempty"`
	Principal        AuthPrincipal  `json:"principal,omitempty"`
	Approved         bool           `json:"approved"`
	Reason           string         `json:"reason,omitempty"`
	State            map[string]any `json:"state,omitempty"`
	DeadlineMs       int64          `json:"deadline_ms,omitempty"`
	CallbackURL      string         `json:"callbackUrl,omitempty"`
	CallbackURLAlt   string         `json:"callback_url,omitempty"`
	CallbackToken    string         `json:"callbackToken,omitempty"`
	CallbackTokenAlt string         `json:"callback_token,omitempty"`
}

// effectiveCallback returns the resolved reverse-callback URL and Bearer token when provided.
func (r BridgeToolResumeRequest) effectiveCallback() (string, string) {
	return firstString(r.CallbackURL, r.CallbackURLAlt), firstString(r.CallbackToken, r.CallbackTokenAlt)
}

// BridgeToolCallResult matches internal/goruntime/contract.ToolCallResult JSON layout.
type BridgeToolCallResult struct {
	Output  any                `json:"output,omitempty"`
	IsErr   bool               `json:"is_error,omitempty"`
	Error   string             `json:"error,omitempty"`
	Effects *BridgeToolEffects `json:"effects,omitempty"`
	Suspend *SuspendInfo       `json:"suspend,omitempty"`
}

type unitHostCall struct {
	Seq  int64          `json:"seq"`
	Op   string         `json:"op"`
	Args map[string]any `json:"args"`
}

type unitWireEnvelope struct {
	V       int             `json:"v"`
	ID      string          `json:"id"`
	Call    *unitHostCall   `json:"call,omitempty"`
	Done    json.RawMessage `json:"done"`
	Suspend *struct {
		Reason  string          `json:"reason"`
		Message string          `json:"message"`
		State   json.RawMessage `json:"state"`
	} `json:"suspend,omitempty"`
	Failed *struct {
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	} `json:"failed,omitempty"`
	Effects []struct {
		DeferTask *struct {
			Task    string `json:"task"`
			Queue   string `json:"queue,omitempty"`
			Input   any    `json:"input"`
			DelayMs int64  `json:"delay_ms,omitempty"`
		} `json:"defer_task,omitempty"`
		UIEvent map[string]any `json:"ui_event,omitempty"`
	} `json:"effects,omitempty"`
}

type pendingUnitCall struct {
	ctx           context.Context
	invocationID  string
	sessionID     string
	callID        string
	principal     AuthPrincipal
	callbackURL   string
	callbackToken string
	replyCh       chan unitWireEnvelope
}

// unitRunner multiplexes concurrent tool/task/cron calls over an in-process unit.Run pipe pair.
type unitRunner struct {
	reg        *Registry
	cronTasks  map[string]string
	hasUnits   bool
	inR        *io.PipeReader
	inW        *io.PipeWriter
	outR       *io.PipeReader
	outW       *io.PipeWriter
	writeMu    sync.Mutex
	pendingMu  sync.Mutex
	pending    map[string]*pendingUnitCall
	seq        atomic.Int64
	doneCh     chan struct{}
	closeOnce  sync.Once
	httpClient *http.Client
}

// newUnitRunner starts an in-process unit.Serve dispatcher for all server-side tools, tasks, crons, and hooks in reg.
func newUnitRunner(reg *Registry, root any) (*unitRunner, error) {
	return newUnitRunnerWithTransport(reg, root, nil)
}

// newUnitRunnerWithTransport starts an in-process unit.Serve dispatcher using an optional custom callback RoundTripper.
func newUnitRunnerWithTransport(reg *Registry, root any, cbTransport http.RoundTripper) (*unitRunner, error) {
	registrations, cronTasks := collectUnitRegistrations(reg)
	hc := &http.Client{Timeout: 2 * time.Minute}
	// Route reverse callbacks through an in-memory RoundTripper when running single-process.
	if cbTransport != nil {
		hc.Transport = cbTransport
	}
	runner := &unitRunner{
		reg:        reg,
		cronTasks:  cronTasks,
		hasUnits:   len(registrations) > 0,
		pending:    make(map[string]*pendingUnitCall),
		doneCh:     make(chan struct{}),
		httpClient: hc,
	}
	// Skip pipe allocation when the project registers no server-executed units.
	if !runner.hasUnits {
		close(runner.doneCh)
		return runner, nil
	}
	// Boot the in-memory io.Pipe worker for registered server units.
	if err := runner.bootPipeLoop(registrations, []unit.Option{unit.WithAppDescription(reg.AppDescriptionProvider(root))}); err != nil {
		return nil, err
	}
	return runner, nil
}

type unitRegistrationProvider interface {
	unitRegistration() (unit.Registration, bool)
}

// appendUnitRegistrations appends executable unit.Registration entries from items onto dst.
func appendUnitRegistrations[T unitRegistrationProvider](dst []unit.Registration, items map[string]T) []unit.Registration {
	for _, item := range items {
		// Include only server-executed units exposing a backing unit.Definition.
		if u, ok := item.unitRegistration(); ok {
			dst = append(dst, u)
		}
	}
	return dst
}

// collectUnitRegistrations snapshots all executable unit.Registrations and CronTask aliases from reg.
func collectUnitRegistrations(reg *Registry) ([]unit.Registration, map[string]string) {
	cronTasks := make(map[string]string)
	// Guard against nil registries.
	if reg == nil {
		return nil, cronTasks
	}
	reg.mu.RLock()
	defer reg.mu.RUnlock()

	var list []unit.Registration
	list = appendUnitRegistrations(list, reg.tools)
	list = appendUnitRegistrations(list, reg.tasks)
	for _, c := range reg.crons {
		// Record CronTask indirections so /tool/execute on cron name invokes its target task.
		if c != nil && c.taskName != "" {
			cronTasks[c.name] = c.taskName
			continue
		}
		// Include inline cron callback units.
		if u, ok := c.unitRegistration(); ok {
			list = append(list, u)
		}
	}
	list = appendUnitRegistrations(list, reg.hookUnits)
	return list, cronTasks
}

// bootPipeLoop binds in-memory io.Pipe streams directly to unit.Serve without touching os.Stdin/os.Stdout.
func (u *unitRunner) bootPipeLoop(registrations []unit.Registration, options []unit.Option) error {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	u.inR, u.inW, u.outR, u.outW = inR, inW, outR, outW

	go func() {
		defer close(u.doneCh)
		_ = unit.Serve(inR, outW, options, registrations...)
		_ = outW.Close()
	}()

	// Send describe handshake on a helper goroutine or synchronously while unit.Serve reads from inR.
	writeErrCh := make(chan error, 1)
	go func() {
		_, werr := inW.Write([]byte(`{"v":1,"id":"__boot__","op":"describe"}` + "\n"))
		writeErrCh <- werr
	}()
	reader := bufio.NewReaderSize(outR, 64<<10)
	bootLine, err := reader.ReadBytes('\n')
	if werr := <-writeErrCh; err == nil && werr != nil {
		err = werr
	}
	// Clean up pipes if boot describe handshake failed.
	if err != nil {
		u.closePipes()
		return err
	}
	var bootEnv unitWireEnvelope
	// Verify that unit.Serve validated all unit declarations cleanly during describe.
	if err := json.Unmarshal(bootLine, &bootEnv); err != nil {
		u.closePipes()
		return fmt.Errorf("decode unit describe handshake: %w", err)
	}
	// Surface unit declaration errors reported during the boot describe call.
	if bootEnv.Failed != nil {
		u.closePipes()
		return fmt.Errorf("invalid unit declaration: %s", bootEnv.Failed.Message)
	}
	go u.readLoop(reader)
	return nil
}

// buildUnitWireCtx formats the unit protocol invocation context map shared by invoke and resume requests.
func buildUnitWireCtx(invID, callID, sessID, userID string, deadlineMs int64, extended map[string]any) map[string]any {
	fields := map[string]any{
		"invocation_id": invID,
		"call_id":       callID,
		"session_id":    sessID,
		"principal":     userID,
		"deadline_ms":   deadlineMs,
	}
	// Allow only non-identity fields from the extended unit context.
	for _, key := range []string{"agent_name", "parent_agent_name", "framework", "is_root", "depth", "metadata", "idempotency_key"} {
		if value, ok := extended[key]; ok {
			fields[key] = value
		}
	}
	return fields
}

// Execute invokes a registered Go tool, task, or cron unit by name.
func (u *unitRunner) Execute(ctx context.Context, req BridgeToolExecuteRequest) BridgeToolCallResult {
	cbURL, cbToken := req.effectiveCallback()
	inputBytes, _ := json.Marshal(req.Input)
	// Ensure null/nil inputs encode as an empty JSON object.
	if len(inputBytes) == 0 || string(inputBytes) == "null" {
		inputBytes = []byte("{}")
	}
	payload := map[string]any{
		"v": 1, "id": "", "op": "invoke", "unit": u.resolveUnitName(req.Name),
		"input": json.RawMessage(inputBytes),
		"ctx":   buildUnitWireCtx(req.InvocationID, req.CallID, req.SessionID, req.Principal.UserID, req.DeadlineMs, req.UnitContext),
	}
	return u.sendUnitRequest(ctx, payload, &pendingUnitCall{
		ctx: ctx, invocationID: req.InvocationID, sessionID: req.SessionID, callID: req.CallID,
		principal: req.Principal, callbackURL: cbURL, callbackToken: cbToken, replyCh: make(chan unitWireEnvelope, 1),
	})
}

// Resume invokes a tool's OnResume handler after a human approval decision.
func (u *unitRunner) Resume(ctx context.Context, req BridgeToolResumeRequest) BridgeToolCallResult {
	cbURL, cbToken := req.effectiveCallback()
	payload := map[string]any{
		"v": 1, "id": "", "op": "resume", "unit": u.resolveUnitName(req.Name),
		"state":    json.RawMessage(encodeResumeStateJSON(req.State)),
		"decision": map[string]any{"approved": req.Approved},
		"ctx":      buildUnitWireCtx(req.InvocationID, req.CallID, req.SessionID, req.Principal.UserID, req.DeadlineMs, req.UnitContext),
	}
	return u.sendUnitRequest(ctx, payload, &pendingUnitCall{
		ctx: ctx, invocationID: req.InvocationID, sessionID: req.SessionID, callID: req.CallID,
		principal: req.Principal, callbackURL: cbURL, callbackToken: cbToken, replyCh: make(chan unitWireEnvelope, 1),
	})
}

// resolveUnitName maps CronTask aliases to their backing Task name.
func (u *unitRunner) resolveUnitName(name string) string {
	trimmed := strings.TrimSpace(name)
	// Follow CronTask target task name when registered.
	if target, ok := u.cronTasks[trimmed]; ok {
		return target
	}
	return trimmed
}

// sendUnitRequest writes one NDJSON request to unit.Run and awaits its correlated reply envelope.
func (u *unitRunner) sendUnitRequest(ctx context.Context, payload map[string]any, pending *pendingUnitCall) BridgeToolCallResult {
	// Return descriptive error immediately when no server units were registered.
	if !u.hasUnits {
		return BridgeToolCallResult{IsErr: true, Error: fmt.Sprintf("no unit named %q registered", payload["unit"])}
	}
	reqID := fmt.Sprintf("call_%d", u.seq.Add(1))
	payload["id"] = reqID

	u.pendingMu.Lock()
	u.pending[reqID] = pending
	u.pendingMu.Unlock()

	defer func() {
		u.pendingMu.Lock()
		delete(u.pending, reqID)
		u.pendingMu.Unlock()
	}()

	// Fail immediately if the pipe writer has closed.
	if err := u.writeLine(payload); err != nil {
		return BridgeToolCallResult{IsErr: true, Error: err.Error()}
	}
	// Wait for either the correlated unit response or caller context cancellation.
	select {
	case env, ok := <-pending.replyCh:
		// Surface pipe shutdown cleanly if server closed mid-call.
		if !ok {
			return BridgeToolCallResult{IsErr: true, Error: "unit runner closed"}
		}
		return translateUnitEnvelope(env, pending.invocationID, pending.callID)
	case <-ctx.Done():
		return BridgeToolCallResult{IsErr: true, Error: ctx.Err().Error()}
	}
}

// translateUnitEnvelope converts a raw unit protocol response into a canonical BridgeToolCallResult.
func translateUnitEnvelope(env unitWireEnvelope, runID, callID string) BridgeToolCallResult {
	// Map unit failures onto IsErr + Error.
	if env.Failed != nil {
		return BridgeToolCallResult{IsErr: true, Error: env.Failed.Message}
	}
	// Map mid-call Ctx.RequestApproval onto SuspendInfo, preserving callID as the resumption handle.
	if env.Suspend != nil {
		return BridgeToolCallResult{
			Suspend: &SuspendInfo{
				Reason:         nonEmptyText(env.Suspend.Reason, "approval"),
				Message:        env.Suspend.Message,
				ContinuationID: callID,
				State:          decodeSuspendStateMap(env.Suspend.State),
			},
		}
	}
	var out any
	// Decode JSON output value when done field is populated.
	if len(env.Done) > 0 {
		_ = json.Unmarshal(env.Done, &out)
	}
	return BridgeToolCallResult{
		Output:  out,
		Effects: translateUnitEffects(env, runID, callID),
	}
}

// translateUnitEffects converts unit defer_task (incl. queue/delay_ms) and ui_event effects into BridgeToolEffects.
func translateUnitEffects(env unitWireEnvelope, runID, callID string) *BridgeToolEffects {
	// Omit effects pointer when the unit emitted no deferred side effects.
	if len(env.Effects) == 0 {
		return nil
	}
	var tasks []BridgeDeferTaskEffect
	var uiEvents []map[string]any
	for _, eff := range env.Effects {
		// Preserve defer_task queue and delay_ms scheduling metadata alongside task input.
		if eff.DeferTask != nil {
			tasks = append(tasks, BridgeDeferTaskEffect{
				Task:    eff.DeferTask.Task,
				Queue:   eff.DeferTask.Queue,
				Input:   coerceToAnyMap(eff.DeferTask.Input),
				DelayMs: eff.DeferTask.DelayMs,
				Delay:   time.Duration(eff.DeferTask.DelayMs) * time.Millisecond,
				RunID:   runID,
				CallID:  callID,
			})
		}
		// Preserve emitted ui_event payloads verbatim for streaming delivery.
		if len(eff.UIEvent) > 0 {
			uiEvents = append(uiEvents, cloneAnyMap(eff.UIEvent))
		}
	}
	// Return nil when no defer_task or ui_event entries were present.
	if len(tasks) == 0 && len(uiEvents) == 0 {
		return nil
	}
	return &BridgeToolEffects{DeferTasks: tasks, UIEvents: uiEvents}
}

// readLoop demultiplexes responses and reverse host callbacks emitted by unit.Run.
func (u *unitRunner) readLoop(reader *bufio.Reader) {
	defer u.failAllPending()
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		// Dispatch non-empty JSON frames before checking EOF.
		if len(trimmed) > 0 {
			u.dispatchFrame(trimmed)
		}
		// Exit loop cleanly when pipe closes.
		if err != nil {
			return
		}
	}
}

// dispatchFrame routes either a reverse host call or a completed unit response.
func (u *unitRunner) dispatchFrame(raw []byte) {
	var env unitWireEnvelope
	// Ignore unparseable frames defensively.
	if json.Unmarshal(raw, &env) != nil {
		return
	}
	u.pendingMu.Lock()
	pending := u.pending[env.ID]
	u.pendingMu.Unlock()
	// Drop stale responses whose caller context already timed out.
	if pending == nil {
		return
	}
	// Spawn reverse host callback in its own goroutine so nested CallTool requests never deadlock readLoop.
	if env.Call != nil {
		go u.handleHostCallback(env.ID, pending, *env.Call)
		return
	}
	// Deliver final unit response without blocking if buffered channel already received a frame.
	select {
	case pending.replyCh <- env:
	default:
	}
}

// handleHostCallback resolves ctx.Storage, ctx.Sandbox, or ctx.CallTool locally first and via callbackURL second.
func (u *unitRunner) handleHostCallback(reqID string, pending *pendingUnitCall, call unitHostCall) {
	val, kind, err := u.executeHostOp(pending, call)
	reply := map[string]any{"seq": call.Seq}
	// Encode either structured host error or JSON ok payload per sdk/go/internal/unit/host.go protocol.
	if err != nil {
		// Default empty host error kinds to generic "error".
		if kind == "" {
			kind = "error"
		}
		reply["error"] = map[string]any{"kind": kind, "message": err.Error()}
	} else {
		// Marshal non-error host call return value as JSON ok payload.
		rawOK, marshalErr := json.Marshal(val)
		// Report unserializable host results as protocol errors rather than panicking.
		if marshalErr != nil {
			reply["error"] = map[string]any{"kind": "error", "message": marshalErr.Error()}
		} else {
			// Embed pre-marshaled JSON bytes under ok.
			reply["ok"] = json.RawMessage(rawOK)
		}
	}
	_ = u.writeLine(map[string]any{"v": 1, "id": reqID, "reply": reply})
}

// executeHostOp dispatches core and extended reverse host operations for a running Go unit.
func (u *unitRunner) executeHostOp(pending *pendingUnitCall, call unitHostCall) (any, string, error) {
	// Route reverse host operations by canonical unit protocol op name.
	switch call.Op {
	case "storage.call":
		return u.handleHostStorageCall(pending, call.Args)
	case "sandbox.run":
		return u.handleHostSandboxCall(pending, call.Args)
	case "tool.call":
		return u.handleHostToolCall(pending, call.Args)
	default:
		return u.dispatchExtendedHostOp(pending, call.Op, call.Args)
	}
}

// handleHostStorageCall checks local registered CustomStores first before forwarding to callbackURL.
func (u *unitRunner) handleHostStorageCall(pending *pendingUnitCall, args map[string]any) (any, string, error) {
	storeName := stringFromMap(args, "name")
	method := stringFromMap(args, "method")
	callArgs := mapFromMap(args, "args")

	u.reg.mu.RLock()
	localStore := u.reg.customStores[storeName]
	u.reg.mu.RUnlock()

	// Execute directly against local CustomStore when registered in Go.
	if localStore != nil {
		res, err := localStore.Call(pending.ctx, method, callArgs)
		return res, "error", err
	}
	// Forward to goruntime callback endpoint when hosted externally.
	if pending.callbackURL != "" {
		return u.forwardHostCallback(pending, "storage.call", args)
	}
	return nil, "not_found", fmt.Errorf("custom store %q is not registered", storeName)
}

// handleHostSandboxCall checks local registered SandboxProviders first before forwarding to callbackURL.
func (u *unitRunner) handleHostSandboxCall(pending *pendingUnitCall, args map[string]any) (any, string, error) {
	sandboxName := stringFromMap(args, "name")
	u.reg.mu.RLock()
	provider := u.reg.sandboxProviders[sandboxName]
	u.reg.mu.RUnlock()

	// Execute directly against local SandboxProvider when registered in Go.
	if provider != nil {
		var files []unit.SandboxFile
		// Decode staged input files when supplied in sandbox.run args.
		if rawFiles, ok := args["files"]; ok && rawFiles != nil {
			encoded, _ := json.Marshal(rawFiles)
			_ = json.Unmarshal(encoded, &files)
		}
		res, err := provider(pending.ctx, SandboxRequest{
			Name:      sandboxName,
			Code:      stringFromMap(args, "code"),
			Files:     files,
			SessionID: pending.sessionID,
			CallID:    pending.callID,
		})
		return res, "error", err
	}
	// Forward to goruntime sandbox executor when callbackURL is configured.
	if pending.callbackURL != "" {
		return u.forwardHostCallback(pending, "sandbox.run", args)
	}
	return nil, "not_found", fmt.Errorf("sandbox %q is not registered", sandboxName)
}

// handleHostToolCall forwards cross-tool invocations to callbackURL (for policy/approval) or executes local Go tools.
func (u *unitRunner) handleHostToolCall(pending *pendingUnitCall, args map[string]any) (any, string, error) {
	// Prefer goruntime callbackURL when provided so approvals, MCP, and Python/WASM tools participate uniformly.
	if pending.callbackURL != "" {
		return u.forwardHostCallback(pending, "tool.call", args)
	}
	toolName := stringFromMap(args, "name")
	res := u.Execute(pending.ctx, BridgeToolExecuteRequest{
		InvocationID: pending.invocationID,
		SessionID:    pending.sessionID,
		CallID:       pending.callID + "_sub",
		Name:         toolName,
		Input:        mapFromMap(args, "input"),
		Principal:    pending.principal,
	})
	// Surface sub-tool failures or mid-call suspensions back to the caller unit.
	if res.IsErr {
		return nil, "error", fmt.Errorf("%s", res.Error)
	}
	// Reject interactive approval suspension inside synchronous nested CallTool invocations.
	if res.Suspend != nil {
		return nil, "denied", fmt.Errorf("nested tool %q requested interactive approval", toolName)
	}
	return res.Output, "", nil
}

// forwardHostCallback posts a reverse callback to goruntime's callbackURL with optional Bearer callbackToken.
func (u *unitRunner) forwardHostCallback(pending *pendingUnitCall, op string, args map[string]any) (any, string, error) {
	bodyBytes, err := json.Marshal(map[string]any{
		"op":            op,
		"invocation_id": pending.invocationID,
		"session_id":    pending.sessionID,
		"call_id":       pending.callID,
		"principal":     pending.principal,
		"args":          args,
	})
	// Surface serialization errors immediately.
	if err != nil {
		return nil, "error", err
	}
	httpReq, err := http.NewRequestWithContext(pending.ctx, http.MethodPost, pending.callbackURL, bytes.NewReader(bodyBytes))
	// Report malformed callbackURL as unavailable host error.
	if err != nil {
		return nil, "unavailable", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// Attach reverse callback Bearer token when supplied by the runtime.
	if pending.callbackToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+pending.callbackToken)
	}
	resp, err := u.httpClient.Do(httpReq)
	// Report network transport failures to callbackURL as unavailable.
	if err != nil {
		return nil, "unavailable", err
	}
	defer resp.Body.Close()
	return decodeForwardedHostReply(resp)
}

// decodeForwardedHostReply parses ok/result/error envelopes returned by a runtime reverse callback endpoint.
func decodeForwardedHostReply(resp *http.Response) (any, string, error) {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var envelope struct {
		OK     json.RawMessage `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  any             `json:"error"`
	}
	// Surface non-2xx HTTP failures when response body is not a structured envelope.
	if json.Unmarshal(raw, &envelope) != nil {
		// Fail on HTTP 4xx/5xx status codes with plain-text bodies.
		if resp.StatusCode >= 400 {
			return nil, "error", fmt.Errorf("callback HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		return nil, "", nil
	}
	// Propagate structured string or object error payloads from the runtime host.
	if envelope.Error != nil {
		return nil, extractHostErrorKind(envelope.Error), fmt.Errorf("%s", extractHostErrorMessage(envelope.Error))
	}
	// Fail on HTTP 4xx/5xx responses that omitted an explicit error field.
	if resp.StatusCode >= 400 {
		return nil, "error", fmt.Errorf("callback HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	target := envelope.OK
	// Accept either "ok" or "result" field from host callback endpoints.
	if len(target) == 0 {
		target = envelope.Result
	}
	var out any
	// Unmarshal non-empty JSON result payload into generic Go value.
	if len(target) > 0 {
		_ = json.Unmarshal(target, &out)
	}
	return out, "", nil
}

// extractHostErrorKind extracts an optional error kind string from a host callback error field.
func extractHostErrorKind(rawErr any) string {
	// Check structured error map for "kind" attribute.
	if m, ok := rawErr.(map[string]any); ok {
		// Return explicit non-empty kind reported by runtime host.
		if k, _ := m["kind"].(string); k != "" {
			return k
		}
	}
	return "error"
}

// extractHostErrorMessage extracts a human-readable message from string or object callback errors.
func extractHostErrorMessage(rawErr any) string {
	// Accept plain string error fields as well as {message: "..."} objects.
	switch v := rawErr.(type) {
	case string:
		return v
	case map[string]any:
		return nonEmptyText(stringFromMap(v, "message"), "host callback failed")
	default:
		return fmt.Sprintf("%v", v)
	}
}

// writeLine serializes value as a single newline-delimited JSON frame onto inW.
func (u *unitRunner) writeLine(value any) error {
	encoded, err := json.Marshal(value)
	// Fail fast on unserializable messages.
	if err != nil {
		return err
	}
	u.writeMu.Lock()
	defer u.writeMu.Unlock()
	// Reject writes after Close has shut down inW.
	if u.inW == nil {
		return fmt.Errorf("unit runner is closed")
	}
	_, err = u.inW.Write(append(encoded, '\n'))
	return err
}

// failAllPending closes any waiting reply channels when readLoop exits.
func (u *unitRunner) failAllPending() {
	u.pendingMu.Lock()
	defer u.pendingMu.Unlock()
	for id, p := range u.pending {
		close(p.replyCh)
		delete(u.pending, id)
	}
}

// Close shuts down the in-process unit.Run loop and closes all pipe file descriptors.
func (u *unitRunner) Close() error {
	// Guard against nil runners.
	if u == nil {
		return nil
	}
	u.closeOnce.Do(func() {
		// Closing inW delivers io.EOF to unit.Run so serve() returns nil cleanly.
		u.writeMu.Lock()
		// Close write end once to signal EOF to unit.Run.
		if u.inW != nil {
			_ = u.inW.Close()
			u.inW = nil
		}
		u.writeMu.Unlock()

		<-u.doneCh
		u.closePipes()
	})
	return nil
}

// closePipes closes any remaining open pipe handles without wrapping typed-nil pointers in interfaces.
func (u *unitRunner) closePipes() {
	// Close each pipe side individually when non-nil.
	if u.inW != nil {
		_ = u.inW.Close()
	}
	if u.outW != nil {
		_ = u.outW.Close()
	}
	if u.inR != nil {
		_ = u.inR.Close()
	}
	if u.outR != nil {
		_ = u.outR.Close()
	}
}

// decodeSuspendStateMap normalizes arbitrary JSON approval state into a map[string]any for SuspendInfo.State.
func decodeSuspendStateMap(raw json.RawMessage) map[string]any {
	trimmed := bytes.TrimSpace(raw)
	// Return nil when no state was attached to RequestApproval.
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	// Preserve JSON objects directly so struct and map states remain transparent.
	if trimmed[0] == '{' {
		var obj map[string]any
		// Return decoded map when raw state is a valid JSON object.
		if json.Unmarshal(trimmed, &obj) == nil {
			return obj
		}
	}
	var scalar any
	_ = json.Unmarshal(trimmed, &scalar)
	return map[string]any{scalarApprovalStateKey: scalar}
}

// encodeResumeStateJSON restores the original JSON state bytes passed to RequestApproval.
func encodeResumeStateJSON(state map[string]any) []byte {
	// Encode absent state as JSON null.
	if state == nil {
		return []byte("null")
	}
	// Unwrap scalar approval state sentinel when present.
	if scalar, wrapped := state[scalarApprovalStateKey]; wrapped && len(state) == 1 {
		raw, err := json.Marshal(scalar)
		// Return unwrapped scalar JSON when marshaling succeeded.
		if err == nil {
			return raw
		}
	}
	raw, err := json.Marshal(state)
	// Fall back to JSON null if state map contains unserializable values.
	if err != nil {
		return []byte("null")
	}
	return raw
}

// coerceToAnyMap converts a deferred task input struct or map into a map[string]any.
func coerceToAnyMap(val any) map[string]any {
	// Return nil cleanly when no input was passed.
	if val == nil {
		return nil
	}
	// Clone map[string]any directly without extra JSON round-trip.
	if m, ok := val.(map[string]any); ok {
		return cloneAnyMap(m)
	}
	raw, err := json.Marshal(val)
	// Ignore unserializable task inputs safely.
	if err != nil {
		return nil
	}
	var out map[string]any
	// Wrap scalar JSON inputs under "value" so task input remains a map.
	if json.Unmarshal(raw, &out) != nil {
		return map[string]any{"value": val}
	}
	return out
}
