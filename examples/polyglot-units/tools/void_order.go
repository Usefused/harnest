// void_order: a Go tool that Harnest guards with a declared approval.

package tools

import "github.com/usefused/harnest/sdk/go/unit"

type VoidOrderInput struct {
	OrderID string `json:"order_id" desc:"Order to void"`
}

// Void an order that has not shipped. Harnest asks a human before every call.
var VoidOrder = unit.Tool(func(ctx *unit.Ctx, in VoidOrderInput) (any, error) {
	return map[string]string{"order_id": in.OrderID, "status": "voided"}, nil
}).Approval("Void order {order_id}?")
