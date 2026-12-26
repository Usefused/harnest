// Package rules applies the tool, model and token rules from an agent's config.yaml while it runs.
package rules

import (
	"context"
	"fmt"
	"path"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

const (
	// DecisionAllow permits execution.
	DecisionAllow = "allow"
	// DecisionDeny blocks execution.
	DecisionDeny = "deny"
	// DecisionRequireApproval pauses execution pending explicit human approval.
	DecisionRequireApproval = "require_approval"
)

// ToolDecision holds the outcome of evaluating a tool call against the rules.
type ToolDecision struct {
	Decision       string
	Reason         string
	OnDeny         string
	ApprovalPrompt string
}

// ModelDecision holds the outcome of evaluating a model invocation or token usage report.
type ModelDecision struct {
	Decision string
	Reason   string
	// Budget is set when the run used too many tokens.
	Budget *contract.TokenBudgetExceededError
}

type runTokenUsage struct {
	input  int
	output int
}

// Evaluator applies the rules and tracks per-run token budgets safely across goroutines.
type Evaluator struct {
	spec  *agentir.RulesSpec
	mu    sync.Mutex
	usage map[string]runTokenUsage
}

// NewEvaluator constructs an Evaluator from the compiled rules, or returns nil when there are none.
func NewEvaluator(spec *agentir.RulesSpec) *Evaluator {
	if spec == nil {
		return nil
	}
	return &Evaluator{spec: spec, usage: make(map[string]runTokenUsage)}
}

// Spec returns the compiled rules or nil.
func (e *Evaluator) Spec() *agentir.RulesSpec {
	if e == nil {
		return nil
	}
	return e.spec
}

// CheckTool evaluates allowlists, denylists, and approval rules for toolName.
func (e *Evaluator) CheckTool(toolName string) ToolDecision {
	if e == nil || e.spec == nil || e.spec.Tools == nil {
		return ToolDecision{Decision: DecisionAllow}
	}
	tools := e.spec.Tools
	// A blocked tool stays blocked even when it is also allowed.
	if dec, denied := checkDenyMatch(tools, toolName); denied {
		return dec
	}
	// Non-empty allowlists reject any tool that does not match an allowed pattern.
	if !allowed(tools.Allow, toolName) {
		return ToolDecision{
			Decision: DecisionDeny,
			Reason:   fmt.Sprintf("tool %q is not allowed by this agent's rules", toolName),
			OnDeny:   "tell_model",
		}
	}
	for _, rule := range tools.RequireApproval {
		if matchesAnyGlob(rule.Tools, toolName) {
			return ToolDecision{
				Decision:       DecisionRequireApproval,
				ApprovalPrompt: firstNonEmpty(rule.Message, fmt.Sprintf("Approval required to run tool %q", toolName)),
				OnDeny:         firstNonEmpty(rule.OnDeny, "tell_model"),
			}
		}
	}
	return ToolDecision{Decision: DecisionAllow}
}

// checkDenyMatch finds the deny rules for a tool, preferring the stricter end_run.
func checkDenyMatch(tools *agentir.ToolRulesSpec, toolName string) (ToolDecision, bool) {
	matched := false
	onDeny := "tell_model"
	reason := fmt.Sprintf("tool %q is blocked by this agent's rules", toolName)
	customMsg := false
	for _, rule := range tools.Deny {
		if !matchesAnyGlob(rule.Tools, toolName) {
			continue
		}
		matched = true
		ruleOnDeny := strings.ToLower(strings.TrimSpace(rule.OnDeny))
		// Promote to end_run when any matching deny rule demands hard termination.
		if ruleOnDeny == "end_run" {
			onDeny = "end_run"
			if strings.TrimSpace(rule.Message) != "" {
				reason = strings.TrimSpace(rule.Message)
				customMsg = true
			}
			continue
		}
		// Keep the first custom message on tell_model rules without overriding an end_run message.
		if !customMsg && strings.TrimSpace(rule.Message) != "" {
			reason = strings.TrimSpace(rule.Message)
			customMsg = true
		}
	}
	if !matched {
		return ToolDecision{}, false
	}
	return ToolDecision{Decision: DecisionDeny, Reason: reason, OnDeny: onDeny}, true
}

// HiddenDeniedTools filters tools down to names blocked by the rules.
func (e *Evaluator) HiddenDeniedTools(toolNames []string) []string {
	if e == nil || e.spec == nil || e.spec.Tools == nil {
		return nil
	}
	var hidden []string
	for _, name := range toolNames {
		if e.CheckTool(name).Decision == DecisionDeny {
			hidden = append(hidden, name)
		}
	}
	return hidden
}

// CheckModel validates provider/model allowlists and pre-call cumulative token limits for runID.
func (e *Evaluator) CheckModel(provider, model, runID string) ModelDecision {
	if e == nil || e.spec == nil || e.spec.Models == nil {
		return ModelDecision{Decision: DecisionAllow}
	}
	if err := CheckModelAllowed(e.spec.Models, provider, model); err != nil {
		return ModelDecision{Decision: DecisionDeny, Reason: err.Error()}
	}
	return e.checkCumulativeTokens(runID, 0, 0)
}

// RecordModelUsage adds token usage for runID and enforces configured token budget ceilings.
func (e *Evaluator) RecordModelUsage(runID string, inputTokens, outputTokens int) ModelDecision {
	if e == nil || e.spec == nil || e.spec.Models == nil || e.spec.Models.TokenBudget == nil {
		return ModelDecision{Decision: DecisionAllow}
	}
	return e.checkCumulativeTokens(runID, inputTokens, outputTokens)
}

// checkCumulativeTokens updates per-run token totals under lock and checks configured ceilings.
func (e *Evaluator) checkCumulativeTokens(runID string, addIn, addOut int) ModelDecision {
	budget := e.spec.Models.TokenBudget
	if budget == nil {
		return ModelDecision{Decision: DecisionAllow}
	}
	e.mu.Lock()
	cur := e.usage[runID]
	cur.input += addIn
	cur.output += addOut
	// Preflight checks with no new usage must not retain a run ID.
	if runID != "" && (addIn != 0 || addOut != 0) {
		e.usage[runID] = cur
	}
	e.mu.Unlock()
	return checkUsageLimits(budget, cur)
}

// Forget drops the token count of a finished run. A Harnest agent keeps its own count, so only other apps need this.
func (e *Evaluator) Forget(runID string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.usage, runID)
}

// checkUsageLimits compares a run's totals with the token budget.
func checkUsageLimits(budget *agentir.TokenBudgetSpec, used runTokenUsage) ModelDecision {
	if budget == nil {
		return ModelDecision{Decision: DecisionAllow}
	}
	for _, check := range []struct {
		name  string
		used  int
		limit *int
	}{
		{"input", used.input, budget.MaxInputTokens},
		{"output", used.output, budget.MaxOutputTokens},
		{"total", used.input + used.output, budget.MaxTotalTokens},
	} {
		if check.limit != nil && check.used > *check.limit {
			exceeded := &contract.TokenBudgetExceededError{Kind: check.name, Limit: *check.limit, Actual: check.used}
			return ModelDecision{Decision: DecisionDeny, Reason: exceeded.Error(), Budget: exceeded}
		}
	}
	return ModelDecision{Decision: DecisionAllow}
}

// CheckModelAllowed validates provider and model names against optional glob allowlists.
func CheckModelAllowed(spec *agentir.ModelRulesSpec, provider, model string) error {
	if spec == nil {
		return nil
	}
	// Check provider allowlist only when non-empty and caller provided a provider label.
	if strings.TrimSpace(provider) != "" && !allowed(spec.AllowedProviders, provider) {
		return fmt.Errorf("provider %q is not allowed by this agent's rules", provider)
	}
	// Check model allowlist only when non-empty and caller provided a model identifier.
	if strings.TrimSpace(model) != "" && !allowed(spec.AllowedModels, model) {
		return fmt.Errorf("model %q is not allowed by this agent's rules", model)
	}
	return nil
}

// AsHookExecutor returns the rules as a hook that runs ahead of the agent's own hooks.
func (e *Evaluator) AsHookExecutor() contract.HookExecutor {
	if e == nil {
		return nil
	}
	return &evaluatorHookExecutor{eval: e}
}

type evaluatorHookExecutor struct {
	eval *Evaluator
}

// HookCount reports 1 for phases actively that the rules check.
func (h *evaluatorHookExecutor) HookCount(phase string) int {
	switch phase {
	case contract.PhaseAfterModel:
		// Only a token budget needs the usage. Other rules need not delay ordinary streaming answers.
		if h.eval.spec.Models == nil || h.eval.spec.Models.TokenBudget == nil {
			return 0
		}
		return 1
	case contract.PhaseBeforeTool, contract.PhaseBeforeModel:
		return 1
	default:
		return 0
	}
}

// RunPhase enforces declarative tool, model, and token rules for canonical lifecycle hook phases.
func (h *evaluatorHookExecutor) RunPhase(_ context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	switch req.Phase {
	case contract.PhaseBeforeTool:
		return h.runBeforeTool(req), nil
	case contract.PhaseBeforeModel:
		return h.runBeforeModel(req), nil
	case contract.PhaseAfterModel:
		return h.runAfterModel(req), nil
	default:
		return contract.HookResponse{}, nil
	}
}

// runBeforeTool checks the target tool name against deny, allow, and approval rules.
func (h *evaluatorHookExecutor) runBeforeTool(req contract.HookRequest) contract.HookResponse {
	toolName := stringField(req.Payload, "tool", "name")
	if toolName == "" {
		return contract.HookResponse{}
	}
	dec := h.eval.CheckTool(toolName)
	if dec.Decision == DecisionDeny {
		return contract.HookResponse{
			Error:   dec.Reason,
			Payload: map[string]any{"rule_decision": DecisionDeny, "on_deny": dec.OnDeny},
		}
	}
	if dec.Decision == DecisionRequireApproval {
		return contract.HookResponse{
			Payload: map[string]any{
				"rule_decision":   DecisionRequireApproval,
				"approval_prompt": dec.ApprovalPrompt,
				"on_deny":         dec.OnDeny,
			},
		}
	}
	return contract.HookResponse{}
}

// runBeforeModel blocks disallowed models/providers, checks budgets, and hides statically denied tools.
func (h *evaluatorHookExecutor) runBeforeModel(req contract.HookRequest) contract.HookResponse {
	provider := stringField(req.Payload, "provider")
	model := stringField(req.Payload, "model")
	dec := h.eval.CheckModel(provider, model, req.InvocationID)
	if dec.Decision == DecisionDeny {
		return contract.HookResponse{
			Error:   dec.Reason,
			Payload: map[string]any{"rule_decision": DecisionDeny},
		}
	}
	toolNames := extractToolNames(req.Payload["tools"])
	hidden := h.eval.HiddenDeniedTools(toolNames)
	if len(hidden) > 0 {
		return contract.HookResponse{HideTools: hidden}
	}
	return contract.HookResponse{}
}

// runAfterModel records reported token usage and returns an error when hard token caps are exceeded.
func (h *evaluatorHookExecutor) runAfterModel(req contract.HookRequest) contract.HookResponse {
	// Native runs supply checkpointed totals. External bridges report each step separately.
	var dec ModelDecision
	if _, native := req.Payload["run_input_tokens"]; native && h.eval.spec.Models != nil {
		dec = checkUsageLimits(h.eval.spec.Models.TokenBudget, runTokenUsage{input: intField(req.Payload, "run_input_tokens"), output: intField(req.Payload, "run_output_tokens")})
	} else {
		dec = h.eval.RecordModelUsage(req.InvocationID, intField(req.Payload, "input_tokens"), intField(req.Payload, "output_tokens"))
	}
	if dec.Decision == DecisionDeny {
		return contract.HookResponse{
			Error:   dec.Reason,
			Payload: map[string]any{"rule_decision": DecisionDeny, "token_budget": dec.Budget},
		}
	}
	return contract.HookResponse{}
}

// allowed reports whether name is on the list. An empty list allows everything.
func allowed(patterns []string, name string) bool {
	return len(patterns) == 0 || matchesAnyGlob(patterns, name)
}

// matchesAnyGlob checks whether name matches any pattern using case-sensitive path.Match semantics.
func matchesAnyGlob(patterns []string, name string) bool {
	for _, pat := range patterns {
		if ok, err := path.Match(strings.TrimSpace(pat), name); err == nil && ok {
			return true
		}
	}
	return false
}

// stringField extracts the first non-empty string value among candidate payload keys.
func stringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// intField extracts an integer count from JSON-decoded numeric payload values.
func intField(m map[string]any, key string) int {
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

// extractToolNames reads tool names from either []string or []any payloads.
func extractToolNames(raw any) []string {
	switch list := raw.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			} else if m, ok := item.(map[string]any); ok {
				if name, ok := m["name"].(string); ok {
					out = append(out, name)
				}
			}
		}
		return out
	default:
		return nil
	}
}

// firstNonEmpty returns the first value that has text in it.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if text := strings.TrimSpace(value); text != "" {
			return text
		}
	}
	return ""
}

// Summary tells an agent's /agent endpoint how many rules are active.
type Summary struct {
	ToolRules  int `json:"toolRules"`
	ModelRules int `json:"modelRules"`
}

// Summarize counts the rules, or returns nil when there are none.
func Summarize(spec *agentir.RulesSpec) *Summary {
	if spec == nil {
		return nil
	}
	out := &Summary{}
	if tools := spec.Tools; tools != nil {
		out.ToolRules = len(tools.Allow) + len(tools.Deny) + len(tools.RequireApproval)
	}
	if models := spec.Models; models != nil {
		out.ModelRules = len(models.AllowedProviders) + len(models.AllowedModels)
		if models.TokenBudget != nil {
			out.ModelRules++
		}
	}
	return out
}
