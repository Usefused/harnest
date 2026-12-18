// Package goruntime assembles the native Go runtime (store, MCP, skills, tools, loops, graphs, and HTTP server) from agent-ir.
package goruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/graph"
	"harnest.dev/harnest/internal/goruntime/httpserver"
	"harnest.dev/harnest/internal/goruntime/llm"
	"harnest.dev/harnest/internal/goruntime/loop"
	"harnest.dev/harnest/internal/goruntime/mcp"
	"harnest.dev/harnest/internal/goruntime/skills"
	"harnest.dev/harnest/internal/goruntime/store"
)

// ToolFactory resolves non-native tool specs (WASM, Python unit, process unit, custom HTTP) into ToolExecutors.
type ToolFactory func(ctx context.Context, id string, spec agentir.ToolSpec, baseDir string) (contract.ToolExecutor, error)

// ExternalLoopFactory connects an ExternalLoopSpec to a contract.Runnable client.
type ExternalLoopFactory func(ctx context.Context, id string, spec agentir.ExternalLoopSpec) (contract.Runnable, error)

// BuildOptions configures optional host extensions, custom clients, and server hooks for Runtime assembly.
type BuildOptions struct {
	ToolFactory         ToolFactory
	ExternalLoopFactory ExternalLoopFactory
	NativeGoTools       map[string]contract.ToolExecutor
	Callbacks           contract.HarnessCallbacks
	Logger              *slog.Logger
	HTTPClient          *http.Client
	LLMClient           llm.Client
	Auth                httpserver.AuthFunc
	MaxConcurrency      int
}

// Runtime holds all initialized Go runtime subsystems and exposes the top-level Entrypoint and HTTP Handler.
type Runtime struct {
	Document      *agentir.Document
	BaseDir       string
	Store         contract.SessionStore
	Skills        *skills.Loader
	MCPClients    map[string]*mcp.Client
	Tools         map[string]contract.ToolExecutor
	Agents        map[string]contract.Runnable
	Graphs        map[string]contract.Runnable
	ExternalLoops map[string]contract.Runnable
	Entrypoint    contract.Runnable
	Server        *httpserver.Server
	Handler       http.Handler
	logger        *slog.Logger
}

// Build validates doc and constructs a complete Runtime ready to serve HTTP/SSE or invoke directly.
func Build(ctx context.Context, doc *agentir.Document, baseDir string, opts BuildOptions) (*Runtime, error) {
	if err := doc.Validate(); err != nil {
		return nil, err
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	sessStore, err := store.NewSessionStore(ctx, doc.Runtime.Storage.Sessions)
	if err != nil {
		return nil, fmt.Errorf("init session store: %w", err)
	}
	rt := &Runtime{
		Document:      doc,
		BaseDir:       baseDir,
		Store:         sessStore,
		MCPClients:    make(map[string]*mcp.Client),
		Tools:         make(map[string]contract.ToolExecutor),
		Agents:        make(map[string]contract.Runnable),
		Graphs:        make(map[string]contract.Runnable),
		ExternalLoops: make(map[string]contract.Runnable),
		logger:        logger,
	}
	if err := rt.assemble(ctx, opts); err != nil {
		_ = rt.Close()
		return nil, err
	}
	return rt, nil
}

// assemble wires skills, MCP servers, tools, external loops, agents, graphs, entrypoint, and HTTP server.
func (r *Runtime) assemble(ctx context.Context, opts BuildOptions) error {
	if err := r.initSkills(); err != nil {
		return err
	}
	if err := r.initMCP(ctx, opts.HTTPClient); err != nil {
		return err
	}
	if err := r.initTools(ctx, opts); err != nil {
		return err
	}
	if err := r.initExternalLoops(ctx, opts.ExternalLoopFactory); err != nil {
		return err
	}
	if err := r.initAgents(opts); err != nil {
		return err
	}
	if err := r.initGraphs(); err != nil {
		return err
	}
	if err := r.selectEntrypoint(); err != nil {
		return err
	}
	return r.initServer(opts)
}

// Close shuts down active MCP connections, closeable tools, external loops, and session store resources.
func (r *Runtime) Close() error {
	// Skip shutdown when receiver is nil during partial initialization.
	if r == nil {
		return nil
	}
	var firstErr error
	for _, client := range r.MCPClients {
		if err := client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	firstErr = closeClosableTools(r.Tools, firstErr)
	firstErr = closeClosableRunnables(r.ExternalLoops, firstErr)
	if closer, ok := r.Store.(interface{ Close() }); ok {
		closer.Close()
	}
	if closer, ok := r.Store.(interface{ Close() error }); ok {
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// closeClosableTools closes any tool executors implementing io.Closer and preserves the first error.
func closeClosableTools(tools map[string]contract.ToolExecutor, firstErr error) error {
	for _, exec := range tools {
		closer, ok := exec.(io.Closer)
		// Skip non-closeable tool executors.
		if !ok || closer == nil {
			continue
		}
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// closeClosableRunnables closes any external loop runnables implementing io.Closer and preserves the first error.
func closeClosableRunnables(runnables map[string]contract.Runnable, firstErr error) error {
	for _, run := range runnables {
		closer, ok := run.(io.Closer)
		// Skip non-closeable external loop runnables.
		if !ok || closer == nil {
			continue
		}
		if err := closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// initSkills loads progressive-disclosure skill metadata when skills are declared in IR.
func (r *Runtime) initSkills() error {
	if len(r.Document.Skills) == 0 {
		return nil
	}
	loader, err := skills.NewLoader(r.BaseDir, r.Document.Skills)
	if err != nil {
		return fmt.Errorf("init skills: %w", err)
	}
	r.Skills = loader
	return nil
}

// initMCP dials all declared MCP servers and registers their filtered tool catalogs.
func (r *Runtime) initMCP(ctx context.Context, hc *http.Client) error {
	for id, spec := range r.Document.MCPServers {
		client, err := mcp.Connect(ctx, id, spec, hc)
		if err != nil {
			return fmt.Errorf("connect mcp %q: %w", id, err)
		}
		r.MCPClients[id] = client
	}
	return nil
}

// initTools binds native Go tools, custom factory tools, and HTTP tool executors.
func (r *Runtime) initTools(ctx context.Context, opts BuildOptions) error {
	for id, spec := range r.Document.Tools {
		exec, err := resolveToolExecutor(ctx, id, spec, r.BaseDir, opts)
		if err != nil {
			return fmt.Errorf("init tool %q: %w", id, err)
		}
		if exec != nil {
			r.Tools[id] = exec
		}
	}
	return nil
}

// resolveToolExecutor selects a NativeGoTools match, client-tool no-op, ToolFactory result, or HTTP executor.
func resolveToolExecutor(ctx context.Context, id string, spec agentir.ToolSpec, baseDir string, opts BuildOptions) (contract.ToolExecutor, error) {
	if exec, ok := opts.NativeGoTools[id]; ok {
		return exec, nil
	}
	if exec, ok := opts.NativeGoTools[spec.Name]; ok {
		return exec, nil
	}
	// Client tools execute in the caller session and bypass server-side tool factories.
	if spec.Options != nil && spec.Options.ClientTool {
		return nil, nil
	}
	if opts.ToolFactory != nil {
		return opts.ToolFactory(ctx, id, spec, baseDir)
	}
	if spec.Runtime.Kind == "http" && spec.Runtime.URL != nil && *spec.Runtime.URL != "" {
		expanded := strings.TrimSpace(os.ExpandEnv(*spec.Runtime.URL))
		// Reject HTTP tool URLs whose env placeholders expand to empty strings.
		if expanded == "" {
			return nil, fmt.Errorf("http tool %q url expanded to empty string", id)
		}
		return &httpToolExecutor{url: expanded, hc: opts.HTTPClient}, nil
	}
	return nil, fmt.Errorf("no executor registered for tool %q (kind=%q)", id, spec.Runtime.Kind)
}

// initExternalLoops constructs Runnables for declared external loops when a factory is supplied.
func (r *Runtime) initExternalLoops(ctx context.Context, factory ExternalLoopFactory) error {
	if factory == nil {
		return nil
	}
	for id, spec := range r.Document.ExternalLoops {
		runnable, err := factory(ctx, id, spec)
		if err != nil {
			return fmt.Errorf("init external loop %q: %w", id, err)
		}
		r.ExternalLoops[id] = runnable
	}
	return nil
}

// initAgents compiles IR AgentSpecs into loop.Agent Runnables including subagent delegation links.
func (r *Runtime) initAgents(opts BuildOptions) error {
	llmClient := opts.LLMClient
	if llmClient == nil {
		llmClient = llm.NewHTTPClient(opts.HTTPClient)
	}
	building := make(map[string]bool)
	for id := range r.Document.Agents {
		if _, err := r.buildAgentRecursive(id, llmClient, opts, building); err != nil {
			return err
		}
	}
	return nil
}

// buildAgentRecursive constructs an Agent and its declared subagents while guarding against cycles.
func (r *Runtime) buildAgentRecursive(id string, llmClient llm.Client, opts BuildOptions, building map[string]bool) (contract.Runnable, error) {
	if existing, ok := r.Agents[id]; ok {
		return existing, nil
	}
	if building[id] {
		return nil, fmt.Errorf("cyclic subagent reference involving %q", id)
	}
	spec, ok := r.Document.Agents[id]
	if !ok {
		return nil, fmt.Errorf("unknown agent %q", id)
	}
	building[id] = true
	defer delete(building, id)

	subagents, err := r.buildSubagentBindings(spec.Subagents, llmClient, opts, building)
	if err != nil {
		return nil, err
	}
	instr, err := loadInstruction(r.BaseDir, spec.Instruction)
	if err != nil {
		return nil, fmt.Errorf("agent %q instruction: %w", id, err)
	}
	agent, err := loop.NewAgent(loop.Config{
		Agent:       spec,
		Model:       llm.ResolveModelConfig(r.Document.Models[spec.Model]),
		Instruction: instr,
		LLM:         llmClient,
		Store:       r.Store,
		Callbacks:   opts.Callbacks,
		Skills:      r.Skills,
		Tools:       r.collectAgentTools(spec),
		Subagents:   subagents,
	})
	if err != nil {
		return nil, err
	}
	r.Agents[id] = agent
	return agent, nil
}

// buildSubagentBindings compiles child agents declared in AgentSpec.Subagents.
func (r *Runtime) buildSubagentBindings(subIDs []string, llmClient llm.Client, opts BuildOptions, building map[string]bool) (map[string]loop.SubagentBinding, error) {
	if len(subIDs) == 0 {
		return nil, nil
	}
	out := make(map[string]loop.SubagentBinding, len(subIDs))
	for _, subID := range subIDs {
		child, err := r.buildAgentRecursive(subID, llmClient, opts, building)
		if err != nil {
			return nil, err
		}
		spec := r.Document.Agents[subID]
		desc := ""
		if spec.Description != nil {
			desc = *spec.Description
		}
		name := spec.Name
		if name == "" {
			name = subID
		}
		out[subID] = loop.SubagentBinding{Name: name, Description: desc, Runnable: child}
	}
	return out, nil
}

// collectAgentTools binds IR tools and MCP tools belonging to one AgentSpec.
func (r *Runtime) collectAgentTools(spec agentir.AgentSpec) map[string]loop.ToolBinding {
	bindings := make(map[string]loop.ToolBinding)
	for _, toolID := range spec.Tools {
		toolSpec, ok := r.Document.Tools[toolID]
		if !ok {
			continue
		}
		desc := ""
		if toolSpec.Description != nil {
			desc = *toolSpec.Description
		}
		toolName := toolSpec.Name
		if toolName == "" {
			toolName = toolID
		}
		bindings[toolName] = loop.ToolBinding{
			Schema: contract.ToolSchema{
				Name:        toolName,
				Description: desc,
				InputSchema: toolSpec.InputSchema,
			},
			Options:  toolSpec.Options,
			Executor: r.Tools[toolID],
		}
	}
	for _, mcpID := range spec.MCP {
		r.bindMCPTools(mcpID, bindings)
	}
	return bindings
}

// bindMCPTools adapts an MCP client's filtered tools into loop.ToolBindings.
func (r *Runtime) bindMCPTools(mcpID string, bindings map[string]loop.ToolBinding) {
	client, ok := r.MCPClients[mcpID]
	if !ok {
		return
	}
	for _, schema := range client.Tools() {
		bindings[schema.Name] = loop.ToolBinding{
			Schema:   schema,
			Executor: &mcpToolExecutor{client: client, toolName: schema.Name},
		}
	}
}

// initGraphs compiles all IR GraphSpecs into DAG Engines.
func (r *Runtime) initGraphs() error {
	for id, spec := range r.Document.Graphs {
		nodeRunnables, err := r.resolveGraphNodes(spec)
		if err != nil {
			return fmt.Errorf("graph %q: %w", id, err)
		}
		eng, err := graph.NewEngine(graph.Config{
			Spec:  spec,
			Nodes: nodeRunnables,
			Store: r.Store,
		})
		if err != nil {
			return fmt.Errorf("graph %q: %w", id, err)
		}
		r.Graphs[id] = eng
	}
	return nil
}

// resolveGraphNodes maps each non-join GraphNodeSpec to its Agent, ExternalLoop, or Unit Runnable.
func (r *Runtime) resolveGraphNodes(spec agentir.GraphSpec) (map[string]contract.Runnable, error) {
	out := make(map[string]contract.Runnable)
	for nodeID, node := range spec.Nodes {
		if node.Kind == "join" {
			continue
		}
		ref := nodeID
		if node.Ref != nil && *node.Ref != "" {
			ref = *node.Ref
		}
		runnable, err := r.lookupNodeRunnable(node.Kind, ref)
		if err != nil {
			return nil, fmt.Errorf("node %q: %w", nodeID, err)
		}
		out[nodeID] = runnable
	}
	return out, nil
}

// lookupNodeRunnable resolves an agent, external_loop, or unit tool into a contract.Runnable.
func (r *Runtime) lookupNodeRunnable(kind, ref string) (contract.Runnable, error) {
	switch kind {
	case "agent":
		if a, ok := r.Agents[ref]; ok {
			return a, nil
		}
	case "external_loop":
		if e, ok := r.ExternalLoops[ref]; ok {
			return e, nil
		}
	case "unit":
		if exec, ok := r.Tools[ref]; ok {
			return &toolRunnable{name: ref, exec: exec}, nil
		}
	}
	return nil, fmt.Errorf("missing %s target %q", kind, ref)
}

// selectEntrypoint binds Runtime.Entrypoint from Document.Entrypoint.
func (r *Runtime) selectEntrypoint() error {
	switch r.Document.Entrypoint.Kind {
	case "agent":
		r.Entrypoint = r.Agents[r.Document.Entrypoint.ID]
	case "graph":
		r.Entrypoint = r.Graphs[r.Document.Entrypoint.ID]
	case "external_loop":
		r.Entrypoint = r.ExternalLoops[r.Document.Entrypoint.ID]
	}
	if r.Entrypoint == nil {
		return fmt.Errorf("entrypoint %s:%s could not be resolved", r.Document.Entrypoint.Kind, r.Document.Entrypoint.ID)
	}
	return nil
}

// initServer builds the HTTP server exposing /healthz, /agent, /sessions, /responses, and opt-in protocols.
func (r *Runtime) initServer(opts BuildOptions) error {
	srv, err := httpserver.New(httpserver.Config{
		Document:       r.Document,
		Runnable:       r.Entrypoint,
		Store:          r.Store,
		Auth:           opts.Auth,
		MaxConcurrency: opts.MaxConcurrency,
	})
	if err != nil {
		return err
	}
	r.Server = srv
	r.Handler = srv.Handler()
	return nil
}

// loadInstruction returns inline text or reads an instruction file safely contained inside baseDir.
func loadInstruction(baseDir string, spec *agentir.InstructionSpec) (string, error) {
	// Skip missing instruction specs.
	if spec == nil {
		return "", nil
	}
	// Prefer inline instruction text when provided.
	if spec.Inline != nil && *spec.Inline != "" {
		return *spec.Inline, nil
	}
	// Return empty prompt when no instruction file path is declared.
	if spec.File == nil || strings.TrimSpace(*spec.File) == "" {
		return "", nil
	}
	target := *spec.File
	// Reject absolute paths so agent specs cannot read arbitrary host files.
	if filepath.IsAbs(target) {
		return "", fmt.Errorf("instruction file path %q must be relative to base dir", target)
	}
	cleanPath, err := resolveContainedFile(baseDir, target)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(cleanPath)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// resolveContainedFile verifies a relative file stays inside baseDir after cleaning and symlink resolution.
func resolveContainedFile(baseDir, relPath string) (string, error) {
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve base dir: %w", err)
	}
	joined := filepath.Clean(filepath.Join(absBase, relPath))
	if !isSubPath(absBase, joined) {
		return "", fmt.Errorf("instruction file %q escapes base dir %q", relPath, absBase)
	}
	realBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		return "", fmt.Errorf("resolve real base dir: %w", err)
	}
	realTarget, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", err
	}
	// Enforce canonical containment after resolving symlinks to prevent symlink escapes.
	if !isSubPath(realBase, realTarget) {
		return "", fmt.Errorf("instruction file %q escapes base dir via symlink", relPath)
	}
	return realTarget, nil
}

// isSubPath reports whether target is equal to or nested beneath root.
func isSubPath(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	// Reject paths that traverse above root with "..".
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// mcpToolExecutor adapts an MCP Client tool call into contract.ToolExecutor.
type mcpToolExecutor struct {
	client   *mcp.Client
	toolName string
}

// Execute forwards the tool invocation to the connected MCP client.
func (m *mcpToolExecutor) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	return m.client.CallTool(ctx, m.toolName, call.Input)
}

// httpToolExecutor invokes an HTTP-backed ToolRuntimeSpec endpoint using JSON POST.
type httpToolExecutor struct {
	url string
	hc  *http.Client
}

const (
	defaultHTTPToolTimeout = 30 * time.Second
	maxHTTPToolBodyBytes   = 4 << 20 // 4 MiB
)

// Execute posts ToolCallRequest.Input as JSON to the configured tool URL.
func (h *httpToolExecutor) Execute(ctx context.Context, call contract.ToolCallRequest) (contract.ToolCallResult, error) {
	targetURL := strings.TrimSpace(os.ExpandEnv(h.url))
	// Reject blank URLs after environment expansion before constructing a request.
	if targetURL == "" {
		return contract.ToolCallResult{}, fmt.Errorf("http tool %q url is empty", call.Name)
	}
	client := h.hc
	// Bound outbound HTTP tool calls with a default timeout when no client is injected.
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPToolTimeout}
	}
	body, err := json.Marshal(call.Input)
	if err != nil {
		return contract.ToolCallResult{}, fmt.Errorf("marshal http tool input: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	defer resp.Body.Close()
	// Bound response reads so an unbounded upstream body cannot exhaust memory.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPToolBodyBytes))
	if err != nil {
		return contract.ToolCallResult{}, fmt.Errorf("read http tool response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return contract.ToolCallResult{IsErr: true, Error: fmt.Sprintf("http %d: %s", resp.StatusCode, raw)}, nil
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		out = string(raw)
	}
	return contract.ToolCallResult{Output: out}, nil
}

// toolRunnable wraps a unit ToolExecutor as a single-step contract.Runnable for Graph nodes.
type toolRunnable struct {
	name string
	exec contract.ToolExecutor
}

// Run executes the unit tool and converts maps with state_delta or route into RunResult.
func (t *toolRunnable) Run(ctx context.Context, req contract.RunRequest, _ contract.EmitFunc) (contract.RunResult, error) {
	inputMap := buildUnitInputMap(req)
	res, err := t.exec.Execute(ctx, contract.ToolCallRequest{
		InvocationID: req.RunID,
		CallID:       req.RunID,
		SessionID:    req.SessionID,
		Name:         t.name,
		Input:        inputMap,
		Principal:    req.Principal,
	})
	if err != nil {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "unit_error", ErrorMessage: err.Error()}, err
	}
	if res.IsErr {
		return contract.RunResult{Status: contract.StatusFailed, ErrorCode: "unit_error", ErrorMessage: res.Error}, nil
	}
	return contract.RunResult{
		Status:     contract.StatusDone,
		Text:       fmt.Sprint(res.Output),
		Output:     res.Output,
		StateDelta: extractUnitStateDelta(res.Output),
	}, nil
}

// buildUnitInputMap preserves req.State alongside map or scalar inputs without mutating req.Input.
func buildUnitInputMap(req contract.RunRequest) map[string]any {
	rawMap, ok := req.Input.(map[string]any)
	// Wrap non-map inputs with both input and state keys.
	if !ok {
		return map[string]any{"input": req.Input, "state": req.State}
	}
	copied := make(map[string]any, len(rawMap)+1)
	for k, v := range rawMap {
		copied[k] = v
	}
	// Preserve caller state when the input map does not explicitly supply a state field.
	if _, hasState := copied["state"]; !hasState && req.State != nil {
		copied["state"] = req.State
	}
	return copied
}

// extractUnitStateDelta copies state_delta and optional route without mutating the tool output map.
func extractUnitStateDelta(output any) map[string]any {
	delta := map[string]any{}
	m, ok := output.(map[string]any)
	// Return empty delta when tool output is not an object map.
	if !ok {
		return delta
	}
	if sd, ok := m["state_delta"].(map[string]any); ok {
		for k, v := range sd {
			delta[k] = v
		}
	}
	// Copy route into the cloned delta so res.Output["state_delta"] stays unmutated.
	if r, ok := m["route"].(string); ok && r != "" {
		delta["route"] = r
	}
	return delta
}

// Resume returns an error since stateless unit tools do not suspend mid-call.
func (t *toolRunnable) Resume(_ context.Context, _ contract.ResumeRequest, _ contract.EmitFunc) (contract.RunResult, error) {
	return contract.RunResult{}, fmt.Errorf("unit tool %q does not support resume", t.name)
}
