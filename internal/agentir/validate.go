// Package agentir provides deep semantic and cross-reference validation for compiled agent-ir documents.
package agentir

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// mcpOAuthEnvVarPattern matches uppercase POSIX environment variable names so inline secrets are rejected.
var mcpOAuthEnvVarPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// ValidateDeep checks structural, cross-reference, graph, and runtime invariants on a Document.
func ValidateDeep(d *Document) error {
	// Guard against nil pointers before calling the receiver method.
	if d == nil {
		return fmt.Errorf("agent-ir document is nil")
	}
	return d.ValidateDeep()
}

// ValidateDeep verifies all base and deep invariants on the IR document.
func (d *Document) ValidateDeep() error {
	// Run base validation first so entrypoint and packaging prerequisites hold.
	if err := d.Validate(); err != nil {
		return err
	}
	return d.validateEntitiesDeep()
}

// validateEntitiesDeep runs each domain validator in dependency order to keep ValidateDeep concise.
func (d *Document) validateEntitiesDeep() error {
	validators := []func() error{
		func() error { return validateModelsDeep(d.Models) },
		func() error { return validateDataModelsDeep(d.DataModels) },
		func() error { return validateSandboxesDeep(d.Sandboxes) },
		func() error { return validateRemoteAgentsDeep(d.RemoteAgents) },
		func() error { return validateExtensionsDeep(d.Extensions) },
		func() error { return validateHookUnitsDeep(d.Hooks) },
		func() error { return validateTasksDeep(d.Tasks) },
		func() error { return validateCronsDeep(d) },
		func() error { return validateAgentsDeep(d) },
		func() error { return validateGraphsDeep(d) },
		func() error { return validateToolsDeep(d.Tools) },
		func() error { return validateMCPServersDeep(d.MCPServers) },
		func() error { return validateSkillsDeep(d.Skills) },
		func() error { return validateRuntimeDeep(d) },
		func() error { return validateRuntimeRules(d) },
		d.validateFeatures,
		d.validateBindings,
		d.validateAppPolicies,
	}
	for _, fn := range validators {
		if err := fn(); err != nil {
			return err
		}
	}
	return nil
}

// validateModelsDeep checks every declared model endpoint specification.
func validateModelsDeep(models map[string]ModelSpec) error {
	for id, spec := range models {
		if err := validateModelSpec(id, spec); err != nil {
			return err
		}
	}
	return nil
}

// validateModelSpec checks required provider, model ID, wire style, and numeric bounds.
func validateModelSpec(id string, spec ModelSpec) error {
	// Reject blank provider identifiers that cannot route requests.
	if strings.TrimSpace(spec.Provider) == "" {
		return fmt.Errorf("model %q: provider must be non-empty", id)
	}
	// A blank name is valid only for a model that its environment variable names.
	if strings.TrimSpace(spec.Model) == "" && strings.TrimSpace(derefString(spec.ModelEnv)) == "" {
		return fmt.Errorf("model %q: model must be non-empty", id)
	}
	if err := validateModelTLS(id, spec.TLS); err != nil {
		return err
	}
	// Restrict apiStyle to protocols implemented by the Go clients.
	switch spec.APIStyle {
	case "responses", "chat_completions", "anthropic_messages", "gemini", APIStyleJEV:
	default:
		return fmt.Errorf("model %q: unsupported apiStyle %q", id, spec.APIStyle)
	}
	return validateModelLimits(id, spec)
}

// validateModelTLS rejects half a client certificate, which would fail only at the first request.
func validateModelTLS(id string, spec *ModelTLSSpec) error {
	if spec != nil && (spec.CertFile == "") != (spec.KeyFile == "") {
		return fmt.Errorf("model %q: tls.certFile and tls.keyFile must be set together", id)
	}
	return nil
}

// validateModelLimits validates optional thinking budget, generation, and retry bounds for a model.
func validateModelLimits(id string, spec ModelSpec) error {
	// Disallow negative thinking token budgets while permitting 0 to explicitly cap reasoning off.
	if spec.ThinkingBudget != nil && *spec.ThinkingBudget < 0 {
		return fmt.Errorf("model %q: thinkingBudget must be >= 0", id)
	}
	gen := spec.Generation
	// Enforce positive token caps when generation overrides are supplied.
	if gen != nil && gen.MaxOutputTokens != nil && *gen.MaxOutputTokens < 1 {
		return fmt.Errorf("model %q: generation.maxOutputTokens must be >= 1", id)
	}
	return validateModelRetry(id, spec.Retry)
}

// validateModelRetry validates optional retry attempt count and initial backoff duration.
func validateModelRetry(id string, retry *RetrySpec) error {
	if retry == nil {
		return nil
	}
	// Require at least one attempt when retry policy is configured.
	if retry.MaxAttempts != nil && *retry.MaxAttempts < 1 {
		return fmt.Errorf("model %q: retry.maxAttempts must be >= 1", id)
	}
	// Allow zero initial backoff for deterministic tests, but reject negative durations.
	if retry.InitialBackoffMs != nil && *retry.InitialBackoffMs < 0 {
		return fmt.Errorf("model %q: retry.initialBackoffMs must be >= 0", id)
	}
	return nil
}

// validateDataModelsDeep verifies declared JSON Schema data models have non-blank names and objects.
func validateDataModelsDeep(models map[string]map[string]any) error {
	for id, schema := range models {
		// Reject blank schema identifiers or nil schema objects.
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("dataModel name must be non-empty")
		}
		if schema == nil {
			return fmt.Errorf("dataModel %q: schema must be a non-null object", id)
		}
	}
	return nil
}

// validateSandboxesDeep checks every sandbox profile and optional resource budget.
func validateSandboxesDeep(sandboxes map[string]SandboxSpec) error {
	for id, sb := range sandboxes {
		// Require sandbox name and provider so runtime adapters can resolve isolation policy.
		if strings.TrimSpace(sb.Name) == "" || strings.TrimSpace(sb.Provider) == "" {
			return fmt.Errorf("sandbox %q: name and provider must be non-empty", id)
		}
		if err := validateOptionalPositiveInt("sandbox "+id+".timeoutSeconds", sb.TimeoutSeconds); err != nil {
			return err
		}
		// Reject non-positive output byte caps when configured.
		if sb.MaxOutputBytes != nil && *sb.MaxOutputBytes < 1 {
			return fmt.Errorf("sandbox %q: maxOutputBytes must be >= 1", id)
		}
		if err := validateSandboxBudget(id, sb.Budget); err != nil {
			return err
		}
		if err := validateSandboxNetwork(id, sb.Network); err != nil {
			return err
		}
	}
	return nil
}

// validateSandboxNetwork validates structured sandbox egress hosts and port numbers when provided.
func validateSandboxNetwork(id string, net *SandboxNetworkPolicySpec) error {
	if net == nil {
		return nil
	}
	// Reject blank host entries inside sandbox network allowlists.
	if err := validateNonBlankList("sandbox "+id+".network.allowedHosts", net.AllowedHosts); err != nil {
		return err
	}
	for _, port := range net.AllowedPorts {
		// Enforce valid TCP/UDP port numbers for outbound allowlist rules.
		if port < 1 || port > 65535 {
			return fmt.Errorf("sandbox %q: network.allowedPorts entry %d must be in [1, 65535]", id, port)
		}
	}
	return nil
}

// validateSandboxBudget ensures all configured sandbox resource limits are positive.
func validateSandboxBudget(id string, b *SandboxBudgetSpec) error {
	if b == nil {
		return nil
	}
	// Enforce strictly positive CPU share when specified.
	if b.CPU != nil && *b.CPU <= 0 {
		return fmt.Errorf("sandbox %q: budget.cpu must be > 0", id)
	}
	if b.MemoryBytes != nil && *b.MemoryBytes < 1 {
		return fmt.Errorf("sandbox %q: budget.memoryBytes must be >= 1", id)
	}
	if b.PIDs != nil && *b.PIDs < 1 {
		return fmt.Errorf("sandbox %q: budget.pids must be >= 1", id)
	}
	if b.ScratchBytes != nil && *b.ScratchBytes < 1 {
		return fmt.Errorf("sandbox %q: budget.scratchBytes must be >= 1", id)
	}
	return nil
}

// validateRemoteAgentsDeep verifies every remote A2A agent endpoint and timeout.
func validateRemoteAgentsDeep(remotes map[string]RemoteAgentSpec) error {
	for id, remote := range remotes {
		// Require non-empty name for subagent and graph node routing.
		if strings.TrimSpace(remote.Name) == "" {
			return fmt.Errorf("remoteAgent %q: name must be non-empty", id)
		}
		if err := validateHTTPOrTemplateURL("remoteAgent "+id, remote.URL); err != nil {
			return err
		}
		if err := validateOptionalPositiveInt("remoteAgent "+id+".timeoutSeconds", remote.TimeoutSeconds); err != nil {
			return err
		}
		// Reject blank host patterns inside remote A2A allowedHosts.
		if err := validateNonBlankList("remoteAgent "+id+".allowedHosts", remote.AllowedHosts); err != nil {
			return err
		}
	}
	return nil
}

// validateExtensionsDeep verifies discovered extension metadata contains required identity fields.
func validateExtensionsDeep(exts map[string]ExtensionSpec) error {
	for id, ext := range exts {
		// Require name, version, and relative bundle path for extension diagnostics.
		if strings.TrimSpace(ext.Name) == "" || strings.TrimSpace(ext.Version) == "" || strings.TrimSpace(ext.Path) == "" {
			return fmt.Errorf("extension %q: name, version, and path must be non-empty", id)
		}
	}
	return nil
}

// validateHookUnitsDeep verifies every private hook unit runtime and optional timeout.
func validateHookUnitsDeep(hooks map[string]HookUnitSpec) error {
	for id, h := range hooks {
		// Require non-empty hook name for lifecycle registration lookups.
		if strings.TrimSpace(h.Name) == "" {
			return fmt.Errorf("hook %q: name must be non-empty", id)
		}
		if err := validateUnitRuntime("hook", id, h.Runtime); err != nil {
			return err
		}
		if err := validateOptionalPositiveInt("hook "+id+".timeoutSeconds", h.TimeoutSeconds); err != nil {
			return err
		}
	}
	return nil
}

// validateTasksDeep verifies every background task unit runtime, retry cap, and timeout.
func validateTasksDeep(tasks map[string]TaskSpec) error {
	for id, task := range tasks {
		// Require non-empty task name for queue dispatch.
		if strings.TrimSpace(task.Name) == "" {
			return fmt.Errorf("task %q: name must be non-empty", id)
		}
		if err := validateUnitRuntime("task", id, task.Runtime); err != nil {
			return err
		}
		if err := validateRetryBounds("task "+id, task.MaxRetries, task.TimeoutSeconds); err != nil {
			return err
		}
	}
	return nil
}

// validateCronsDeep ensures ID-based scheduling cannot silently select an unrelated executor.
func validateCronsDeep(d *Document) error {
	for id, cron := range d.Crons {
		// A dynamic alias can share a task's ID only when it actually invokes that task.
		if _, exists := d.Tasks[id]; cron.Dynamic && exists && strings.TrimSpace(derefString(cron.Task)) != id {
			return fmt.Errorf("dynamic cron %q conflicts with a different task of the same ID", id)
		}
		// Validate each target before exposing it to tools or a model.
		if err := validateCronSpec(d, id, cron); err != nil {
			return err
		}
	}
	return nil
}

// validateCronSpec keeps dynamic targets out of the static ticker and checks the execution policy.
func validateCronSpec(d *Document, id string, cron CronSpec) error {
	// Require a stable name for dispatch and for model-visible targets.
	if strings.TrimSpace(cron.Name) == "" {
		return fmt.Errorf("cron %q: name must be non-empty", id)
	}
	// Model control always requires a separate opt-in dynamic declaration.
	if cron.AgentManaged && !cron.Dynamic {
		return fmt.Errorf("cron %q: agentManaged requires dynamic", id)
	}
	// Dynamic declarations authorize scheduling without creating any job at startup.
	if cron.Dynamic && cron.Schedule != "" {
		return fmt.Errorf("cron %q: dynamic and schedule are mutually exclusive", id)
	}
	// Omitted or malformed fixed schedules must never opt a handler into agent access.
	if !cron.Dynamic && len(strings.Fields(cron.Schedule)) != 5 {
		return fmt.Errorf("cron %q: schedule %q must contain 5 whitespace-separated fields", id, cron.Schedule)
	}
	// An agent turn has no task executor and can only target the native root agent.
	if cron.AgentTurn {
		return validateAgentTurnCron(d, id, cron)
	}
	// Runtime handlers and named tasks use the same checks for both scheduling modes.
	if err := validateCronTarget(d, id, cron); err != nil {
		return err
	}
	return validateRetryBounds("cron "+id, cron.MaxRetries, cron.TimeoutSeconds)
}

// validateAgentTurnCron rejects ambiguous targets and automatic retries of a conversational turn.
func validateAgentTurnCron(d *Document, id string, cron CronSpec) error {
	// A future prompt must never be mistaken for an ordinary task or an unattended fixed schedule.
	if !cron.Dynamic || cron.Runtime != nil || cron.Task != nil || d.Entrypoint.Kind != "agent" {
		return fmt.Errorf("cron %q: agentTurn requires a dynamic agent target without task or runtime", id)
	}
	// Retrying a whole model turn could duplicate tool effects.
	if cron.MaxRetries != nil && *cron.MaxRetries != 0 {
		return fmt.Errorf("cron %q: agentTurn cannot retry a turn", id)
	}
	return validateRetryBounds("cron "+id, cron.MaxRetries, cron.TimeoutSeconds)
}

// validateCronTarget verifies a cron job references a declared task or provides a valid runtime.
func validateCronTarget(d *Document, id string, cron CronSpec) error {
	taskRef := strings.TrimSpace(derefString(cron.Task))
	hasTask := taskRef != ""
	hasRuntime := cron.Runtime != nil
	// A dynamic alias must identify one unambiguous executor.
	if cron.Dynamic && hasTask && hasRuntime {
		return fmt.Errorf("cron %q: choose one of task or runtime", id)
	}
	// Require at least one execution target so scheduled ticks can dispatch work.
	if !hasTask && !hasRuntime {
		return fmt.Errorf("cron %q: must specify task or runtime", id)
	}
	// Resolve named task targets against d.Tasks. Before the build it lacks the tasks written in Go or Node.
	if hasTask && !d.unbuiltTasks {
		if _, ok := d.Tasks[taskRef]; !ok {
			return fmt.Errorf("cron %q: references unknown task %q", id, taskRef)
		}
	}
	if hasRuntime {
		return validateUnitRuntime("cron", id, *cron.Runtime)
	}
	return nil
}

// validateRetryBounds checks shared retry count (0..100) and positive timeout invariants.
func validateRetryBounds(label string, maxRetries, timeoutSeconds *int) error {
	// Match schemas/agent-ir.schema.json bounds for task/cron maxRetries.
	if maxRetries != nil && (*maxRetries < 0 || *maxRetries > 100) {
		return fmt.Errorf("%s: maxRetries must be in [0, 100]", label)
	}
	return validateOptionalPositiveInt(label+".timeoutSeconds", timeoutSeconds)
}

// validateOptionalPositiveInt fails when an optional integer pointer is explicitly less than 1.
func validateOptionalPositiveInt(label string, val *int) error {
	if val != nil && *val < 1 {
		return fmt.Errorf("%s must be >= 1", label)
	}
	return nil
}

// validateAgentsDeep checks each agent's fields, references, hooks, loop bounds, and local subagent DAG.
func validateAgentsDeep(d *Document) error {
	for id, agent := range d.Agents {
		if err := validateSingleAgent(d, id, agent); err != nil {
			return err
		}
	}
	return validateSubagentCycles(d.Agents)
}

// validateSingleAgent checks all invariants on one AgentSpec entry.
func validateSingleAgent(d *Document, id string, agent AgentSpec) error {
	// Require non-empty agent name for logs and tool attribution.
	if strings.TrimSpace(agent.Name) == "" {
		return fmt.Errorf("agent %q: name must be non-empty", id)
	}
	if err := validateAgentHistory(id, agent.History); err != nil {
		return err
	}
	if err := validateAgentInstruction(id, agent.Instruction); err != nil {
		return err
	}
	if err := validateAgentRefs(d, id, agent); err != nil {
		return err
	}
	if err := validateAgentHooks(d, id, agent.Hooks); err != nil {
		return err
	}
	if err := validateAgentLoop(id, agent.Loop); err != nil {
		return err
	}
	if err := validateTokenPolicy(id, agent.TokenPolicy); err != nil {
		return err
	}
	if err := validateSkillSelection(id, agent.SkillSelection); err != nil {
		return err
	}
	return validateOutputPolicy(id, agent.OutputPolicy)
}

// validateTokenPolicy checks per-agent token policy bounds: positive caps, a non-negative
// output reserve, and an exact output-token parameter name.
func validateTokenPolicy(id string, pol *TokenPolicySpec) error {
	if pol == nil {
		return nil
	}
	if err := validateTokenPolicyCaps(id, pol); err != nil {
		return err
	}
	return validateTokenPolicyControls(id, pol)
}

// validateTokenPolicyCaps validates the positive integer caps and the non-negative output reserve.
func validateTokenPolicyCaps(id string, pol *TokenPolicySpec) error {
	caps := []struct {
		field string
		value *int
	}{
		{"maxInputTokens", pol.MaxInputTokens},
		{"maxOutputTokens", pol.MaxOutputTokens},
		{"maxTotalTokens", pol.MaxTotalTokens},
		{"maxModelCalls", pol.MaxModelCalls},
		{"contextWindow", pol.ContextWindow},
		{"keepRecentTurns", pol.KeepRecentTurns},
		{"maxToolResultChars", pol.MaxToolResultChars},
	}
	for _, cap := range caps {
		// Every cap is optional; a supplied value must still be >= 1.
		if err := validateOptionalPositiveInt("agent "+id+".tokenPolicy."+cap.field, cap.value); err != nil {
			return err
		}
	}
	// A zero reserve is meaningful (no reservation), so only negatives are rejected.
	if pol.ReserveOutputTokens != nil && *pol.ReserveOutputTokens < 0 {
		return fmt.Errorf("agent %s.tokenPolicy.reserveOutputTokens must be >= 0", id)
	}
	return nil
}

// validateTokenPolicyControls validates the output-token parameter name exactly as the schema enumerates it.
func validateTokenPolicyControls(id string, pol *TokenPolicySpec) error {
	if pol.OutputTokenParameter == nil {
		return nil
	}
	// Match the JSON Schema enum exactly: no empty string and no surrounding whitespace.
	switch *pol.OutputTokenParameter {
	case "max_tokens", "max_completion_tokens", "max_output_tokens":
		return nil
	default:
		return fmt.Errorf("agent %q: unsupported tokenPolicy.outputTokenParameter %q", id, *pol.OutputTokenParameter)
	}
}

// validateSkillSelection checks optional positive bounds on dynamic skill selection settings.
func validateSkillSelection(id string, sel *SkillSelectionSpec) error {
	if sel == nil {
		return nil
	}
	if err := validateOptionalPositiveInt("agent "+id+".skillSelection.timeoutSeconds", sel.TimeoutSeconds); err != nil {
		return err
	}
	return validateOptionalPositiveInt("agent "+id+".skillSelection.maxCandidates", sel.MaxCandidates)
}

// validateAppPolicies checks SDK defaults before any model or store is opened.
func (d *Document) validateAppPolicies() error {
	// Negative values have no portable meaning for expiry or retention.
	if f := d.Runtime.FeedbackConfig; f != nil && (f.TTLSeconds < 0 || f.RetentionDays < 0) {
		return fmt.Errorf("runtime.feedbackConfig limits must be nonnegative")
	}
	seen := map[string]bool{}
	for _, key := range d.Runtime.ProtectedStateKeys {
		// Empty or duplicate keys can hide a configuration error.
		if strings.TrimSpace(key) == "" || seen[key] {
			return fmt.Errorf("runtime.protectedStateKeys: invalid or duplicate key %q", key)
		}
		seen[key] = true
	}
	return validateOutputPolicy("runtime", d.Runtime.OutputPolicy)
}

// validateOutputPolicy checks AgentMetadataMode values when explicitly configured.
func validateOutputPolicy(id string, pol *OutputPolicySpec) error {
	if pol == nil || pol.AgentMetadataMode == nil {
		return nil
	}
	// Accept only canonical metadata visibility modes to avoid silent fallback surprises.
	switch strings.ToLower(strings.TrimSpace(*pol.AgentMetadataMode)) {
	case "", "normalized", "suppress", "raw":
		return nil
	default:
		return fmt.Errorf("agent %q: unsupported outputPolicy.agentMetadataMode %q", id, *pol.AgentMetadataMode)
	}
}

// validateAgentHistory ensures history mode matches supported IR semantics.
func validateAgentHistory(id, history string) error {
	// Empty history defaults to session in the runtime; reject legacy "last_turn" or unknown values.
	switch history {
	case "", "session", "turn", "none":
		return nil
	default:
		return fmt.Errorf("agent %q: unsupported history mode %q", id, history)
	}
}

// validateAgentInstruction ensures an instruction block specifies exactly one source when present.
func validateAgentInstruction(id string, inst *InstructionSpec) error {
	if inst == nil {
		return nil
	}
	hasInline := inst.Inline != nil && strings.TrimSpace(*inst.Inline) != ""
	hasFile := inst.File != nil && strings.TrimSpace(*inst.File) != ""
	// Reject empty instruction objects that provide neither inline text nor a file path.
	if !hasInline && !hasFile {
		return fmt.Errorf("agent %q: instruction must set inline or file", id)
	}
	// Reject ambiguous instruction objects that specify both inline and file at once.
	if hasInline && hasFile {
		return fmt.Errorf("agent %q: instruction cannot set both inline and file", id)
	}
	return nil
}

// validateAgentRefs verifies all tools, MCP servers, skills, sandboxes, and subagents resolve in the Document.
func validateAgentRefs(d *Document, id string, agent AgentSpec) error {
	if err := checkStringRefs("agent "+id+" tool", agent.Tools, d.Tools); err != nil {
		return err
	}
	if err := checkStringRefs("agent "+id+" mcp", agent.MCP, d.MCPServers); err != nil {
		return err
	}
	if err := checkStringRefs("agent "+id+" skill", agent.Skills, d.Skills); err != nil {
		return err
	}
	if err := checkStringRefs("agent "+id+" sandbox", agent.Sandboxes, d.Sandboxes); err != nil {
		return err
	}
	return validateAgentSubagentRefs(d, id, agent.Subagents)
}

// validateAgentSubagentRefs allows subagents targeting either local agents or remote A2A agents.
func validateAgentSubagentRefs(d *Document, id string, subs []string) error {
	for _, sub := range subs {
		// Prevent immediate self-recursion before running full local cycle detection.
		if sub == id {
			return fmt.Errorf("agent %q cannot reference itself as a subagent", id)
		}
		_, isLocal := d.Agents[sub]
		_, isRemote := d.RemoteAgents[sub]
		// Accept either a local AgentSpec or a declared RemoteAgentSpec.
		if !isLocal && !isRemote {
			return fmt.Errorf("agent %q references unknown subagent %q", id, sub)
		}
	}
	return nil
}

// checkStringRefs verifies every key in refs exists inside targetMap.
func checkStringRefs[V any](label string, refs []string, targetMap map[string]V) error {
	for _, ref := range refs {
		// Reject blank or unresolved entity references early.
		if _, ok := targetMap[ref]; !ok {
			return fmt.Errorf("%s references unknown entry %q", label, ref)
		}
	}
	return nil
}

// validateSubagentCycles detects delegation cycles across local agent subagent trees.
func validateSubagentCycles(agents map[string]AgentSpec) error {
	// Track 0=unvisited, 1=visiting, 2=visited per local agent ID.
	state := make(map[string]int, len(agents))
	for id := range agents {
		if state[id] != 0 {
			continue
		}
		if err := visitSubagentDFS(id, agents, state); err != nil {
			return err
		}
	}
	return nil
}

// visitSubagentDFS performs three-color DFS across local agents, skipping remote A2A targets.
func visitSubagentDFS(id string, agents map[string]AgentSpec, state map[string]int) error {
	state[id] = 1
	for _, sub := range agents[id].Subagents {
		// Skip remote A2A agents since they cannot participate in local agent recursion cycles.
		if _, isLocal := agents[sub]; !isLocal {
			continue
		}
		// Encountering an active ancestor indicates a delegation cycle.
		if state[sub] == 1 {
			return fmt.Errorf("agent %q has cyclic subagent reference to %q", id, sub)
		}
		if state[sub] == 0 {
			if err := visitSubagentDFS(sub, agents, state); err != nil {
				return err
			}
		}
	}
	state[id] = 2
	return nil
}

// validateAgentHooks verifies hook phases, ordered lists, and unit or legacy module:symbol targets.
func validateAgentHooks(d *Document, id string, hooks map[string]HookList) error {
	for phase, refs := range hooks {
		// Reject blank phase names or empty hook lists.
		if strings.TrimSpace(phase) == "" || len(refs) == 0 {
			return fmt.Errorf("agent %q: hook %q must have a non-empty phase and at least one unit ref", id, phase)
		}
		for _, ref := range refs {
			if err := validateSingleHookRef(d, id, phase, ref); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateSingleHookRef checks one HookRefSpec against d.Hooks or legacy Python module:symbol syntax.
func validateSingleHookRef(d *Document, agentID, phase string, ref HookRefSpec) error {
	unit := strings.TrimSpace(ref.Unit)
	if unit == "" {
		return fmt.Errorf("agent %q: hook %q contains empty unit ref", agentID, phase)
	}
	// When d.Hooks is populated, require non-legacy hook refs to resolve to a declared hook unit.
	if len(d.Hooks) > 0 {
		if _, exists := d.Hooks[unit]; !exists && !strings.Contains(unit, ":") {
			return fmt.Errorf("agent %q: hook %q references unknown hook unit %q", agentID, phase, unit)
		}
	}
	return nil
}

// validateAgentLoop validates numeric bounds and compaction triggers on an agent loop.
func validateAgentLoop(id string, loop *LoopSpec) error {
	if loop == nil {
		return nil
	}
	// Check all positive integer loop bounds uniformly.
	for _, check := range []struct {
		name string
		val  *int
	}{
		{"maxSteps", loop.MaxSteps},
		{"maxTokens", loop.MaxTokens},
		{"maxToolConcurrency", loop.MaxToolConcurrency},
		{"doomLoopThreshold", loop.DoomLoopThreshold},
	} {
		if check.val != nil && *check.val < 1 {
			return fmt.Errorf("agent %q: loop.%s must be >= 1", id, check.name)
		}
	}
	// Compaction trigger ratio must lie within (0, 1] when compaction is enabled.
	if loop.Compaction != nil && loop.Compaction.Enabled && (loop.Compaction.TriggerRatio <= 0 || loop.Compaction.TriggerRatio > 1) {
		return fmt.Errorf("agent %q: loop.compaction.triggerRatio must be in (0, 1]", id)
	}
	return nil
}

// validateGraphsDeep verifies every graph's nodes, edges, join semantics, and reachability.
func validateGraphsDeep(d *Document) error {
	for id, graph := range d.Graphs {
		if err := validateGraphSpec(d, id, graph); err != nil {
			return err
		}
	}
	return nil
}

// validateGraphSpec validates one deterministic graph definition.
func validateGraphSpec(d *Document, id string, graph GraphSpec) error {
	// Require non-empty graph name for diagnostics and tracing.
	if strings.TrimSpace(graph.Name) == "" {
		return fmt.Errorf("graph %q: name must be non-empty", id)
	}
	// Enforce positive concurrency limits when explicitly set.
	if err := validateOptionalPositiveInt("graph "+id+".maxConcurrency", graph.MaxConcurrency); err != nil {
		return err
	}
	// Reject empty graphs that cannot execute any node from START.
	if len(graph.Nodes) == 0 {
		return fmt.Errorf("graph %q: must define at least one node", id)
	}
	if err := validateGraphNodes(d, id, graph.Nodes); err != nil {
		return err
	}
	if err := validateGraphEdges(id, graph.Nodes, graph.Edges); err != nil {
		return err
	}
	if err := validateGraphCycles(id, graph.Nodes, graph.Edges); err != nil {
		return err
	}
	return validateGraphReachability(id, graph.Nodes, graph.Edges)
}

// validateGraphNodes verifies node IDs, kinds, and entity references.
func validateGraphNodes(d *Document, graphID string, nodes map[string]GraphNodeSpec) error {
	for nodeID, node := range nodes {
		// Disallow blank or reserved START identifiers as node keys.
		if strings.TrimSpace(nodeID) == "" || nodeID == "START" || nodeID == "__START__" {
			return fmt.Errorf("graph %q: invalid node ID %q", graphID, nodeID)
		}
		if err := validateGraphNodeRef(d, graphID, nodeID, node); err != nil {
			return err
		}
	}
	return nil
}

// validateGraphNodeRef checks one graph node's kind and entity reference against Document maps.
func validateGraphNodeRef(d *Document, graphID, nodeID string, node GraphNodeSpec) error {
	ref := derefString(node.Ref)
	// Enforce per-kind reference rules matching agent-ir.schema.json.
	switch node.Kind {
	case "agent":
		return checkNodeTarget(graphID, nodeID, "agent", ref, d.Agents)
	case "unit":
		return checkNodeTarget(graphID, nodeID, "unit", ref, d.Tools)
	case "remote_a2a":
		return checkNodeTarget(graphID, nodeID, "remote_a2a", ref, d.RemoteAgents)
	case "join":
		// Join barriers coordinate incoming branches and must not reference another entity.
		if strings.TrimSpace(ref) != "" {
			return fmt.Errorf("graph %q: join node %q must not specify ref", graphID, nodeID)
		}
		return nil
	default:
		return fmt.Errorf("graph %q: node %q has unsupported kind %q", graphID, nodeID, node.Kind)
	}
}

// checkNodeTarget verifies a non-empty ref exists inside the expected Document map.
func checkNodeTarget[V any](graphID, nodeID, kind, ref string, entities map[string]V) error {
	// Reject missing ref strings before map lookup.
	if strings.TrimSpace(ref) == "" {
		return fmt.Errorf("graph %q: %s node %q requires ref", graphID, kind, nodeID)
	}
	if _, ok := entities[ref]; !ok {
		return fmt.Errorf("graph %q: node %q references unknown %s %q", graphID, nodeID, kind, ref)
	}
	return nil
}

// validateGraphEdges verifies edge endpoints, deduplication, and join incoming edges.
func validateGraphEdges(graphID string, nodes map[string]GraphNodeSpec, edges []GraphEdgeSpec) error {
	type edgeKey struct {
		source, target, route string
		hasRoute              bool
	}
	seen := make(map[edgeKey]struct{}, len(edges))
	incoming := make(map[string]int, len(nodes))
	for _, edge := range edges {
		if err := validateGraphEdgeEndpoints(graphID, nodes, edge); err != nil {
			return err
		}
		key := edgeKey{
			source:   edge.Source,
			target:   edge.Target,
			route:    derefString(edge.Route),
			hasRoute: edge.Route != nil,
		}
		// Reject duplicate edges between the same endpoints with identical route guard.
		if _, dup := seen[key]; dup {
			return fmt.Errorf("graph %q: duplicate edge %q -> %q", graphID, edge.Source, edge.Target)
		}
		seen[key] = struct{}{}
		incoming[edge.Target]++
	}
	return validateJoinIncomingEdges(graphID, nodes, incoming)
}

// CheckGraphEdges applies the rules that hold while someone still edits a graph: known ends, no duplicates, no cycles.
func CheckGraphEdges(graph GraphSpec) error {
	connected := make(map[string]GraphNodeSpec, len(graph.Nodes))
	for id := range graph.Nodes {
		// A join may wait for its first connection until the graph is complete.
		connected[id] = GraphNodeSpec{Kind: "agent"}
	}
	if err := validateGraphEdges(graph.Name, connected, graph.Edges); err != nil {
		return err
	}
	return validateGraphCycles(graph.Name, connected, graph.Edges)
}

// UnreachableNodes returns the nodes that never run, in alphabetical order.
func UnreachableNodes(graph GraphSpec) []string {
	adj := make(map[string][]string, len(graph.Nodes)+1)
	for _, edge := range graph.Edges {
		adj[edge.Source] = append(adj[edge.Source], edge.Target)
	}
	visited, missing := bfsReachable(adj, len(graph.Nodes)), []string{}
	for id := range graph.Nodes {
		if !visited[id] {
			missing = append(missing, id)
		}
	}
	slices.Sort(missing)
	return missing
}

// validateGraphEdgeEndpoints checks that edge source and target point to valid nodes, START, or END.
func validateGraphEdgeEndpoints(graphID string, nodes map[string]GraphNodeSpec, edge GraphEdgeSpec) error {
	// Edge source must be START or a declared graph node.
	if edge.Source != "START" {
		if _, ok := nodes[edge.Source]; !ok {
			return fmt.Errorf("graph %q: edge references unknown source %q", graphID, edge.Source)
		}
	} else if edge.Route != nil {
		// Disallow routed edges leaving START because no prior node produced a route value.
		return fmt.Errorf("graph %q: edge from START to %q cannot specify route", graphID, edge.Target)
	}
	// Exempt END sentinel as a terminal edge target; all other targets must be declared nodes.
	if edge.Target != "END" {
		if _, ok := nodes[edge.Target]; !ok {
			return fmt.Errorf("graph %q: edge references unknown target %q", graphID, edge.Target)
		}
	}
	return nil
}

// validateGraphCycles rejects directed cycles among graph nodes using three-color DFS.
func validateGraphCycles(graphID string, nodes map[string]GraphNodeSpec, edges []GraphEdgeSpec) error {
	adj := make(map[string][]string, len(nodes)+1)
	for _, edge := range edges {
		// Skip terminal END edges because END has no outgoing transitions.
		if edge.Target == "END" {
			continue
		}
		adj[edge.Source] = append(adj[edge.Source], edge.Target)
	}
	// Track 0=unvisited, 1=visiting, 2=visited across nodes.
	state := make(map[string]int, len(nodes)+1)
	for nodeID := range nodes {
		if state[nodeID] != 0 {
			continue
		}
		if err := visitGraphDFS(graphID, nodeID, adj, state); err != nil {
			return err
		}
	}
	return nil
}

// visitGraphDFS traverses outgoing edges and fails when encountering an active ancestor.
func visitGraphDFS(graphID, nodeID string, adj map[string][]string, state map[string]int) error {
	state[nodeID] = 1
	for _, next := range adj[nodeID] {
		// Encountering an active ancestor indicates a graph cycle.
		if state[next] == 1 {
			return fmt.Errorf("graph %q: cycle detected involving edge %q -> %q", graphID, nodeID, next)
		}
		if state[next] == 0 {
			if err := visitGraphDFS(graphID, next, adj, state); err != nil {
				return err
			}
		}
	}
	state[nodeID] = 2
	return nil
}

// validateJoinIncomingEdges confirms every join node has at least one incoming branch.
func validateJoinIncomingEdges(graphID string, nodes map[string]GraphNodeSpec, incoming map[string]int) error {
	for nodeID, node := range nodes {
		// Orphan join nodes can never be triggered by upstream branches.
		if node.Kind == "join" && incoming[nodeID] < 1 {
			return fmt.Errorf("graph %q: join node %q requires at least one incoming edge", graphID, nodeID)
		}
	}
	return nil
}

// validateGraphReachability checks that every node in the graph is reachable from START.
func validateGraphReachability(graphID string, nodes map[string]GraphNodeSpec, edges []GraphEdgeSpec) error {
	if missing := UnreachableNodes(GraphSpec{Nodes: nodes, Edges: edges}); len(missing) > 0 {
		return fmt.Errorf("graph %q: node %q is unreachable from START", graphID, missing[0])
	}
	return nil
}

// bfsReachable returns all non-END nodes reachable from START in adj.
func bfsReachable(adj map[string][]string, hint int) map[string]bool {
	visited := make(map[string]bool, hint)
	queue := []string{"START"}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range adj[cur] {
			// Skip END sentinel because it is a terminal sink, not a declared node.
			if next == "END" || visited[next] {
				continue
			}
			visited[next] = true
			queue = append(queue, next)
		}
	}
	return visited
}

// validateToolsDeep checks every declared tool specification and its runtime binding.
func validateToolsDeep(tools map[string]ToolSpec) error {
	for id, tool := range tools {
		// Require non-empty tool names for model function calling schemas.
		if strings.TrimSpace(tool.Name) == "" {
			return fmt.Errorf("tool %q: name must be non-empty", id)
		}
		if err := validateUnitRuntime("tool", id, tool.Runtime); err != nil {
			return err
		}
		if err := validateToolOptions(id, tool.Options); err != nil {
			return err
		}
	}
	return nil
}

// validateUnitRuntime verifies required fields for each supported tool/task/cron/hook runtime kind.
func validateUnitRuntime(entityKind, id string, rt ToolRuntimeSpec) error {
	label := fmt.Sprintf("%s %q", entityKind, id)
	// Dispatch validation by unit execution runtime kind.
	switch rt.Kind {
	case "native_go":
		return validateNativeGoUnit(label, rt)
	case "wasm":
		return requireNonBlankField(label, "wasm runtime requires module", rt.Module)
	case "python_unit":
		return validatePythonUnit(label, rt)
	case "process_unit":
		return validateProcessUnit(label, rt)
	default:
		return fmt.Errorf("%s: unsupported runtime.kind %q", label, rt.Kind)
	}
}

// validateNativeGoUnit ensures native Go units identify a built-in symbol or entrypoint.
func validateNativeGoUnit(label string, rt ToolRuntimeSpec) error {
	// Require at least one of symbol or entrypoint for native Go dispatch.
	if strings.TrimSpace(derefString(rt.Symbol)) == "" && strings.TrimSpace(derefString(rt.Entrypoint)) == "" {
		return fmt.Errorf("%s: native_go runtime requires symbol or entrypoint", label)
	}
	return nil
}

// validatePythonUnit ensures python_unit runtimes specify both module and symbol.
func validatePythonUnit(label string, rt ToolRuntimeSpec) error {
	// Reject incomplete module:symbol coordinates before Python unit execution.
	if strings.TrimSpace(derefString(rt.Module)) == "" || strings.TrimSpace(derefString(rt.Symbol)) == "" {
		return fmt.Errorf("%s: python_unit runtime requires module and symbol", label)
	}
	return nil
}

// validateProcessUnit ensures process_unit runtimes specify an executable command slice.
func validateProcessUnit(label string, rt ToolRuntimeSpec) error {
	// Require a non-empty binary name as the first command argument.
	if len(rt.Command) == 0 || strings.TrimSpace(rt.Command[0]) == "" {
		return fmt.Errorf("%s: process_unit runtime requires non-empty command", label)
	}
	return nil
}

// requireNonBlankField returns a formatted error when an optional pointer field is missing or blank.
func requireNonBlankField(label, message string, val *string) error {
	// Reject nil or whitespace-only fields.
	if strings.TrimSpace(derefString(val)) == "" {
		return fmt.Errorf("%s: %s", label, message)
	}
	return nil
}

// validateHTTPOrTemplateURL ensures an HTTP URL is a valid absolute URI or contains a ${VAR} placeholder.
func validateHTTPOrTemplateURL(label, rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	// Reject blank HTTP URLs before runtime dispatch.
	if trimmed == "" {
		return fmt.Errorf("%s: http runtime requires url", label)
	}
	// Allow ${VAR} templates that are expanded from deployment env at runtime.
	if strings.Contains(trimmed, "${") {
		return nil
	}
	parsed, err := url.ParseRequestURI(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("%s: invalid http url %q", label, rawURL)
	}
	return nil
}

// validateToolOptions checks optional approval, onDeny policy, and timeout bounds.
func validateToolOptions(id string, opts *ToolOptionsSpec) error {
	if opts == nil {
		return nil
	}
	if err := validateApprovalSpec("tool "+id+".options.approval", opts.Approval); err != nil {
		return err
	}
	// Restrict onDeny to the two canonical denial recovery behaviors.
	if opts.OnDeny != nil {
		switch *opts.OnDeny {
		case "tell_model", "end_run":
		default:
			return fmt.Errorf("tool %q: unsupported options.onDeny %q", id, *opts.OnDeny)
		}
	}
	if err := validateOptionalPositiveInt("tool "+id+".options.timeoutSeconds", opts.TimeoutSeconds); err != nil {
		return err
	}
	if err := validateOptionalPositiveInt("tool "+id+".options.approvalTimeoutSeconds", opts.ApprovalTimeoutSeconds); err != nil {
		return err
	}
	return validateOptionalPositiveInt("tool "+id+".options.clientToolTimeoutSeconds", opts.ClientToolTimeoutSeconds)
}

// validateApprovalSpec checks prompt message and selective tool entries on an ApprovalSpec.
func validateApprovalSpec(label string, a *ApprovalSpec) error {
	if a == nil {
		return nil
	}
	// Reject blank scalar prompts or explicitly blank message overrides.
	if (a.scalar && (a.Message == nil || strings.TrimSpace(*a.Message) == "")) ||
		(a.Message != nil && strings.TrimSpace(*a.Message) == "") {
		return fmt.Errorf("%s: message must be non-empty", label)
	}
	for _, toolName := range a.Tools {
		// Reject blank tool names inside selective approval lists.
		if strings.TrimSpace(toolName) == "" {
			return fmt.Errorf("%s: tools cannot contain empty entries", label)
		}
	}
	return nil
}

// validateMCPServersDeep validates all declared MCP server transports, limits, and filters.
func validateMCPServersDeep(servers map[string]MCPServerSpec) error {
	for id, srv := range servers {
		if err := validateMCPServer(id, srv); err != nil {
			return err
		}
	}
	return nil
}

// validateMCPServer checks transport-specific fields, OAuth settings, policy limits, approval, and filters.
func validateMCPServer(id string, srv MCPServerSpec) error {
	// Verify transport-specific endpoint or command prerequisites before checking optional settings.
	if err := validateMCPTransport(id, srv); err != nil {
		return err
	}
	// Reject malformed static HTTP header names or CRLF injection sequences in mcp.json or mcp/*.yaml.
	if err := validateMCPHeaders(id, srv.Headers); err != nil {
		return err
	}
	// Validate optional OAuth 2.1 settings against transport, env var, and URL invariants.
	if err := validateMCPOAuth(id, srv); err != nil {
		return err
	}
	if err := validateMCPLimitsAndApproval(id, srv); err != nil {
		return err
	}
	if err := validateMCPFilters(id, srv.AllowTools, srv.DenyTools); err != nil {
		return err
	}
	if err := validateNonBlankList("mcpServer "+id+".resourcesAllow", srv.ResourcesAllow); err != nil {
		return err
	}
	return validateNonBlankList("mcpServer "+id+".promptsAllow", srv.PromptsAllow)
}

// validateMCPHeaders ensures static MCP header entries have non-empty names and contain no CR/LF injection characters.
func validateMCPHeaders(id string, headers map[string]string) error {
	for name, val := range headers {
		// Reject blank header names or control newlines that could split outbound HTTP headers.
		if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "\r\n") {
			return fmt.Errorf("mcpServer %q: invalid static header name %q", id, name)
		}
		if strings.ContainsAny(val, "\r\n") {
			return fmt.Errorf("mcpServer %q: static header %q contains CR/LF control characters", id, name)
		}
	}
	return nil
}

// validateMCPOAuth enforces transport restrictions, env var reference syntax, and HTTP(S) URLs on MCPOAuthSpec.
func validateMCPOAuth(id string, srv MCPServerSpec) error {
	// Skip OAuth validation when the server does not declare an oauth block.
	if srv.OAuth == nil {
		return nil
	}
	// Native MCP OAuth 2.1 only applies to remote HTTP/SSE MCP transports, never local stdio or OpenAPI bridges.
	if srv.Transport != "streamable_http" && srv.Transport != "sse" {
		return fmt.Errorf("mcpServer %q: oauth is only supported on streamable_http and sse transports", id)
	}
	oauth := srv.OAuth
	// Reject blank scope strings that would produce malformed space-delimited OAuth scope parameters.
	if err := validateNonBlankList("mcpServer "+id+".oauth.scopes", oauth.Scopes); err != nil {
		return err
	}
	// Reject explicitly blank clientId values while permitting nil for RFC 7591 dynamic client registration.
	if oauth.ClientID != nil && strings.TrimSpace(*oauth.ClientID) == "" {
		return fmt.Errorf("mcpServer %q: oauth.clientId must be non-empty when set", id)
	}
	// Require clientSecretEnv to name an uppercase environment variable paired with a static clientId.
	if err := validateMCPOAuthSecretEnv(id, oauth); err != nil {
		return err
	}
	return validateMCPOAuthURLs(id, oauth)
}

// validateMCPOAuthSecretEnv ensures clientSecretEnv references an uppercase env var name and is paired with clientId.
func validateMCPOAuthSecretEnv(id string, oauth *MCPOAuthSpec) error {
	// Omit validation when confidential client authentication is not configured.
	if oauth.ClientSecretEnv == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*oauth.ClientSecretEnv)
	// Enforce uppercase env var naming so raw tokens or literal secrets cannot be pasted into config files.
	if !mcpOAuthEnvVarPattern.MatchString(trimmed) {
		return fmt.Errorf("mcpServer %q: oauth.clientSecretEnv must name an uppercase environment variable (never an inline secret)", id)
	}
	// Reject orphaned clientSecretEnv without clientId because dynamic registration ignores static client secrets.
	if oauth.ClientID == nil || strings.TrimSpace(*oauth.ClientID) == "" {
		return fmt.Errorf("mcpServer %q: oauth.clientSecretEnv requires oauth.clientId", id)
	}
	return nil
}

// validateMCPOAuthURLs validates every optional explicit OAuth endpoint and resource URL on MCPOAuthSpec.
func validateMCPOAuthURLs(id string, oauth *MCPOAuthSpec) error {
	fields := []struct {
		name string
		val  *string
	}{
		{"authorizationUrl", oauth.AuthorizationURL},
		{"tokenUrl", oauth.TokenURL},
		{"registrationUrl", oauth.RegistrationURL},
		{"redirectUrl", oauth.RedirectURL},
		{"resource", oauth.Resource},
	}
	for _, f := range fields {
		// Validate each explicitly configured URL override as an absolute http(s) URL without embedded credentials.
		if err := validateOptionalMCPOAuthURL(id, f.name, f.val); err != nil {
			return err
		}
	}
	return nil
}

// validateOptionalMCPOAuthURL checks that an optional OAuth URL override is an absolute http:// or https:// URL without userinfo.
func validateOptionalMCPOAuthURL(id, field string, raw *string) error {
	// Allow omitted optional URL overrides so discovery or request-origin derivation can fill them in.
	if raw == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*raw)
	parsed, err := url.ParseRequestURI(trimmed)
	// Reject blank, relative, non-HTTP(S), or hostless URLs before runtime OAuth flows attempt to dial them.
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("mcpServer %q: oauth.%s must be a valid http:// or https:// URL", id, field)
	}
	// Reject embedded URL userinfo so credentials are never hardcoded inside declarative MCP specs.
	if parsed.User != nil {
		return fmt.Errorf("mcpServer %q: oauth.%s must not contain embedded credentials", id, field)
	}
	return nil
}

// validateMCPTransport checks transport-specific endpoint or command requirements.
func validateMCPTransport(id string, srv MCPServerSpec) error {
	switch srv.Transport {
	case "streamable_http", "sse":
		return validateRemoteMCPTransport(id, srv)
	case "stdio":
		return validateStdioMCPTransport(id, srv)
	case "openapi":
		return validateOpenAPIMCPTransport(id, srv)
	default:
		return fmt.Errorf("mcpServer %q: unsupported transport %q", id, srv.Transport)
	}
}

// validateRemoteMCPTransport verifies HTTP/SSE transports specify url and omit command.
func validateRemoteMCPTransport(id string, srv MCPServerSpec) error {
	if strings.TrimSpace(derefString(srv.URL)) == "" {
		return fmt.Errorf("mcpServer %q: %s transport requires url", id, srv.Transport)
	}
	if len(srv.Command) > 0 {
		return fmt.Errorf("mcpServer %q: %s transport cannot set command", id, srv.Transport)
	}
	return nil
}

// validateStdioMCPTransport verifies stdio transports specify command and omit url.
func validateStdioMCPTransport(id string, srv MCPServerSpec) error {
	if len(srv.Command) == 0 || strings.TrimSpace(srv.Command[0]) == "" {
		return fmt.Errorf("mcpServer %q: stdio transport requires non-empty command", id)
	}
	if strings.TrimSpace(derefString(srv.URL)) != "" {
		return fmt.Errorf("mcpServer %q: stdio transport cannot set url", id)
	}
	return nil
}

// validateOpenAPIMCPTransport verifies OpenAPI-backed MCP entries specify openApiSpec and omit command.
func validateOpenAPIMCPTransport(id string, srv MCPServerSpec) error {
	// OpenAPI-backed MCP entries derive tools from openApiSpec and cannot spawn stdio commands.
	if strings.TrimSpace(derefString(srv.OpenAPISpec)) == "" {
		return fmt.Errorf("mcpServer %q: openapi transport requires openApiSpec", id)
	}
	if len(srv.Command) > 0 {
		return fmt.Errorf("mcpServer %q: openapi transport cannot set command", id)
	}
	return nil
}

// validateMCPLimitsAndApproval validates timeouts, maxContentBytes, and approval settings on an MCP server.
func validateMCPLimitsAndApproval(id string, srv MCPServerSpec) error {
	if err := validateOptionalPositiveInt("mcpServer "+id+".timeoutSeconds", srv.TimeoutSeconds); err != nil {
		return err
	}
	if err := validateOptionalPositiveInt("mcpServer "+id+".sseReadTimeoutSeconds", srv.SSEReadTimeoutSeconds); err != nil {
		return err
	}
	if srv.MaxContentBytes != nil && *srv.MaxContentBytes < 1 {
		return fmt.Errorf("mcpServer %q: maxContentBytes must be >= 1", id)
	}
	return validateApprovalSpec("mcpServer "+id+".approval", srv.Approval)
}

// validateMCPFilters ensures allowTools and denyTools contain no blank entries.
func validateMCPFilters(id string, allow, deny []string) error {
	if err := validateNonBlankList("mcpServer "+id+".allowTools", allow); err != nil {
		return err
	}
	return validateNonBlankList("mcpServer "+id+".denyTools", deny)
}

// validateNonBlankList rejects empty or whitespace-only entries in string policy lists.
func validateNonBlankList(label string, items []string) error {
	for _, item := range items {
		// Reject blank entries that would match unintentionally or fail runtime policy checks.
		if strings.TrimSpace(item) == "" {
			return fmt.Errorf("%s cannot contain empty entries", label)
		}
	}
	return nil
}

// validateSkillsDeep verifies skill identities, bundle paths, and declared resources.
func validateSkillsDeep(skills map[string]SkillSpec) error {
	for id, skill := range skills {
		// Require skill name and path so progressive loading can resolve SKILL.md.
		if strings.TrimSpace(skill.Name) == "" || strings.TrimSpace(skill.Path) == "" {
			return fmt.Errorf("skill %q: name and path must be non-empty", id)
		}
		for _, res := range skill.Resources {
			if strings.TrimSpace(res) == "" {
				return fmt.Errorf("skill %q: resources cannot contain empty entries", id)
			}
		}
	}
	return nil
}

// validateRuntimeDeep verifies storage backends, TLS, auth, and Python runtime consistency.
func validateRuntimeDeep(d *Document) error {
	if err := validateAllStorageBackends(&d.Runtime.Storage); err != nil {
		return err
	}
	if err := validateTLSRuntime(d.Runtime.Server.TLS); err != nil {
		return err
	}
	if err := validateServerRuntime(&d.Runtime.Server); err != nil {
		return err
	}
	if err := validateAuthRuntime(d.Runtime.Auth); err != nil {
		return err
	}
	// Validate runtime.agentCard structurally whenever provided directly or loaded from agent-card.yaml.
	if d.Runtime.AgentCard != nil {
		if err := validateAgentCard(d.Runtime.AgentCard); err != nil {
			return err
		}
	}
	// Require runtime.python.required=true whenever any Python unit, legacy hook, or Python loop is present.
	if documentUsesPython(d) && !d.Runtime.Python.Required {
		return fmt.Errorf("runtime.python.required must be true when python_unit tools, tasks, crons, hooks, legacy Python hooks, or Python external loops are declared")
	}
	return nil
}

// validateServerRuntime checks server port, concurrency limit, and agentPrincipal policy mode.
func validateServerRuntime(srv *ServerRuntimeSpec) error {
	// Enforce standard TCP port range when an explicit listen port is configured.
	if srv.Port != nil && (*srv.Port < 1 || *srv.Port > 65535) {
		return fmt.Errorf("runtime.server.port must be in [1, 65535]")
	}
	if err := validateOptionalPositiveInt("runtime.server.maxConcurrentRequests", srv.MaxConcurrentRequests); err != nil {
		return err
	}
	// Restrict agentPrincipal to documented HTTP principal modes when explicitly configured.
	if srv.AgentPrincipal != nil {
		switch strings.TrimSpace(*srv.AgentPrincipal) {
		case "", "optional", "required":
		default:
			return fmt.Errorf("runtime.server.agentPrincipal: unsupported mode %q", *srv.AgentPrincipal)
		}
	}
	// Reject blank state prefixes so prefix protection guards cannot match every state key.
	return validateNonBlankList("runtime.server.protectedStatePrefixes", srv.ProtectedStatePrefixes)
}

// validateAgentCard verifies required identity fields and structural validity of A2A agent card fields.
func validateAgentCard(card map[string]any) error {
	if len(card) == 0 {
		return fmt.Errorf("agent-card.yaml must be a non-empty mapping")
	}
	for _, field := range []string{"name", "description"} {
		if err := requireNonEmptyCardString(card, field); err != nil {
			return err
		}
	}
	if err := validateOptionalCardString(card, "version"); err != nil {
		return err
	}
	if err := validateAgentCardEndpoints(card); err != nil {
		return err
	}
	if err := validateAgentCardCapabilities(card); err != nil {
		return err
	}
	if err := validateAgentCardModes(card, "defaultInputModes"); err != nil {
		return err
	}
	return validateAgentCardModes(card, "defaultOutputModes")
}

// requireNonEmptyCardString ensures key exists in card and holds a non-empty string.
func requireNonEmptyCardString(card map[string]any, key string) error {
	raw, ok := card[key]
	if !ok {
		return fmt.Errorf("agent-card.yaml: missing required field %q", key)
	}
	s, ok := raw.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return fmt.Errorf("agent-card.yaml: field %q must be a non-empty string", key)
	}
	return nil
}

// validateOptionalCardString verifies key holds a non-empty string whenever present in card.
func validateOptionalCardString(card map[string]any, key string) error {
	raw, ok := card[key]
	if !ok {
		return nil
	}
	s, ok := raw.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return fmt.Errorf("agent-card.yaml: field %q must be a non-empty string", key)
	}
	return nil
}

// validateAgentCardEndpoints checks optional legacy url and A2A 1.0 supportedInterfaces entries.
func validateAgentCardEndpoints(card map[string]any) error {
	if rawURL, ok := card["url"]; ok {
		if err := validateCardURLField("url", rawURL); err != nil {
			return err
		}
	}
	rawIfaces, ok := card["supportedInterfaces"]
	if !ok {
		return nil
	}
	items, ok := rawIfaces.([]any)
	if !ok || len(items) == 0 {
		return fmt.Errorf("agent-card.yaml: supportedInterfaces must be a non-empty list")
	}
	for i, item := range items {
		if err := validateCardInterface(i, item); err != nil {
			return err
		}
	}
	return nil
}

// validateCardInterface verifies one supportedInterfaces entry carries url, protocolBinding, and protocolVersion.
func validateCardInterface(idx int, raw any) error {
	obj, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("agent-card.yaml: supportedInterfaces[%d] must be a mapping", idx)
	}
	if err := validateCardURLField(fmt.Sprintf("supportedInterfaces[%d].url", idx), obj["url"]); err != nil {
		return err
	}
	for _, field := range []string{"protocolBinding", "protocolVersion"} {
		s, ok := obj[field].(string)
		if !ok || strings.TrimSpace(s) == "" {
			return fmt.Errorf("agent-card.yaml: supportedInterfaces[%d].%s must be a non-empty string", idx, field)
		}
	}
	return nil
}

// validateCardURLField ensures an agent-card URL field is a string with a valid scheme and host.
func validateCardURLField(label string, raw any) error {
	s, ok := raw.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return fmt.Errorf("agent-card.yaml: %s must be a non-empty URL string", label)
	}
	parsed, err := url.Parse(strings.TrimSpace(s))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("agent-card.yaml: %s must be an absolute URL with scheme and host", label)
	}
	return nil
}

// validateAgentCardCapabilities checks that optional capabilities is a mapping with boolean flags and object extensions.
func validateAgentCardCapabilities(card map[string]any) error {
	raw, ok := card["capabilities"]
	if !ok {
		return nil
	}
	caps, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("agent-card.yaml: capabilities must be a mapping")
	}
	for _, flag := range []string{"streaming", "pushNotifications", "extendedAgentCard"} {
		if val, exists := caps[flag]; exists {
			if _, isBool := val.(bool); !isBool {
				return fmt.Errorf("agent-card.yaml: capabilities.%s must be a boolean", flag)
			}
		}
	}
	if exts, exists := caps["extensions"]; exists {
		if _, isSlice := exts.([]any); !isSlice {
			return fmt.Errorf("agent-card.yaml: capabilities.extensions must be a list")
		}
	}
	return nil
}

// validateAgentCardModes checks that optional defaultInputModes/defaultOutputModes holds non-empty strings.
func validateAgentCardModes(card map[string]any, key string) error {
	raw, ok := card[key]
	if !ok {
		return nil
	}
	switch modes := raw.(type) {
	case []any:
		return validateCardModeAnySlice(key, modes)
	case []string:
		return validateCardModeStringSlice(key, modes)
	default:
		return fmt.Errorf("agent-card.yaml: %s must be a non-empty list of strings", key)
	}
}

// validateCardModeAnySlice validates decoded YAML string lists for agent-card mode fields.
func validateCardModeAnySlice(key string, modes []any) error {
	if len(modes) == 0 {
		return fmt.Errorf("agent-card.yaml: %s must be non-empty", key)
	}
	for i, item := range modes {
		s, ok := item.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return fmt.Errorf("agent-card.yaml: %s[%d] must be a non-empty string", key, i)
		}
	}
	return nil
}

// validateCardModeStringSlice validates typed Go string lists for agent-card mode fields.
func validateCardModeStringSlice(key string, modes []string) error {
	if len(modes) == 0 {
		return fmt.Errorf("agent-card.yaml: %s must be non-empty", key)
	}
	for i, s := range modes {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("agent-card.yaml: %s[%d] must be a non-empty string", key, i)
		}
	}
	return nil
}

// validateAllStorageBackends checks fixed storage slots and every custom named store.
func validateAllStorageBackends(s *StorageRuntimeSpec) error {
	for label, backend := range map[string]*StorageBackendSpec{
		"sessions":   s.Sessions,
		"durability": s.Durability,
		"assets":     s.Assets,
		"memory":     s.Memory,
		"feedback":   s.Feedback,
		"skills":     s.Skills,
	} {
		if err := validateStorageBackend(label, backend); err != nil {
			return err
		}
	}
	// Validate eval capture storage against its narrower supported backend set.
	if err := validateEvalsStorageBackend(s.Evals); err != nil {
		return err
	}
	// Validate MCP OAuth token/flow persistence against backends implementing MCPOAuthTokenStore.
	if err := validateMCPOAuthStorageBackend(s.MCPOAuth); err != nil {
		return err
	}
	for name, backend := range s.Custom {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("runtime.storage.custom: store name must be non-empty")
		}
		b := backend
		if err := validateStorageBackend("custom."+name, &b); err != nil {
			return err
		}
	}
	return nil
}

// validateEvalsStorageBackend ensures runtime.storage.evals uses only supported capture kinds ("none", "memory", "sqlite", "postgres").
func validateEvalsStorageBackend(backend *StorageBackendSpec) error {
	// Allow omitted evals storage to default to in-memory capture at runtime.
	if backend == nil {
		return nil
	}
	// Restrict eval capture storage to backends implemented by internal/goruntime/evals.
	switch backend.Kind {
	case "none", "memory", "sqlite", "postgres":
		return nil
	default:
		return fmt.Errorf("runtime.storage.evals: unsupported kind %q", backend.Kind)
	}
}

// validateMCPOAuthStorageBackend ensures runtime.storage.mcpOAuth uses only supported OAuth token/flow backends.
func validateMCPOAuthStorageBackend(backend *StorageBackendSpec) error {
	// Allow omitted mcpOAuth storage to inherit runtime.storage.sessions or default to memory.
	if backend == nil {
		return nil
	}
	// Restrict declarative MCP OAuth persistence to built-in backends; external DBs register via lifecycle.mcpOAuthStore.
	switch backend.Kind {
	case "memory", "sqlite":
		return nil
	default:
		return fmt.Errorf("runtime.storage.mcpOAuth: unsupported kind %q (expected memory or sqlite)", backend.Kind)
	}
}

// validateStorageBackend ensures an optional storage backend uses a known provider kind.
func validateStorageBackend(label string, backend *StorageBackendSpec) error {
	if backend == nil {
		return nil
	}
	// Match storageBackend enum in schemas/agent-ir.schema.json.
	switch backend.Kind {
	case "none", "memory", "sqlite", "postgres", "redis", "filesystem", "s3":
		return nil
	default:
		return fmt.Errorf("runtime.storage.%s: unsupported kind %q", label, backend.Kind)
	}
}

// validateTLSRuntime checks cert/key pairing and mTLS CA requirements on server TLS configuration.
func validateTLSRuntime(tlsCfg *TLSRuntimeSpec) error {
	if tlsCfg == nil {
		return nil
	}
	hasCert := strings.TrimSpace(tlsCfg.CertFile) != ""
	hasKey := strings.TrimSpace(tlsCfg.KeyFile) != ""
	// Require certFile and keyFile to be provided together.
	if hasCert != hasKey {
		return fmt.Errorf("runtime.server.tls: certFile and keyFile must both be set")
	}
	// Restrict clientAuth to documented TLS modes and require caCerts when enforced.
	switch tlsCfg.ClientAuth {
	case "", "none", "optional":
		return nil
	case "required":
		if strings.TrimSpace(derefString(tlsCfg.CACerts)) == "" {
			return fmt.Errorf("runtime.server.tls: caCerts is required when clientAuth is %q", "required")
		}
		return nil
	default:
		return fmt.Errorf("runtime.server.tls: unsupported clientAuth %q", tlsCfg.ClientAuth)
	}
}

// validateAuthRuntime checks that server authentication mode matches supported modes.
func validateAuthRuntime(auth *AuthRuntimeSpec) error {
	if auth == nil || auth.Mode == "" {
		return nil
	}
	// Match authRuntimeSpec.mode enum in schemas/agent-ir.schema.json.
	switch auth.Mode {
	case "anonymous", "bearer_env", "header", "jwt_jwks":
		return nil
	default:
		return fmt.Errorf("runtime.auth: unsupported mode %q", auth.Mode)
	}
}

// documentUsesPython reports whether any unit, legacy Python hook, external loop, or Python extension requires Python.
func documentUsesPython(d *Document) bool {
	// Check server-side python_unit tools, tasks, crons, or hook units.
	if d.UnitKinds()["python_unit"] {
		return true
	}
	// Check legacy module:symbol Python hook bindings on agents.
	if hasPythonHookRefs(d) {
		return true
	}
	for _, ext := range d.Extensions {
		// Require Python only for extensions targeting the Python runtime; pure Go extensions remain zero-Python.
		if strings.EqualFold(ext.Language, "python") {
			return true
		}
	}
	return false
}

// UnitRuntimes enumerates server-side workers, excluding client-only tools and cron task references.
func (d *Document) UnitRuntimes() []ToolRuntimeSpec {
	units := make([]ToolRuntimeSpec, 0, len(d.Tools)+len(d.Tasks)+len(d.Crons)+len(d.Hooks))
	for _, tool := range d.Tools {
		// Private input tools are always client-collected and never require a server runtime worker.
		if tool.Options == nil || (!tool.Options.ClientTool && !tool.Options.PrivateInput) {
			units = append(units, tool.Runtime)
		}
	}
	for _, task := range d.Tasks {
		units = append(units, task.Runtime)
	}
	for _, cron := range d.Crons {
		if cron.Runtime != nil {
			units = append(units, *cron.Runtime)
		}
	}
	for _, hook := range d.Hooks {
		units = append(units, hook.Runtime)
	}
	return units
}

// UnitKinds inventories worker implementations shared by validation and packaging.
func (d *Document) UnitKinds() map[string]bool {
	kinds := make(map[string]bool)
	for _, unit := range d.UnitRuntimes() {
		kinds[unit.Kind] = true
	}
	return kinds
}

// NeedsScheduler includes fixed jobs, registered tasks and tools able to retain an inline callback.
func (d *Document) NeedsScheduler() bool {
	return len(d.Tasks)+len(d.Crons) > 0 || d.HasCronWorkers()
}

// HasCronWorkers reports whether a tool can create a worker-local schedule with no static task.
func (d *Document) HasCronWorkers() bool {
	for _, tool := range d.Tools {
		// A client-only or private-input tool has no server dispatcher to hold a closure.
		if tool.Options != nil && (tool.Options.ClientTool || tool.Options.PrivateInput) {
			continue
		}
		// Include only Unit runtimes that can service another invocation after a tool returns.
		switch tool.Runtime.Kind {
		case "native_go", "python_unit":
			return true
		case "process_unit":
			// Per-call workers cannot retain a closure after the tool returns.
			if strings.EqualFold(strings.TrimSpace(derefString(tool.Runtime.Entrypoint)), "serve") {
				return true
			}
		}
	}
	return false
}

// hasPythonHookRefs reports whether any runtime or agent hook binding invokes a Python hook unit or legacy module:symbol.
func hasPythonHookRefs(d *Document) bool {
	for _, refs := range d.Runtime.Hooks {
		// Treat app-wide runtime.hooks referencing python_unit hooks as requiring a host Python runtime.
		if hookListUsesPython(d.Hooks, refs) {
			return true
		}
	}
	for _, agent := range d.Agents {
		for _, refs := range agent.Hooks {
			if hookListUsesPython(d.Hooks, refs) {
				return true
			}
		}
	}
	return false
}

// hookListUsesPython checks whether any entry in refs targets a python_unit hook or legacy Python symbol.
func hookListUsesPython(units map[string]HookUnitSpec, refs HookList) bool {
	for _, ref := range refs {
		if unit, ok := units[ref.Unit]; ok {
			if unit.Runtime.Kind == "python_unit" {
				return true
			}
			continue
		}
		// Unregistered module:symbol refs represent legacy Python lifecycle callbacks.
		if strings.Contains(ref.Unit, ":") {
			return true
		}
	}
	return false
}

// derefString converts a nullable string pointer to its value or empty string.
func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
