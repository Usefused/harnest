// Lets a unit ask the project's decision model.
package unit

import "context"

// EvaluateDecisions asks the decision model questions about input in one call, and decodes the answers, which are keyed
// by question name, into answers.
func (c *Ctx) EvaluateDecisions(ctx context.Context, input, questions, answers any) error {
	reply := struct {
		Answers any `json:"answers"`
	}{answers}
	return c.callWithContext(ctx, "decision.evaluate", map[string]any{"input": input, "questions": questions}, &reply)
}

// ModelDelta streams a text.delta or reasoning.delta from a provider to its active invocation.
func (c *Ctx) ModelDelta(text, kind string) error {
	return c.callWithContext(c.Context, "model.delta", map[string]any{"text": text, "type": kind}, nil)
}
