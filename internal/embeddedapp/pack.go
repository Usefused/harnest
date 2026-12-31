// Attaches a compiled company CLI Pack (instructions, tools, rules, and lifecycle hooks) to live embedded runtimes.
package embeddedapp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/packbinary"
	"harnest.dev/harnest/internal/rules"
)

const maxPackSidecarLineBytes = 16 << 20

// PackAttachment holds a live company CLI sidecar connection and the original Pack metadata to merge into an embedded agent.
type PackAttachment struct {
	Name              string
	Version           string
	Command           string
	Instructions      string
	Tools             []contract.ToolSchema
	HoldsAnswers      bool
	Rules             *agentir.RulesSpec
	ToolOptions       map[string]*agentir.ToolOptionsSpec
	ToolOutputSchemas map[string]map[string]any
	baseDir           string
	client            *packRPCClient
}

// packHelloReply decodes the pack section of a `sidecar.hello` response from a company CLI.
type packHelloReply struct {
	Pack *struct {
		Name         string                `json:"name"`
		Version      string                `json:"version"`
		Command      string                `json:"command"`
		Instructions string                `json:"instructions"`
		Tools        []contract.ToolSchema `json:"tools"`
		HoldsAnswers bool                  `json:"holds_answers"`
	} `json:"pack"`
}

// packPolicyReply mirrors SidecarProtocol PolicyReply returned by `policy.*` operations.
type packPolicyReply struct {
	Decision         string   `json:"decision"`
	Reason           string   `json:"reason,omitempty"`
	OnDeny           string   `json:"on_deny,omitempty"`
	ApprovalPrompt   string   `json:"approval_prompt,omitempty"`
	Input            any      `json:"input,omitempty"`
	Output           any      `json:"output,omitempty"`
	ModelOverride    string   `json:"model_override,omitempty"`
	HideTools        []string `json:"hide_tools,omitempty"`
	AllowedTools     []string `json:"allowed_tools"`
	SystemDirectives []string `json:"system_directives,omitempty"`
}

// OpenPack validates packRef as a company CLI, reads its embedded original IR rules, and starts `<pack> sidecar`.
func OpenPack(ctx context.Context, packRef, baseDir string) (*PackAttachment, error) {
	binaryPath, err := resolvePackBinary(packRef)
	if err != nil {
		return nil, err
	}
	origDoc, err := readPackOriginalIR(binaryPath)
	if err != nil {
		return nil, err
	}
	workDir := strings.TrimSpace(baseDir)
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	client, err := startPackRPCClient(binaryPath, workDir)
	if err != nil {
		return nil, err
	}
	att, err := initPackAttachment(ctx, client, binaryPath, workDir, origDoc)
	// Always stop the spawned company CLI subprocess when handshake initialization fails.
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	return att, nil
}

// resolvePackBinary locates a company CLI by explicit filesystem path or PATH lookup.
func resolvePackBinary(packRef string) (string, error) {
	trimmed := strings.TrimSpace(packRef)
	// Reject blank pack references before probing PATH or the filesystem.
	if trimmed == "" {
		return "", fmt.Errorf("pack must name a company CLI executable")
	}
	if strings.ContainsAny(trimmed, `/\`) || strings.HasPrefix(trimmed, ".") {
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			return "", fmt.Errorf("resolve pack %q: %w", trimmed, err)
		}
		info, err := os.Stat(abs)
		// Require an existing regular executable file for explicit pack paths.
		if err != nil || info.IsDir() {
			return "", fmt.Errorf("company CLI %q was not found", trimmed)
		}
		return abs, nil
	}
	found, err := exec.LookPath(trimmed)
	if err != nil {
		return "", fmt.Errorf("company CLI %q was not found on PATH", trimmed)
	}
	return found, nil
}

// readPackOriginalIR validates that binaryPath carries an embedded Pack and decodes its original-ir.json.
func readPackOriginalIR(binaryPath string) (*agentir.Document, error) {
	cacheRoot, err := os.UserCacheDir()
	// Fall back to os.TempDir when a minimal environment omits user cache directories.
	if err != nil || strings.TrimSpace(cacheRoot) == "" {
		cacheRoot = os.TempDir()
	}
	loaded, err := packbinary.Materialize(binaryPath, cacheRoot)
	if err != nil {
		return nil, fmt.Errorf("inspect company CLI %s: %w", binaryPath, err)
	}
	// Refuse standard harnest binaries that carry no stamped company Pack.
	if loaded == nil {
		return nil, fmt.Errorf("%s contains no pack; pass the company CLI built with `harnest compile`", binaryPath)
	}
	rawIR, err := loaded.OriginalIR()
	if err != nil {
		return nil, fmt.Errorf("read embedded original IR from %s: %w", binaryPath, err)
	}
	var doc agentir.Document
	if err := json.Unmarshal(rawIR, &doc); err != nil {
		return nil, fmt.Errorf("decode embedded original IR from %s: %w", binaryPath, err)
	}
	return &doc, nil
}

// initPackAttachment runs sidecar.hello on client and extracts Pack instructions, tools, and original tool options.
func initPackAttachment(ctx context.Context, client *packRPCClient, binaryPath, workDir string, origDoc *agentir.Document) (*PackAttachment, error) {
	raw, err := client.Call(ctx, "sidecar.hello", nil)
	if err != nil {
		return nil, fmt.Errorf("handshake with company CLI %s: %w", binaryPath, err)
	}
	var hello packHelloReply
	if err := json.Unmarshal(raw, &hello); err != nil {
		return nil, fmt.Errorf("decode sidecar.hello from %s: %w", binaryPath, err)
	}
	// Require the sidecar binary to advertise an active embedded Pack.
	if hello.Pack == nil {
		return nil, fmt.Errorf("%s contains no pack; pass the company CLI built with `harnest compile`", binaryPath)
	}
	optsByTool, schemasByTool := collectOriginalToolMeta(origDoc)
	return &PackAttachment{
		Name:              hello.Pack.Name,
		Version:           hello.Pack.Version,
		Command:           hello.Pack.Command,
		Instructions:      hello.Pack.Instructions,
		Tools:             hello.Pack.Tools,
		HoldsAnswers:      hello.Pack.HoldsAnswers,
		Rules:             origDoc.Runtime.Rules,
		ToolOptions:       optsByTool,
		ToolOutputSchemas: schemasByTool,
		baseDir:           workDir,
		client:            client,
	}, nil
}

// collectOriginalToolMeta indexes authored tool Options and OutputSchema from the Pack's original IR by tool name.
func collectOriginalToolMeta(origDoc *agentir.Document) (map[string]*agentir.ToolOptionsSpec, map[string]map[string]any) {
	optsMap := make(map[string]*agentir.ToolOptionsSpec)
	schemaMap := make(map[string]map[string]any)
	if origDoc == nil {
		return optsMap, schemaMap
	}
	for id, spec := range origDoc.Tools {
		name := strings.TrimSpace(spec.Name)
		if name == "" {
			name = id
		}
		if spec.Options != nil {
			cp := *spec.Options
			optsMap[name] = &cp
		}
		if len(spec.OutputSchema) > 0 {
			schemaMap[name] = spec.OutputSchema
		}
	}
	return optsMap, schemaMap
}

// Close shuts down the underlying company CLI sidecar subprocess.
func (p *PackAttachment) Close() error {
	// Guard against nil receivers or double-close calls.
	if p == nil || p.client == nil {
		return nil
	}
	return p.client.Close()
}

// HookExecutor returns the Pack's lifecycle hook executor that runs ahead of app hooks.
func (p *PackAttachment) HookExecutor() contract.HookExecutor {
	return &packHookExecutor{att: p}
}

// ApplyDoc merges Pack instructions, rules, and tool specs onto doc and binds Pack tool executors into toolDst.
func (p *PackAttachment) ApplyDoc(doc *agentir.Document, toolDst map[string]contract.ToolExecutor) error {
	// Reject graph roots because Pack instructions and tools attach to an agent root.
	if doc.Entrypoint.Kind != "agent" {
		return fmt.Errorf("pack %s requires an agent root, not a %s", p.Name, doc.Entrypoint.Kind)
	}
	if err := p.checkToolCollisions(doc); err != nil {
		return err
	}
	root, ok := doc.Agents[doc.Entrypoint.ID]
	if !ok {
		return fmt.Errorf("pack %s: root agent %q not found", p.Name, doc.Entrypoint.ID)
	}
	root.Instruction = p.prependInstructions(root.Instruction)
	if doc.Tools == nil {
		doc.Tools = make(map[string]agentir.ToolSpec)
	}
	p.attachPackTools(doc, &root, toolDst)
	doc.Agents[doc.Entrypoint.ID] = root
	if p.Rules != nil {
		doc.Runtime.Rules = p.Rules
	}
	return nil
}

// Apply configures both doc and opts (NativeGoTools, PackHooks, and Closers) to enforce this Pack on a live embedded runtime.
func (p *PackAttachment) Apply(doc *agentir.Document, opts *goruntime.BuildOptions) error {
	if opts.NativeGoTools == nil {
		opts.NativeGoTools = make(map[string]contract.ToolExecutor)
	}
	if err := p.ApplyDoc(doc, opts.NativeGoTools); err != nil {
		return err
	}
	opts.PackHooks = p.HookExecutor()
	opts.Closers = append(opts.Closers, p)
	return nil
}

// checkToolCollisions fails closed when the embedding app declares any tool sharing a name with a Pack tool.
func (p *PackAttachment) checkToolCollisions(doc *agentir.Document) error {
	packNames := make(map[string]bool, len(p.Tools))
	for _, t := range p.Tools {
		packNames[t.Name] = true
	}
	var clashes []string
	for id, spec := range doc.Tools {
		name := strings.TrimSpace(spec.Name)
		if name == "" {
			name = id
		}
		if packNames[name] {
			clashes = append(clashes, name)
		}
	}
	// Never allow an app tool to shadow a company Pack tool.
	if len(clashes) > 0 {
		sort.Strings(clashes)
		return fmt.Errorf("this app already has these tools: %s; rename them before attaching pack %s", strings.Join(clashes, ", "), p.Name)
	}
	return nil
}

// prependInstructions places Pack instructions ahead of the embedding app's root instructions.
func (p *PackAttachment) prependInstructions(existing *agentir.InstructionSpec) *agentir.InstructionSpec {
	packText := strings.TrimSpace(p.Instructions)
	if packText == "" {
		return existing
	}
	ownText := readExistingInstruction(existing, p.baseDir)
	combined := packText
	if ownText != "" {
		combined = packText + "\n\n" + ownText
	}
	return &agentir.InstructionSpec{Inline: &combined}
}

// readExistingInstruction returns inline or file-backed instruction text from spec when present.
func readExistingInstruction(spec *agentir.InstructionSpec, baseDir string) string {
	if spec == nil {
		return ""
	}
	if spec.Inline != nil {
		return strings.TrimSpace(*spec.Inline)
	}
	if spec.File != nil && strings.TrimSpace(*spec.File) != "" {
		target := strings.TrimSpace(*spec.File)
		if !filepath.IsAbs(target) && baseDir != "" {
			target = filepath.Join(baseDir, filepath.FromSlash(target))
		}
		if raw, err := os.ReadFile(target); err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	return ""
}

// attachPackTools registers each Pack tool into doc.Tools, root.Tools, and toolDst backed by `pack.call_tool`.
func (p *PackAttachment) attachPackTools(doc *agentir.Document, root *agentir.AgentSpec, toolDst map[string]contract.ToolExecutor) {
	for _, schema := range p.Tools {
		desc := schema.Description
		sym := schema.Name
		doc.Tools[schema.Name] = agentir.ToolSpec{
			Name:         schema.Name,
			Description:  &desc,
			InputSchema:  schema.InputSchema,
			OutputSchema: p.ToolOutputSchemas[schema.Name],
			Options:      p.ToolOptions[schema.Name],
			Runtime:      agentir.ToolRuntimeSpec{Kind: "native_go", Symbol: &sym},
		}
		if !slices.Contains(root.Tools, schema.Name) {
			root.Tools = append(root.Tools, schema.Name)
		}
		toolDst[schema.Name] = &packToolExecutor{client: p.client, name: schema.Name}
	}
}

// packToolExecutor executes one company Pack tool through `pack.tool_call` on the company CLI sidecar.
type packToolExecutor struct {
	client *packRPCClient
	name   string
}

// Execute forwards the tool invocation to the company CLI and returns its structured result or tool error.
func (e *packToolExecutor) Execute(ctx context.Context, req contract.ToolCallRequest) (contract.ToolCallResult, error) {
	raw, err := e.client.Call(ctx, "pack.tool_call", map[string]any{
		"name":       e.name,
		"args":       req.Input,
		"run_id":     req.InvocationID,
		"session_id": req.SessionID,
		"call_id":    req.CallID,
		"principal":  req.Principal,
	})
	if err != nil {
		return contract.ToolCallResult{IsErr: true, Error: err.Error()}, err
	}
	var reply struct {
		Output any    `json:"output"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return contract.ToolCallResult{IsErr: true, Error: err.Error()}, err
	}
	// Preserve recoverable tool failures as model-visible tool errors.
	if reply.Error != "" {
		return contract.ToolCallResult{IsErr: true, Error: reply.Error}, nil
	}
	return contract.ToolCallResult{Output: reply.Output}, nil
}

// packHookExecutor bridges runtime lifecycle phases to the company CLI's `policy.*` operations.
type packHookExecutor struct {
	att *PackAttachment
}

// HookCount reports 1 for PhaseAfterInvoke when the Pack's hooks inspect answers, keeping streaming fast otherwise.
func (h *packHookExecutor) HookCount(phase string) int {
	if h.att != nil && h.att.HoldsAnswers && phase == contract.PhaseAfterInvoke {
		return 1
	}
	return 0
}

// packPolicyOps maps runtime lifecycle phase names onto SidecarProtocol `policy.*` RPC method names.
var packPolicyOps = map[string]string{
	contract.PhaseBeforeInvoke: "policy.before_invoke",
	contract.PhaseAfterInvoke:  "policy.after_invoke",
	contract.PhaseOnError:      "policy.on_error",
	contract.PhaseBeforeModel:  "policy.before_model",
	contract.PhaseAfterModel:   "policy.after_model",
	contract.PhaseBeforeTool:   "policy.before_tool",
	contract.PhaseAfterTool:    "policy.after_tool",
	contract.PhaseOnToolError:  "policy.on_tool_error",
}

// RunPhase sends supported lifecycle phases to the company CLI and translates PolicyReply into contract.HookResponse.
func (h *packHookExecutor) RunPhase(ctx context.Context, req contract.HookRequest) (contract.HookResponse, error) {
	op, ok := packPolicyOps[req.Phase]
	// Ignore runtime-only phases (such as HTTP/session/feedback hooks) that the Pack policy protocol does not define.
	if !ok {
		return contract.HookResponse{}, nil
	}
	raw, err := h.att.client.Call(ctx, op, buildPackPolicyParams(req))
	if req.Phase == contract.PhaseAfterInvoke || req.Phase == contract.PhaseOnError {
		// Reset the company CLI's per-run token budget counter whenever a turn concludes.
		_, _ = h.att.client.Call(ctx, "pack.end_run", map[string]any{"run_id": req.InvocationID})
	}
	if err != nil {
		return contract.HookResponse{}, err
	}
	var reply packPolicyReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return contract.HookResponse{}, fmt.Errorf("decode %s reply: %w", op, err)
	}
	return translatePackPolicyReply(req.Phase, reply), nil
}

// buildPackPolicyParams builds a SidecarProtocol PolicyRequest map from a native runtime HookRequest.
func buildPackPolicyParams(req contract.HookRequest) map[string]any {
	params := map[string]any{
		"framework":  "harnest",
		"agent_name": req.AgentName,
		"run_id":     req.InvocationID,
		"session_id": req.SessionID,
		"call_id":    req.CallID,
		"principal":  req.Principal,
	}
	copyPolicyPayloadFields(params, req.Phase, req.Payload)
	return params
}

// copyPolicyPayloadFields copies phase-relevant payload fields from HookRequest into PolicyRequest params.
func copyPolicyPayloadFields(params map[string]any, phase string, payload map[string]any) {
	if len(payload) == 0 {
		return
	}
	for _, key := range []string{"input", "text", "tool", "provider", "model", "tools", "messages", "input_tokens", "output_tokens", "tool_calls", "error"} {
		if val, ok := payload[key]; ok {
			params[key] = val
		}
	}
	copyPolicyToolPayload(params, phase, payload)
}

// copyPolicyToolPayload maps tool arguments and tool results onto the SidecarProtocol args/result fields.
func copyPolicyToolPayload(params map[string]any, phase string, payload map[string]any) {
	if args, ok := payload["args"]; ok {
		params["args"] = args
	} else if in, ok := payload["input"]; ok && (phase == contract.PhaseBeforeTool || phase == contract.PhaseAfterTool) {
		params["args"] = in
	}
	if res, ok := payload["result"]; ok {
		params["result"] = res
	} else if out, ok := payload["output"]; ok && phase == contract.PhaseAfterTool {
		params["result"] = out
	}
}

// translatePackPolicyReply converts a SidecarProtocol PolicyReply into a native loop HookResponse.
func translatePackPolicyReply(phase string, reply packPolicyReply) contract.HookResponse {
	// Propagate explicit policy denials with on_deny metadata so loop.Agent enforces tell_model vs end_run.
	if reply.Decision == rules.DecisionDeny {
		reason := strings.TrimSpace(reply.Reason)
		if reason == "" {
			reason = "denied by company pack"
		}
		out := contract.HookResponse{Error: reason}
		if reply.OnDeny != "" {
			out.Payload = map[string]any{"on_deny": reply.OnDeny}
		}
		return out
	}
	resp := contract.HookResponse{
		RewrittenInput:   reply.Input,
		ModelOverride:    reply.ModelOverride,
		HideTools:        reply.HideTools,
		AllowedTools:     reply.AllowedTools,
		SystemDirectives: reply.SystemDirectives,
	}
	applyPackPolicyOutput(phase, reply.Output, &resp)
	return resp
}

// applyPackPolicyOutput maps reply.Output to ShortCircuitText/FinishResult on before-phases and RewrittenOutput on after-phases.
func applyPackPolicyOutput(phase string, output any, resp *contract.HookResponse) {
	if output == nil {
		return
	}
	// Before-step outputs short-circuit execution instead of rewriting a completed output.
	if phase == contract.PhaseBeforeInvoke || phase == contract.PhaseBeforeModel || phase == contract.PhaseBeforeTool {
		if text, ok := output.(string); ok {
			resp.ShortCircuitText = &text
		} else {
			resp.FinishResult = output
		}
		return
	}
	resp.RewrittenOutput = output
}

// packRPCClient manages a stdio JSON-RPC connection to a `<company-cli> sidecar` child process.
type packRPCClient struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	reader   *bufio.Reader
	mu       sync.Mutex
	nextID   atomic.Int64
	closed   bool
	closeErr error
}

// startPackRPCClient spawns `<binaryPath> sidecar --cwd <workDir>` with stdio pipes.
func startPackRPCClient(binaryPath, workDir string) (*packRPCClient, error) {
	cmd := exec.Command(binaryPath, "sidecar", "--cwd", workDir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open pack sidecar stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("open pack sidecar stdout: %w", err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start company CLI %s sidecar: %w", binaryPath, err)
	}
	return &packRPCClient{
		cmd:    cmd,
		stdin:  stdin,
		reader: bufio.NewReaderSize(stdout, 64*1024),
	}, nil
}

// Call executes one synchronous JSON-RPC request/response round-trip against the company CLI sidecar.
func (c *packRPCClient) Call(ctx context.Context, op string, params any) (json.RawMessage, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.New("company CLI pack sidecar is closed")
	}
	id := strconv.FormatInt(c.nextID.Add(1), 10)
	if err := c.writeRequestLocked(id, op, params); err != nil {
		return nil, err
	}
	return c.readReplyLocked(id)
}

// writeRequestLocked encodes and flushes one newline-delimited SidecarProtocol envelope while holding c.mu.
func (c *packRPCClient) writeRequestLocked(id, op string, params any) error {
	env := map[string]any{"v": 1, "id": id, "op": op}
	if params != nil {
		env["params"] = params
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = c.stdin.Write(raw)
	return err
}

// readReplyLocked reads lines from the sidecar until the response matching id arrives while holding c.mu.
func (c *packRPCClient) readReplyLocked(wantID string) (json.RawMessage, error) {
	for {
		line, err := readBoundedLine(c.reader, maxPackSidecarLineBytes)
		if err != nil {
			return nil, fmt.Errorf("read company CLI sidecar reply: %w", err)
		}
		var env struct {
			ID     string          `json:"id"`
			Event  string          `json:"event"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(line, &env); err != nil {
			return nil, fmt.Errorf("decode company CLI sidecar frame: %w", err)
		}
		// Skip asynchronous event frames when waiting for a direct RPC reply.
		if env.Event != "" || env.ID != wantID {
			continue
		}
		if env.Error != nil {
			return nil, errors.New(env.Error.Message)
		}
		return env.Result, nil
	}
}

// readBoundedLine reads one newline-delimited line up to maxBytes to prevent unbounded memory allocation.
func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		buf = append(buf, chunk...)
		if len(buf) > maxBytes {
			return nil, fmt.Errorf("pack sidecar frame exceeds %d bytes", maxBytes)
		}
		if !isPrefix {
			return buf, nil
		}
	}
}

// Close closes the sidecar stdin pipe and waits for the child process to exit cleanly.
func (c *packRPCClient) Close() error {
	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		return err
	}
	c.closed = true
	_ = c.stdin.Close()
	c.mu.Unlock()
	if c.cmd != nil && c.cmd.Process != nil {
		err := c.cmd.Wait()
		// Ignore normal pipe-closed exit errors during explicit teardown.
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			c.closeErr = err
		}
	}
	return c.closeErr
}
