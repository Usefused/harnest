// Tool failing_tool raises a predictable error for wire error-handling tests.
package tools

import (
	"errors"

	"github.com/usefused/harnest/sdk/go/unit"
)

// FailingToolInput supplies the error suffix emitted by FailingTool.
type FailingToolInput struct {
	Reason string `json:"reason" desc:"Failure reason"`
}

// FailingTool always fails so contract tests can assert error propagation.
var FailingTool = unit.Tool(func(_ *unit.Ctx, in FailingToolInput) (any, error) {
	return nil, errors.New("boom:" + in.Reason)
})
