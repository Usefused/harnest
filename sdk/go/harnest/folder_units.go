// Native Go folder authoring builders (tools/*.go, tasks/*.go, cron/*.go, hooks/*.go) and Ctx type aliases for Harnest by Fused.
package harnest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/usefused/harnest/sdk/go/unit"
)

// Ctx carries per-call identity, deadlines, sandboxes, task deferral, approvals, state, and UI events for Go tools, tasks, crons, and hooks.
type Ctx = unit.Ctx

// ToolContext aliases Ctx to mirror Python's harnest.ToolContext naming.
type ToolContext = unit.Ctx

// Resumption carries human approval decisions delivered to OnResume tool handlers.
type Resumption = unit.Resumption

// Sandbox executes isolated code in a named agent sandbox profile.
type Sandbox = unit.Sandbox

// SandboxFile represents an input or output file exchanged with a Sandbox run.
type SandboxFile = unit.SandboxFile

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

// HookUnitDef declares a private host-invoked hook unit (`hooks/<name>.go`).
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

// MustBindFolderUnit binds a discovered folder Go unit onto DefaultRegistry and panics on invalid declarations.
func MustBindFolderUnit(agentID, kind, name, doc string, def any) {
	// Fail fast during generated init() startup when a folder unit declaration is malformed.
	if err := DefaultRegistry().BindFolderUnit(agentID, kind, name, doc, def); err != nil {
		panic(err)
	}
}

// BindFolderUnit binds a discovered folder Go unit (*ToolDef, *TaskDef, *CronDef, *HookUnitDef, or *unit.Definition) onto r.
func (r *Registry) BindFolderUnit(agentID, kind, name, doc string, def any) error {
	// Reject nil registries or empty unit names.
	if r == nil || strings.TrimSpace(name) == "" {
		return fmt.Errorf("harnest: invalid folder unit binding %q", name)
	}
	switch v := def.(type) {
	case *ToolDef:
		return r.bindFolderTool(agentID, kind, name, doc, v)
	case *TaskDef:
		return r.bindFolderTask(kind, name, doc, v)
	case *CronDef:
		return r.bindFolderCron(kind, name, doc, v)
	case *HookUnitDef:
		return r.bindFolderHook(kind, name, doc, v)
	case *unit.Definition:
		return r.bindLegacyUnitDefinition(agentID, kind, name, doc, v)
	default:
		return fmt.Errorf("harnest: %s %q has unsupported Go unit type %T", kind, name, def)
	}
}

// bindFolderTool validates kind=="tool", populates name/description, registers t, and records folder attachment.
func (r *Registry) bindFolderTool(agentID, kind, name, doc string, t *ToolDef) error {
	// Prevent tasks/crons/hooks from registering *ToolDef under the wrong folder.
	if kind != "tool" || t == nil {
		return fmt.Errorf("harnest: tools/%s.go must declare a tool (got %s)", name, kind)
	}
	key := r.chooseFolderToolKey(agentID, name)
	t.name = key
	t.description = nonEmptyText(t.description, nonEmptyText(doc, name))
	// Ensure the underlying unit definition carries a non-empty description for describe checks.
	if t.unitDef != nil {
		t.unitDef.Description(t.description)
	}
	r.RegisterTool(t)
	r.recordFolderToolAttachment(agentID, key)
	return nil
}

// chooseFolderToolKey disambiguates subagent folder tools when a root tool already uses the same name.
func (r *Registry) chooseFolderToolKey(agentID, name string) string {
	trimmedAgent := strings.TrimSpace(agentID)
	// Root-level tools always keep their exact stem name.
	if trimmedAgent == "" {
		return strings.TrimSpace(name)
	}
	r.mu.RLock()
	_, exists := r.tools[strings.TrimSpace(name)]
	r.mu.RUnlock()
	// Prefix subagent tool key only when it collides with an existing tool registration.
	if exists {
		return trimmedAgent + "_" + strings.TrimSpace(name)
	}
	return strings.TrimSpace(name)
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
	t.description = nonEmptyText(t.description, nonEmptyText(doc, name))
	// Ensure backing unit carries non-empty description.
	if t.unitDef != nil {
		t.unitDef.Description(t.description)
	}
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
	c.description = nonEmptyText(c.description, nonEmptyText(doc, name))
	// Sync description onto inline cron unit definitions.
	if c.unitDef != nil {
		c.unitDef.Description(c.description)
	}
	r.RegisterCron(c)
	return nil
}

// bindFolderHook validates kind=="hook", populates name/description, and registers h.
func (r *Registry) bindFolderHook(kind, name, doc string, h *HookUnitDef) error {
	// Reject non-hook folder declarations.
	if kind != "hook" || h == nil {
		return fmt.Errorf("harnest: hooks/%s.go must declare a hook (got %s)", name, kind)
	}
	h.name = strings.TrimSpace(name)
	h.description = nonEmptyText(h.description, nonEmptyText(doc, name))
	// Sync description onto backing hook unit definitions.
	if h.unitDef != nil {
		h.unitDef.Description(h.description)
	}
	r.RegisterHookUnit(h)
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
	if r.hookUnits == nil {
		r.hookUnits = make(map[string]*HookUnitDef)
	}
	r.hookUnits[h.name] = h
}

type describedLegacyUnit struct {
	Name        string         `json:"name"`
	Kind        string         `json:"kind"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
	Options     struct {
		Approval                 string `json:"approval"`
		OnDeny                   string `json:"on_deny"`
		Durable                  bool   `json:"durable"`
		TimeoutSeconds           int    `json:"timeout_seconds"`
		ClientTool               bool   `json:"client_tool"`
		Permission               string `json:"permission"`
		PrivateInput             bool   `json:"private_input"`
		ApprovalTimeoutSeconds   int    `json:"approval_timeout_seconds"`
		ClientToolTimeoutSeconds int    `json:"client_tool_timeout_seconds"`
		Queue                    string `json:"queue"`
		MaxRetries               int    `json:"max_retries"`
		Schedule                 string `json:"schedule"`
	} `json:"options"`
}

// inspectLegacyUnitDefinition runs an in-memory unit.Serve describe call to extract metadata and validate def.
func inspectLegacyUnitDefinition(name, doc string, def *unit.Definition) (describedLegacyUnit, error) {
	// Reject nil *unit.Definition pointers upfront.
	if def == nil {
		return describedLegacyUnit{}, fmt.Errorf("harnest: unit %q is nil", name)
	}
	reg := unit.Named(name, def).WithDoc(nonEmptyText(doc, name))
	in := bytes.NewReader([]byte(`{"v":1,"id":"1","op":"describe"}` + "\n"))
	var out bytes.Buffer
	// Execute unit.Serve purely in memory with zero OS pipes or subprocesses.
	if err := unit.Serve(in, &out, nil, reg); err != nil {
		return describedLegacyUnit{}, err
	}
	var env struct {
		Describe *struct {
			Units []describedLegacyUnit `json:"units"`
		} `json:"describe"`
		Failed *struct {
			Message string `json:"message"`
		} `json:"failed"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &env); err != nil {
		return describedLegacyUnit{}, fmt.Errorf("harnest: decode unit %q metadata: %w", name, err)
	}
	// Surface declaration validation errors reported by sdk/go/unit.
	if env.Failed != nil {
		return describedLegacyUnit{}, fmt.Errorf("harnest: %s", env.Failed.Message)
	}
	if env.Describe == nil || len(env.Describe.Units) != 1 {
		return describedLegacyUnit{}, fmt.Errorf("harnest: unit %q returned no descriptor", name)
	}
	return env.Describe.Units[0], nil
}

// bindLegacyUnitDefinition promotes a sdk/go/unit *unit.Definition into a native in-process Registry entry.
func (r *Registry) bindLegacyUnitDefinition(agentID, expectedKind, name, doc string, def *unit.Definition) error {
	meta, err := inspectLegacyUnitDefinition(name, doc, def)
	// Abort if unit validation or metadata inspection failed.
	if err != nil {
		return err
	}
	// Enforce folder-to-unit-kind correspondence (e.g. tools/*.go must declare unit.Tool).
	if meta.Kind != expectedKind {
		return fmt.Errorf("harnest: %s/%s.go declares %s instead of %s", expectedKind, name, meta.Kind, expectedKind)
	}
	return r.registerPromotedLegacyUnit(agentID, name, def, meta)
}

// registerPromotedLegacyUnit converts validated legacy unit metadata into a native ToolDef, TaskDef, CronDef, or HookUnitDef.
func (r *Registry) registerPromotedLegacyUnit(agentID, name string, def *unit.Definition, meta describedLegacyUnit) error {
	timeout := time.Duration(meta.Options.TimeoutSeconds) * time.Second
	switch meta.Kind {
	case "tool":
		key := r.chooseFolderToolKey(agentID, name)
		var unitPtr *unit.Definition
		// Keep server-side unitDef only for non-client tools.
		if !meta.Options.ClientTool {
			unitPtr = def
		}
		r.RegisterTool(&ToolDef{
			name:                   key,
			description:            meta.Description,
			inputSchema:            meta.InputSchema,
			approval:               meta.Options.Approval,
			onDeny:                 meta.Options.OnDeny,
			durable:                meta.Options.Durable,
			timeout:                timeout,
			clientTool:             meta.Options.ClientTool,
			privateInput:           meta.Options.PrivateInput,
			permission:             meta.Options.Permission,
			approvalTimeoutSeconds: meta.Options.ApprovalTimeoutSeconds,
			clientToolTimeoutSecs:  meta.Options.ClientToolTimeoutSeconds,
			unitDef:                unitPtr,
		})
		r.recordFolderToolAttachment(agentID, key)
		return nil
	case "task":
		r.RegisterTask(&TaskDef{
			name:        name,
			description: meta.Description,
			inputSchema: meta.InputSchema,
			queue:       nonEmptyText(meta.Options.Queue, "default"),
			maxRetries:  meta.Options.MaxRetries,
			durable:     meta.Options.Durable,
			timeout:     timeout,
			unitDef:     def,
		})
		return nil
	case "cron":
		r.RegisterCron(&CronDef{
			name:        name,
			description: meta.Description,
			schedule:    meta.Options.Schedule,
			queue:       nonEmptyText(meta.Options.Queue, "default"),
			maxRetries:  meta.Options.MaxRetries,
			durable:     meta.Options.Durable,
			timeout:     timeout,
			unitDef:     def,
		})
		return nil
	case "hook":
		r.RegisterHookUnit(&HookUnitDef{
			name:        name,
			description: meta.Description,
			timeout:     timeout,
			unitDef:     def,
		})
		return nil
	default:
		return fmt.Errorf("harnest: unsupported unit kind %q", meta.Kind)
	}
}
