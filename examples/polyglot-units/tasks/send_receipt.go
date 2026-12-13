// send_receipt: a Go task that also queues a Python task.

package tasks

import "github.com/usefused/harnest/sdk/go/unit"

type SendReceiptInput struct {
	OrderID   string `json:"order_id"`
	Reference string `json:"reference"`
}

// Email the customer a refund receipt.
var SendReceipt = unit.Task(func(ctx *unit.Ctx, in SendReceiptInput) (any, error) {
	ctx.Log("info", "receipt for "+in.OrderID)
	// Python tasks are deferred the same way as Go ones.
	ctx.DeferTask("record_refund", map[string]any{"order_id": in.OrderID})
	return map[string]string{"sent": in.Reference}, nil
}).Queue("receipts").MaxRetries(5)
