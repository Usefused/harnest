// Package unit declares Harnest tools, tasks, cron jobs, and private hooks written in Go.
//
// Each file in an agent's tools/, tasks/, cron/, or lifecycle/ folder declares one
// unit with a package-level variable named after the file:
//
//	// Refund an order.
//	var RefundOrder = unit.Tool(func(ctx *unit.Ctx, in RefundOrderInput) (any, error) {
//		return map[string]string{"status": "refunded"}, nil
//	})
//
// Harnest generates the program's main function, which registers every unit
// and calls Run. Unit authors never handle the JSON protocol themselves.
package unit

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// Kind is the folder a unit belongs to.
type Kind string

const (
	// KindTool is a model-callable tool declared in tools/.
	KindTool Kind = "tool"
	// KindTask is a queued task declared in tasks/.
	KindTask Kind = "task"
	// KindCron is a scheduled job declared in cron/.
	KindCron Kind = "cron"
	// KindHook is a private host-invoked lifecycle or sidecar callback declared in lifecycle/.
	KindHook Kind = "hook"
)

// Definition is one declared unit. Build it with Tool, Task, Cron, Hook, or
// HookFunc and configure it with the chained option methods.
type Definition struct {
	kind                   Kind
	description            string
	approval               string
	endOnDeny              bool
	durable                bool
	timeout                time.Duration
	clientTool             bool
	permission             string
	privateInput           bool
	approvalTimeoutSeconds int
	clientToolTimeoutSecs  int
	queue                  string
	maxRetries             int
	schedule               string
	inputType              reflect.Type
	handler                func(*Ctx, json.RawMessage) (any, error)
	resume                 func(*Ctx, Resumption) (any, error)
	problems               []string
}

// Tool declares a model-callable tool. In must be a struct; its exported
// fields and json tags become the tool's input schema.
func Tool[In any](run func(*Ctx, In) (any, error)) *Definition {
	return typed(KindTool, run)
}

// WithClientTool declares a schema-only client-hosted tool whose execution
// runs in the caller or browser session rather than inside this unit binary.
func WithClientTool[In any]() *Definition {
	definition := &Definition{
		kind:       KindTool,
		clientTool: true,
		inputType:  reflect.TypeOf((*In)(nil)).Elem(),
	}
	// Require object-shaped inputs matching the unit protocol schema contract.
	if !validInputType(KindTool, definition.inputType) {
		definition.problem(fmt.Sprintf("tool input must be a struct, got %s", definition.inputType))
	}
	definition.handler = func(_ *Ctx, _ json.RawMessage) (any, error) {
		return nil, fmt.Errorf("client tool must be executed by the client session")
	}
	return definition
}

// Task declares a queued task with the default queue and three retries.
func Task[In any](run func(*Ctx, In) (any, error)) *Definition {
	definition := typed(KindTask, run)
	definition.queue, definition.maxRetries = "default", 3
	return definition
}

// Cron declares a scheduled job. schedule is a five-column UTC cron
// expression, such as "0 9 * * 1-5". The job owns its own queued task.
func Cron(schedule string, run func(*Ctx) (any, error)) *Definition {
	definition := &Definition{kind: KindCron, schedule: schedule, queue: "default", maxRetries: 3}
	if run == nil {
		definition.problem("Cron needs a function")
		return definition
	}
	definition.handler = func(ctx *Ctx, _ json.RawMessage) (any, error) { return run(ctx) }
	return definition
}

// Hook declares a private host-invoked lifecycle or sidecar callback. Hooks
// are never exposed to the model as tools. In must be a struct or a string-keyed
// map whose JSON encoding is an object.
func Hook[In any](run func(*Ctx, In) (any, error)) *Definition {
	return typed(KindHook, run)
}

// HookFunc declares a private host-invoked callback that takes no input fields.
func HookFunc(run func(*Ctx) (any, error)) *Definition {
	definition := &Definition{kind: KindHook}
	// Reject nil handlers during describe so compilation reports the file name.
	if run == nil {
		definition.problem("hook needs a function")
		return definition
	}
	definition.handler = func(ctx *Ctx, _ json.RawMessage) (any, error) { return run(ctx) }
	return definition
}

// validInputType verifies that In encodes as a JSON object for the unit kind.
func validInputType(kind Kind, inputType reflect.Type) bool {
	// Tools and tasks expose named fields to schemas, so they require structs.
	if inputType.Kind() == reflect.Struct {
		return true
	}
	// Private hooks may also accept dynamic string-keyed maps for generic payloads.
	return kind == KindHook && inputType.Kind() == reflect.Map && inputType.Key().Kind() == reflect.String
}

// typed builds a definition whose handler decodes JSON input into In.
func typed[In any](kind Kind, run func(*Ctx, In) (any, error)) *Definition {
	definition := &Definition{kind: kind, inputType: reflect.TypeOf((*In)(nil)).Elem()}
	// Reject nil handlers during describe so compilation fails with diagnostics.
	if run == nil {
		definition.problem(fmt.Sprintf("%s needs a function", kind))
		return definition
	}
	// Enforce object-shaped inputs matching the unit protocol contract.
	if !validInputType(kind, definition.inputType) {
		definition.problem(fmt.Sprintf("%s input must be a struct, got %s", kind, definition.inputType))
	}
	definition.handler = func(ctx *Ctx, raw json.RawMessage) (any, error) {
		var input In
		if err := decodeInput(raw, &input); err != nil {
			return nil, err
		}
		return run(ctx, input)
	}
	return definition
}

// Description sets the text the model or operator sees. Without it, Harnest
// uses the comment written above the unit's variable.
func (d *Definition) Description(text string) *Definition {
	d.description = text
	return d
}

// Approval makes Harnest ask a human before every call of this tool. After a
// denial the tool does not run and the model is told, unless EndRunOnDeny is set.
func (d *Definition) Approval(message string) *Definition {
	if d.kind != KindTool {
		d.problem("Approval is only available on tools")
	}
	d.approval = message
	return d
}

// EndRunOnDeny stops the whole run when the human denies Approval. Without it,
// the model is told about the denial and can answer the user.
func (d *Definition) EndRunOnDeny() *Definition {
	if d.kind != KindTool {
		d.problem("EndRunOnDeny is only available on tools")
	}
	d.endOnDeny = true
	return d
}

// Durable records successful calls and approval boundaries for replay.
func (d *Definition) Durable() *Definition {
	d.durable = true
	return d
}

// Timeout bounds one call. Harnest stops the call when it is exceeded.
func (d *Definition) Timeout(limit time.Duration) *Definition {
	if limit <= 0 {
		d.problem("Timeout must be positive")
	}
	d.timeout = limit
	return d
}

// requireToolKind records a declaration problem when a tool-only option is applied to another kind.
func (d *Definition) requireToolKind(optionName string) {
	// Only model-callable tools support client-tool, permission, and timeout options.
	if d.kind != KindTool {
		d.problem(optionName + " is only available on tools")
	}
}

// ClientTool marks this tool as hosted by the client/browser session rather than the server worker.
func (d *Definition) ClientTool() *Definition {
	d.requireToolKind("ClientTool")
	d.clientTool = true
	return d
}

// Permission declares the Agent Runtime Principal permission required to expose and execute this tool.
func (d *Definition) Permission(perm string) *Definition {
	d.requireToolKind("Permission")
	trimmed := strings.TrimSpace(perm)
	// Reject blank permission names so access control never silently becomes unrestricted.
	if trimmed == "" {
		d.problem("Permission must be non-empty")
	}
	d.permission = trimmed
	return d
}

// PrivateInput marks this tool as collecting one-shot private client input excluded from durable history.
func (d *Definition) PrivateInput() *Definition {
	d.requireToolKind("PrivateInput")
	// Private input is always collected by the client UI rather than a server handler.
	d.clientTool = true
	d.privateInput = true
	return d
}

// ApprovalTimeout sets the TTL in seconds for pending human approval waits on this tool.
func (d *Definition) ApprovalTimeout(seconds int) *Definition {
	d.requireToolKind("ApprovalTimeout")
	// Reject non-positive approval timeouts during describe validation.
	if seconds <= 0 {
		d.problem("ApprovalTimeout must be positive")
	}
	d.approvalTimeoutSeconds = seconds
	return d
}

// ClientToolTimeout sets the TTL in seconds for pending client-hosted tool execution waits.
func (d *Definition) ClientToolTimeout(seconds int) *Definition {
	d.requireToolKind("ClientToolTimeout")
	// Reject non-positive client-tool timeouts during describe validation.
	if seconds <= 0 {
		d.problem("ClientToolTimeout must be positive")
	}
	d.clientToolTimeoutSecs = seconds
	return d
}

// Queue sets the task queue for a task or cron job.
func (d *Definition) Queue(name string) *Definition {
	// Only queued workloads (tasks and cron jobs) belong to a task queue.
	if d.kind != KindTask && d.kind != KindCron {
		d.problem("Queue is only available on tasks and cron jobs")
	}
	d.queue = name
	return d
}

// MaxRetries sets how often a failed task or cron run is retried (0–100).
func (d *Definition) MaxRetries(count int) *Definition {
	// Only queued workloads (tasks and cron jobs) configure automatic retries.
	if d.kind != KindTask && d.kind != KindCron {
		d.problem("MaxRetries is only available on tasks and cron jobs")
	}
	// Enforce the protocol's documented retry bounds during describe.
	if count < 0 || count > 100 {
		d.problem("MaxRetries must be between 0 and 100")
	}
	d.maxRetries = count
	return d
}

// OnResume handles the human decision after the tool called
// Ctx.RequestApproval. It runs in a fresh call, so everything it needs must
// travel in the approval state.
func (d *Definition) OnResume(handle func(*Ctx, Resumption) (any, error)) *Definition {
	if d.kind != KindTool {
		d.problem("OnResume is only available on tools in this version")
	}
	d.resume = handle
	return d
}

// problem records a declaration mistake. Mistakes surface in describe so the
// Harnest compiler can report every one with the unit's file name.
func (d *Definition) problem(message string) {
	d.problems = append(d.problems, message)
}

// Registration pairs a definition with the unit name taken from its file.
// Harnest's generated entry point creates these; authors do not.
type Registration struct {
	name       string
	doc        string
	definition *Definition
}

// Named registers a definition under the unit name derived from its file.
func Named(name string, definition *Definition) Registration {
	return Registration{name: name, definition: definition}
}

// WithDoc supplies the comment written above the unit's variable, used when
// the definition sets no explicit Description.
func (r Registration) WithDoc(doc string) Registration {
	r.doc = doc
	return r
}

// effectiveDescription prefers an explicit description over the doc comment.
func (r Registration) effectiveDescription() string {
	if r.definition != nil && r.definition.description != "" {
		return r.definition.description
	}
	return r.doc
}
