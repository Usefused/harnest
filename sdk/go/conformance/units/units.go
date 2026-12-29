// Package units declares the protocol conformance units with the Go library.
package units

import (
	"errors"
	"fmt"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

type echoInput struct {
	Text string `json:"text"`
}

type amountInput struct {
	Amount int `json:"amount"`
}

type failInput struct {
	Retryable bool `json:"retryable"`
}

type orderInput struct {
	OrderID string `json:"order_id"`
}

var echo = unit.Tool(func(_ *unit.Ctx, in echoInput) (any, error) {
	return map[string]string{"echo": in.Text}, nil
}).Description("Echo the text back.")

var needsApproval = unit.Tool(func(ctx *unit.Ctx, in amountInput) (any, error) {
	if in.Amount > 100 {
		return ctx.RequestApproval(fmt.Sprintf("Approve %d?", in.Amount), in)
	}
	return map[string]any{"status": "ok", "amount": in.Amount}, nil
}).OnResume(func(_ *unit.Ctx, r unit.Resumption) (any, error) {
	if !r.Approved {
		return map[string]string{"status": "declined"}, nil
	}
	var state amountInput
	if err := r.State(&state); err != nil {
		return nil, err
	}
	return map[string]any{"status": "approved", "amount": state.Amount}, nil
}).Description("Approve large amounts.")

var fails = unit.Tool(func(_ *unit.Ctx, in failInput) (any, error) {
	err := errors.New("requested failure")
	if in.Retryable {
		return nil, unit.Retryable(err)
	}
	return nil, err
}).Description("Fail on purpose.")

var panics = unit.Tool(func(_ *unit.Ctx, _ struct{}) (any, error) {
	panic("conformance crash")
}).Description("Crash on purpose.")

var queueReceipt = unit.Task(func(ctx *unit.Ctx, in orderInput) (any, error) {
	ctx.DeferTask("send_receipt", map[string]string{"order_id": in.OrderID})
	return map[string]bool{"queued": true}, nil
}).Queue("billing").MaxRetries(2).Description("Queue a receipt.")

var nightly = unit.Cron("0 2 * * *", func(_ *unit.Ctx) (any, error) {
	return map[string]bool{"ran": true}, nil
}).Description("Run nightly.")

type callsHostInput struct {
	Tool string `json:"tool"`
	Text string `json:"text"`
}

var callsHost = unit.Tool(func(ctx *unit.Ctx, in callsHostInput) (any, error) {
	var result any
	err := ctx.CallTool(in.Tool, map[string]string{"text": in.Text}, &result)
	var failed *unit.HostError
	if errors.As(err, &failed) {
		return map[string]any{"error": failed.Message, "kind": failed.Kind}, nil
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"result": result}, nil
}).Description("Call another tool through Harnest.")

// All returns every conformance unit under its protocol name.
func All() []unit.Registration {
	return []unit.Registration{
		unit.Named("calls_host", callsHost),
		unit.Named("echo", echo),
		unit.Named("needs_approval", needsApproval),
		unit.Named("fails", fails),
		unit.Named("panics", panics),
		unit.Named("queue_receipt", queueReceipt),
		unit.Named("nightly", nightly),
	}
}
