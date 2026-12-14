// Package unit declares Harnest tools, tasks, and cron jobs written in Go.
//
// Each file in an agent's tools/, tasks/, or cron/ folder declares one unit
// with a package-level variable named after the file:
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
)

// Definition is one declared unit. Build it with Tool, Task, or Cron and
// configure it with the chained option methods.
type Definition struct {
	kind        Kind
	description string
	approval    string
	durable     bool
	timeout     time.Duration
	queue       string
	maxRetries  int
	schedule    string
	inputType   reflect.Type
	handler     func(*Ctx, json.RawMessage) (any, error)
	resume      func(*Ctx, Resumption) (any, error)
	problems    []string
}

// Tool declares a model-callable tool. In must be a struct; its exported
// fields and json tags become the tool's input schema.
func Tool[In any](run func(*Ctx, In) (any, error)) *Definition {
	return typed(KindTool, run)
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

// typed builds a definition whose handler decodes JSON input into In.
func typed[In any](kind Kind, run func(*Ctx, In) (any, error)) *Definition {
	definition := &Definition{kind: kind, inputType: reflect.TypeOf((*In)(nil)).Elem()}
	if run == nil {
		definition.problem(fmt.Sprintf("%s needs a function", kind))
		return definition
	}
	if definition.inputType.Kind() != reflect.Struct {
		// Models call tools with named arguments, so the input must be an object.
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

// Approval makes Harnest ask a human before every call of this tool.
func (d *Definition) Approval(message string) *Definition {
	if d.kind != KindTool {
		d.problem("Approval is only available on tools")
	}
	d.approval = message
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

// Queue sets the task queue for a task or cron job.
func (d *Definition) Queue(name string) *Definition {
	if d.kind == KindTool {
		d.problem("Queue is only available on tasks and cron jobs")
	}
	d.queue = name
	return d
}

// MaxRetries sets how often a failed task or cron run is retried (0–100).
func (d *Definition) MaxRetries(count int) *Definition {
	if d.kind == KindTool {
		d.problem("MaxRetries is only available on tasks and cron jobs")
	}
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
