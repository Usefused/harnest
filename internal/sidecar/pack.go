// Adds the original agent of a company CLI to an ADK or LangGraph app: its instructions, tools, rules and hooks.
package sidecar

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/rules"
)

// Pack is the original agent inside a company CLI.
type Pack struct {
	Name, Version, Command string
	// PythonProject is the text of the original's pyproject.toml, if it has one.
	PythonProject string
	// Open builds the original. The returned function removes its temporary files.
	Open func(context.Context) (*goruntime.WiredRuntime, func(), error)
}

// openedPack is the running original.
type openedPack struct {
	runtime *goruntime.WiredRuntime
	guest   *goruntime.Guest
	release func()
}

// openPack builds the original once. A failure is reported to every caller, so an app never continues without its pack.
func (s *Server) openPack(ctx context.Context) (*openedPack, error) {
	pack := s.cfg.Pack
	if pack == nil {
		return nil, fmt.Errorf("this is the standard harnest, which contains no pack; use your company CLI")
	}
	s.packOpen.Lock()
	defer s.packOpen.Unlock()
	if s.opened != nil {
		return s.opened, nil
	}
	// The runtime outlives the request that starts it.
	runtime, release, err := pack.Open(context.WithoutCancel(ctx))
	if err != nil {
		return nil, fmt.Errorf("start pack %s: %w", pack.Name, err)
	}
	opened := &openedPack{runtime: runtime, release: release}
	if opened.guest, err = runtime.Guest(); err != nil {
		opened.close()
		return nil, fmt.Errorf("pack %s cannot be added to this app: %w", pack.Name, err)
	}
	s.opened = opened
	return opened, nil
}

// close stops the original and removes its temporary files.
func (o *openedPack) close() {
	_ = o.runtime.Close()
	o.release()
}

// closePack stops the original if it is running.
func (s *Server) closePack() {
	s.packOpen.Lock()
	defer s.packOpen.Unlock()
	if s.opened != nil {
		s.opened.close()
		s.opened = nil
	}
}

// describePack collects what the app adds to its own agent.
func (s *Server) describePack(ctx context.Context) (*PackDetail, error) {
	opened, err := s.openPack(ctx)
	if err != nil {
		return nil, err
	}
	instructions, err := opened.guest.GuestInstructions(ctx)
	if err != nil {
		return nil, err
	}
	pack := s.cfg.Pack
	return &PackDetail{
		Name: pack.Name, Version: pack.Version, Command: pack.Command, PythonProject: pack.PythonProject,
		Instructions: instructions, Tools: opened.guest.GuestTools(), HoldsAnswers: opened.guest.GuestHoldsAnswer(),
	}, nil
}

// handlePackToolCall runs one of the pack's tools. The app checks the call with policy.before_tool first.
func (s *Server) handlePackToolCall(ctx context.Context, raw json.RawMessage) (any, error) {
	var req PackToolCall
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	opened, err := s.openPack(ctx)
	if err != nil {
		return nil, err
	}
	res, err := opened.guest.CallTool(ctx, contract.ToolCallRequest{
		InvocationID: req.RunID, CallID: req.CallID, SessionID: req.SessionID, Name: req.Name, Input: req.Args, Principal: req.Principal,
	})
	if err != nil {
		return nil, err
	}
	// The model can correct a failed call, so a failure is an answer and not a broken request.
	if res.IsErr {
		return map[string]any{"error": res.Error}, nil
	}
	return map[string]any{"output": res.Output}, nil
}

// handleEndRun forgets the token count of a finished run.
func (s *Server) handleEndRun(ctx context.Context, raw json.RawMessage) (any, error) {
	var req PolicyRequest
	if err := decodeParams(raw, &req); err != nil {
		return nil, err
	}
	opened, err := s.openPack(ctx)
	if err != nil {
		return nil, err
	}
	opened.runtime.Rules.Forget(req.RunID)
	return map[string]any{"ok": true}, nil
}

// policyStep turns a request into the same hook payload that a Harnest agent sends.
type policyStep struct {
	phase   string
	payload func(PolicyRequest) map[string]any
}

// policySteps are the points of a turn that the app reports.
var policySteps = map[string]policyStep{
	"policy.before_invoke": {contract.PhaseBeforeInvoke, func(r PolicyRequest) map[string]any {
		return map[string]any{"agent": r.AgentName, "input": r.Input}
	}},
	"policy.after_invoke": {contract.PhaseAfterInvoke, func(r PolicyRequest) map[string]any {
		return map[string]any{"agent": r.AgentName, "status": string(contract.StatusDone), "text": r.Text}
	}},
	"policy.on_error": {contract.PhaseOnError, func(r PolicyRequest) map[string]any {
		return map[string]any{"error_code": "app_error", "message": r.Error}
	}},
	"policy.before_model": {contract.PhaseBeforeModel, func(r PolicyRequest) map[string]any {
		return map[string]any{"provider": r.Provider, "model": r.Model, "tools": r.Tools, "messages": r.Messages}
	}},
	"policy.after_model": {contract.PhaseAfterModel, func(r PolicyRequest) map[string]any {
		return map[string]any{"provider": r.Provider, "model": r.Model, "input_tokens": r.InputTokens, "output_tokens": r.OutputTokens, "tool_calls": r.ToolCalls, "text": r.Text}
	}},
	"policy.before_tool": {contract.PhaseBeforeTool, func(r PolicyRequest) map[string]any {
		return map[string]any{"tool": r.Tool, "input": r.Args, "args": r.Args}
	}},
	"policy.after_tool": {contract.PhaseAfterTool, func(r PolicyRequest) map[string]any {
		return map[string]any{"tool": r.Tool, "input": r.Args, "args": r.Args, "output": r.Result, "result": r.Result}
	}},
	"policy.on_tool_error": {contract.PhaseOnToolError, func(r PolicyRequest) map[string]any {
		return map[string]any{"tool": r.Tool, "error": r.Error}
	}},
}

// handlePolicy runs the rules and hooks for one step.
func (s *Server) handlePolicy(ctx context.Context, step policyStep, raw json.RawMessage) (PolicyReply, error) {
	var req PolicyRequest
	if err := decodeParams(raw, &req); err != nil {
		return PolicyReply{}, err
	}
	opened, err := s.openPack(ctx)
	if err != nil {
		return PolicyReply{}, err
	}
	var resp contract.HookResponse
	if hooks := opened.runtime.Hooks; hooks != nil {
		resp, err = hooks.RunPhase(ctx, contract.HookRequest{
			Phase: step.phase, Framework: req.Framework, AgentName: req.AgentName, InvocationID: req.RunID,
			SessionID: req.SessionID, CallID: req.CallID, Principal: req.Principal, Payload: step.payload(req),
		})
	}
	// Failures were already reported by the app, so a hook cannot turn them into something else.
	if step.phase == contract.PhaseOnError || step.phase == contract.PhaseOnToolError {
		return PolicyReply{Decision: rules.DecisionAllow}, nil
	}
	reply := policyReply(resp, err)
	if step.phase == contract.PhaseBeforeTool && reply.Decision == rules.DecisionAllow {
		addToolApproval(opened.guest, req, &reply)
	}
	return reply, nil
}

// policyReply converts what the hooks returned.
func policyReply(resp contract.HookResponse, err error) PolicyReply {
	onDeny, _ := resp.Payload["on_deny"].(string)
	if err == nil && len(resp.RewrittenMessages) > 0 {
		err = fmt.Errorf("a hook of the pack rewrites the whole conversation, which only Harnest agents support")
	}
	if err != nil {
		return PolicyReply{Decision: rules.DecisionDeny, Reason: err.Error(), OnDeny: onDeny}
	}
	if resp.Error != "" {
		return PolicyReply{Decision: rules.DecisionDeny, Reason: resp.Error, OnDeny: onDeny}
	}
	reply := PolicyReply{
		Decision: rules.DecisionAllow, Input: resp.RewrittenInput, Output: resp.RewrittenOutput, ModelOverride: strings.TrimSpace(resp.ModelOverride),
		HideTools: resp.HideTools, AllowedTools: resp.AllowedTools, SystemDirectives: resp.SystemDirectives,
	}
	if reply.Input == nil {
		reply.Input = resp.Payload["modified_args"]
	}
	if reply.Output == nil {
		reply.Output = resp.Payload["rewritten_result"]
	}
	// A finished result replaces everything else, as it does in a Harnest agent.
	if resp.ShortCircuitText != nil {
		reply.Output = *resp.ShortCircuitText
	} else if resp.FinishResult != nil {
		reply.Output = resp.FinishResult
	}
	if resp.Payload["rule_decision"] == rules.DecisionRequireApproval {
		reply.Decision, reply.OnDeny = rules.DecisionRequireApproval, onDeny
		reply.ApprovalPrompt, _ = resp.Payload["approval_prompt"].(string)
	}
	return reply
}

// addToolApproval asks for the approval that a pack tool declares itself.
func addToolApproval(guest *goruntime.Guest, req PolicyRequest, reply *PolicyReply) {
	args := req.Args
	if rewritten, ok := reply.Input.(map[string]any); ok {
		args = rewritten
	}
	// A hook that already supplied the result leaves nothing to approve.
	if prompt, onDeny, needed := guest.GuestApproval(req.Tool, args); needed && reply.Output == nil {
		reply.Decision, reply.ApprovalPrompt, reply.OnDeny = rules.DecisionRequireApproval, prompt, onDeny
	}
}
