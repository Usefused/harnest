// Package governance evaluates declarative tool, model, token, and coverage rules at runtime.
package governance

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
	// DecisionDeny blocks execution under pack policy.
	DecisionDeny = "deny"
	// DecisionRequireApproval pauses execution pending explicit human approval.
	DecisionRequireApproval = "require_approval"

	// CoverageFull indicates native Go loop enforcement covering every rule directly.
	CoverageFull = "full"
	// CoverageBridgeIntercepted indicates an external loop advertises all four inner governance hooks.
	CoverageBridgeIntercepted = "bridge_intercepted"
	// CoverageOuterOnly indicates only outer HTTP/invocation boundary governance is guaranteed.
	CoverageOuterOnly = "outer_only"
)

// RequiredBridgeHooks lists the inner governance callbacks an external loop must support for strict enforcement.
var RequiredBridgeHooks = []string{
	contract.PhaseBeforeTool,
	contract.PhaseAfterTool,
	contract.PhaseBeforeModel,
	contract.PhaseAfterModel,
}

// ToolDecision holds the outcome of evaluating a tool call against declarative pack governance.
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
	OnExceed string
}

// CoverageReport describes how completely a target runtime enforces the active governance policy.
type CoverageReport struct {
	Level        string
	MissingHooks []string
	Err          error
}

type runTokenUsage struct {
	input  int
	output int
}

// Evaluator applies composed declarative governance rules and tracks per-run token budgets safely across goroutines.
type Evaluator struct {
	spec  *agentir.GovernanceRuntimeSpec
	mu    sync.Mutex
	usage map[string]runTokenUsage
}

// NewEvaluator constructs an Evaluator from compiled IR governance policy, returning nil when unconfigured.
func NewEvaluator(spec *agentir.GovernanceRuntimeSpec) *Evaluator {
	if spec == nil {
		return nil
	}
	return &Evaluator{spec: spec, usage: make(map[string]runTokenUsage)}
}

// Spec returns the underlying compiled GovernanceRuntimeSpec or nil.
func (e *Evaluator) Spec() *agentir.GovernanceRuntimeSpec {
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
	// Deny rules and legacy string deny globs always take precedence over allowlists and approval rules.
	if dec, denied := checkDenyMatch(tools, toolName); denied {
		return dec
	}
	// Non-empty allowlists reject any tool that does not match an allowed pattern.
	if !matchesAllGroups(toolName, tools.Allow, tools.AllowGroups) {
		return ToolDecision{
			Decision: DecisionDeny,
			Reason:   fmt.Sprintf("tool %q is not in pack governance allowlist", toolName),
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

// checkDenyMatch evaluates per-rule DenyRules and plain Deny globs, preferring stricter end_run across matches.
func checkDenyMatch(tools *agentir.ToolGovernanceSpec, toolName string) (ToolDecision, bool) {
	matched := matchesAnyGlob(tools.Deny, toolName)
	onDeny := "tell_model"
	reason := fmt.Sprintf("tool %q is denied by pack governance", toolName)
	customMsg := false
	for _, rule := range tools.DenyRules {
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

// HiddenDeniedTools filters tools down to names statically denied by pack governance.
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
		return ModelDecision{Decision: DecisionDeny, Reason: err.Error(), OnExceed: "error"}
	}
	return e.checkCumulativeTokens(runID, 0, 0)
}

// RecordModelUsage adds token usage for runID and enforces configured token budget ceilings.
func (e *Evaluator) RecordModelUsage(runID string, inputTokens, outputTokens int) ModelDecision {
	if e == nil || e.spec == nil || e.spec.Models == nil || e.spec.Models.TokenPolicy == nil {
		return ModelDecision{Decision: DecisionAllow}
	}
	return e.checkCumulativeTokens(runID, inputTokens, outputTokens)
}

// checkCumulativeTokens updates per-run token totals under lock and checks configured ceilings.
func (e *Evaluator) checkCumulativeTokens(runID string, addIn, addOut int) ModelDecision {
	tp := e.spec.Models.TokenPolicy
	if tp == nil {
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
	return checkUsageLimits(tp, cur)
}

// checkUsageLimits applies shared overflow semantics to native and bridge totals.
func checkUsageLimits(tp *agentir.TokenPolicySpec, cur runTokenUsage) ModelDecision {
	// A dry-run ceiling is diagnostic, never a hard stop.
	if tp == nil || tp.DryRun {
		return ModelDecision{Decision: DecisionAllow}
	}
	onExceed := "error"
	// Use hard enforcement unless the pack explicitly says otherwise.
	if tp.OnExceed != nil && strings.TrimSpace(*tp.OnExceed) != "" {
		onExceed = strings.ToLower(strings.TrimSpace(*tp.OnExceed))
	}
	return evaluateTokenLimits(tp, cur, onExceed)
}

// evaluateTokenLimits checks input, output, and total token totals against TokenPolicySpec caps.
func evaluateTokenLimits(tp *agentir.TokenPolicySpec, cur runTokenUsage, onExceed string) ModelDecision {
	if tp.MaxInputTokens != nil && cur.input > *tp.MaxInputTokens {
		return denyOrWarnBudget(onExceed, fmt.Sprintf("input token budget exceeded (%d > %d)", cur.input, *tp.MaxInputTokens))
	}
	if tp.MaxOutputTokens != nil && cur.output > *tp.MaxOutputTokens {
		return denyOrWarnBudget(onExceed, fmt.Sprintf("output token budget exceeded (%d > %d)", cur.output, *tp.MaxOutputTokens))
	}
	total := cur.input + cur.output
	if tp.MaxTotalTokens != nil && total > *tp.MaxTotalTokens {
		return denyOrWarnBudget(onExceed, fmt.Sprintf("total token budget exceeded (%d > %d)", total, *tp.MaxTotalTokens))
	}
	return ModelDecision{Decision: DecisionAllow}
}

// denyOrWarnBudget denies execution unless the token policy explicitly allows warn mode.
func denyOrWarnBudget(onExceed, reason string) ModelDecision {
	if onExceed == "warn" {
		return ModelDecision{Decision: DecisionAllow, Reason: reason, OnExceed: onExceed}
	}
	return ModelDecision{Decision: DecisionDeny, Reason: reason, OnExceed: onExceed}
}

// CheckModelAllowed validates provider and model names against optional glob allowlists.
func CheckModelAllowed(spec *agentir.ModelGovernanceSpec, provider, model string) error {
	if spec == nil {
		return nil
	}
	// Check provider allowlist only when non-empty and caller provided a provider label.
	if strings.TrimSpace(provider) != "" && !matchesAllGroups(provider, spec.AllowedProviders, spec.ProviderGroups) {
		return fmt.Errorf("provider %q is not allowed by pack governance", provider)
	}
	// Check model allowlist only when non-empty and caller provided a model identifier.
	if strings.TrimSpace(model) != "" && !matchesAllGroups(model, spec.AllowedModels, spec.ModelGroups) {
		return fmt.Errorf("model %q is not allowed by pack governance", model)
	}
	return nil
}

// CheckCoverage compares an external loop's advertised governance_hooks against RequiredBridgeHooks.
func (e *Evaluator) CheckCoverage(supportedHooks []string) CoverageReport {
	supported := make(map[string]bool, len(supportedHooks))
	for _, h := range supportedHooks {
		supported[strings.TrimSpace(h)] = true
	}
	var missing []string
	for _, req := range RequiredBridgeHooks {
		if !supported[req] {
			missing = append(missing, req)
		}
	}
	if len(missing) == 0 {
		return CoverageReport{Level: CoverageBridgeIntercepted}
	}
	report := CoverageReport{Level: CoverageOuterOnly, MissingHooks: missing}
	// Fail startup in strict mode whenever active tool/model rules cannot be intercepted inside the bridge.
	if e != nil && e.spec != nil && !strings.EqualFold(e.spec.Enforcement, "warn") && e.requiresBridgeHooks() {
		report.Err = fmt.Errorf("external loop missing required governance hooks %v under strict enforcement", missing)
	}
	return report
}

// requiresBridgeHooks reports whether active governance policy contains rules needing inner bridge interception.
func (e *Evaluator) requiresBridgeHooks() bool {
	if e == nil || e.spec == nil {
		return false
	}
	if e.spec.Tools != nil || e.spec.Models != nil {
		return true
	}
	for _, phase := range RequiredBridgeHooks {
		if len(e.spec.Hooks[phase]) > 0 {
			return true
		}
	}
	return false
}

// AsHookExecutor exposes declarative governance evaluation as a contract.HookExecutor prepended ahead of agent hooks.
func (e *Evaluator) AsHookExecutor() contract.HookExecutor {
	if e == nil {
		return nil
	}
	return &evaluatorHookExecutor{eval: e}
}

type evaluatorHookExecutor struct {
	eval *Evaluator
}

// HookCount reports 1 for phases actively evaluated by declarative pack governance.
func (h *evaluatorHookExecutor) HookCount(phase string) int {
	switch phase {
	// Tool-only governance need not delay ordinary streaming answers.
	case contract.PhaseAfterModel, contract.PhaseAfterInvoke, contract.PhaseOnError:
		// Only a token policy evaluates usage and needs terminal cleanup.
		if h.eval.spec.Models == nil || h.eval.spec.Models.TokenPolicy == nil {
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
	case contract.PhaseAfterInvoke, contract.PhaseOnError:
		// External bridges keep per-run usage only until termination.
		h.eval.mu.Lock()
		delete(h.eval.usage, req.InvocationID)
		h.eval.mu.Unlock()
		return contract.HookResponse{}, nil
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
			Payload: map[string]any{"governance_decision": DecisionDeny, "on_deny": dec.OnDeny},
		}
	}
	if dec.Decision == DecisionRequireApproval {
		return contract.HookResponse{
			Payload: map[string]any{
				"governance_decision": DecisionRequireApproval,
				"approval_prompt":     dec.ApprovalPrompt,
				"on_deny":             dec.OnDeny,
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
			Payload: map[string]any{"governance_decision": DecisionDeny},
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
		dec = checkUsageLimits(h.eval.spec.Models.TokenPolicy, runTokenUsage{input: intField(req.Payload, "run_input_tokens"), output: intField(req.Payload, "run_output_tokens")})
	} else {
		dec = h.eval.RecordModelUsage(req.InvocationID, intField(req.Payload, "input_tokens"), intField(req.Payload, "output_tokens"))
	}
	if dec.Decision == DecisionDeny {
		return contract.HookResponse{
			Error:   dec.Reason,
			Payload: map[string]any{"governance_decision": DecisionDeny},
		}
	}
	return contract.HookResponse{}
}

// matchesAllGroups requires a concrete name to satisfy every contributing pack.
func matchesAllGroups(name string, primary []string, groups [][]string) bool {
	// A single pack uses the original flat allowlist representation.
	if len(primary) > 0 && !matchesAnyGlob(primary, name) {
		return false
	}
	for _, group := range groups {
		// A match in one pack cannot compensate for a rejection by another.
		if !matchesAnyGlob(group, name) {
			return false
		}
	}
	return true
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
