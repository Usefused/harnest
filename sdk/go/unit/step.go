// Lets a unit that replaces a lifecycle step still run Harnest's own version.
package unit

import "context"

// selfKey finds the unit context behind contexts that were derived from it.
type selfKey struct{}

// Value returns this context for the SDK's private key and otherwise behaves like any context.
func (c *Ctx) Value(key any) any {
	if key == (selfKey{}) {
		return c
	}
	// Contexts built in tests may have no parent.
	if c.Context == nil {
		return nil
	}
	return c.Context.Value(key)
}

// FromContext returns the unit context that ctx is or was derived from.
func FromContext(ctx context.Context) (*Ctx, bool) {
	if ctx == nil {
		return nil, false
	}
	found, ok := ctx.Value(selfKey{}).(*Ctx)
	return found, ok
}

// RunStep runs Harnest's version of a lifecycle step, such as "memory.extract", and decodes its result into out.
func (c *Ctx) RunStep(ctx context.Context, step string, with map[string]any, input, out any) error {
	return c.RunStepWith(ctx, step, "", with, input, out)
}

// RunStepWith does the same for a step that has more than one Harnest version. An empty builtin uses the default.
func (c *Ctx) RunStepWith(ctx context.Context, step, builtin string, with map[string]any, input, out any) error {
	args := map[string]any{"step": step, "input": input}
	if builtin != "" {
		args["builtin"] = builtin
	}
	// Without options, Harnest uses the ones from the project.
	if len(with) > 0 {
		args["with"] = with
	}
	return c.callWithContext(ctx, "step.run", args, out)
}
