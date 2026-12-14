// refund_order: a Go tool that refunds orders, pausing for approval above £100.

package tools

import (
	"fmt"
	"os"

	"github.com/usefused/harnest/sdk/go/unit"
	"polyglotunits/lib"
)

type RefundOrderInput struct {
	OrderID     string `json:"order_id" desc:"Order to refund"`
	AmountPence int    `json:"amount_pence" desc:"Amount in pence" minimum:"1"`
}

// Refund an order. Refunds over £100 need a human's approval.
var RefundOrder = unit.Tool(func(ctx *unit.Ctx, in RefundOrderInput) (any, error) {
	if in.AmountPence > 10_000 {
		message := fmt.Sprintf("Refund £%.2f on order %s?", float64(in.AmountPence)/100, in.OrderID)
		return ctx.RequestApproval(message, in)
	}
	return refund(ctx, in)
}).Durable().OnResume(func(ctx *unit.Ctx, decision unit.Resumption) (any, error) {
	if !decision.Approved {
		return map[string]string{"status": "declined"}, nil
	}
	var in RefundOrderInput
	if err := decision.State(&in); err != nil {
		return nil, err
	}
	return refund(ctx, in)
})

func refund(ctx *unit.Ctx, in RefundOrderInput) (any, error) {
	reference := lib.RefundReference(in.OrderID, ctx.CallID())
	ctx.Log("info", "refunding "+in.OrderID)
	// The receipt is queued only after this call succeeds.
	ctx.DeferTask("send_receipt", map[string]any{"order_id": in.OrderID, "reference": reference})
	return map[string]any{
		"status":       "refunded",
		"reference":    reference,
		"amount_pence": in.AmountPence,
		"authorised":   os.Getenv("REFUND_API_TOKEN") != "",
	}, nil
}
