// Tool needs_approval requires human confirmation and tells the model on denial.
package tools

import "github.com/usefused/harnest/sdk/go/harnest"

// NeedsApprovalInput names the item awaiting approval.
type NeedsApprovalInput struct {
	Item string `json:"item" desc:"Item requiring approval"`
}

// NeedsApproval returns an approved marker after a human approves the call.
var NeedsApproval = harnest.NewTool(func(_ *harnest.Ctx, in NeedsApprovalInput) (any, error) {
	return "approved:" + in.Item, nil
}).Approval("Approve item?")
