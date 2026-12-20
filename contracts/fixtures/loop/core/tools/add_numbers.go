// Tool add_numbers returns the sum of two integers for wire contract tests.
package tools

import "github.com/usefused/harnest/sdk/go/harnest"

// AddNumbersInput defines the integer operands accepted by AddNumbers.
type AddNumbersInput struct {
	A int `json:"a" desc:"First integer operand"`
	B int `json:"b" desc:"Second integer operand"`
}

// AddNumbers sums two integers and returns the result as a JSON number.
var AddNumbers = harnest.NewTool(func(_ *harnest.Ctx, in AddNumbersInput) (any, error) {
	return in.A + in.B, nil
})
