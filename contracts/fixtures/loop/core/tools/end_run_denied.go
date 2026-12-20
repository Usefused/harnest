// Tool end_run_denied requires human confirmation and ends the run on denial.
package tools

import "github.com/usefused/harnest/sdk/go/harnest"

// EndRunDeniedInput names the protected item awaiting approval.
type EndRunDeniedInput struct {
	Item string `json:"item" desc:"Protected item requiring approval"`
}

// EndRunDenied terminates the run when denied instead of notifying the model.
var EndRunDenied = harnest.NewTool(func(_ *harnest.Ctx, in EndRunDeniedInput) (any, error) {
	return "allowed:" + in.Item, nil
}).Approval("Approve protected action?").EndRunOnDeny()
