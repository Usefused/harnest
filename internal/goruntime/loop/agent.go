// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// Agent implements contract.Runnable as an event-sourced native Go turn loop.
type Agent struct {
	cfg Config
}

// NewAgent validates cfg and constructs a runnable native turn-loop Agent.
func NewAgent(cfg Config) (*Agent, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	return &Agent{cfg: cfg}, nil
}

// Run binds attachment access to one invocation and executes its streaming model and tool steps.
func (a *Agent) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	spanCtx, span := startSpan(ctx, a.cfg.Telemetry, "agent.turn", map[string]any{
		"agent":      a.cfg.Agent.Name,
		"run_id":     req.RunID,
		"session_id": req.SessionID,
	})
	defer span.End()
	// Attach a turn-scoped ActiveRunTracker and session ID so callbacks enforce scoping and auditing.
	spanCtx = contract.WithActiveRunTracker(spanCtx, &contract.ActiveRunTracker{InvocationID: req.RunID})
	spanCtx = contract.WithSessionID(spanCtx, req.SessionID)
	defer a.revokeSessionCredentialsOnDone(spanCtx, req.SessionID)

	// Enforce permissions and input schema before loading session state or invoking hooks.
	if res, blocked := a.guardEntrySpec(req); blocked {
		span.SetAttribute("status", string(res.Status))
		span.SetAttribute("error_code", res.ErrorCode)
		return res, nil
	}
	// Fail before hooks or history can observe unvalidated inline user media.
	if err := prepareChatInput(spanCtx, a.cfg, &req); err != nil {
		return newFailedResult("invalid_input", err.Error(), nil), nil
	}
	spanCtx, err := assets.BindToolFiles(spanCtx, &req)
	// Abort before inference if a tool-only file could not be prepared safely.
	if err != nil {
		return newFailedResult("invalid_input", err.Error(), nil), nil
	}
	initial, err := loadInitialHistory(spanCtx, a.cfg, req)
	if err != nil {
		return a.failWithHook(spanCtx, span, req.RunID, req.SessionID, req.Principal, newFailedResult("session_load_failed", err.Error(), nil), err)
	}
	st, err := a.newTurnState(spanCtx, req, initial, emit)
	// Surface strict skill selector errors before running hooks or invoking the model.
	if err != nil {
		return a.failWithHook(spanCtx, span, req.RunID, req.SessionID, req.Principal, newFailedResult("skill_selection_failed", err.Error(), nil), err)
	}
	// Bind only this request's CSVs before applying hook restrictions to the tool list.
	a = a.withCSVReader(st, req.ModelInput)
	// Run before_invoke after session hydration so hooks see State, ServerState, and Metadata.
	if res, blocked := a.runBeforeInvoke(spanCtx, st, req.Input); blocked {
		span.SetAttribute("status", string(res.Status))
		span.SetAttribute("error_code", res.ErrorCode)
		return res, nil
	}
	if st.pendingFinish != nil {
		span.SetAttribute("status", string(st.pendingFinish.Status))
		return *st.pendingFinish, nil
	}
	res, err := a.executeLoop(spanCtx, st)
	span.SetAttribute("status", string(res.Status))
	if res.Status == contract.StatusFailed {
		span.SetAttribute("error_code", res.ErrorCode)
		_, _ = runTurnHook(spanCtx, a.cfg, st, contract.PhaseOnError, "", map[string]any{
			"error_code": res.ErrorCode,
			"message":    res.ErrorMessage,
		})
	}
	return res, err
}

// newTurnState initializes safe history and the current invocation's model-only inputs.
func (a *Agent) newTurnState(ctx context.Context, req contract.RunRequest, initial initialSessionHistory, emit contract.EmitFunc) (*turnState, error) {
	baseInstr, err := buildBaseInstructions(ctx, a.cfg, extractQueryText(req.Input))
	// Propagate strict DecisionSkillSelector failures instead of continuing with missing skill context.
	if err != nil {
		return nil, err
	}
	st := &turnState{
		runID:        req.RunID,
		sessionID:    req.SessionID,
		principal:    req.Principal,
		maxSteps:     effectiveMaxSteps(req, a.cfg.Agent),
		maxTokens:    effectiveMaxTokens(req, a.cfg.Agent),
		messages:     initial.promptHistory,
		modelContent: initial.modelContent,
		transcript:   initial.transcript,
		state:        initial.state,
		serverState:  initial.serverState,
		metadata:     initial.metadata,
		stateDelta:   map[string]any{},
		loadedSkills: make(map[string]struct{}),
		doom:         doomTracker{threshold: effectiveDoomThreshold(a.cfg.Agent)},
		baseInstr:    baseInstr,
		tools:        buildActiveTools(a.cfg, req.Tools),
		extraTools:   append([]contract.ToolSchema(nil), req.Tools...),
	}
	st.emit = wrapEventEmitter(ctx, a.cfg, st, emit)
	return st, nil
}

// guardEntrySpec enforces declared permissions and input schema validation before running a turn.
func (a *Agent) guardEntrySpec(req contract.RunRequest) (contract.RunResult, bool) {
	if err := checkAgentPermissions(a.cfg.Agent.Permissions, req.Principal); err != nil {
		return newFailedResult("permission_denied", err.Error(), nil), true
	}
	if err := validateInputSchema(a.cfg.Agent.InputSchema, req.Input); err != nil {
		return newFailedResult("invalid_input", err.Error(), nil), true
	}
	return contract.RunResult{}, false
}

// runBeforeInvoke executes the before_invoke lifecycle hook and applies state, principal, input, tool, and short-circuit mutations.
func (a *Agent) runBeforeInvoke(ctx context.Context, st *turnState, input any) (contract.RunResult, bool) {
	resp, err := runTurnHook(ctx, a.cfg, st, contract.PhaseBeforeInvoke, "", map[string]any{
		"agent": a.cfg.Agent.Name,
		"input": input,
	})
	// Abort the turn before model execution when before_invoke returns an error.
	if err != nil || resp.Error != "" {
		return newFailedResult("hook_error", hookErrorMessage(resp, err), nil), true
	}
	applyHookTurnMutations(st, resp)
	// Apply rewritten user input onto the active message window and transcript.
	if resp.RewrittenInput != nil {
		rewriteLastUserMessage(st, resp.RewrittenInput)
	}
	// Apply full message-list rewrites from before_model transiently for this model step.
	if len(resp.RewrittenMessages) > 0 {
		st.pendingMessages = cloneMessages(resp.RewrittenMessages)
	}
	// Short-circuit the turn before calling the model when the hook supplied final output.
	if resp.ShortCircuitText != nil {
		res, finishErr := a.finishTextTurn(ctx, st, *resp.ShortCircuitText)
		if finishErr != nil {
			return res, true
		}
		st.pendingFinish = &res
	} else if resp.FinishResult != nil {
		st.pendingOutput = resp.FinishResult
		st.hasPendingOutput = true
		res, finishErr := a.finishTextTurn(ctx, st, stringifyHookValue(resp.FinishResult))
		if finishErr != nil {
			return res, true
		}
		st.pendingFinish = &res
	}
	return contract.RunResult{}, false
}

// failWithHook records span errors and dispatches on_error before returning a terminal failure.
func (a *Agent) failWithHook(ctx context.Context, span contract.TelemetrySpan, runID, sessionID string, principal contract.Principal, res contract.RunResult, err error) (contract.RunResult, error) {
	if err != nil {
		span.RecordError(err)
	}
	span.SetAttribute("status", string(res.Status))
	span.SetAttribute("error_code", res.ErrorCode)
	_, _ = runHook(ctx, a.cfg, "on_error", runID, sessionID, "", principal, map[string]any{
		"error_code": res.ErrorCode,
		"message":    res.ErrorMessage,
	})
	return res, err
}

// Resume restores a suspended approval, client-tool, or mid-call checkpoint and continues the turn loop.
func (a *Agent) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	cp, err := a.loadCheckpoint(ctx, req)
	if err != nil {
		return newFailedResult("resume_invalid", err.Error(), nil), err
	}
	st, err := a.restoreTurnState(ctx, cp, req, emit)
	// Abort resume cleanly if strict skill selection fails while rebuilding instructions.
	if err != nil {
		return newFailedResult("skill_selection_failed", err.Error(), nil), err
	}
	// Attach a turn-scoped ActiveRunTracker and session ID on resumed turns so callbacks keep identity.
	ctx = contract.WithActiveRunTracker(ctx, &contract.ActiveRunTracker{InvocationID: st.runID})
	ctx = contract.WithSessionID(ctx, st.sessionID)
	defer a.revokeSessionCredentialsOnDone(ctx, st.sessionID)
	action, err := a.applyResumePayload(ctx, st, cp, req)
	if err != nil {
		_ = a.saveSession(ctx, st, nil)
		return newFailedResult("resume_failed", err.Error(), st.stateDelta), err
	}
	// Clear the stored checkpoint on terminal approval denial so stale continuations cannot replay.
	if action.FailedCode != "" {
		_ = a.saveSession(ctx, st, nil)
		return newFailedResult(action.FailedCode, action.FailedMsg, st.stateDelta), nil
	}
	if action.Suspend != nil {
		return a.suspendTurn(ctx, st, action.Suspend, action.SuspendReason, action.MidCallToolState, action.SubagentSuspend, cp.PendingCalls, action.SuspendIdx, action.Outcomes)
	}
	if err := a.commitToolOutcomes(ctx, st, action.Outcomes); err != nil {
		_ = a.saveSession(ctx, st, nil)
		return newFailedResult("doom_loop", err.Error(), st.stateDelta), nil
	}
	return a.executeLoop(ctx, st)
}

// executeLoop preserves invocation-local files across tool and repair steps until return.
func (a *Agent) executeLoop(ctx context.Context, st *turnState) (contract.RunResult, error) {
	for {
		if err := checkContext(ctx); err != nil {
			return newFailedResult("cancelled", err.Error(), st.stateDelta), err
		}
		if st.step >= st.maxSteps {
			return newFailedResult("max_steps_exceeded", fmt.Sprintf("exceeded maxSteps (%d)", st.maxSteps), st.stateDelta), nil
		}
		st.step++
		emitEvent(st.emit, "step.started", map[string]any{"step": st.step})
		res, err := a.invokeLLM(ctx, st)
		if err != nil {
			return a.handleModelCallError(st, err), err
		}
		if st.pendingFinish != nil {
			return *st.pendingFinish, nil
		}
		if exceeded := a.recordUsage(st, res.Usage); exceeded {
			return newFailedResult("budget_exceeded", fmt.Sprintf("token budget %d exceeded (%d used)", st.maxTokens, st.totalTokens), st.stateDelta), nil
		}
		if len(res.ToolCalls) == 0 {
			done, out, finishErr := a.completeNoToolStep(ctx, st, res)
			if done {
				return out, finishErr
			}
			continue
		}
		stopped, out, err := a.handleToolStep(ctx, st, res)
		if stopped {
			return out, err
		}
	}
}

// handleModelCallError maps TokenBudgetExceededError and other model failures onto typed RunResults.
func (a *Agent) handleModelCallError(st *turnState, err error) contract.RunResult {
	// Surface TokenBudgetExceededError with a dedicated error code so callers can distinguish budget rejections.
	if _, isTokErr := err.(*contract.TokenBudgetExceededError); isTokErr {
		return newFailedResult("token_budget_exceeded", err.Error(), st.stateDelta)
	}
	return newFailedResult("model_error", err.Error(), st.stateDelta)
}

// completeNoToolStep rejects reasoning-only outputs, triggers bounded repair retries, or finishes the text turn.
func (a *Agent) completeNoToolStep(ctx context.Context, st *turnState, res llm.StreamResult) (bool, contract.RunResult, error) {
	// Reject reasoning-only completions that omit customer-facing answer text.
	if strings.TrimSpace(res.Text) == "" && strings.TrimSpace(res.Reasoning) != "" {
		return true, newFailedResult("reasoning_only_output", "model returned reasoning without customer-facing text", st.stateDelta), nil
	}
	if a.maybeRetryStructuredOutput(st, res.Text) {
		return false, contract.RunResult{}, nil
	}
	st.lastFinishReason = "stop"
	out, err := a.finishTextTurn(ctx, st, res.Text)
	return true, out, err
}

// maybeRetryStructuredOutput appends repair feedback and returns true when OutputSchema validation fails with retries left.
func (a *Agent) maybeRetryStructuredOutput(st *turnState, text string) bool {
	// Skip repair logic when no OutputSchema is declared or hook already set an explicit Output override.
	if len(a.cfg.Agent.OutputSchema) == 0 || st.hasPendingOutput {
		return false
	}
	if _, err := validateOutputSchema(a.cfg.Agent.OutputSchema, text); err == nil {
		return false
	} else if st.outputRepairAttempts < effectiveOutputRepairRetries(a.cfg) {
		st.outputRepairAttempts++
		st.messages = append(st.messages,
			contract.Message{Role: "assistant", Content: []contract.ContentPart{{Type: "text", Text: text}}},
			contract.Message{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: fmt.Sprintf("Your previous response did not match the required JSON schema: %s. Respond with ONLY valid JSON matching the schema.", err.Error())}}},
		)
		return true
	}
	return false
}

// invokeLLM builds the private prompt after hook rewrites and enforces token policy before streaming.
func (a *Agent) invokeLLM(ctx context.Context, st *turnState) (llm.StreamResult, error) {
	activeLLM, modelCfg, tools, instructions, shortCircuit, err := a.prepareModelCall(ctx, st)
	// Abort before opening an upstream model stream when before_model rejects the step.
	if err != nil {
		return llm.StreamResult{}, err
	}
	// Record effective model/provider identity for normalized RunResult.Metadata emission.
	recordLastModelIdentity(st, modelCfg)
	// Skip calling LLM.Stream when before_model supplied a ShortCircuitText or FinishResult completion.
	if shortCircuit != nil {
		if *shortCircuit != "" {
			emitEvent(st.emit, "text.delta", map[string]any{"text": *shortCircuit})
		}
		return llm.StreamResult{Text: *shortCircuit}, nil
	}
	if st.pendingFinish != nil {
		return llm.StreamResult{Text: st.pendingFinish.Text}, nil
	}
	// Count selected CSV values in the prompt budget without storing them in the conversation.
	msgs := st.modelMessages(a.cfg)
	msgs, tools, tokReport, err := applyTokenPolicy(ctx, a.cfg.TokenPolicy, msgs, tools, st.sessionID)
	clampModelMaxOutputTokens(&modelCfg, a.cfg.TokenPolicy)
	if a.cfg.TokenPolicy != nil {
		emitEvent(st.emit, "token.report", tokenReportMap(tokReport))
	}
	if err != nil {
		return llm.StreamResult{}, err
	}

	spanCtx, span := startSpan(ctx, a.cfg.Telemetry, "llm.stream", map[string]any{
		"agent":    a.cfg.Agent.Name,
		"step":     st.step,
		"provider": modelCfg.Provider,
		"model":    modelCfg.Model,
	})
	defer span.End()

	// Tool workers may read only the CSV references remaining in the final model request.
	a.scopeCSVReader(st, msgs, tools)
	res, err := activeLLM.Stream(spanCtx, llm.StreamRequest{
		Model:        modelCfg,
		Instructions: instructions,
		Messages:     msgs,
		Tools:        tools,
		OutputSchema: a.cfg.Agent.OutputSchema,
	}, st.emit)
	// Custom clients can also echo request content. Sanitize before tracing or notifying hooks.
	if err != nil {
		err = llm.MediaSafeError(msgs, err)
		span.RecordError(err)
		_, _ = runTurnHook(spanCtx, a.cfg, st, contract.PhaseOnModelError, "", map[string]any{
			"step":  st.step,
			"model": modelCfg.Model,
			"error": err.Error(),
		})
		return llm.StreamResult{}, err
	}
	span.SetAttribute("input_tokens", res.Usage.InputTokens)
	span.SetAttribute("output_tokens", res.Usage.OutputTokens)
	span.SetAttribute("cached_tokens", res.Usage.CachedTokens)
	if nextReport, outErr := checkTokenPolicyOutput(a.cfg.TokenPolicy, res.Usage.InputTokens, res.Usage.OutputTokens, st.sessionID, tokReport); outErr != nil {
		emitEvent(st.emit, "token.report", tokenReportMap(nextReport))
		return llm.StreamResult{}, outErr
	}
	return a.applyAfterModelHook(spanCtx, st, modelCfg.Model, res)
}

// recordLastModelIdentity stores non-empty model and provider names on turnState for metadata emission.
func recordLastModelIdentity(st *turnState, cfg llm.ModelConfig) {
	if cfg.Model != "" {
		st.lastModel = cfg.Model
	}
	if cfg.Provider != "" {
		st.lastProvider = cfg.Provider
	}
}

// applyAfterModelHook runs after_model and applies returned state, tool, directive, rewrite, and short-circuit mutations.
func (a *Agent) applyAfterModelHook(ctx context.Context, st *turnState, modelName string, res llm.StreamResult) (llm.StreamResult, error) {
	resp, err := runTurnHook(ctx, a.cfg, st, contract.PhaseAfterModel, "", map[string]any{
		"step":       st.step,
		"model":      modelName,
		"tool_calls": len(res.ToolCalls),
		"text":       res.Text,
	})
	if err != nil || resp.Error != "" {
		return llm.StreamResult{}, fmt.Errorf("%s", hookErrorMessage(resp, err))
	}
	applyHookTurnMutations(st, resp)
	if resp.ShortCircuitText != nil {
		res.Text = *resp.ShortCircuitText
		res.ToolCalls = nil
		return res, nil
	}
	if resp.RewrittenOutput != nil {
		res.Text = stringifyHookValue(resp.RewrittenOutput)
		if _, isStr := resp.RewrittenOutput.(string); !isStr {
			st.pendingOutput = resp.RewrittenOutput
			st.hasPendingOutput = true
		}
		res.ToolCalls = nil
		return res, nil
	}
	if resp.FinishResult != nil {
		st.pendingOutput = resp.FinishResult
		st.hasPendingOutput = true
		res.Text = stringifyHookValue(resp.FinishResult)
		res.ToolCalls = nil
	}
	return res, nil
}

// resolveModelOverride applies a plain model name or "provider:model" override using cfg.ResolveModelClient when available.
func (a *Agent) resolveModelOverride(override string, base llm.ModelConfig) (llm.Client, llm.ModelConfig) {
	active := a.cfg.LLM
	trimmed := strings.TrimSpace(override)
	// Keep default model and client when hook supplied no override.
	if trimmed == "" {
		return active, base
	}
	// Parse optional "provider:model" syntax so hooks can route across providers per step.
	if provider, model, hasSep := strings.Cut(trimmed, ":"); hasSep && strings.TrimSpace(provider) != "" && strings.TrimSpace(model) != "" {
		p := strings.TrimSpace(provider)
		m := strings.TrimSpace(model)
		if a.cfg.ResolveModelClient != nil {
			if client, resolvedCfg, ok := a.cfg.ResolveModelClient(p, m); ok {
				if client != nil {
					active = client
				}
				return active, resolvedCfg
			}
		}
		base.Provider = p
		base.Model = m
		return active, base
	}
	base.Model = trimmed
	return active, base
}

// buildToolNameSet builds a lookup set for hidden tool names, returning nil when empty.
func buildToolNameSet(names []string) map[string]bool {
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set
}

// buildOptionalToolNameSet preserves nil (unrestricted) versus non-nil empty (deny all) for AllowedTools.
func buildOptionalToolNameSet(names []string) map[string]bool {
	if names == nil {
		return nil
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set
}

// prepareModelCall runs before_model and resolves per-step model, permission-filtered tools, directives, or short-circuit text.
func (a *Agent) prepareModelCall(ctx context.Context, st *turnState) (llm.Client, llm.ModelConfig, []contract.ToolSchema, string, *string, error) {
	// Reset transient per-step visibility maps so prior step overrides do not leak forward.
	st.stepHiddenTools = nil
	st.stepAllowedTools = nil
	modelCfg := a.cfg.Model
	// Compute permission-filtered tools before invoking before_model so hooks inspect the exact candidate list.
	initialTools := filterToolsByPermission(ctx, st.tools, a.cfg, st)
	resp, err := runTurnHook(ctx, a.cfg, st, contract.PhaseBeforeModel, "", map[string]any{
		"step":     st.step,
		"model":    modelCfg.Model,
		"provider": modelCfg.Provider,
		"tools":    toolNamesFromSchemas(initialTools),
	})
	if err != nil || resp.Error != "" {
		return nil, llm.ModelConfig{}, nil, "", nil, fmt.Errorf("%s", hookErrorMessage(resp, err))
	}
	// Apply before_model directives transiently so multi-step turns do not duplicate per-call instructions.
	applyHookStateUpdates(st, resp)
	if resp.AgentPrincipal != nil {
		ap := *resp.AgentPrincipal
		st.agentPrincipal = &ap
	}
	activeLLM, modelCfg := a.resolveModelOverride(resp.ModelOverride, modelCfg)
	// Record per-step HideTools/AllowedTools so executeBoundOrCallbackTool blocks hallucinated calls.
	st.stepHiddenTools = buildToolNameSet(resp.HideTools)
	st.stepAllowedTools = buildOptionalToolNameSet(resp.AllowedTools)
	tools := filterHiddenTools(initialTools, resp.HideTools)
	tools = filterAllowedTools(tools, resp.AllowedTools)
	instructions := appendSystemDirectives(st.baseInstr, resp.SystemDirectives)
	if resp.RewrittenInput != nil {
		rewriteLastUserMessage(st, resp.RewrittenInput)
	}
	// Apply full message-list rewrites from before_model transiently for this model step.
	if len(resp.RewrittenMessages) > 0 {
		st.pendingMessages = cloneMessages(resp.RewrittenMessages)
	}
	if resp.FinishResult != nil {
		st.pendingOutput = resp.FinishResult
		st.hasPendingOutput = true
		finished, finishErr := a.finishTextTurn(ctx, st, stringifyHookValue(resp.FinishResult))
		if finishErr != nil {
			return nil, llm.ModelConfig{}, nil, "", nil, finishErr
		}
		st.pendingFinish = &finished
	}
	return activeLLM, modelCfg, tools, instructions, resp.ShortCircuitText, nil
}

// toolNamesFromSchemas extracts tool names in slice order for before_model hook inspection.
func toolNamesFromSchemas(tools []contract.ToolSchema) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		// Skip unnamed schemas defensively so hooks receive callable identifiers only.
		if tool.Name != "" {
			names = append(names, tool.Name)
		}
	}
	return names
}

// recordUsage emits a canonical usage event and checks maxTokens guardrail.
func (a *Agent) recordUsage(st *turnState, u llm.Usage) bool {
	st.totalTokens += u.InputTokens + u.OutputTokens
	emitEvent(st.emit, "usage", map[string]any{
		"input_tokens":  u.InputTokens,
		"output_tokens": u.OutputTokens,
		"cached_tokens": u.CachedTokens,
	})
	return st.maxTokens > 0 && st.totalTokens > st.maxTokens
}

// handleToolStep appends the assistant tool-call turn, runs tools, and checks suspension/doom-loop state.
func (a *Agent) handleToolStep(ctx context.Context, st *turnState, res llm.StreamResult) (bool, contract.RunResult, error) {
	st.lastFinishReason = "tool_calls"
	a.appendAssistantToolMessage(st, res)
	action := executeToolBatch(ctx, a.cfg, st, res.ToolCalls, 0, nil)
	if action.FailedCode != "" {
		return true, newFailedResult(action.FailedCode, action.FailedMsg, st.stateDelta), nil
	}
	if action.Suspend != nil {
		suspended, err := a.suspendTurn(ctx, st, action.Suspend, action.SuspendReason, action.MidCallToolState, action.SubagentSuspend, res.ToolCalls, action.SuspendIdx, action.Outcomes)
		return true, suspended, err
	}
	if err := a.commitToolOutcomes(ctx, st, action.Outcomes); err != nil {
		return true, newFailedResult("doom_loop", err.Error(), st.stateDelta), nil
	}
	return false, contract.RunResult{}, nil
}

// appendAssistantToolMessage records the assistant text + tool_call parts and emits tool.call events.
func (a *Agent) appendAssistantToolMessage(st *turnState, res llm.StreamResult) {
	var parts []contract.ContentPart
	if res.Text != "" {
		parts = append(parts, contract.ContentPart{Type: "text", Text: res.Text})
	}
	for _, tc := range res.ToolCalls {
		parts = append(parts, buildToolCallPart(tc))
		emitEvent(st.emit, "tool.call", map[string]any{
			"call_id": tc.ID,
			"name":    tc.Name,
			"input":   tc.Arguments,
		})
	}
	st.appendMessage(contract.Message{
		Role:    "assistant",
		Content: parts,
	})
}

// commitToolOutcomes publishes receipts in call order while retaining private results only for inference.
func (a *Agent) commitToolOutcomes(ctx context.Context, st *turnState, outs []toolOutcome) error {
	for _, out := range outs {
		// Merge loaded skill markers deterministically after parallel execution completes.
		if out.LoadedSkill != "" {
			st.loadedSkills[out.LoadedSkill] = struct{}{}
		}
		// Merge subagent and hook state deltas in call-index order to avoid map write races.
		for k, v := range out.StateDelta {
			st.state[k] = v
			st.stateDelta[k] = v
		}
		for k, v := range out.ServerState {
			st.serverState[k] = v
		}
		if len(out.HideTools) > 0 {
			st.tools = filterHiddenTools(st.tools, out.HideTools)
		}
		if len(out.SystemDirectives) > 0 {
			st.baseInstr = appendSystemDirectives(st.baseInstr, out.SystemDirectives)
		}
		// Apply deferred background tasks and UI events deterministically in call order.
		applyToolEffects(ctx, a.cfg, st, out.Call.ID, out.Result.Effects)
		emitEvent(st.emit, "tool.result", map[string]any{
			"call_id":  out.Call.ID,
			"name":     out.Call.Name,
			"output":   out.Result.Output,
			"is_error": out.Result.IsErr,
		})
		st.appendToolResult(out)
	}
	switch st.doom.observe(outs) {
	case "nudge":
		st.appendMessage(contract.Message{
			Role: "user",
			Content: []contract.ContentPart{{
				Type: "text",
				Text: "The previous tool call failed repeatedly with the same arguments. Change your approach or answer without repeating the failing call.",
			}},
		})
	case "abort":
		_ = a.saveSession(ctx, st, nil)
		return fmt.Errorf("doom loop detected after %d consecutive identical failing calls", st.doom.count)
	}
	return nil
}

// appendToolResult keeps the public receipt in both durable windows and the data in neither.
func (st *turnState) appendToolResult(out toolOutcome) {
	// Only the invocation-bound CSV reader returns private text, and only for an attached file.
	if out.modelText != "" {
		st.modelContent[len(st.messages)] = []contract.ContentPart{{Type: "text", Text: out.modelText, Sensitive: true}}
	}
	st.appendMessage(contract.Message{
		Role:       "tool",
		Name:       out.Call.Name,
		ToolCallID: out.Call.ID,
		Content:    []contract.ContentPart{{Type: "text", Text: formatToolOutput(out.Result)}},
	})
}

// finishTextTurn validates optional outputSchema, writes outputKey stateDelta, applies after_invoke mutations, and saves the session.
func (a *Agent) finishTextTurn(ctx context.Context, st *turnState, text string) (contract.RunResult, error) {
	parsedOutput := st.pendingOutput
	// Validate structured output unless a hook explicitly supplied a FinishResult/RewrittenOutput payload.
	if !st.hasPendingOutput {
		var err error
		parsedOutput, err = validateOutputSchema(a.cfg.Agent.OutputSchema, text)
		if err != nil {
			return newFailedResult("invalid_output", err.Error(), st.stateDelta), nil
		}
	}
	st.appendMessage(contract.Message{
		Role:    "assistant",
		Content: []contract.ContentPart{{Type: "text", Text: text}},
	})
	if a.cfg.Agent.OutputKey != nil && *a.cfg.Agent.OutputKey != "" {
		val := any(text)
		if parsedOutput != nil {
			val = parsedOutput
		}
		st.state[*a.cfg.Agent.OutputKey] = val
		st.stateDelta[*a.cfg.Agent.OutputKey] = val
	}
	result := contract.RunResult{
		Status:     contract.StatusDone,
		Text:       text,
		Output:     parsedOutput,
		StateDelta: st.stateDelta,
	}
	// Expose agent execution metadata according to effective AgentMetadataMode (suppress, normalized, or raw).
	metaMode := effectiveOutputPolicy(a.cfg).EffectiveAgentMetadataMode()
	if metaMode == contract.AgentMetadataModeNormalized || metaMode == contract.AgentMetadataModeRaw {
		result.Metadata = buildResultMetadata(st, metaMode)
	}
	result, hookErr := a.applyAfterInvokeHook(ctx, st, result)
	if hookErr != nil {
		return newFailedResult("hook_error", hookErr.Error(), st.stateDelta), nil
	}
	if err := a.saveSession(ctx, st, nil); err != nil {
		return newFailedResult("session_save_failed", err.Error(), st.stateDelta), err
	}
	return result, nil
}

// buildResultMetadata builds RunResult.Metadata honoring normalized vs raw AgentMetadataMode.
func buildResultMetadata(st *turnState, mode contract.AgentMetadataMode) map[string]any {
	finishReason := st.lastFinishReason
	// Default finish_reason to "stop" for completed text turns without an explicit step marker.
	if finishReason == "" {
		finishReason = "stop"
	}
	meta := map[string]any{
		"model":         st.lastModel,
		"provider":      st.lastProvider,
		"finish_reason": finishReason,
		"steps":         st.step,
		"total_tokens":  st.totalTokens,
	}
	// Include raw metadata only when callers explicitly opt into raw metadata mode.
	if mode == contract.AgentMetadataModeRaw {
		if rawMeta, ok := st.metadata["raw_agent_metadata"]; ok {
			meta["raw"] = rawMeta
			meta["raw_agent_metadata"] = rawMeta
		}
	}
	return meta
}

// applyAfterInvokeHook dispatches after_invoke and applies returned state, text, output, and error mutations.
func (a *Agent) applyAfterInvokeHook(ctx context.Context, st *turnState, result contract.RunResult) (contract.RunResult, error) {
	resp, err := runTurnHook(ctx, a.cfg, st, contract.PhaseAfterInvoke, "", map[string]any{
		"agent":  a.cfg.Agent.Name,
		"status": string(result.Status),
		"steps":  st.step,
		"text":   result.Text,
	})
	if err != nil || resp.Error != "" {
		return result, fmt.Errorf("%s", hookErrorMessage(resp, err))
	}
	applyHookTurnMutations(st, resp)
	result.StateDelta = st.stateDelta
	if resp.ShortCircuitText != nil {
		result.Text = *resp.ShortCircuitText
	}
	if resp.RewrittenOutput != nil {
		result.Output = resp.RewrittenOutput
		if s, ok := resp.RewrittenOutput.(string); ok {
			result.Text = s
		}
	}
	if resp.FinishResult != nil {
		result.Output = resp.FinishResult
		if s, ok := resp.FinishResult.(string); ok {
			result.Text = s
		}
	}
	return result, nil
}

// revokeSessionCredentialsOnDone best-effort revokes ephemeral credentials bound to sessionID when callbacks support it.
func (a *Agent) revokeSessionCredentialsOnDone(ctx context.Context, sessionID string) {
	// Skip revocation when sessionID is blank or callbacks do not implement CredentialRevoker.
	if strings.TrimSpace(sessionID) == "" || a.cfg.Callbacks == nil {
		return
	}
	if revoker, ok := a.cfg.Callbacks.(contract.CredentialRevoker); ok {
		_ = revoker.RevokeSessionCredentials(ctx, sessionID)
	}
}

// suspendTurn checkpoints turn state and returns StatusSuspended with SuspendInfo.
func (a *Agent) suspendTurn(ctx context.Context, st *turnState, info *contract.SuspendInfo, suspendReason string, midCallState map[string]any, subSuspend *subagentSuspendState, pendingCalls []llm.ToolCall, suspendIdx int, outs []toolOutcome) (contract.RunResult, error) {
	if suspendReason == "" {
		suspendReason = info.Reason
	}
	cpMap := encodeCheckpointMap(st, suspendReason, info.Payload, midCallState, subSuspend, pendingCalls, suspendIdx, outs)
	info.State = cpMap
	if err := a.saveSession(ctx, st, info); err != nil {
		return newFailedResult("session_save_failed", err.Error(), st.stateDelta), err
	}
	return contract.RunResult{
		Status:     contract.StatusSuspended,
		StateDelta: st.stateDelta,
		Suspend:    info,
	}, nil
}

// encodeCheckpointMap serializes turn-loop continuation state into an opaque JSON map.
func encodeCheckpointMap(st *turnState, suspendReason string, suspendPayload, midCallState map[string]any, subSuspend *subagentSuspendState, pendingCalls []llm.ToolCall, suspendIdx int, outs []toolOutcome) map[string]any {
	loaded := make([]string, 0, len(st.loadedSkills))
	for name := range st.loadedSkills {
		loaded = append(loaded, name)
	}
	argHash, _ := suspendPayload["argument_hash"].(string)
	cp := checkpointState{
		RunID:            st.runID,
		SessionID:        st.sessionID,
		UserID:           st.principal.UserID,
		SuspendReason:    suspendReason,
		Step:             st.step,
		MaxSteps:         st.maxSteps,
		MaxTokens:        st.maxTokens,
		TotalTokens:      st.totalTokens,
		Messages:         st.messages,
		Transcript:       st.transcript,
		ExtraTools:       st.extraTools,
		State:            st.state,
		ServerState:      st.serverState,
		Metadata:         st.metadata,
		StateDelta:       st.stateDelta,
		PendingCalls:     pendingCalls,
		SuspendIndex:     suspendIdx,
		ArgumentHash:     argHash,
		MidCallToolState: midCallState,
		SubagentSuspend:  subSuspend,
		CompletedOuts:    outs,
		LastSig:          st.doom.lastSig,
		DoomCount:        st.doom.count,
		Nudged:           st.doom.nudged,
		LoadedSkills:     loaded,
	}
	raw, _ := json.Marshal(cp)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// loadCheckpoint extracts checkpointState from req.State or the session's stored Checkpoint.
func (a *Agent) loadCheckpoint(ctx context.Context, req contract.ResumeRequest) (checkpointState, error) {
	stateMap, err := a.resolveCheckpointMap(ctx, req)
	// Abort if checkpoint lookup itself failed or no state could be resolved.
	if err != nil {
		return checkpointState{}, err
	}
	raw, err := json.Marshal(stateMap)
	// Reject unserializable state maps cleanly.
	if err != nil {
		return checkpointState{}, err
	}
	var cp checkpointState
	// Decode typed checkpoint fields from the generic state map.
	if err := json.Unmarshal(raw, &cp); err != nil {
		return checkpointState{}, err
	}
	// Ensure the suspended call index points to an actual pending tool call.
	if cp.SuspendIndex < 0 || cp.SuspendIndex >= len(cp.PendingCalls) {
		return checkpointState{}, fmt.Errorf("invalid suspend index %d in checkpoint", cp.SuspendIndex)
	}
	return cp, nil
}

// resolveCheckpointMap prefers explicit ResumeRequest.State and verifies continuationID when loading from store.
func (a *Agent) resolveCheckpointMap(ctx context.Context, req contract.ResumeRequest) (map[string]any, error) {
	// Use explicit caller-provided state map when present.
	if len(req.State) > 0 {
		return req.State, nil
	}
	// Fall back to the persisted session checkpoint when SessionStore is available.
	if a.cfg.Store != nil && req.SessionID != "" {
		rec, err := a.cfg.Store.GetSession(ctx, req.SessionID)
		if err != nil {
			return nil, err
		}
		if rec != nil && rec.Checkpoint != nil && len(rec.Checkpoint.State) > 0 {
			// Reject mismatched continuation IDs so stale or forged resume tokens cannot hijack a suspension.
			if rec.Checkpoint.ContinuationID != req.ContinuationID {
				return nil, fmt.Errorf("continuation ID mismatch for session %q", req.SessionID)
			}
			return rec.Checkpoint.State, nil
		}
	}
	return nil, fmt.Errorf("missing checkpoint state for continuation %q", req.ContinuationID)
}

// restoreTurnState rebuilds mutable turnState from a decoded checkpoint while preserving budgets, tools, and owner.
func (a *Agent) restoreTurnState(ctx context.Context, cp checkpointState, req contract.ResumeRequest, emit contract.EmitFunc) (*turnState, error) {
	baseInstr, err := buildBaseInstructions(ctx, a.cfg, "")
	// Propagate strict DecisionSkillSelector failures instead of silently resuming without skill context.
	if err != nil {
		return nil, err
	}
	maxSteps := cp.MaxSteps
	// Fall back to configured agent defaults when resuming older checkpoints without MaxSteps.
	if maxSteps <= 0 {
		maxSteps = effectiveMaxSteps(contract.RunRequest{}, a.cfg.Agent)
	}
	maxTokens := cp.MaxTokens
	if maxTokens <= 0 {
		maxTokens = effectiveMaxTokens(contract.RunRequest{}, a.cfg.Agent)
	}
	extraTools := cp.ExtraTools
	// Prefer explicit ResumeRequest.Tools when the caller re-supplies runtime tools on resume.
	if len(req.Tools) > 0 {
		extraTools = req.Tools
	}
	loaded := make(map[string]struct{}, len(cp.LoadedSkills))
	for _, name := range cp.LoadedSkills {
		loaded[name] = struct{}{}
	}
	transcript := cp.Transcript
	// Fall back to prompt messages if an older checkpoint lacked a separate transcript slice.
	if len(transcript) == 0 {
		transcript = append([]contract.Message(nil), cp.Messages...)
	}
	principal := req.Principal
	principal.UserID = firstNonEmpty(req.Principal.UserID, cp.UserID)
	st := &turnState{
		runID:       firstNonEmpty(req.RunID, cp.RunID),
		sessionID:   firstNonEmpty(req.SessionID, cp.SessionID),
		principal:   principal,
		step:        cp.Step,
		maxSteps:    maxSteps,
		maxTokens:   maxTokens,
		totalTokens: cp.TotalTokens,
		// Checkpoints created by older versions may include media in either window.
		messages:     historyMessages(cp.Messages),
		transcript:   historyMessages(transcript),
		state:        cloneMap(cp.State),
		serverState:  cloneMap(cp.ServerState),
		metadata:     cloneMap(cp.Metadata),
		stateDelta:   cloneMap(cp.StateDelta),
		loadedSkills: loaded,
		doom: doomTracker{
			threshold: effectiveDoomThreshold(a.cfg.Agent),
			lastSig:   cp.LastSig,
			count:     cp.DoomCount,
			nudged:    cp.Nudged,
		},
		baseInstr:  baseInstr,
		tools:      buildActiveTools(a.cfg, extraTools),
		extraTools: append([]contract.ToolSchema(nil), extraTools...),
	}
	st.emit = wrapEventEmitter(ctx, a.cfg, st, emit)
	return st, nil
}

// firstNonEmpty returns primary when non-empty, otherwise fallback.
func firstNonEmpty(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}

// applyResumePayload resolves the suspended boundary call using persisted reason or tool binding, never req.Reason.
func (a *Agent) applyResumePayload(ctx context.Context, st *turnState, cp checkpointState, req contract.ResumeRequest) (batchAction, error) {
	outs := make([]toolOutcome, len(cp.PendingCalls))
	copy(outs, cp.CompletedOuts)
	tc := cp.PendingCalls[cp.SuspendIndex]
	action, done, err := a.resolveSuspendedSlot(ctx, st, cp, tc, outs, req)
	if err != nil || done {
		return action, err
	}
	// Resume remaining tool calls in the interrupted batch if more calls followed SuspendIndex.
	if cp.SuspendIndex+1 < len(cp.PendingCalls) {
		return executeToolBatch(ctx, a.cfg, st, cp.PendingCalls, cp.SuspendIndex+1, outs), nil
	}
	return batchAction{Outcomes: outs}, nil
}

// resolveSuspendedSlot resumes the exact suspended slot by persisted reason and returns done=true on terminal denial or re-suspend.
func (a *Agent) resolveSuspendedSlot(ctx context.Context, st *turnState, cp checkpointState, tc llm.ToolCall, outs []toolOutcome, req contract.ResumeRequest) (batchAction, bool, error) {
	binding := a.cfg.Tools[tc.Name]
	if cp.SuspendReason == "subagent_suspend" && cp.SubagentSuspend != nil {
		out, err := a.resumeSuspendedSubagent(ctx, st, tc, cp.SubagentSuspend, req)
		return finishSuspendedSlot(outs, cp.SuspendIndex, out, err)
	}
	if cp.SuspendReason == "mid_call" {
		out, err := a.resumeMidCallTool(ctx, st, tc, binding, cp.MidCallToolState, req.Payload)
		return finishSuspendedSlot(outs, cp.SuspendIndex, out, err)
	}
	if isResumingClientTool(cp.SuspendReason, binding) {
		out := resumeClientToolOutcome(tc, binding, req.Payload)
		outs[cp.SuspendIndex] = out
		recordExecutedTool(ctx, out)
		return batchAction{}, false, nil
	}
	// Verify approval argument_hash before executing approved tool calls to prevent argument tampering across suspend/resume.
	if err := verifyApprovalArgumentHash(cp.ArgumentHash, tc.Arguments, req.Payload); err != nil {
		return batchAction{FailedCode: "approval_hash_mismatch", FailedMsg: err.Error()}, true, nil
	}
	approved, reason := parseApprovalPayload(req.Payload)
	_, out, _, failCode, failMsg := handleApprovalDecision(ctx, a.cfg, st, tc, binding, approved, reason)
	if failCode != "" {
		return batchAction{FailedCode: failCode, FailedMsg: failMsg}, true, nil
	}
	return finishSuspendedSlot(outs, cp.SuspendIndex, out, nil)
}

// verifyApprovalArgumentHash rejects tampered pending arguments or mismatched resume argument_hash values.
func verifyApprovalArgumentHash(expectedHash string, args map[string]any, payload map[string]any) error {
	// Skip hash enforcement for legacy checkpoints created before argument_hash persistence.
	if strings.TrimSpace(expectedHash) == "" {
		return nil
	}
	actualHash := approvalArgumentHash(args)
	if actualHash != expectedHash {
		return fmt.Errorf("approval argument hash mismatch: pending call arguments were modified")
	}
	// Reject explicit caller-supplied argument_hash overrides that disagree with the approved snapshot.
	if supplied, ok := payload["argument_hash"].(string); ok && strings.TrimSpace(supplied) != "" && strings.TrimSpace(supplied) != expectedHash {
		return fmt.Errorf("approval argument hash mismatch: resume payload hash does not match suspended call")
	}
	return nil
}

// finishSuspendedSlot stores a resumed outcome and re-suspends when the tool or subagent paused again.
func finishSuspendedSlot(outs []toolOutcome, idx int, out toolOutcome, err error) (batchAction, bool, error) {
	if err != nil {
		return batchAction{}, true, err
	}
	outs[idx] = out
	if out.Result.Suspend != nil {
		return buildMidCallSuspendAction(outs, idx), true, nil
	}
	return batchAction{}, false, nil
}

// resumeSuspendedSubagent forwards ResumeRequest to the suspended child subagent Runnable.
func (a *Agent) resumeSuspendedSubagent(ctx context.Context, st *turnState, tc llm.ToolCall, subState *subagentSuspendState, req contract.ResumeRequest) (toolOutcome, error) {
	sub, ok := a.cfg.Subagents[subState.Name]
	// Reject resume when the child subagent binding is no longer registered.
	if !ok || sub.Runnable == nil {
		return toolOutcome{}, fmt.Errorf("suspended subagent %q is not registered", subState.Name)
	}
	target := attachParentHooks(sub.Runnable, a.cfg.Hooks, a.cfg.OutputPolicy, a.cfg.AgentPrincipal)
	res, err := target.Resume(ctx, contract.ResumeRequest{
		RunID:          fmt.Sprintf("%s_%s", st.runID, tc.ID),
		SessionID:      subState.ChildSessionID,
		ContinuationID: subState.ChildContinuationID,
		Reason:         req.Reason,
		State:          cloneMap(subState.ChildState),
		Payload:        req.Payload,
		Principal:      st.principal,
	}, st.emit)
	return convertSubagentResult(tc, subState.Name, subState.ChildSessionID, res, err), nil
}

// resumeMidCallTool dispatches a mid-call suspension resume to a ResumableToolExecutor.
func (a *Agent) resumeMidCallTool(ctx context.Context, st *turnState, tc llm.ToolCall, binding ToolBinding, toolState, payload map[string]any) (toolOutcome, error) {
	resumer, ok := binding.Executor.(contract.ResumableToolExecutor)
	// Reject mid-call resume when the bound tool executor cannot continue suspended state.
	if !ok {
		return toolOutcome{}, fmt.Errorf("tool %q does not implement ResumableToolExecutor", tc.Name)
	}
	approved, reason := parseApprovalPayload(payload)
	callReq := contract.ToolCallRequest{
		InvocationID: st.runID,
		CallID:       tc.ID,
		SessionID:    st.sessionID,
		Name:         tc.Name,
		Input:        tc.Arguments,
		Principal:    st.principal,
	}
	res, err := resumer.Resume(ctx, callReq, approved, reason, toolState)
	if err != nil {
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: err.Error()}, Err: err.Error()}, nil
	}
	return toolOutcome{Call: tc, Result: res}, nil
}

// isResumingClientTool derives client-tool vs approval strictly from persisted checkpoint reason or tool binding.
func isResumingClientTool(persistedReason string, binding ToolBinding) bool {
	// Trust the server-persisted suspend reason when present so callers cannot bypass approval gates.
	if persistedReason != "" {
		return persistedReason == "client_tool"
	}
	// For legacy checkpoints without SuspendReason, always favor approval when both flags are set.
	if requiresApproval(binding.Options) {
		return false
	}
	return binding.Options != nil && binding.Options.ClientTool
}

// resumeClientToolOutcome maps client-submitted tool output into a toolOutcome, redacting PrivateInput payloads.
func resumeClientToolOutcome(tc llm.ToolCall, binding ToolBinding, payload map[string]any) toolOutcome {
	isErr, _ := payload["is_error"].(bool)
	errText, _ := payload["error"].(string)
	res := contract.ToolCallResult{
		Output: payload["output"],
		IsErr:  isErr,
		Error:  errText,
	}
	return toolOutcome{
		Call:   tc,
		Result: sanitizePrivateInputResult(binding, res),
	}
}

// parseApprovalPayload interprets approval boolean or decision string from ResumeRequest.Payload.
func parseApprovalPayload(payload map[string]any) (bool, string) {
	reason, _ := payload["reason"].(string)
	if approved, ok := payload["approved"].(bool); ok {
		return approved, reason
	}
	dec, _ := payload["decision"].(string)
	return strings.EqualFold(dec, "approve") || strings.EqualFold(dec, "approved"), reason
}

// saveSession persists full transcript messages, state, server state, and policy metadata to SessionStore.
func (a *Agent) saveSession(ctx context.Context, st *turnState, cp *contract.SuspendInfo) error {
	if a.cfg.Store == nil || st.sessionID == "" {
		return nil
	}
	msgs := st.transcript
	// Fall back to prompt window messages only if transcript was not populated.
	if len(msgs) == 0 {
		msgs = st.messages
	}
	rec := a.prepareSavedSessionRecord(ctx, st, msgs, cp)
	return a.cfg.Store.PutSession(ctx, rec)
}

// prepareSavedSessionRecord merges turn transcript and state onto any pre-existing session policy fields.
func (a *Agent) prepareSavedSessionRecord(ctx context.Context, st *turnState, msgs []contract.Message, cp *contract.SuspendInfo) *contract.SessionRecord {
	meta := cloneMap(st.metadata)
	// Strip raw_agent_metadata from persisted session metadata unless PersistRawAgentMetadata is enabled.
	if !effectiveOutputPolicy(a.cfg).PersistRawAgentMetadata {
		delete(meta, "raw_agent_metadata")
	}
	rec := &contract.SessionRecord{
		ID:          st.sessionID,
		UserID:      st.principal.UserID,
		Messages:    msgs,
		State:       st.state,
		ServerState: cloneMap(st.serverState),
		Metadata:    meta,
		Checkpoint:  cp,
	}
	existing, err := a.cfg.Store.GetSession(ctx, st.sessionID)
	// Preserve session-level visibility, TTL, timestamps, and base server state when updating an existing record.
	if err == nil && existing != nil {
		rec.Hidden = existing.Hidden
		rec.TTLSeconds = existing.TTLSeconds
		rec.ExpiresAt = existing.ExpiresAt
		rec.CreatedAt = existing.CreatedAt
		rec.ServerState = mergeMaps(existing.ServerState, st.serverState)
		rec.Metadata = mergeMaps(existing.Metadata, meta)
		if !effectiveOutputPolicy(a.cfg).PersistRawAgentMetadata {
			delete(rec.Metadata, "raw_agent_metadata")
		}
	}
	return rec
}
