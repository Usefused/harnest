// Native Go folder authoring builders (tools/*.go, tasks/*.go, cron/*.go, lifecycle/*.go) and Ctx type aliases for Harnest by Fused.
package harnest

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

// Ctx carries per-call identity, deadlines, sandboxes, task deferral, approvals, state, and UI events for Go tools, tasks, crons, and hooks.
type Ctx = unit.Ctx

// TaskRequest binds an invocation without enqueueing it.
type TaskRequest = unit.TaskRequest

// TaskHandle can be used directly as a CronRequest target.
type TaskHandle = unit.TaskHandle

// CronRequest describes a session-scoped schedule created from a tool via Ctx.CronCreate.
type CronRequest = unit.CronRequest

// ToolContext aliases Ctx to mirror Python's harnest.ToolContext naming.
type ToolContext = unit.Ctx

// Resumption carries human approval decisions delivered to OnResume tool handlers.
type Resumption = unit.Resumption

// Sandbox executes isolated code in a named agent sandbox profile.
type Sandbox = unit.Sandbox

// SandboxFile represents an input or output file exchanged with a Sandbox run.
type SandboxFile = unit.SandboxFile

// Retryable marks err as a transient failure eligible for task or cron retry backoff.
func Retryable(err error) error {
	return unit.Retryable(err)
}

// RetryableError aliases Retryable so folder unit authors never need to import sdk/go/unit.
func RetryableError(err error) error {
	return unit.Retryable(err)
}

// NonRetryable marks err as a permanent failure that will not be retried automatically.
func NonRetryable(err error) error {
	// Preserve nil errors without wrapping.
	if err == nil {
		return nil
	}
	// Strip any inner retryable marker so unit protocol reporting treats the failure as permanent.
	if unit.IsRetryable(err) {
		return errors.New(err.Error())
	}
	return err
}

// IsRetryable reports whether err (or a wrapped cause) was marked transient via Retryable.
func IsRetryable(err error) bool {
	return unit.IsRetryable(err)
}

// NewTool declares a folder-discovered Go tool (`tools/<name>.go`) whose name and fallback description come from the file and doc comment.
func NewTool[In any](fn func(*Ctx, In) (any, error)) *ToolDef {
	var wrapped *unit.Definition
	// Construct a backing unit handler when a non-nil callback is supplied.
	if fn != nil {
		wrapped = unit.Tool(func(ctx *unit.Ctx, in dynamicUnitInput[In]) (any, error) {
			return fn(ctx, in.value)
		})
	}
	return &ToolDef{
		inputSchema: SchemaFor[In](),
		unitDef:     wrapped,
	}
}

// NewClientTool declares a folder-discovered schema-only client/browser tool (`tools/<name>.go`).
func NewClientTool[In any]() *ToolDef {
	return &ToolDef{
		inputSchema: SchemaFor[In](),
		clientTool:  true,
	}
}

// NewPrivateInput declares a folder-discovered client-collected private input tool (`tools/<name>.go`).
func NewPrivateInput[In any]() *ToolDef {
	return NewClientTool[In]().PrivateInput()
}

// WithDescription sets explicit model-visible documentation on a ToolDef, overriding any doc comment.
func (t *ToolDef) WithDescription(desc string) *ToolDef {
	// Guard against nil receivers in fluent chains.
	if t == nil {
		return nil
	}
	t.description = desc
	// Sync explicit description onto the backing unit definition when present.
	if t.unitDef != nil && strings.TrimSpace(desc) != "" {
		t.unitDef.Description(desc)
	}
	return t
}

// NewTask declares a folder-discovered queued background task (`tasks/<name>.go`).
func NewTask[In any](fn func(*Ctx, In) (any, error)) *TaskDef {
	var wrapped *unit.Definition
	// Construct a backing unit task handler when a non-nil callback is supplied.
	if fn != nil {
		wrapped = unit.Task(func(ctx *unit.Ctx, in dynamicUnitInput[In]) (any, error) {
			return fn(ctx, in.value)
		})
	}
	return &TaskDef{
		inputSchema: SchemaFor[In](),
		queue:       "default",
		maxRetries:  3,
		unitDef:     wrapped,
	}
}

// Description sets explicit operator-facing documentation on a TaskDef.
func (t *TaskDef) Description(desc string) *TaskDef {
	// Guard against nil receivers in fluent chains.
	if t == nil {
		return nil
	}
	t.description = desc
	// Sync explicit description onto the backing unit definition when present.
	if t.unitDef != nil && strings.TrimSpace(desc) != "" {
		t.unitDef.Description(desc)
	}
	return t
}

// NewCron declares a folder-discovered scheduled UTC cron job (`cron/<name>.go`).
func NewCron(schedule string, fn func(*Ctx) (any, error)) *CronDef {
	var wrapped *unit.Definition
	// Construct a backing inline cron unit when a non-nil callback is supplied.
	if fn != nil {
		wrapped = unit.Cron(schedule, fn)
	}
	return &CronDef{
		schedule:   strings.TrimSpace(schedule),
		queue:      "default",
		maxRetries: 3,
		unitDef:    wrapped,
	}
}

// NewCronTask declares a folder-discovered scheduled UTC cron job (`cron/<name>.go`) targeting a named Task.
func NewCronTask(schedule, taskName string) *CronDef {
	return &CronDef{
		schedule:   strings.TrimSpace(schedule),
		taskName:   strings.TrimSpace(taskName),
		queue:      "default",
		maxRetries: 3,
	}
}

// NewDynamicCronTask allows tools to schedule a registered task under this target.
func NewDynamicCronTask(taskName string) *CronDef {
	return &CronDef{dynamic: true, taskName: strings.TrimSpace(taskName)}
}

// NewAgentTurnCron allows tools to schedule a future prompt in the originating session.
func NewAgentTurnCron() *CronDef {
	return &CronDef{dynamic: true, agentTurn: true}
}

// HookUnitDef declares a private host-invoked hook unit (`lifecycle/<name>.go`).
type HookUnitDef struct {
	name        string
	description string
	timeout     time.Duration
	unitDef     *unit.Definition
}

// NewHook declares a folder-discovered private hook unit accepting typed input In.
func NewHook[In any](fn func(*Ctx, In) (any, error)) *HookUnitDef {
	var wrapped *unit.Definition
	// Construct a backing hook unit when a non-nil callback is supplied.
	if fn != nil {
		wrapped = unit.Hook(func(ctx *unit.Ctx, in dynamicUnitInput[In]) (any, error) {
			return fn(ctx, in.value)
		})
	}
	return &HookUnitDef{unitDef: wrapped}
}

// NewHookFunc declares a folder-discovered private hook unit taking no input payload.
func NewHookFunc(fn func(*Ctx) (any, error)) *HookUnitDef {
	var wrapped *unit.Definition
	// Construct a backing no-input hook unit when a non-nil callback is supplied.
	if fn != nil {
		wrapped = unit.HookFunc(fn)
	}
	return &HookUnitDef{unitDef: wrapped}
}

// Description sets explicit documentation on a HookUnitDef.
func (h *HookUnitDef) Description(desc string) *HookUnitDef {
	// Guard against nil receivers in fluent chains.
	if h == nil {
		return nil
	}
	h.description = desc
	// Sync explicit description onto the backing unit definition when present.
	if h.unitDef != nil && strings.TrimSpace(desc) != "" {
		h.unitDef.Description(desc)
	}
	return h
}

// Timeout bounds a single execution of this private hook unit.
func (h *HookUnitDef) Timeout(d time.Duration) *HookUnitDef {
	// Ignore nil receivers or non-positive durations safely.
	if h == nil || d <= 0 {
		return h
	}
	h.timeout = d
	// Sync timeout onto the backing unit definition when present.
	if h.unitDef != nil {
		h.unitDef.Timeout(d)
	}
	return h
}

// unitRegistration wraps the hook's backing unit.Definition as a named unit.Registration.
func (h *HookUnitDef) unitRegistration() (unit.Registration, bool) {
	// Skip hooks missing a backing handler.
	if h == nil || h.unitDef == nil {
		return unit.Registration{}, false
	}
	return unit.Named(h.name, h.unitDef).WithDoc(nonEmptyText(h.description, h.name)), true
}

// SandboxDef declares a folder-discovered isolated sandbox profile (`sandbox/<name>.go`).
type SandboxDef struct {
	cfg SandboxConfig
}

// NewSandbox declares a folder-discovered sandbox profile (`sandbox/<name>.go`) from cfg.
func NewSandbox(cfg SandboxConfig) *SandboxDef {
	normalized := cfg
	// Default omitted sandbox provider to "docker" when an image is set, otherwise "local".
	if strings.TrimSpace(normalized.Provider) == "" {
		if strings.TrimSpace(normalized.Image) != "" {
			normalized.Provider = "docker"
		} else {
			normalized.Provider = "local"
		}
	}
	return &SandboxDef{cfg: normalized}
}

// DockerSandbox declares a folder-discovered Docker sandbox profile (`sandbox/<name>.go`) using image.
func DockerSandbox(image string) *SandboxDef {
	return NewSandbox(SandboxConfig{
		Provider: "docker",
		Image:    strings.TrimSpace(image),
	})
}

// Language sets the execution runtime language (e.g. "python", "bash", "node") on a SandboxDef.
func (s *SandboxDef) Language(lang string) *SandboxDef {
	// Guard against nil receivers in fluent chains.
	if s == nil {
		return nil
	}
	s.cfg.Language = strings.TrimSpace(lang)
	return s
}

// NetworkNone disables all outbound network access inside the sandbox container.
func (s *SandboxDef) NetworkNone() *SandboxDef {
	// Guard against nil receivers in fluent chains.
	if s == nil {
		return nil
	}
	s.cfg.Network = &SandboxNetworkPolicy{Mode: "none"}
	return s
}

// NetworkAllowlist restricts outbound sandbox network access to the specified hosts.
func (s *SandboxDef) NetworkAllowlist(hosts ...string) *SandboxDef {
	// Guard against nil receivers in fluent chains.
	if s == nil {
		return nil
	}
	s.cfg.Network = &SandboxNetworkPolicy{
		Mode:         "allowlist",
		AllowedHosts: appendUniqueNonEmpty(nil, hosts...),
	}
	return s
}

// TimeoutSeconds sets the maximum per-run execution timeout in seconds on a SandboxDef.
func (s *SandboxDef) TimeoutSeconds(seconds int) *SandboxDef {
	// Ignore nil receivers or non-positive durations safely.
	if s == nil || seconds <= 0 {
		return s
	}
	s.cfg.TimeoutSeconds = seconds
	return s
}

// MaxOutputBytes caps captured stdout/stderr bytes per sandbox run.
func (s *SandboxDef) MaxOutputBytes(maxBytes int64) *SandboxDef {
	// Ignore nil receivers or non-positive byte limits safely.
	if s == nil || maxBytes <= 0 {
		return s
	}
	s.cfg.MaxOutputBytes = maxBytes
	return s
}

// NewMCP declares a folder-discovered MCP client connection (`mcp/<name>.go`) whose name comes from the filename stem.
func NewMCP(cfg MCPConfig) *MCPServer {
	normalized := cfg
	// Infer transport automatically when omitted so Command-based stdio and URL-based HTTP stay ergonomic.
	if strings.TrimSpace(normalized.Transport) == "" {
		if len(normalized.Command) > 0 {
			normalized.Transport = "stdio"
		} else {
			normalized.Transport = "streamable_http"
		}
	}
	return &MCPServer{cfg: normalized}
}

// MustBindFolderUnit binds a discovered folder Go unit onto DefaultRegistry and panics on invalid declarations.
func MustBindFolderUnit(agentID, kind, name, doc string, def any) {
	// Fail fast during generated init() startup when a folder unit declaration is malformed.
	if err := DefaultRegistry().BindFolderUnit(agentID, kind, name, doc, def); err != nil {
		panic(err)
	}
}

// BindFolderUnit binds a discovered native folder Go unit (*ToolDef, *TaskDef, *CronDef, *HookUnitDef, *SandboxDef, or *MCPServer) onto r.
func (r *Registry) BindFolderUnit(agentID, kind, name, doc string, def any) error {
	// Reject nil registries or empty unit names.
	if r == nil || strings.TrimSpace(name) == "" {
		return fmt.Errorf("harnest: invalid folder unit binding %q", name)
	}
	// Dispatch native Go folder definitions by their concrete authoring builder type.
	switch v := def.(type) {
	case *ToolDef:
		return r.bindFolderTool(agentID, kind, name, doc, v)
	case *TaskDef:
		return r.bindFolderTask(kind, name, doc, v)
	case *CronDef:
		return r.bindFolderCron(kind, name, doc, v)
	case *HookUnitDef:
		return r.bindFolderHook(kind, name, doc, v)
	case *SandboxDef:
		return r.bindFolderSandbox(agentID, kind, name, v)
	case *MCPServer:
		return r.bindFolderMCP(kind, name, v)
	default:
		return fmt.Errorf("harnest: %s %q has unsupported Go unit type %T", kind, name, def)
	}
}

// resolveFolderUnitDesc selects explicit description, doc comment, or unit name and syncs server-backed units.
func resolveFolderUnitDesc(explicit, doc, name string, u *unit.Definition) string {
	desc := nonEmptyText(explicit, nonEmptyText(doc, name))
	// Ensure server-backed unit definitions carry a non-empty description for describe checks.
	if u != nil {
		u.Description(desc)
	}
	return desc
}

// bindFolderTool validates kind=="tool", populates name/description, registers t, and records folder attachment.
func (r *Registry) bindFolderTool(agentID, kind, name, doc string, t *ToolDef) error {
	// Prevent tasks/crons/hooks from registering *ToolDef under the wrong folder.
	if kind != "tool" || t == nil {
		return fmt.Errorf("harnest: tools/%s.go must declare a tool (got %s)", name, kind)
	}
	key := r.chooseFolderToolKey(agentID, name)
	t.name = key
	t.description = resolveFolderUnitDesc(t.description, doc, name, t.unitDef)
	r.RegisterTool(t)
	r.recordFolderToolAttachment(agentID, key)
	return nil
}

// chooseFolderToolKey disambiguates subagent folder tools when a root tool already uses the same name.
func (r *Registry) chooseFolderToolKey(agentID, name string) string {
	trimmedAgent := strings.TrimSpace(agentID)
	trimmedName := strings.TrimSpace(name)
	// Root-level tools always keep their exact stem name.
	if trimmedAgent == "" {
		return trimmedName
	}
	r.mu.RLock()
	_, exists := r.tools[trimmedName]
	r.mu.RUnlock()
	// Prefix subagent tool key only when it collides with an existing tool registration.
	if exists {
		return trimmedAgent + "_" + trimmedName
	}
	return trimmedName
}

// recordFolderToolAttachment remembers folder-discovered tools for root or subagent attachment during IR synthesis.
func (r *Registry) recordFolderToolAttachment(agentID, toolKey string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	trimmedAgent := strings.TrimSpace(agentID)
	// Track root folder tools separately from subagent-scoped folder tools.
	if trimmedAgent == "" {
		r.folderTools = appendUniqueNonEmpty(r.folderTools, toolKey)
		return
	}
	// Allocate subagent attachment map lazily on first subagent tool binding.
	if r.subagentTools == nil {
		r.subagentTools = make(map[string][]string)
	}
	r.subagentTools[trimmedAgent] = appendUniqueNonEmpty(r.subagentTools[trimmedAgent], toolKey)
}

// bindFolderTask validates kind=="task", populates name/description, and registers t.
func (r *Registry) bindFolderTask(kind, name, doc string, t *TaskDef) error {
	// Reject non-task folder declarations.
	if kind != "task" || t == nil {
		return fmt.Errorf("harnest: tasks/%s.go must declare a task (got %s)", name, kind)
	}
	t.name = strings.TrimSpace(name)
	t.description = resolveFolderUnitDesc(t.description, doc, name, t.unitDef)
	r.RegisterTask(t)
	return nil
}

// bindFolderCron validates kind=="cron", populates name/description, and registers c.
func (r *Registry) bindFolderCron(kind, name, doc string, c *CronDef) error {
	// Reject non-cron folder declarations.
	if kind != "cron" || c == nil {
		return fmt.Errorf("harnest: cron/%s.go must declare a cron schedule (got %s)", name, kind)
	}
	c.name = strings.TrimSpace(name)
	c.description = resolveFolderUnitDesc(c.description, doc, name, c.unitDef)
	r.RegisterCron(c)
	return nil
}

// bindFolderHook validates kind=="hook", populates name/description, and registers h.
func (r *Registry) bindFolderHook(kind, name, doc string, h *HookUnitDef) error {
	// Reject non-hook folder declarations.
	if kind != "hook" || h == nil {
		return fmt.Errorf("harnest: lifecycle/%s.go must declare a hook (got %s)", name, kind)
	}
	h.name = strings.TrimSpace(name)
	h.description = resolveFolderUnitDesc(h.description, doc, name, h.unitDef)
	r.RegisterHookUnit(h)
	return nil
}

// bindFolderSandbox validates kind=="sandbox", populates cfg.Name from the filename stem, and scopes attachment to root or agentID.
func (r *Registry) bindFolderSandbox(agentID, kind, name string, s *SandboxDef) error {
	// Reject non-sandbox folder declarations.
	if kind != "sandbox" || s == nil {
		return fmt.Errorf("harnest: sandbox/%s.go must declare a sandbox (got %s)", name, kind)
	}
	trimmed := strings.TrimSpace(name)
	s.cfg.Name = trimmed
	r.RegisterSandbox(s.cfg)
	r.mu.Lock()
	defer r.mu.Unlock()
	trimmedAgent := strings.TrimSpace(agentID)
	// Keep subagent-local sandboxes scoped to that subagent so they never leak onto the root agent.
	if trimmedAgent == "" {
		r.folderSandboxes = appendUniqueNonEmpty(r.folderSandboxes, trimmed)
		return nil
	}
	if r.subagentSandboxes == nil {
		r.subagentSandboxes = make(map[string][]string)
	}
	r.subagentSandboxes[trimmedAgent] = appendUniqueNonEmpty(r.subagentSandboxes[trimmedAgent], trimmed)
	return nil
}

// bindFolderMCP validates kind=="mcp", populates s.name from the filename stem, and registers s.
func (r *Registry) bindFolderMCP(kind, name string, s *MCPServer) error {
	// Reject non-MCP folder declarations.
	if kind != "mcp" || s == nil {
		return fmt.Errorf("harnest: mcp/%s.go must declare an MCP server (got %s)", name, kind)
	}
	trimmed := strings.TrimSpace(name)
	s.name = trimmed
	r.RegisterMCPServer(s)
	r.mu.Lock()
	r.folderMCP = appendUniqueNonEmpty(r.folderMCP, trimmed)
	r.mu.Unlock()
	return nil
}

// RegisterHookUnit records a private HookUnitDef in the registry for IR emission and execution.
func (r *Registry) RegisterHookUnit(h *HookUnitDef) {
	// Ignore nil registries, nil hooks, or unnamed placeholders.
	if r == nil || h == nil || h.name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Allocate hookUnits map lazily on first registration.
	if r.hookUnits == nil {
		r.hookUnits = make(map[string]*HookUnitDef)
	}
	r.hookUnits[h.name] = h
}

// UnitRunnable marks named Go unit definitions (*ToolDef, *TaskDef, *CronDef, *HookUnitDef)
// that can be served by a standalone stdio worker binary via RunUnits.
type UnitRunnable interface {
	unitRegistration() (unit.Registration, bool)
}

// RunUnits serves the supplied named tools, tasks, crons, or hooks over the Harnest stdio unit protocol.
func RunUnits(units ...UnitRunnable) {
	regs := make([]unit.Registration, 0, len(units))
	for _, item := range units {
		// Skip nil or schema-only entries that have no server handler.
		if item == nil {
			continue
		}
		if reg, ok := item.unitRegistration(); ok {
			regs = append(regs, reg)
		}
	}
	unit.Run(regs...)
}
