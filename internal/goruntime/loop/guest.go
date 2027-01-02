// Lends an agent's instructions and tools to an app that runs its own turns, such as an ADK or LangGraph app.
package loop

import (
	"context"
	"fmt"
	"slices"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// GuestTools lists what the app can call: tools, MCP tools, subagents and skills. Tools that a Harnest client answers are left out.
func (a *Agent) GuestTools() []contract.ToolSchema {
	bindings := a.cfg.resolveTools(context.Background(), contract.Principal{})
	var out []contract.ToolSchema
	for _, tool := range buildActiveToolsFromBindings(context.Background(), a.cfg, bindings, nil) {
		if !needsClient(bindings[tool.Name]) {
			out = append(out, tool)
		}
	}
	return out
}

// needsClient reports a tool whose answer comes from the user interface.
func needsClient(binding ToolBinding) bool {
	return isPrivateInputTool(binding) || (binding.Options != nil && binding.Options.ClientTool)
}

// GuestInstructions returns the system prompt, including the list of skills.
func (a *Agent) GuestInstructions(ctx context.Context) (string, error) {
	cfg := a.cfg
	// The app sends no user message here, so nothing can choose between skills.
	cfg.SkillSelector = nil
	return buildBaseInstructions(ctx, cfg, "")
}

// GuestHoldsAnswer reports whether hooks check the finished answer, so the app must not show it earlier.
func (a *Agent) GuestHoldsAnswer() bool {
	return holdsAnswer(a.cfg.Hooks)
}

// GuestApproval returns the question for a person and what follows a refusal, or false when the tool may run.
func (a *Agent) GuestApproval(name string, args map[string]any) (prompt, onDeny string, needed bool) {
	bindings := a.cfg.resolveTools(context.Background(), contract.Principal{})
	binding, bound := bindings[name]
	if !bound || !requiresApproval(binding.Options) {
		return "", "", false
	}
	onDeny = "tell_model"
	if binding.Options.OnDeny != nil && *binding.Options.OnDeny != "" {
		onDeny = *binding.Options.OnDeny
	}
	prompt = binding.Options.Approval.PromptMessage(fmt.Sprintf("Approval required to run tool %q", name))
	return interpolateApprovalPrompt(prompt, args), onDeny, true
}

// CallGuestTool runs one tool. The app has already checked the call with the rules and hooks, so they do not run again.
func (a *Agent) CallGuestTool(ctx context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	ctx = contract.WithSessionID(ctx, req.SessionID)
	ctx = contract.WithRunUser(ctx, req.Principal.UserID)
	bindings := a.cfg.resolveTools(ctx, req.Principal)
	st := &turnState{runID: req.InvocationID, sessionID: req.SessionID, principal: req.Principal, state: map[string]any{}, toolBindings: bindings}
	call := llm.ToolCall{ID: req.CallID, Name: req.Name, Arguments: req.Input}
	res, err := a.runGuestTool(ctx, st, call)
	if err != nil {
		return res, err
	}
	if res.Suspend != nil {
		return res, fmt.Errorf("tool %q paused for a person while it was running, which only Harnest agents can continue; ask for approval before the tool runs instead", req.Name)
	}
	if !res.IsErr {
		applyToolEffects(ctx, a.cfg, st, req.CallID, res.Effects)
	}
	return res, nil
}

// hasGuestTool reports whether GuestTools lists the name.
func (a *Agent) hasGuestTool(name string) bool {
	return slices.ContainsFunc(a.GuestTools(), func(tool contract.ToolSchema) bool { return tool.Name == name })
}

// runGuestTool chooses between a subagent, a skill and an ordinary tool.
func (a *Agent) runGuestTool(ctx context.Context, st *turnState, call llm.ToolCall) (contract.ToolCallResult, error) {
	if sub, ok := a.cfg.Subagents[call.Name]; ok && !isSkillLoader(ctx, a.cfg, call.Name) {
		return executeSubagentTool(ctx, a.cfg, st, call, sub).Result, nil
	}
	if !a.hasGuestTool(call.Name) {
		return contract.ToolCallResult{}, fmt.Errorf("unknown tool %q", call.Name)
	}
	binding, bound := st.lookupTool(a.cfg, call.Name)
	problem := checkBoundToolPermission(ctx, a.cfg, st, call.Name, binding, bound)
	if problem == "" {
		problem = validateBoundToolInput(binding, bound, call.Arguments)
	}
	if problem != "" {
		return contract.ToolCallResult{IsErr: true, Error: problem}, nil
	}
	callCtx, cancel := withToolTimeout(ctx, binding.Options)
	defer cancel()
	res, _, err := invokeToolExecutor(callCtx, a.cfg, st, call, binding, bound)
	if err != nil || res.IsErr || res.Suspend != nil {
		return res, err
	}
	return res, validateToolOutputSchema(binding.OutputSchema, res.Output)
}
