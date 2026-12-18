// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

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

// Run executes a turn loop from user input through streaming LLM steps and tool invocations.
func (a *Agent) Run(ctx context.Context, req contract.RunRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	promptHistory, transcript, state, err := loadInitialHistory(ctx, a.cfg, req)
	if err != nil {
		return newFailedResult("session_load_failed", err.Error(), nil), err
	}
	st := &turnState{
		runID:        req.RunID,
		sessionID:    req.SessionID,
		principal:    req.Principal,
		maxSteps:     effectiveMaxSteps(req, a.cfg.Agent),
		maxTokens:    effectiveMaxTokens(req, a.cfg.Agent),
		messages:     promptHistory,
		transcript:   transcript,
		state:        state,
		stateDelta:   map[string]any{},
		loadedSkills: make(map[string]struct{}),
		doom:         doomTracker{threshold: effectiveDoomThreshold(a.cfg.Agent)},
		emit:         emit,
		baseInstr:    buildBaseInstructions(a.cfg),
		tools:        buildActiveTools(a.cfg, req.Tools),
		extraTools:   append([]contract.ToolSchema(nil), req.Tools...),
	}
	return a.executeLoop(ctx, st)
}

// Resume restores a suspended approval or client-tool checkpoint and continues the turn loop.
func (a *Agent) Resume(ctx context.Context, req contract.ResumeRequest, emit contract.EmitFunc) (contract.RunResult, error) {
	cp, err := a.loadCheckpoint(ctx, req)
	if err != nil {
		return newFailedResult("resume_invalid", err.Error(), nil), err
	}
	st := a.restoreTurnState(cp, req, emit)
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
		return a.suspendTurn(ctx, st, action.Suspend, cp.PendingCalls, action.SuspendIdx, action.Outcomes)
	}
	if err := a.commitToolOutcomes(ctx, st, action.Outcomes); err != nil {
		_ = a.saveSession(ctx, st, nil)
		return newFailedResult("doom_loop", err.Error(), st.stateDelta), nil
	}
	return a.executeLoop(ctx, st)
}

// executeLoop runs step iterations until final text completion, suspension, or guardrail exit.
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
		promptMsgs := maybeCompactHistory(a.cfg, st.messages, st.maxTokens)

		res, err := a.invokeLLM(ctx, st, promptMsgs)
		if err != nil {
			return newFailedResult("model_error", err.Error(), st.stateDelta), err
		}
		if exceeded := a.recordUsage(st, res.Usage); exceeded {
			return newFailedResult("budget_exceeded", fmt.Sprintf("token budget %d exceeded (%d used)", st.maxTokens, st.totalTokens), st.stateDelta), nil
		}
		if len(res.ToolCalls) == 0 {
			return a.finishTextTurn(ctx, st, res.Text)
		}
		stopped, out, err := a.handleToolStep(ctx, st, res)
		if stopped {
			return out, err
		}
	}
}

// invokeLLM streams one model step with prompt-cache-stable instruction, tool ordering, and optional output schema.
func (a *Agent) invokeLLM(ctx context.Context, st *turnState, msgs []contract.Message) (llm.StreamResult, error) {
	return a.cfg.LLM.Stream(ctx, llm.StreamRequest{
		Model:        a.cfg.Model,
		Instructions: st.baseInstr,
		Messages:     msgs,
		Tools:        st.tools,
		OutputSchema: a.cfg.Agent.OutputSchema,
	}, st.emit)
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
	a.appendAssistantToolMessage(st, res)
	action := executeToolBatch(ctx, a.cfg, st, res.ToolCalls, 0, nil)
	if action.FailedCode != "" {
		return true, newFailedResult(action.FailedCode, action.FailedMsg, st.stateDelta), nil
	}
	if action.Suspend != nil {
		suspended, err := a.suspendTurn(ctx, st, action.Suspend, res.ToolCalls, action.SuspendIdx, action.Outcomes)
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

// commitToolOutcomes merges deferred mutations, emits tool.result events in deterministic order, and updates doom-loop tracking.
func (a *Agent) commitToolOutcomes(ctx context.Context, st *turnState, outs []toolOutcome) error {
	for _, out := range outs {
		// Merge loaded skill markers deterministically after parallel execution completes.
		if out.LoadedSkill != "" {
			st.loadedSkills[out.LoadedSkill] = struct{}{}
		}
		// Merge subagent state deltas in call-index order to avoid map write races.
		for k, v := range out.StateDelta {
			st.state[k] = v
			st.stateDelta[k] = v
		}
		emitEvent(st.emit, "tool.result", map[string]any{
			"call_id":  out.Call.ID,
			"name":     out.Call.Name,
			"output":   out.Result.Output,
			"is_error": out.Result.IsErr,
		})
		st.appendMessage(contract.Message{
			Role:       "tool",
			Name:       out.Call.Name,
			ToolCallID: out.Call.ID,
			Content:    []contract.ContentPart{{Type: "text", Text: formatToolOutput(out.Result)}},
		})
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

// finishTextTurn validates optional outputSchema, writes outputKey stateDelta, and saves the session.
func (a *Agent) finishTextTurn(ctx context.Context, st *turnState, text string) (contract.RunResult, error) {
	parsedOutput, err := validateOutputSchema(a.cfg.Agent.OutputSchema, text)
	if err != nil {
		return newFailedResult("invalid_output", err.Error(), st.stateDelta), nil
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
	if err := a.saveSession(ctx, st, nil); err != nil {
		return newFailedResult("session_save_failed", err.Error(), st.stateDelta), err
	}
	return contract.RunResult{
		Status:     contract.StatusDone,
		Text:       text,
		Output:     parsedOutput,
		StateDelta: st.stateDelta,
		Metadata:   map[string]any{"steps": st.step, "total_tokens": st.totalTokens},
	}, nil
}

// suspendTurn checkpoints turn state and returns StatusSuspended with SuspendInfo.
func (a *Agent) suspendTurn(ctx context.Context, st *turnState, info *contract.SuspendInfo, pendingCalls []llm.ToolCall, suspendIdx int, outs []toolOutcome) (contract.RunResult, error) {
	cpMap := encodeCheckpointMap(st, info.Reason, pendingCalls, suspendIdx, outs)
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
func encodeCheckpointMap(st *turnState, suspendReason string, pendingCalls []llm.ToolCall, suspendIdx int, outs []toolOutcome) map[string]any {
	loaded := make([]string, 0, len(st.loadedSkills))
	for name := range st.loadedSkills {
		loaded = append(loaded, name)
	}
	cp := checkpointState{
		RunID:         st.runID,
		SessionID:     st.sessionID,
		UserID:        st.principal.UserID,
		SuspendReason: suspendReason,
		Step:          st.step,
		MaxSteps:      st.maxSteps,
		MaxTokens:     st.maxTokens,
		TotalTokens:   st.totalTokens,
		Messages:      st.messages,
		Transcript:    st.transcript,
		ExtraTools:    st.extraTools,
		State:         st.state,
		StateDelta:    st.stateDelta,
		PendingCalls:  pendingCalls,
		SuspendIndex:  suspendIdx,
		CompletedOuts: outs,
		LastSig:       st.doom.lastSig,
		DoomCount:     st.doom.count,
		Nudged:        st.doom.nudged,
		LoadedSkills:  loaded,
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
func (a *Agent) restoreTurnState(cp checkpointState, req contract.ResumeRequest, emit contract.EmitFunc) *turnState {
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
	return &turnState{
		runID:        firstNonEmpty(req.RunID, cp.RunID),
		sessionID:    firstNonEmpty(req.SessionID, cp.SessionID),
		principal:    principal,
		step:         cp.Step,
		maxSteps:     maxSteps,
		maxTokens:    maxTokens,
		totalTokens:  cp.TotalTokens,
		messages:     cp.Messages,
		transcript:   transcript,
		state:        cloneMap(cp.State),
		stateDelta:   cloneMap(cp.StateDelta),
		loadedSkills: loaded,
		doom: doomTracker{
			threshold: effectiveDoomThreshold(a.cfg.Agent),
			lastSig:   cp.LastSig,
			count:     cp.DoomCount,
			nudged:    cp.Nudged,
		},
		emit:       emit,
		baseInstr:  buildBaseInstructions(a.cfg),
		tools:      buildActiveTools(a.cfg, extraTools),
		extraTools: append([]contract.ToolSchema(nil), extraTools...),
	}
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
	binding := a.cfg.Tools[tc.Name]

	if isResumingClientTool(cp.SuspendReason, binding) {
		outs[cp.SuspendIndex] = resumeClientToolOutcome(tc, req.Payload)
	} else {
		approved, reason := parseApprovalPayload(req.Payload)
		_, out, _, failCode, failMsg := handleApprovalDecision(ctx, a.cfg, st, tc, binding, approved, reason)
		if failCode != "" {
			return batchAction{FailedCode: failCode, FailedMsg: failMsg}, nil
		}
		outs[cp.SuspendIndex] = out
	}
	// Resume remaining tool calls in the interrupted batch if more calls followed SuspendIndex.
	if cp.SuspendIndex+1 < len(cp.PendingCalls) {
		return executeToolBatch(ctx, a.cfg, st, cp.PendingCalls, cp.SuspendIndex+1, outs), nil
	}
	return batchAction{Outcomes: outs}, nil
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

// resumeClientToolOutcome maps client-submitted tool output into a toolOutcome.
func resumeClientToolOutcome(tc llm.ToolCall, payload map[string]any) toolOutcome {
	isErr, _ := payload["is_error"].(bool)
	errText, _ := payload["error"].(string)
	return toolOutcome{
		Call: tc,
		Result: contract.ToolCallResult{
			Output: payload["output"],
			IsErr:  isErr,
			Error:  errText,
		},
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

// saveSession persists full transcript messages, state, and optional suspend checkpoint to SessionStore.
func (a *Agent) saveSession(ctx context.Context, st *turnState, cp *contract.SuspendInfo) error {
	if a.cfg.Store == nil || st.sessionID == "" {
		return nil
	}
	msgs := st.transcript
	// Fall back to prompt window messages only if transcript was not populated.
	if len(msgs) == 0 {
		msgs = st.messages
	}
	return a.cfg.Store.PutSession(ctx, &contract.SessionRecord{
		ID:         st.sessionID,
		UserID:     st.principal.UserID,
		Messages:   msgs,
		State:      st.state,
		Checkpoint: cp,
	})
}
