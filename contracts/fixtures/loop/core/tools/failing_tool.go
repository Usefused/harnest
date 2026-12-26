// Tool failing_tool raises a predictable error for wire error-handling tests.
package tools

import (
	"errors"

	"github.com/usefused/harnest/sdk/go/harnest"
)

// FailingToolInput supplies the error suffix emitted by FailingTool.
type FailingToolInput struct {
	Reason string `json:"reason" desc:"Failure reason"`
}

// FailingTool always fails so contract tests can assert error propagation.
var FailingTool = harnest.NewTool(func(_ *harnest.Ctx, in FailingToolInput) (any, error) {
	return nil, harnest.NonRetryable(errors.New("boom:" + in.Reason))
})
