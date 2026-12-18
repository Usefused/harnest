// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// batchAction captures whether tool execution finished or hit an interactive suspend boundary.
type batchAction struct {
	Outcomes   []toolOutcome
	Suspend    *contract.SuspendInfo
	SuspendIdx int
	FailedCode string
	FailedMsg  string
}

// executeToolBatch runs a step's tool calls concurrently up to maxToolConcurrency in deterministic order.
func executeToolBatch(ctx context.Context, cfg Config, st *turnState, calls []llm.ToolCall, startIdx int, prior []toolOutcome) batchAction {
	// Scan for interactive boundaries (approval or clientTool) sequentially at their exact slot before parallel dispatch.
	if boundaryIdx := findNextInteractiveIndex(cfg, calls, startIdx); boundaryIdx >= 0 {
		return handleInteractivePrefix(ctx, cfg, st, calls, startIdx, boundaryIdx, prior)
	}
	outs := make([]toolOutcome, len(calls))
	copy(outs, prior)
	runParallelSlice(ctx, cfg, st, calls, startIdx, len(calls), outs)
	return batchAction{Outcomes: outs}
}

// handleInteractivePrefix executes tools before an interactive boundary, then triggers suspend or continues if sync-resolved.
func handleInteractivePrefix(ctx context.Context, cfg Config, st *turnState, calls []llm.ToolCall, startIdx, boundaryIdx int, prior []toolOutcome) batchAction {
	outs := make([]toolOutcome, len(calls))
	copy(outs, prior)
	// Execute any preceding non-interactive tools deterministically before pausing at boundaryIdx.
	if boundaryIdx > startIdx {
		runParallelSlice(ctx, cfg, st, calls, startIdx, boundaryIdx, outs)
	}
	tc := calls[boundaryIdx]
	binding := cfg.Tools[tc.Name]
	// Try synchronous callbacks first if host provided an interactive resolver.
	if resolved, outcome, suspend, failCode, failMsg := resolveInteractiveCall(ctx, cfg, st, tc, binding); !resolved {
		return batchAction{Outcomes: outs, Suspend: suspend, SuspendIdx: boundaryIdx}
	} else if failCode != "" {
		return batchAction{FailedCode: failCode, FailedMsg: failMsg}
	} else {
		outs[boundaryIdx] = outcome
	}
	// Continue with remaining tools in the batch after boundaryIdx resolved synchronously.
	if boundaryIdx+1 < len(calls) {
		return executeToolBatch(ctx, cfg, st, calls, boundaryIdx+1, outs)
	}
	return batchAction{Outcomes: outs}
}

// findNextInteractiveIndex finds the earliest tool call in [startIdx, len) needing approval or client execution.
func findNextInteractiveIndex(cfg Config, calls []llm.ToolCall, startIdx int) int {
	for i := startIdx; i < len(calls); i++ {
		binding, ok := cfg.Tools[calls[i].Name]
		if !ok || binding.Options == nil {
			continue
		}
		if requiresApproval(binding.Options) || binding.Options.ClientTool {
			return i
		}
	}
	return -1
}

// requiresApproval reports whether ToolOptionsSpec requires human confirmation before execution.
func requiresApproval(opts *agentir.ToolOptionsSpec) bool {
	if opts == nil || opts.Approval == nil {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(*opts.Approval))
	return mode != "" && mode != "never" && mode != "none"
}

// resolveInteractiveCall checks approval before client execution so dual-flagged tools always require confirmation first.
func resolveInteractiveCall(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall, binding ToolBinding) (bool, toolOutcome, *contract.SuspendInfo, string, string) {
	// Enforce approval gates prior to delegating execution to the client session.
	if requiresApproval(binding.Options) {
		return trySyncApproval(ctx, cfg, st, tc, binding)
	}
	return trySyncClientTool(ctx, cfg, st, tc)
}

// trySyncClientTool invokes HarnessCallbacks.RequestClientTool or emits a client_tool suspension.
func trySyncClientTool(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall) (bool, toolOutcome, *contract.SuspendInfo, string, string) {
	if cfg.Callbacks != nil {
		res, err := cfg.Callbacks.RequestClientTool(ctx, contract.ClientToolRequest{
			SessionID: st.sessionID,
			RunID:     st.runID,
			CallID:    tc.ID,
			Name:      tc.Name,
			Input:     tc.Arguments,
		})
		if err == nil {
			return true, toolOutcome{Call: tc, Result: res}, nil, "", ""
		}
		if !errors.Is(err, ErrSuspendPending) {
			return true, toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: err.Error()}, Err: err.Error()}, nil, "", ""
		}
	}
	contID := fmt.Sprintf("ct_%s_%s", st.runID, tc.ID)
	return false, toolOutcome{}, &contract.SuspendInfo{
		Reason:         "client_tool",
		ContinuationID: contID,
		Message:        fmt.Sprintf("Client execution required for tool %q", tc.Name),
		Payload: map[string]any{
			"tool_name": tc.Name,
			"call_id":   tc.ID,
			"input":     tc.Arguments,
		},
	}, "", ""
}

// trySyncApproval invokes HarnessCallbacks.RequestApproval or emits an approval suspension.
func trySyncApproval(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall, binding ToolBinding) (bool, toolOutcome, *contract.SuspendInfo, string, string) {
	if cfg.Callbacks != nil {
		dec, err := cfg.Callbacks.RequestApproval(ctx, contract.ApprovalRequest{
			SessionID: st.sessionID,
			RunID:     st.runID,
			ToolName:  tc.Name,
			CallID:    tc.ID,
			Message:   fmt.Sprintf("Approve execution of tool %q", tc.Name),
			Input:     tc.Arguments,
		})
		if err == nil {
			return handleApprovalDecision(ctx, cfg, st, tc, binding, dec.Approved, dec.Reason)
		}
		if !errors.Is(err, ErrSuspendPending) {
			return true, toolOutcome{}, nil, "approval_error", err.Error()
		}
	}
	contID := fmt.Sprintf("apr_%s_%s", st.runID, tc.ID)
	return false, toolOutcome{}, &contract.SuspendInfo{
		Reason:         "approval",
		ContinuationID: contID,
		Message:        fmt.Sprintf("Approval required to execute tool %q", tc.Name),
		Payload: map[string]any{
			"tool_name": tc.Name,
			"call_id":   tc.ID,
			"input":     tc.Arguments,
		},
	}, "", ""
}

// handleApprovalDecision runs the tool when approved or applies onDeny policy when rejected.
func handleApprovalDecision(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall, binding ToolBinding, approved bool, reason string) (bool, toolOutcome, *contract.SuspendInfo, string, string) {
	if approved {
		out := executeSingleTool(ctx, cfg, st, tc)
		return true, out, nil, "", ""
	}
	// Honor onDeny="fail" or "end_run" by aborting the turn; default "tell_model" feeds denial back as tool error.
	if binding.Options != nil && binding.Options.OnDeny != nil && (*binding.Options.OnDeny == "fail" || *binding.Options.OnDeny == "end_run") {
		msg := "tool approval denied"
		if reason != "" {
			msg = reason
		}
		return true, toolOutcome{}, nil, "approval_denied", msg
	}
	denyMsg := "Tool execution denied by user."
	if reason != "" {
		denyMsg = fmt.Sprintf("Tool execution denied: %s", reason)
	}
	return true, toolOutcome{
		Call:   tc,
		Result: contract.ToolCallResult{IsErr: true, Error: denyMsg, Output: denyMsg},
	}, nil, "", ""
}

// runParallelSlice executes calls[start:end] bounded by maxToolConcurrency while preserving slice order.
func runParallelSlice(ctx context.Context, cfg Config, st *turnState, calls []llm.ToolCall, start, end int, outs []toolOutcome) {
	limit := effectiveToolConcurrency(cfg.Agent)
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i := start; i < end; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			outs[idx] = executeSingleTool(ctx, cfg, st, calls[idx])
		}(i)
	}
	wg.Wait()
}

// executeSingleTool dispatches built-in skills, subagents, durable journal lookup, and tool execution.
func executeSingleTool(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall) toolOutcome {
	// Route built-in load_skill calls directly to the progressive-disclosure loader.
	if tc.Name == loadSkillToolName && cfg.Skills != nil {
		return executeLoadSkill(cfg, st, tc)
	}
	// Route declared subagent calls to their bound Runnable.
	if sub, ok := cfg.Subagents[tc.Name]; ok {
		return executeSubagentTool(ctx, st, tc, sub)
	}
	return executeBoundOrCallbackTool(ctx, cfg, st, tc)
}

// executeBoundOrCallbackTool checks durable journal replay, executes the tool with timeout, and commits journal.
func executeBoundOrCallbackTool(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall) toolOutcome {
	binding, bound := cfg.Tools[tc.Name]
	isDurable := bound && binding.Options != nil && binding.Options.Durable
	jKey := durableJournalKey(tc)
	// Return cached durable output on replay hit before re-invoking side-effectful tools.
	if isDurable {
		if hit, ok := checkDurableJournal(ctx, cfg, st.sessionID, jKey); ok {
			return toolOutcome{Call: tc, Result: hit}
		}
	}
	callCtx, cancel := withToolTimeout(ctx, binding.Options)
	defer cancel()
	res, err := invokeToolExecutor(callCtx, cfg, st, tc, binding, bound)
	// Convert Go execution error into a tool error outcome for the model/doom-loop tracker.
	if err != nil {
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: err.Error()}, Err: err.Error()}
	}
	// Commit durable journal entry only after successful non-error execution.
	if isDurable && !res.IsErr {
		_ = putDurableJournal(ctx, cfg, st.sessionID, jKey, res)
	}
	return toolOutcome{Call: tc, Result: res}
}

// withToolTimeout applies tool.options.timeoutSeconds when configured.
func withToolTimeout(ctx context.Context, opts *agentir.ToolOptionsSpec) (context.Context, context.CancelFunc) {
	if opts != nil && opts.TimeoutSeconds != nil && *opts.TimeoutSeconds > 0 {
		return context.WithTimeout(ctx, time.Duration(*opts.TimeoutSeconds)*time.Second)
	}
	return ctx, func() {}
}

// invokeToolExecutor calls the tool's local ToolExecutor or falls back to HarnessCallbacks.CallTool.
func invokeToolExecutor(ctx context.Context, cfg Config, st *turnState, tc llm.ToolCall, binding ToolBinding, bound bool) (contract.ToolCallResult, error) {
	req := contract.ToolCallRequest{
		InvocationID: st.runID,
		CallID:       tc.ID,
		SessionID:    st.sessionID,
		Name:         tc.Name,
		Input:        tc.Arguments,
		Principal:    st.principal,
	}
	if bound && binding.Executor != nil {
		return binding.Executor.Execute(ctx, req)
	}
	if cfg.Callbacks != nil {
		return cfg.Callbacks.CallTool(ctx, req)
	}
	return contract.ToolCallResult{}, fmt.Errorf("unknown tool %q", tc.Name)
}

// executeLoadSkill validates the requested skill against cfg.Agent.Skills and returns its deferred loaded-skill marker.
func executeLoadSkill(cfg Config, _ *turnState, tc llm.ToolCall) toolOutcome {
	skillName, _ := tc.Arguments["skill_name"].(string)
	resourcePath, _ := tc.Arguments["resource"].(string)
	// Restrict load_skill calls strictly to skills attached to this agent.
	if !isAllowedAgentSkill(cfg, skillName) {
		errMsg := fmt.Sprintf("skill %q is not enabled for this agent", skillName)
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: errMsg}, Err: errMsg}
	}
	if resourcePath != "" {
		content, err := cfg.Skills.ReadResource(skillName, resourcePath)
		if err != nil {
			return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: err.Error()}, Err: err.Error()}
		}
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{Output: content}}
	}
	loaded, err := cfg.Skills.Load(skillName)
	if err != nil {
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: err.Error()}, Err: err.Error()}
	}
	// Record LoadedSkill on the outcome so commitToolOutcomes merges it without racing on st.loadedSkills.
	return toolOutcome{Call: tc, Result: contract.ToolCallResult{Output: loaded}, LoadedSkill: loaded.Name}
}

// isAllowedAgentSkill reports whether skillName matches an entry or resolved summary name in cfg.Agent.Skills.
func isAllowedAgentSkill(cfg Config, skillName string) bool {
	// Reject blank skill names immediately.
	if strings.TrimSpace(skillName) == "" {
		return false
	}
	for _, declared := range cfg.Agent.Skills {
		if declared == skillName {
			return true
		}
	}
	for _, summary := range cfg.Skills.Summaries(cfg.Agent.Skills) {
		if summary.Name == skillName {
			return true
		}
	}
	return false
}

// executeSubagentTool invokes a nested subagent Runnable in an isolated child session and defers StateDelta merging.
func executeSubagentTool(ctx context.Context, st *turnState, tc llm.ToolCall, sub SubagentBinding) toolOutcome {
	prompt, _ := tc.Arguments["input"].(string)
	if prompt == "" {
		prompt, _ = tc.Arguments["message"].(string)
	}
	childSessionID := ""
	// Derive an isolated child session ID so nested subagents never overwrite the parent checkpoint.
	if st.sessionID != "" {
		childSessionID = fmt.Sprintf("%s::sub:%s", st.sessionID, tc.ID)
	}
	res, err := sub.Runnable.Run(ctx, contract.RunRequest{
		RunID:     fmt.Sprintf("%s_%s", st.runID, tc.ID),
		SessionID: childSessionID,
		Input:     prompt,
		State:     cloneMap(st.state),
		Principal: st.principal,
	}, st.emit)
	if err != nil {
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: err.Error()}, Err: err.Error()}
	}
	if res.Status == contract.StatusFailed {
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: res.ErrorMessage}, Err: res.ErrorMessage}
	}
	// Surface subagent suspensions as an explicit error instead of returning an empty tool success.
	if res.Status == contract.StatusSuspended {
		reason := ""
		if res.Suspend != nil {
			reason = res.Suspend.Reason
		}
		errMsg := fmt.Sprintf("subagent %q suspended (%s)", sub.Name, reason)
		return toolOutcome{Call: tc, Result: contract.ToolCallResult{IsErr: true, Error: errMsg}, Err: errMsg}
	}
	out := any(res.Text)
	// Prefer structured output when the subagent produced a typed Output payload.
	if res.Output != nil {
		out = res.Output
	}
	// Return StateDelta on the outcome so parallel tool execution stays race-free on st.
	return toolOutcome{
		Call:       tc,
		Result:     contract.ToolCallResult{Output: out},
		StateDelta: cloneMap(res.StateDelta),
	}
}

// durableJournalKey computes a stable cache key combining tool name, call ID, and canonical argument hash.
func durableJournalKey(tc llm.ToolCall) string {
	rawArgs, _ := json.Marshal(tc.Arguments)
	sum := sha256.Sum256(rawArgs)
	return fmt.Sprintf("durable:%s:%s:%s", tc.Name, tc.ID, hex.EncodeToString(sum[:8]))
}

// checkDurableJournal looks up a previously committed durable tool result via Callbacks or Store.
func checkDurableJournal(ctx context.Context, cfg Config, sessionID, key string) (contract.ToolCallResult, bool) {
	if sessionID == "" {
		return contract.ToolCallResult{}, false
	}
	var raw any
	var found bool
	var err error
	if cfg.Callbacks != nil {
		raw, found, err = cfg.Callbacks.GetJournal(ctx, sessionID, key)
	} else if cfg.Store != nil {
		raw, found, err = cfg.Store.GetJournal(ctx, sessionID, key)
	}
	if err != nil || !found {
		return contract.ToolCallResult{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return contract.ToolCallResult{}, false
	}
	var res contract.ToolCallResult
	if err := json.Unmarshal(encoded, &res); err != nil {
		return contract.ToolCallResult{}, false
	}
	return res, true
}

// putDurableJournal persists a successful durable tool result via Callbacks or Store.
func putDurableJournal(ctx context.Context, cfg Config, sessionID, key string, res contract.ToolCallResult) error {
	if sessionID == "" {
		return nil
	}
	if cfg.Callbacks != nil {
		return cfg.Callbacks.PutJournal(ctx, sessionID, key, res)
	}
	if cfg.Store != nil {
		return cfg.Store.PutJournal(ctx, sessionID, key, res)
	}
	return nil
}

// observe updates consecutive failing tool-call tracking and returns ("", false) | ("nudge", true) | ("abort", true).
func (d *doomTracker) observe(outs []toolOutcome) string {
	if d.threshold <= 0 {
		return ""
	}
	for _, out := range outs {
		if !out.Result.IsErr {
			d.reset()
			continue
		}
		sig := toolCallSignature(out.Call)
		if sig == d.lastSig {
			d.count++
		} else {
			d.lastSig = sig
			d.count = 1
			d.nudged = false
		}
	}
	if d.count < d.threshold {
		return ""
	}
	// Inject one steering nudge on first threshold hit; abort cleanly if the identical failure repeats.
	if !d.nudged {
		d.nudged = true
		return "nudge"
	}
	return "abort"
}

// reset clears consecutive failure counters after any successful tool execution.
func (d *doomTracker) reset() {
	d.lastSig = ""
	d.count = 0
	d.nudged = false
}

// toolCallSignature builds a canonical signature string for doom-loop comparison.
func toolCallSignature(tc llm.ToolCall) string {
	raw, _ := json.Marshal(tc.Arguments)
	return tc.Name + ":" + string(raw)
}

// formatToolOutput converts a ToolCallResult into string text for LLM tool messages.
func formatToolOutput(res contract.ToolCallResult) string {
	if res.IsErr && res.Error != "" {
		return fmt.Sprintf("error: %s", res.Error)
	}
	if s, ok := res.Output.(string); ok {
		return s
	}
	raw, err := json.Marshal(res.Output)
	if err != nil {
		return fmt.Sprint(res.Output)
	}
	return string(raw)
}
