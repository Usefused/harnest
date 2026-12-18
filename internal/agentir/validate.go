// Package agentir provides deep semantic and cross-reference validation for compiled agent-ir documents.
package agentir

import (
	"fmt"
	"net/url"
	"strings"

	"harnest.dev/harnest/internal/frameworks"
)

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
	// Validate model provider and generation settings before agent references.
	if err := validateModelsDeep(d.Models); err != nil {
		return err
	}
	// Validate agent definitions, tool/MCP/skill/subagent links, hooks, and loop bounds.
	if err := validateAgentsDeep(d); err != nil {
		return err
	}
	// Validate graph topology, node references, join constraints, and reachability.
	if err := validateGraphsDeep(d); err != nil {
		return err
	}
	// Validate tool runtimes and execution options.
	if err := validateToolsDeep(d.Tools); err != nil {
		return err
	}
	// Validate MCP server transports and tool filters.
	if err := validateMCPServersDeep(d.MCPServers); err != nil {
		return err
	}
	// Validate progressive-disclosure skill paths and resource lists.
	if err := validateSkillsDeep(d.Skills); err != nil {
		return err
	}
	// Validate external loop frameworks and transport endpoints.
	if err := validateExternalLoopsDeep(d.ExternalLoops); err != nil {
		return err
	}
	return validateRuntimeDeep(d)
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
	// Reject blank model names because runtime defaults require an explicit ID.
	if strings.TrimSpace(spec.Model) == "" {
		return fmt.Errorf("model %q: model must be non-empty", id)
	}
	// Restrict apiStyle to protocols implemented by the Go LLM clients.
	switch spec.APIStyle {
	case "responses", "chat_completions", "anthropic_messages", "gemini":
	default:
		return fmt.Errorf("model %q: unsupported apiStyle %q", id, spec.APIStyle)
	}
	if err := validateModelLimits(id, spec.Generation, spec.Retry); err != nil {
		return err
	}
	return nil
}

// validateModelLimits validates optional generation and retry bounds for a model.
func validateModelLimits(id string, gen *GenerationSpec, retry *RetrySpec) error {
	// Enforce positive token caps when generation overrides are supplied.
	if gen != nil && gen.MaxOutputTokens != nil && *gen.MaxOutputTokens < 1 {
		return fmt.Errorf("model %q: generation.maxOutputTokens must be >= 1", id)
	}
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

// validateAgentsDeep checks each agent's fields, references, hooks, loop bounds, and subagent DAG.
func validateAgentsDeep(d *Document) error {
	for id, agent := range d.Agents {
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
		if err := validateAgentHooks(id, agent.Hooks); err != nil {
			return err
		}
		if err := validateAgentLoop(id, agent.Loop); err != nil {
			return err
		}
	}
	return validateSubagentCycles(d.Agents)
}

// validateAgentHistory ensures history mode matches supported IR semantics.
func validateAgentHistory(id, history string) error {
	// Empty history defaults to session in the runtime; reject unknown explicit values.
	switch history {
	case "", "session", "none", "last_turn":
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

// validateAgentRefs verifies all tools, MCP servers, skills, and subagents resolve in the Document.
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
	for _, sub := range agent.Subagents {
		// Prevent immediate self-recursion before running full cycle detection.
		if sub == id {
			return fmt.Errorf("agent %q cannot reference itself as a subagent", id)
		}
		if _, ok := d.Agents[sub]; !ok {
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

// validateSubagentCycles detects delegation cycles across agent subagent trees.
func validateSubagentCycles(agents map[string]AgentSpec) error {
	// Track 0=unvisited, 1=visiting, 2=visited per agent ID.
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

// visitSubagentDFS performs three-color DFS to detect subagent cycles.
func visitSubagentDFS(id string, agents map[string]AgentSpec, state map[string]int) error {
	state[id] = 1
	for _, sub := range agents[id].Subagents {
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

// validateAgentHooks verifies hook phase names and callback symbols are non-empty.
func validateAgentHooks(id string, hooks map[string]string) error {
	for phase, target := range hooks {
		// Reject blank phase names or missing target symbols.
		if strings.TrimSpace(phase) == "" || strings.TrimSpace(target) == "" {
			return fmt.Errorf("agent %q: hook %q must have a non-empty phase and target", id, phase)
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
	if graph.MaxConcurrency != nil && *graph.MaxConcurrency < 1 {
		return fmt.Errorf("graph %q: maxConcurrency must be >= 1", id)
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
	case "external_loop":
		return checkNodeTarget(graphID, nodeID, "external_loop", ref, d.ExternalLoops)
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
	adj := make(map[string][]string, len(nodes)+1)
	for _, edge := range edges {
		adj[edge.Source] = append(adj[edge.Source], edge.Target)
	}
	visited := make(map[string]bool, len(nodes))
	queue := []string{"START"}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range adj[cur] {
			// Skip END sentinel because it is a terminal sink, not a declared node.
			if next == "END" {
				continue
			}
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	for nodeID := range nodes {
		// Fail when any declared node cannot be reached from START.
		if !visited[nodeID] {
			return fmt.Errorf("graph %q: node %q is unreachable from START", graphID, nodeID)
		}
	}
	return nil
}

// validateToolsDeep checks every declared tool specification and its runtime binding.
func validateToolsDeep(tools map[string]ToolSpec) error {
	for id, tool := range tools {
		// Require non-empty tool names for model function calling schemas.
		if strings.TrimSpace(tool.Name) == "" {
			return fmt.Errorf("tool %q: name must be non-empty", id)
		}
		if err := validateToolRuntime(id, tool.Runtime); err != nil {
			return err
		}
		if err := validateToolOptions(id, tool.Options); err != nil {
			return err
		}
	}
	return nil
}

// validateToolRuntime verifies required fields for each supported tool runtime kind.
func validateToolRuntime(id string, rt ToolRuntimeSpec) error {
	// Dispatch validation by tool execution runtime kind.
	switch rt.Kind {
	case "native_go":
		return validateNativeGoTool(id, rt)
	case "wasm":
		return requireNonBlankField(id, "wasm runtime requires module", rt.Module)
	case "python_unit":
		return validatePythonUnitTool(id, rt)
	case "process_unit":
		return validateProcessUnitTool(id, rt)
	case "http":
		return validateHTTPToolURL(id, derefString(rt.URL))
	default:
		return fmt.Errorf("tool %q: unsupported runtime.kind %q", id, rt.Kind)
	}
}

// validateNativeGoTool ensures native Go tools identify a built-in symbol or entrypoint.
func validateNativeGoTool(id string, rt ToolRuntimeSpec) error {
	// Require at least one of symbol or entrypoint for native Go dispatch.
	if strings.TrimSpace(derefString(rt.Symbol)) == "" && strings.TrimSpace(derefString(rt.Entrypoint)) == "" {
		return fmt.Errorf("tool %q: native_go runtime requires symbol or entrypoint", id)
	}
	return nil
}

// validatePythonUnitTool ensures python_unit tools specify both module and symbol.
func validatePythonUnitTool(id string, rt ToolRuntimeSpec) error {
	// Reject incomplete module:symbol coordinates before Python unit execution.
	if strings.TrimSpace(derefString(rt.Module)) == "" || strings.TrimSpace(derefString(rt.Symbol)) == "" {
		return fmt.Errorf("tool %q: python_unit runtime requires module and symbol", id)
	}
	return nil
}

// validateProcessUnitTool ensures process_unit tools specify an executable command slice.
func validateProcessUnitTool(id string, rt ToolRuntimeSpec) error {
	// Require a non-empty binary name as the first command argument.
	if len(rt.Command) == 0 || strings.TrimSpace(rt.Command[0]) == "" {
		return fmt.Errorf("tool %q: process_unit runtime requires non-empty command", id)
	}
	return nil
}

// requireNonBlankField returns a formatted error when an optional pointer field is missing or blank.
func requireNonBlankField(id, message string, val *string) error {
	// Reject nil or whitespace-only fields.
	if strings.TrimSpace(derefString(val)) == "" {
		return fmt.Errorf("tool %q: %s", id, message)
	}
	return nil
}

// validateHTTPToolURL ensures an HTTP tool specifies a valid URL or env placeholder.
func validateHTTPToolURL(id, rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	// Reject blank HTTP tool URLs before runtime dispatch.
	if trimmed == "" {
		return fmt.Errorf("tool %q: http runtime requires url", id)
	}
	// Allow ${VAR} templates that are expanded from deployment env at runtime.
	if strings.Contains(trimmed, "${") {
		return nil
	}
	parsed, err := url.ParseRequestURI(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("tool %q: invalid http url %q", id, rawURL)
	}
	return nil
}

// validateToolOptions checks optional approval, onDeny policy, and timeout bounds.
func validateToolOptions(id string, opts *ToolOptionsSpec) error {
	if opts == nil {
		return nil
	}
	// Restrict onDeny to the supported denial recovery behaviors.
	if opts.OnDeny != nil {
		switch *opts.OnDeny {
		case "tell_model", "fail", "end_run":
		default:
			return fmt.Errorf("tool %q: unsupported options.onDeny %q", id, *opts.OnDeny)
		}
	}
	// Require positive timeouts when explicitly configured.
	if opts.TimeoutSeconds != nil && *opts.TimeoutSeconds < 1 {
		return fmt.Errorf("tool %q: options.timeoutSeconds must be >= 1", id)
	}
	return nil
}

// validateMCPServersDeep validates all declared MCP server transports and filters.
func validateMCPServersDeep(servers map[string]MCPServerSpec) error {
	for id, srv := range servers {
		if err := validateMCPServer(id, srv); err != nil {
			return err
		}
	}
	return nil
}

// validateMCPServer checks transport-specific fields and allow/deny tool lists.
func validateMCPServer(id string, srv MCPServerSpec) error {
	// Validate transport-specific endpoint or command requirements.
	switch srv.Transport {
	case "streamable_http", "sse":
		if strings.TrimSpace(derefString(srv.URL)) == "" {
			return fmt.Errorf("mcpServer %q: %s transport requires url", id, srv.Transport)
		}
		if len(srv.Command) > 0 {
			return fmt.Errorf("mcpServer %q: %s transport cannot set command", id, srv.Transport)
		}
	case "stdio":
		if len(srv.Command) == 0 || strings.TrimSpace(srv.Command[0]) == "" {
			return fmt.Errorf("mcpServer %q: stdio transport requires non-empty command", id)
		}
		if strings.TrimSpace(derefString(srv.URL)) != "" {
			return fmt.Errorf("mcpServer %q: stdio transport cannot set url", id)
		}
	default:
		return fmt.Errorf("mcpServer %q: unsupported transport %q", id, srv.Transport)
	}
	return validateMCPFilters(id, srv.AllowTools, srv.DenyTools)
}

// validateMCPFilters ensures allowTools and denyTools contain no blank entries.
func validateMCPFilters(id string, allow, deny []string) error {
	for _, toolName := range allow {
		if strings.TrimSpace(toolName) == "" {
			return fmt.Errorf("mcpServer %q: allowTools cannot contain empty entries", id)
		}
	}
	for _, toolName := range deny {
		if strings.TrimSpace(toolName) == "" {
			return fmt.Errorf("mcpServer %q: denyTools cannot contain empty entries", id)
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

// validateExternalLoopsDeep validates every external LoopProtocol adapter configuration.
func validateExternalLoopsDeep(loops map[string]ExternalLoopSpec) error {
	for id, loop := range loops {
		// Require explicit name and framework label for LoopProtocol routing.
		if strings.TrimSpace(loop.Name) == "" || strings.TrimSpace(loop.Framework) == "" {
			return fmt.Errorf("externalLoop %q: name and framework must be non-empty", id)
		}
		if err := validateExternalLoopTransport(id, loop.Transport); err != nil {
			return err
		}
	}
	return nil
}

// validateExternalLoopTransport verifies transport-specific connection fields.
func validateExternalLoopTransport(id string, tr ExternalLoopTransportSpec) error {
	// Dispatch transport validation by LoopProtocol transport kind.
	switch tr.Kind {
	case "stdio":
		if len(tr.Command) == 0 || strings.TrimSpace(tr.Command[0]) == "" {
			return fmt.Errorf("externalLoop %q: stdio transport requires non-empty command", id)
		}
	case "unix":
		if strings.TrimSpace(derefString(tr.SocketPath)) == "" {
			return fmt.Errorf("externalLoop %q: unix transport requires socketPath", id)
		}
	case "http_sse":
		if strings.TrimSpace(derefString(tr.URL)) == "" {
			return fmt.Errorf("externalLoop %q: http_sse transport requires url", id)
		}
	default:
		return fmt.Errorf("externalLoop %q: unsupported transport.kind %q", id, tr.Kind)
	}
	return nil
}

// validateRuntimeDeep verifies storage backend kinds and Python runtime consistency.
func validateRuntimeDeep(d *Document) error {
	for label, backend := range map[string]*StorageBackendSpec{
		"sessions":   d.Runtime.Storage.Sessions,
		"durability": d.Runtime.Storage.Durability,
		"assets":     d.Runtime.Storage.Assets,
	} {
		if err := validateStorageBackend(label, backend); err != nil {
			return err
		}
	}
	// Require runtime.python.required=true whenever Python tools or hooks are present.
	if documentUsesPython(d) && !d.Runtime.Python.Required {
		return fmt.Errorf("runtime.python.required must be true when python_unit tools, hooks, or Python external loops are declared")
	}
	return nil
}

// validateStorageBackend ensures an optional storage backend uses a known provider kind.
func validateStorageBackend(label string, backend *StorageBackendSpec) error {
	if backend == nil {
		return nil
	}
	// Match storageBackend enum in schemas/agent-ir.schema.json.
	switch backend.Kind {
	case "none", "memory", "postgres", "redis", "filesystem", "s3":
		return nil
	default:
		return fmt.Errorf("runtime.storage.%s: unsupported kind %q", label, backend.Kind)
	}
}

// documentUsesPython reports whether any tool, hook, or external loop requires Python execution.
func documentUsesPython(d *Document) bool {
	for _, tool := range d.Tools {
		if tool.Runtime.Kind == "python_unit" {
			return true
		}
	}
	for _, agent := range d.Agents {
		if len(agent.Hooks) > 0 {
			return true
		}
	}
	for _, loop := range d.ExternalLoops {
		if isPythonExternalLoop(loop) {
			return true
		}
	}
	return false
}

// isPythonExternalLoop reports whether a local stdio external loop targets a Python framework or interpreter.
func isPythonExternalLoop(loop ExternalLoopSpec) bool {
	// Remote http_sse and unix loops run outside the local runtime and do not require local Python.
	if loop.Transport.Kind != "stdio" {
		return false
	}
	fw := strings.ToLower(strings.TrimSpace(loop.Framework))
	// Registered built-in frameworks and explicit python targets require Python runtime packaging.
	if frameworks.Known(fw) || fw == "python" {
		return true
	}
	// Check stdio command executable name for python/uv invocations.
	if len(loop.Transport.Command) > 0 {
		cmd := strings.ToLower(loop.Transport.Command[0])
		if strings.Contains(cmd, "python") || strings.HasSuffix(cmd, "/uv") || cmd == "uv" {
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
