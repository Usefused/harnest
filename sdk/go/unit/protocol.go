// Protocol messages and request dispatch (version 1, see sdk/protocol).
package unit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"sort"
	"sync"
	"time"
)

const protocolVersion = 1

type request struct {
	V        int             `json:"v"`
	ID       string          `json:"id"`
	Op       string          `json:"op"`
	Unit     string          `json:"unit"`
	Input    json.RawMessage `json:"input"`
	State    json.RawMessage `json:"state"`
	Decision struct {
		Approved bool `json:"approved"`
	} `json:"decision"`
	Ctx struct {
		InvocationID string `json:"invocation_id"`
		CallID       string `json:"call_id"`
		Principal    string `json:"principal"`
		DeadlineMS   int64  `json:"deadline_ms"`
	} `json:"ctx"`
}

type response struct {
	V        int        `json:"v"`
	ID       string     `json:"id"`
	Done     *doneBody  `json:"-"`
	Suspend  *suspended `json:"suspend,omitempty"`
	Failed   *failure   `json:"failed,omitempty"`
	Describe *catalogue `json:"describe,omitempty"`
	Effects  []effect   `json:"effects,omitempty"`
}

// doneBody keeps a literal JSON null result distinguishable from "no done".
type doneBody struct{ value json.RawMessage }

// MarshalJSON writes done only when present, including a null result.
func (r response) MarshalJSON() ([]byte, error) {
	type plain response
	encoded, err := json.Marshal(plain(r))
	if err != nil || r.Done == nil {
		return encoded, err
	}
	// Splice "done" in so a nil result still serialises as "done": null.
	return append(encoded[:len(encoded)-1], []byte(`,"done":`+string(r.Done.value)+`}`)...), nil
}

type suspended struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
	State   any    `json:"state"`
}

type failure struct {
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

type catalogue struct {
	Units []descriptor `json:"units"`
}

type descriptor struct {
	Name        string         `json:"name"`
	Kind        Kind           `json:"kind"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
	Resumable   bool           `json:"resumable"`
	Options     map[string]any `json:"options"`
}

// dispatcher answers requests for one set of registered units.
type dispatcher struct {
	units map[string]Registration
	order []string
	logs  io.Writer
	logMu sync.Mutex
	// host is set by the run loop; without it calls back into Harnest fail.
	host *hostClient
}

func newDispatcher(registrations []Registration, logs io.Writer) *dispatcher {
	units := make(map[string]Registration, len(registrations))
	for _, registration := range registrations {
		units[registration.name] = registration
	}
	order := make([]string, 0, len(units))
	for name := range units {
		order = append(order, name)
	}
	sort.Strings(order)
	return &dispatcher{units: units, order: order, logs: logs}
}

// handle decodes one raw request and always produces a response.
func (d *dispatcher) handle(raw []byte) response {
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		return failedResponse("", fmt.Errorf("malformed request: %w", err), false)
	}
	if req.V != protocolVersion {
		return failedResponse(req.ID, fmt.Errorf(
			"unsupported protocol version %d; this library speaks version %d", req.V, protocolVersion), false)
	}
	switch req.Op {
	case "describe":
		return d.describe(req.ID)
	case "invoke", "resume":
		return d.call(req)
	}
	return failedResponse(req.ID, fmt.Errorf("unknown operation %q", req.Op), false)
}

// describe reports every unit, or the declaration problems that block them.
func (d *dispatcher) describe(id string) response {
	units := make([]descriptor, 0, len(d.order))
	var problems []string
	for _, name := range d.order {
		item, issues := describeUnit(d.units[name])
		units = append(units, item)
		problems = append(problems, issues...)
	}
	if len(problems) > 0 {
		return failedResponse(id, fmt.Errorf("invalid unit declarations: %v", problems), false)
	}
	return response{V: protocolVersion, ID: id, Describe: &catalogue{Units: units}}
}

// call runs invoke or resume for one unit with panic and deadline handling.
func (d *dispatcher) call(req request) response {
	registration, ok := d.units[req.Unit]
	if !ok || registration.definition == nil {
		return failedResponse(req.ID, fmt.Errorf("no unit named %q in this binary", req.Unit), false)
	}
	ctx, cancel := d.newCtx(req, registration)
	defer cancel()
	result, err := d.run(ctx, req, registration.definition)
	return outcome(req.ID, ctx, result, err)
}

// run executes the handler and turns a panic into an ordinary error.
func (d *dispatcher) run(ctx *Ctx, req request, definition *Definition) (result any, err error) {
	defer func() {
		if value := recover(); value != nil {
			ctx.Log("error", string(debug.Stack()))
			result, err = nil, panicError(req.Unit, value)
		}
	}()
	if req.Op == "resume" {
		if definition.resume == nil {
			return nil, fmt.Errorf("unit %q cannot be resumed: it has no OnResume handler", req.Unit)
		}
		return definition.resume(ctx, Resumption{Approved: req.Decision.Approved, state: req.State})
	}
	return definition.handler(ctx, req.Input)
}

// newCtx builds the per-call context, applying the host's deadline.
func (d *dispatcher) newCtx(req request, registration Registration) (*Ctx, context.CancelFunc) {
	base, cancel := context.WithCancelCause(context.Background())
	limit := newDeadline(time.Duration(req.Ctx.DeadlineMS)*time.Millisecond, cancel)
	ctx := &Ctx{
		Context: base, unit: req.Unit, invocationID: req.Ctx.InvocationID, callID: req.Ctx.CallID,
		principal: req.Ctx.Principal, requestID: req.ID, host: d.host, deadline: limit,
		logs: d.logs, logMu: &d.logMu,
	}
	return ctx, func() {
		limit.stop()
		cancel(context.Canceled)
	}
}

// outcome maps a handler's return values onto done, suspend, or failed.
func outcome(id string, ctx *Ctx, result any, err error) response {
	var pause *suspension
	if errors.As(err, &pause) {
		return response{V: protocolVersion, ID: id, Suspend: &suspended{
			Reason: "approval", Message: pause.message, State: pause.state,
		}}
	}
	if err != nil {
		return failedResponse(id, err, IsRetryable(err))
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return failedResponse(id, fmt.Errorf("result is not JSON-serialisable: %w", err), false)
	}
	return response{V: protocolVersion, ID: id, Done: &doneBody{value: encoded}, Effects: ctx.effects}
}

func failedResponse(id string, err error, retry bool) response {
	return response{V: protocolVersion, ID: id, Failed: &failure{Message: err.Error(), Retryable: retry}}
}

// describeUnit builds one descriptor and lists declaration problems.
func describeUnit(registration Registration) (descriptor, []string) {
	definition := registration.definition
	if definition == nil {
		return descriptor{Name: registration.name}, []string{registration.name + ": declaration is nil"}
	}
	problems := make([]string, 0, len(definition.problems))
	for _, problem := range definition.problems {
		problems = append(problems, registration.name+": "+problem)
	}
	description := registration.effectiveDescription()
	if description == "" {
		problems = append(problems, registration.name+": needs a Description or a comment above its variable")
	}
	return descriptor{
		Name: registration.name, Kind: definition.kind, Description: description,
		InputSchema: inputSchema(definition), Resumable: definition.resume != nil,
		Options: options(definition),
	}, problems
}

func inputSchema(definition *Definition) map[string]any {
	if definition.inputType == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return schemaFor(definition.inputType)
}

// options includes only the settings that apply to the unit's kind.
func options(definition *Definition) map[string]any {
	values := map[string]any{}
	if definition.durable {
		values["durable"] = true
	}
	if definition.timeout > 0 {
		values["timeout_seconds"] = int(definition.timeout.Round(time.Second) / time.Second)
	}
	// Private hooks do not use approvals, queues, or schedules.
	if definition.kind == KindHook {
		return values
	}
	if definition.kind == KindTool {
		if definition.approval != "" {
			values["approval"] = definition.approval
			// The default stays implicit so older runtimes accept the declaration.
			if definition.endOnDeny {
				values["on_deny"] = "end_run"
			}
		}
		return values
	}
	values["queue"], values["max_retries"] = definition.queue, definition.maxRetries
	if definition.kind == KindCron {
		values["schedule"] = definition.schedule
	}
	return values
}
