// Ordered lifecycle hook execution and HookRequest-to-HookResponse state merging for Harnest by Fused.
package harnest

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
)

// hookRunState threads mutable request/response state across ordered listeners within one phase execution.
type hookRunState struct {
	req      HookRequest
	resp     HookResponse
	modelReq *ModelCallRequest
}

// RunHookPhase executes all listeners registered for req.Phase in ascending order and returns a merged HookResponse.
func (r *Registry) RunHookPhase(ctx context.Context, req HookRequest) HookResponse {
	listeners := r.orderedListeners(req.Phase)
	// Return an empty response fast when no listeners are registered for this phase.
	if len(listeners) == 0 {
		return HookResponse{}
	}
	st := &hookRunState{req: cloneHookRequest(req)}
	for _, listener := range listeners {
		before := st.resp
		err := listener.fn(ctx, st)
		// Treat DropEvent as an intentional event omission rather than an execution failure.
		if errors.Is(err, DropEvent) {
			st.resp.DropEvent = true
			return st.resp
		}
		// Stop executing remaining hooks and record Error when a listener rejects or fails.
		if err != nil {
			st.resp.Error = err.Error()
			return st.resp
		}
		// Stop immediately if a listener already set DropEvent or Error directly.
		if st.resp.DropEvent || st.resp.Error != "" {
			return st.resp
		}
		st.threadRewrites(before)
	}
	return st.resp
}

// threadRewrites shows the next listener what this one rewrote, and lets the latest rewrite win.
func (st *hookRunState) threadRewrites(before HookResponse) {
	switch st.req.Phase {
	case PhaseAfterInvoke, PhaseAfterModel:
		st.threadOutput(before, "text")
	case PhaseAfterTool:
		st.threadOutput(before, "output", "result")
	case PhaseBeforeInvoke:
		st.setPayload(st.resp.RewrittenInput, "input")
	case PhaseBeforeTool:
		// The runtime accepts only argument objects here.
		if args, ok := st.resp.RewrittenInput.(map[string]any); ok {
			st.setPayload(args, "input", "args")
		}
	}
}

// threadOutput resolves FinishResult and RewrittenOutput to whichever this listener changed and publishes it under keys.
func (st *hookRunState) threadOutput(before HookResponse, keys ...string) {
	finishChanged := !reflect.DeepEqual(before.FinishResult, st.resp.FinishResult)
	outputChanged := !reflect.DeepEqual(before.RewrittenOutput, st.resp.RewrittenOutput)
	// Clear the older field, because the runtime would otherwise prefer FinishResult regardless of order.
	if outputChanged && !finishChanged {
		st.resp.FinishResult = nil
	} else if finishChanged && !outputChanged {
		st.resp.RewrittenOutput = nil
	}
	value := st.resp.FinishResult
	if value == nil {
		value = st.resp.RewrittenOutput
	}
	// Text hooks read a string even when an earlier listener returned structured data.
	if _, isText := value.(string); value != nil && !isText && keys[0] == "text" {
		raw, err := json.Marshal(value)
		if err != nil {
			return
		}
		value = string(raw)
	}
	st.setPayload(value, keys...)
}

// setPayload stores a rewritten value for later listeners; nil means nothing was rewritten.
func (st *hookRunState) setPayload(value any, keys ...string) {
	if value == nil {
		return
	}
	// Direct callers may dispatch a phase without a payload.
	if st.req.Payload == nil {
		st.req.Payload = map[string]any{}
	}
	for _, key := range keys {
		st.req.Payload[key] = value
	}
}

// orderedListeners returns a snapshot of phase listeners sorted by ascending order and registration sequence.
func (r *Registry) orderedListeners(phase string) []registeredHook {
	// Guard against nil registries.
	if r == nil {
		return nil
	}
	r.mu.RLock()
	raw := r.hooks[phase]
	// Avoid slice allocation when phase has no registered hooks.
	if len(raw) == 0 {
		r.mu.RUnlock()
		return nil
	}
	cp := append([]registeredHook(nil), raw...)
	r.mu.RUnlock()

	sort.SliceStable(cp, func(i, j int) bool {
		// Sort primarily by explicit WithOrder priority, breaking ties by registration sequence.
		if cp[i].order != cp[j].order {
			return cp[i].order < cp[j].order
		}
		return cp[i].seq < cp[j].seq
	})
	return cp
}

// cloneHookRequest creates isolated map copies so chained listeners can evolve state cleanly.
func cloneHookRequest(req HookRequest) HookRequest {
	cp := req
	cp.Headers = cloneStringMap(req.Headers)
	cp.Query = cloneStringMap(req.Query)
	cp.Metadata = cloneAnyMap(req.Metadata)
	cp.State = cloneAnyMap(req.State)
	cp.ServerState = cloneAnyMap(req.ServerState)
	cp.Payload = cloneAnyMap(req.Payload)
	cp.Principal = AuthPrincipal{
		UserID:      req.Principal.UserID,
		Claims:      cloneAnyMap(req.Principal.Claims),
		Credentials: cloneStringMap(req.Principal.Credentials),
	}
	return cp
}

// runAuthenticateHook executes an OnAuthenticate callback and threads any returned AuthPrincipal forward.
func runAuthenticateHook(ctx context.Context, st *hookRunState, fn func(context.Context, AuthRequest) (*AuthPrincipal, error)) error {
	authReq := AuthRequest{
		Method:   st.req.Method,
		Path:     st.req.Path,
		Headers:  cloneStringMap(st.req.Headers),
		Query:    cloneStringMap(st.req.Query),
		Metadata: cloneAnyMap(st.req.Metadata),
		Payload:  cloneAnyMap(st.req.Payload),
	}
	principal, err := fn(ctx, authReq)
	// Propagate authentication rejections directly.
	if err != nil {
		return err
	}
	// Record authenticated principal on response and subsequent hooks when non-nil.
	if principal != nil {
		cp := *principal
		st.resp.Principal = &cp
		st.req.Principal = cp
	}
	return nil
}

// buildAgentContext constructs an AgentContext from the active hookRunState.
func buildAgentContext(st *hookRunState) *AgentContext {
	return &AgentContext{
		Framework:        st.req.Framework,
		AgentName:        firstString(st.req.AgentName, stringFromMap(st.req.Payload, "agent")),
		InvocationID:     st.req.InvocationID,
		SessionID:        st.req.SessionID,
		Principal:        st.req.Principal,
		Metadata:         st.req.Metadata,
		State:            st.req.State,
		ServerState:      st.req.ServerState,
		Payload:          st.req.Payload,
		StateDelta:       cloneAnyMap(st.resp.StateDelta),
		ServerStateDelta: cloneAnyMap(st.resp.ServerState),
		FinishResult:     st.resp.FinishResult,
		RewrittenInput:   st.resp.RewrittenInput,
		RewrittenOutput:  st.resp.RewrittenOutput,
	}
}

// commitAgentContext writes mutated Payload, StateDelta, ServerStateDelta, and rewrite/finish fields back onto hookRunState.
func commitAgentContext(st *hookRunState, ac *AgentContext) {
	// Persist payload updates for downstream hooks and the runtime caller.
	if len(ac.Payload) > 0 {
		st.req.Payload = ac.Payload
		st.resp.Payload = ac.Payload
	}
	// Persist non-empty state deltas when the hook added state updates.
	if len(ac.StateDelta) > 0 {
		st.resp.StateDelta = ac.StateDelta
	}
	commitCommonMutations(st, ac.ServerStateDelta, ac.FinishResult, ac.RewrittenInput, ac.RewrittenOutput)
}

// commitCommonMutations propagates server-state delta, finish, and input/output rewrites onto HookResponse.
func commitCommonMutations(st *hookRunState, serverDelta map[string]any, finish, rewrittenIn, rewrittenOut any) {
	// Merge non-empty server-private state delta into both request and response snapshots.
	if len(serverDelta) > 0 {
		st.req.ServerState = mergeAnyMaps(st.req.ServerState, serverDelta)
		st.resp.ServerState = mergeAnyMaps(st.resp.ServerState, serverDelta)
	}
	// Record early terminal finish value when populated by the hook.
	if finish != nil {
		st.resp.FinishResult = finish
	}
	// Record rewritten input payload when populated by the hook.
	if rewrittenIn != nil {
		st.resp.RewrittenInput = rewrittenIn
	}
	// Record rewritten output payload when populated by the hook.
	if rewrittenOut != nil {
		st.resp.RewrittenOutput = rewrittenOut
	}
}

// mergeAnyMaps returns a shallow union of base and overlay, allocating lazily when needed.
func mergeAnyMaps(base, overlay map[string]any) map[string]any {
	out := cloneAnyMap(base)
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

// runAgentHook executes a BeforeAgent or AfterAgent callback and records payload/state mutations.
func runAgentHook(ctx context.Context, st *hookRunState, fn func(context.Context, *AgentContext) error) error {
	ac := buildAgentContext(st)
	// Abort immediately if the listener returns an error.
	if err := fn(ctx, ac); err != nil {
		return err
	}
	commitAgentContext(st, ac)
	return nil
}

// runOnEventHook executes an OnEvent callback with extracted event type and data.
func runOnEventHook(ctx context.Context, st *hookRunState, fn func(context.Context, *AgentContext, AgentEvent) error) error {
	ac := buildAgentContext(st)
	ev := AgentEvent{
		Type: stringFromMap(st.req.Payload, "type"),
		Data: mapFromMap(st.req.Payload, "data"),
	}
	// Propagate DropEvent sentinel or listener errors to RunHookPhase.
	if err := fn(ctx, ac, ev); err != nil {
		return err
	}
	// Persist modified event data back into Payload when listener mutated ev.Data.
	if ev.Data != nil {
		ac.Payload["data"] = ev.Data
	}
	commitAgentContext(st, ac)
	return nil
}

// runAgentErrorHook executes an OnAgentError observer with the error message reported in Payload.
func runAgentErrorHook(ctx context.Context, st *hookRunState, fn func(context.Context, *AgentContext, error) error) error {
	ac := buildAgentContext(st)
	msg := firstString(stringFromMap(st.req.Payload, "message"), stringFromMap(st.req.Payload, "error"))
	return fn(ctx, ac, errors.New(nonEmptyText(msg, "agent error")))
}

// buildModelContext constructs a read-only ModelContext from the active hookRunState.
func buildModelContext(st *hookRunState) ModelContext {
	return ModelContext{
		Framework:    st.req.Framework,
		AgentName:    st.req.AgentName,
		InvocationID: st.req.InvocationID,
		SessionID:    st.req.SessionID,
		Step:         intFromMap(st.req.Payload, "step"),
		Principal:    st.req.Principal,
		Metadata:     cloneAnyMap(st.req.Metadata),
		State:        cloneAnyMap(st.req.State),
		ServerState:  cloneAnyMap(st.req.ServerState),
	}
}

// initialModelCallRequest decodes the starting ModelCallRequest from HookRequest.Payload on the first BeforeModel hook.
func initialModelCallRequest(payload map[string]any) ModelCallRequest {
	req := ModelCallRequest{
		Model:            stringFromMap(payload, "model"),
		Provider:         stringFromMap(payload, "provider"),
		SystemDirectives: sliceOfStringsFromMap(payload, "system_directives"),
	}
	// Populate Tools only when payload explicitly supplied a tool inventory so nil vs [] stays exact.
	if _, hasTools := payload["tools"]; hasTools {
		req.Tools = sliceOfStringsFromMap(payload, "tools")
	}
	// Decode optional messages array when passed by the runtime loop.
	if rawMsgs, ok := payload["messages"]; ok && rawMsgs != nil {
		encoded, err := json.Marshal(rawMsgs)
		// Unmarshal normalized JSON messages when serialization succeeded.
		if err == nil {
			_ = json.Unmarshal(encoded, &req.Messages)
		}
	}
	return req
}

// runBeforeModelHook threads an immutable ModelCallRequest across ordered BeforeModel listeners and populates HookResponse.
func runBeforeModelHook(ctx context.Context, st *hookRunState, fn func(context.Context, ModelContext, ModelCallRequest) (ModelCallRequest, error)) error {
	// Initialize tracked ModelCallRequest once so chained listeners build on prior overrides.
	if st.modelReq == nil {
		initReq := initialModelCallRequest(st.req.Payload)
		st.modelReq = &initReq
	}
	updated, err := fn(ctx, buildModelContext(st), *st.modelReq)
	// Stop immediately when BeforeModel rejects the call.
	if err != nil {
		return err
	}
	st.modelReq = &updated
	applyModelRequestToResponse(&st.resp, updated)
	return nil
}

// applyModelRequestToResponse projects fluent ModelCallRequest mutations onto canonical HookResponse fields.
func applyModelRequestToResponse(resp *HookResponse, req ModelCallRequest) {
	// Populate model_override when WithModel was called.
	if req.modelOverridden && strings.TrimSpace(req.Model) != "" {
		resp.ModelOverride = req.Model
	}
	// Populate hide_tools when HideTools was called.
	if len(req.hiddenTools) > 0 {
		resp.HideTools = append([]string(nil), req.hiddenTools...)
	}
	// Populate allowed_tools when AllowTools was called, or when HideTools filtered an explicit initial Tools slice.
	if req.hasAllowOverride {
		resp.AllowedTools = append([]string(nil), req.allowedTools...)
	} else if len(req.hiddenTools) > 0 && req.Tools != nil {
		// Emit the remaining visible tools so runtimes enforcing AllowedTools apply HideTools too.
		resp.AllowedTools = append([]string(nil), req.Tools...)
	}
	// Populate system_directives when AppendDirective added instructions.
	if len(req.SystemDirectives) > 0 {
		resp.SystemDirectives = append([]string(nil), req.SystemDirectives...)
	}
	// Populate short_circuit_text when ShortCircuit was invoked.
	if text, ok := req.ShortCircuitText(); ok {
		resp.ShortCircuitText = &text
	}
	// Populate rewritten_messages when WithMessages replaced the conversation history.
	if req.messagesOverridden {
		resp.RewrittenMessages = append([]ModelMessage(nil), req.Messages...)
	}
}

// runAfterModelHook executes an AfterModel listener with completed turn details.
func runAfterModelHook(ctx context.Context, st *hookRunState, fn func(context.Context, ModelContext, ModelCallResponse) error) error {
	return fn(ctx, buildModelContext(st), buildModelCallResponse(st))
}

// runAfterModelMutatorHook executes a mutable AfterModelMutator listener and commits output, finish, and state mutations.
func runAfterModelMutatorHook(ctx context.Context, st *hookRunState, fn func(context.Context, ModelContext, *ModelCallResponse) error) error {
	res := buildModelCallResponse(st)
	// Abort immediately when the after_model listener rejects the model turn.
	if err := fn(ctx, buildModelContext(st), &res); err != nil {
		return err
	}
	// Merge public StateDelta additions emitted by the listener.
	if len(res.StateDelta) > 0 {
		st.resp.StateDelta = mergeAnyMaps(st.resp.StateDelta, res.StateDelta)
	}
	commitCommonMutations(st, res.ServerStateDelta, res.FinishResult, nil, res.RewrittenOutput)
	return nil
}

// buildModelCallResponse constructs a ModelCallResponse snapshot from the active hookRunState.
func buildModelCallResponse(st *hookRunState) ModelCallResponse {
	return ModelCallResponse{
		Model:            stringFromMap(st.req.Payload, "model"),
		Text:             stringFromMap(st.req.Payload, "text"),
		Reasoning:        stringFromMap(st.req.Payload, "reasoning"),
		ToolCalls:        intFromMap(st.req.Payload, "tool_calls"),
		Payload:          cloneAnyMap(st.req.Payload),
		RewrittenOutput:  st.resp.RewrittenOutput,
		FinishResult:     st.resp.FinishResult,
		StateDelta:       cloneAnyMap(st.resp.StateDelta),
		ServerStateDelta: cloneAnyMap(st.resp.ServerState),
	}
}

// buildToolHookContext constructs a ToolHookContext from the active hookRunState.
func buildToolHookContext(st *hookRunState) *ToolHookContext {
	return &ToolHookContext{
		Framework:        st.req.Framework,
		AgentName:        st.req.AgentName,
		InvocationID:     st.req.InvocationID,
		SessionID:        st.req.SessionID,
		CallID:           st.req.CallID,
		ToolName:         firstString(stringFromMap(st.req.Payload, "tool"), stringFromMap(st.req.Payload, "name")),
		Input:            mapFromMap(st.req.Payload, "input"),
		Output:           st.req.Payload["output"],
		Principal:        st.req.Principal,
		Metadata:         st.req.Metadata,
		State:            st.req.State,
		ServerState:      st.req.ServerState,
		StateDelta:       cloneAnyMap(st.resp.StateDelta),
		ServerStateDelta: cloneAnyMap(st.resp.ServerState),
		FinishResult:     st.resp.FinishResult,
		RewrittenInput:   st.resp.RewrittenInput,
		RewrittenOutput:  st.resp.RewrittenOutput,
	}
}

// runToolHook executes a BeforeTool or AfterTool callback and syncs Input/Output and HookResponse mutations.
func runToolHook(ctx context.Context, st *hookRunState, fn func(context.Context, *ToolHookContext) error) error {
	tc := buildToolHookContext(st)
	// Return error immediately if BeforeTool/AfterTool rejects execution.
	if err := fn(ctx, tc); err != nil {
		return err
	}
	// Persist updated tool input arguments back to Payload.
	if tc.Input != nil {
		st.req.Payload["input"] = tc.Input
		st.resp.Payload = st.req.Payload
	}
	// Persist updated tool output back to Payload when non-nil.
	if tc.Output != nil {
		st.req.Payload["output"] = tc.Output
		st.resp.Payload = st.req.Payload
	}
	// Merge public StateDelta updates from tool hook.
	if len(tc.StateDelta) > 0 {
		st.resp.StateDelta = mergeAnyMaps(st.resp.StateDelta, tc.StateDelta)
	}
	commitCommonMutations(st, tc.ServerStateDelta, tc.FinishResult, tc.RewrittenInput, tc.RewrittenOutput)
	return nil
}

// buildMCPHookContext constructs an MCPHookContext from the active hookRunState.
func buildMCPHookContext(st *hookRunState) *MCPHookContext {
	headers := cloneStringMap(st.resp.Headers)
	// Initialize Headers from request headers on first MCP hook in the chain.
	if headers == nil {
		headers = cloneStringMap(st.req.Headers)
	}
	// Ensure non-nil map so BeforeMCP listeners can assign custom outbound headers directly.
	if headers == nil {
		headers = map[string]string{}
	}
	return &MCPHookContext{
		Framework:    st.req.Framework,
		AgentName:    st.req.AgentName,
		InvocationID: st.req.InvocationID,
		SessionID:    st.req.SessionID,
		CallID:       st.req.CallID,
		ServerName:   stringFromMap(st.req.Payload, "server"),
		ToolName:     firstString(stringFromMap(st.req.Payload, "tool"), stringFromMap(st.req.Payload, "name")),
		Input:        mapFromMap(st.req.Payload, "input"),
		Output:       st.req.Payload["output"],
		Headers:      headers,
		Principal:    st.req.Principal,
		Metadata:     st.req.Metadata,
	}
}

// runMCPHook executes a BeforeMCP or AfterMCP callback and commits header/payload edits.
func runMCPHook(ctx context.Context, st *hookRunState, fn func(context.Context, *MCPHookContext) error) error {
	mc := buildMCPHookContext(st)
	// Propagate MCP hook rejections immediately.
	if err := fn(ctx, mc); err != nil {
		return err
	}
	// Record custom outbound MCP headers when populated.
	if len(mc.Headers) > 0 {
		st.resp.Headers = cloneStringMap(mc.Headers)
	}
	// Record updated MCP tool input onto Payload.
	if mc.Input != nil {
		st.req.Payload["input"] = mc.Input
		st.resp.Payload = st.req.Payload
	}
	// Record updated MCP tool output onto Payload when present.
	if mc.Output != nil {
		st.req.Payload["output"] = mc.Output
		st.resp.Payload = st.req.Payload
	}
	return nil
}

// buildHTTPHookContext constructs an HTTPHookContext from the active hookRunState.
func buildHTTPHookContext(st *hookRunState) *HTTPHookContext {
	respHeaders := cloneStringMap(st.resp.Headers)
	// Ensure ResponseHeaders is always writable by BeforeHTTP/AfterHTTP hooks.
	if respHeaders == nil {
		respHeaders = map[string]string{}
	}
	status := st.resp.StatusCode
	// Fall back to status_code reported in Payload for AfterHTTP/OnHTTPError hooks.
	if status == 0 {
		status = intFromMap(st.req.Payload, "status_code")
	}
	return &HTTPHookContext{
		Method:          st.req.Method,
		Path:            st.req.Path,
		Headers:         cloneStringMap(st.req.Headers),
		Query:           cloneStringMap(st.req.Query),
		StatusCode:      status,
		ResponseHeaders: respHeaders,
		Principal:       st.req.Principal,
		Metadata:        st.req.Metadata,
		Payload:         st.req.Payload,
	}
}

// runHTTPHook executes an HTTPScope, BeforeHTTP, or AfterHTTP listener and records routing, header, status, and early-finish mutations.
func runHTTPHook(ctx context.Context, st *hookRunState, fn func(context.Context, *HTTPHookContext) error) error {
	origMethod, origPath := st.req.Method, st.req.Path
	hc := buildHTTPHookContext(st)
	// Stop immediately when HTTP middleware hook returns an error.
	if err := fn(ctx, hc); err != nil {
		return err
	}
	applyHTTPRoutingMutations(st, hc, origMethod, origPath)
	applyHTTPResponseMutations(st, hc)
	return nil
}

// applyHTTPRoutingMutations records BeforeHTTP method/path rewrites onto st.req and st.resp.Payload.
func applyHTTPRoutingMutations(st *hookRunState, hc *HTTPHookContext, origMethod, origPath string) {
	newMethod := strings.ToUpper(strings.TrimSpace(hc.Method))
	// Record method rewrites so chained listeners and httpserver observe the updated verb.
	if newMethod != "" && newMethod != origMethod {
		st.req.Method = newMethod
		setHookResponsePayloadKey(st, "rewritten_method", newMethod)
	}
	newPath := strings.TrimSpace(hc.Path)
	// Record absolute path rewrites so chained listeners and httpserver route to the updated path.
	if strings.HasPrefix(newPath, "/") && newPath != origPath {
		st.req.Path = newPath
		setHookResponsePayloadKey(st, "rewritten_path", newPath)
	}
}

// applyHTTPResponseMutations records response headers, status overrides, and early Finish responses onto st.resp.
func applyHTTPResponseMutations(st *hookRunState, hc *HTTPHookContext) {
	// Persist response headers added by the hook.
	if len(hc.ResponseHeaders) > 0 {
		st.resp.Headers = cloneStringMap(hc.ResponseHeaders)
	}
	// Persist explicit HTTP status code overrides.
	if hc.StatusCode > 0 {
		st.resp.StatusCode = hc.StatusCode
	}
	// Mark early-finish responses so httpserver short-circuits even on 2xx/3xx status codes.
	if hc.hasFinished || hc.FinishResult != nil {
		st.resp.FinishResult = hc.FinishResult
		setHookResponsePayloadKey(st, "http_finished", true)
	}
}

// setHookResponsePayloadKey stores a key/value entry inside st.resp.Payload, allocating the map lazily.
func setHookResponsePayloadKey(st *hookRunState, key string, val any) {
	// Allocate response Payload map on first write.
	if st.resp.Payload == nil {
		st.resp.Payload = map[string]any{}
	}
	st.resp.Payload[key] = val
}

// runHTTPAgentPrincipalHook executes a legacy HTTPAgentPrincipal callback returning *AuthPrincipal.
func runHTTPAgentPrincipalHook(ctx context.Context, st *hookRunState, fn func(context.Context, *HTTPHookContext) (*AuthPrincipal, error)) error {
	hc := buildHTTPHookContext(st)
	principal, err := fn(ctx, hc)
	// Propagate principal derivation errors immediately.
	if err != nil {
		return err
	}
	// Record derived caller auth principal onto HookResponse and active request state.
	if principal != nil {
		cp := *principal
		st.resp.Principal = &cp
		st.req.Principal = cp
	}
	return nil
}

// runHTTPAgentRuntimePrincipalHook executes an HTTPAgentRuntimePrincipal callback without conflating caller auth identity.
func runHTTPAgentRuntimePrincipalHook(ctx context.Context, st *hookRunState, fn func(context.Context, *HTTPHookContext) (*AgentRuntimePrincipal, error)) error {
	hc := buildHTTPHookContext(st)
	ap, err := fn(ctx, hc)
	// Propagate runtime principal derivation errors immediately.
	if err != nil {
		return err
	}
	// Clone slices and claims so downstream hooks cannot mutate caller-owned principal data.
	if ap != nil {
		cp := cloneAgentRuntimePrincipal(*ap)
		st.resp.AgentPrincipal = &cp
	}
	return nil
}

// cloneAgentRuntimePrincipal produces an isolated copy of p's slices and claims map.
func cloneAgentRuntimePrincipal(p AgentRuntimePrincipal) AgentRuntimePrincipal {
	return AgentRuntimePrincipal{
		Subject:     p.Subject,
		Permissions: append([]string(nil), p.Permissions...),
		Scopes:      append([]string(nil), p.Scopes...),
		Claims:      cloneAnyMap(p.Claims),
	}
}

// runSessionCreateHook executes BeforeCreateSession or OnSessionCreated and syncs policy mutations to HookResponse.
func runSessionCreateHook(ctx context.Context, st *hookRunState, fn func(context.Context, *SessionCreateHookRequest) error) error {
	req := &SessionCreateHookRequest{
		Framework:   st.req.Framework,
		AgentName:   st.req.AgentName,
		SessionID:   firstString(st.req.SessionID, stringFromMap(st.req.Payload, "session_id")),
		UserID:      firstString(st.req.Principal.UserID, stringFromMap(st.req.Payload, "user_id")),
		Principal:   st.req.Principal,
		State:       st.req.State,
		StateDelta:  cloneAnyMap(st.resp.StateDelta),
		ServerState: cloneAnyMap(st.req.ServerState),
		Hidden:      st.resp.Hidden,
		TTLSeconds:  st.resp.TTLSeconds,
	}
	// Seed Hidden from initial Payload when not yet modified by an earlier listener.
	if req.Hidden == nil {
		req.Hidden = boolPtrFromMap(st.req.Payload, "hidden")
	}
	// Seed TTLSeconds from initial Payload when not yet modified by an earlier listener.
	if req.TTLSeconds == nil {
		req.TTLSeconds = floatPtrFromMap(st.req.Payload, "ttl_seconds")
	}
	// Abort immediately when session policy listener rejects creation.
	if err := fn(ctx, req); err != nil {
		return err
	}
	commitSessionCreateMutations(st, req)
	return nil
}

// commitSessionCreateMutations copies mutated session state, visibility, and TTL fields onto HookResponse.
func commitSessionCreateMutations(st *hookRunState, req *SessionCreateHookRequest) {
	// Persist ServerState mutations for downstream hooks and session storage.
	if len(req.ServerState) > 0 {
		st.req.ServerState = cloneAnyMap(req.ServerState)
		st.resp.ServerState = cloneAnyMap(req.ServerState)
	}
	// Persist initial StateDelta additions.
	if len(req.StateDelta) > 0 {
		st.resp.StateDelta = cloneAnyMap(req.StateDelta)
	}
	// Persist visibility policy flag when set.
	if req.Hidden != nil {
		st.resp.Hidden = Bool(*req.Hidden)
	}
	// Persist idle TTL duration when set.
	if req.TTLSeconds != nil {
		st.resp.TTLSeconds = Float64(*req.TTLSeconds)
	}
}

// runSessionListHook executes BeforeListSessions and propagates IncludeHidden policy updates.
func runSessionListHook(ctx context.Context, st *hookRunState, fn func(context.Context, *SessionListHookQuery) error) error {
	includeHidden := st.resp.IncludeHidden
	// Seed IncludeHidden from initial Payload when not yet set by a prior listener.
	if includeHidden == nil {
		includeHidden = boolPtrFromMap(st.req.Payload, "include_hidden")
	}
	query := &SessionListHookQuery{
		Framework:     st.req.Framework,
		AgentName:     st.req.AgentName,
		UserID:        firstString(st.req.Principal.UserID, stringFromMap(st.req.Payload, "user_id")),
		Principal:     st.req.Principal,
		After:         stringFromMap(st.req.Payload, "after"),
		Limit:         intFromMap(st.req.Payload, "limit"),
		IncludeHidden: includeHidden,
	}
	// Propagate query policy rejections directly.
	if err := fn(ctx, query); err != nil {
		return err
	}
	// Persist updated IncludeHidden flag onto HookResponse.
	if query.IncludeHidden != nil {
		st.resp.IncludeHidden = Bool(*query.IncludeHidden)
	}
	return nil
}

// buildFeedbackHookContext constructs a FeedbackHookContext from the active hookRunState.
func buildFeedbackHookContext(st *hookRunState) *FeedbackHookContext {
	return &FeedbackHookContext{
		ResponseID: stringFromMap(st.req.Payload, "response_id"),
		SessionID:  firstString(st.req.SessionID, stringFromMap(st.req.Payload, "session_id")),
		UserID:     firstString(st.req.Principal.UserID, stringFromMap(st.req.Payload, "user_id")),
		// Support both legacy "vote" and canonical HTTP "rating" payload keys.
		Vote:      firstString(stringFromMap(st.req.Payload, "vote"), stringFromMap(st.req.Payload, "rating")),
		Reason:    stringFromMap(st.req.Payload, "reason"),
		Comment:   stringFromMap(st.req.Payload, "comment"),
		Metadata:  st.req.Metadata,
		Principal: st.req.Principal,
		Payload:   st.req.Payload,
	}
}

// runFeedbackHook executes BeforeFeedback or AfterFeedback and syncs payload updates.
func runFeedbackHook(ctx context.Context, st *hookRunState, fn func(context.Context, *FeedbackHookContext) error) error {
	fc := buildFeedbackHookContext(st)
	// Stop immediately when BeforeFeedback rejects the feedback submission.
	if err := fn(ctx, fc); err != nil {
		return err
	}
	// Write back mutated feedback vote into Payload (preserving canonical "rating" when present).
	if fc.Vote != "" {
		st.req.Payload["vote"] = fc.Vote
		if _, hasRating := st.req.Payload["rating"]; hasRating {
			st.req.Payload["rating"] = fc.Vote
		}
	}
	// Write back mutated feedback reason into Payload when non-empty.
	if fc.Reason != "" {
		st.req.Payload["reason"] = fc.Reason
	}
	// Write back sanitized feedback comment into Payload when non-empty.
	if fc.Comment != "" {
		st.req.Payload["comment"] = fc.Comment
	}
	// Attach non-empty mutated Payload onto HookResponse.
	if len(st.req.Payload) > 0 {
		st.resp.Payload = st.req.Payload
	}
	return nil
}

// runOnlineEvalHook executes an OnlineEval scorer and merges returned metric scores into HookResponse.Scores.
func runOnlineEvalHook(ctx context.Context, st *hookRunState, fn func(context.Context, OnlineEvalContext) (map[string]any, error)) error {
	ec := OnlineEvalContext{
		InvocationID: st.req.InvocationID,
		ResponseID:   firstString(stringFromMap(st.req.Payload, "response_id"), st.req.InvocationID),
		SessionID:    st.req.SessionID,
		AgentName:    st.req.AgentName,
		Principal:    st.req.Principal,
		Input:        st.req.Payload["input"],
		Output:       st.req.Payload["output"],
		Text:         firstString(stringFromMap(st.req.Payload, "output_text"), stringFromMap(st.req.Payload, "text")),
		Metadata:     cloneAnyMap(st.req.Metadata),
		Payload:      cloneAnyMap(st.req.Payload),
	}
	scores, err := fn(ctx, ec)
	// Propagate scorer errors directly.
	if err != nil {
		return err
	}
	mergeIntoAnyMap(&st.resp.Scores, scores)
	return nil
}

// firstString returns a when non-empty, otherwise b.
func firstString(a, b string) string {
	// Prefer primary non-empty string.
	if a != "" {
		return a
	}
	return b
}

// stringFromMap extracts a string value by key from m, returning "" when absent or non-string.
func stringFromMap(m map[string]any, key string) string {
	// Guard against nil maps.
	if m == nil {
		return ""
	}
	val, _ := m[key].(string)
	return val
}

// intFromMap extracts an integer value from int, int64, or float64 JSON numbers in m.
func intFromMap(m map[string]any, key string) int {
	// Guard against nil maps.
	if m == nil {
		return 0
	}
	// Handle both in-process Go int types and JSON-decoded float64 numbers.
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}

// boolPtrFromMap extracts a *bool value when key is present and boolean in m.
func boolPtrFromMap(m map[string]any, key string) *bool {
	// Guard against nil maps.
	if m == nil {
		return nil
	}
	// Return pointer only when key holds an actual boolean value.
	if b, ok := m[key].(bool); ok {
		return Bool(b)
	}
	return nil
}

// floatPtrFromMap extracts a *float64 value when key holds a float64 or int in m.
func floatPtrFromMap(m map[string]any, key string) *float64 {
	// Guard against nil maps.
	if m == nil {
		return nil
	}
	// Accept float64 or integer numbers decoded from JSON payloads.
	switch v := m[key].(type) {
	case float64:
		return Float64(v)
	case int:
		return Float64(float64(v))
	default:
		return nil
	}
}

// mapFromMap returns a map[string]any child entry under key, or an empty initialized map if absent.
func mapFromMap(m map[string]any, key string) map[string]any {
	// Guard against nil maps.
	if m == nil {
		return map[string]any{}
	}
	// Clone existing sub-map so mutations do not race with external readers.
	if sub, ok := m[key].(map[string]any); ok {
		return cloneAnyMap(sub)
	}
	return map[string]any{}
}

// sliceOfStringsFromMap extracts []string or []any string slices under key from m.
func sliceOfStringsFromMap(m map[string]any, key string) []string {
	// Guard against nil maps.
	if m == nil {
		return nil
	}
	// Normalize native []string and JSON-decoded []any arrays uniformly.
	switch raw := m[key].(type) {
	case []string:
		return append([]string(nil), raw...)
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			// Retain only string elements from heterogeneous JSON arrays.
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// InvokeHook executes all hooks registered on r for req.Phase and returns the merged HookResponse.
// When r is nil, DefaultRegistry is used.
func InvokeHook(ctx context.Context, r *Registry, req HookRequest) HookResponse {
	// Default to the process-wide registry so concise tests need no extra boilerplate.
	if r == nil {
		r = DefaultRegistry()
	}
	return r.RunHookPhase(ctx, req)
}

// RegisteredHooks returns the sorted list of lifecycle phase names that have at least one listener on r.
// When r is nil, DefaultRegistry is used.
func RegisteredHooks(r *Registry) []string {
	// Fall back to DefaultRegistry when caller omits an explicit registry.
	if r == nil {
		r = DefaultRegistry()
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.hooks))
	for phase, list := range r.hooks {
		// Report only phases with active listeners.
		if len(list) > 0 {
			out = append(out, phase)
		}
	}
	sort.Strings(out)
	return out
}

// UnitBinary resolves the compiled binary path for a Go app inside projectDir (honoring HARNEST_UNIT_BINARY).
func UnitBinary(projectDir string) string {
	// Prefer explicit environment override used in CI and integration test harnesses.
	if override := strings.TrimSpace(os.Getenv("HARNEST_UNIT_BINARY")); override != "" {
		return override
	}
	base := strings.TrimSpace(projectDir)
	// Default to the current working directory when caller leaves projectDir blank.
	if base == "" {
		base = "."
	}
	return filepath.Join(base, ".harnest", "bin", "agent-app")
}
