// File scheduled_run.go marks runs that a schedule started, so features can tell them from a user's request.
package contract

import "context"

// scheduledRunKey is the context key of the mark.
type scheduledRunKey struct{}

// WithScheduledRun marks everything done with the context as part of a run that a schedule started.
func WithScheduledRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, scheduledRunKey{}, true)
}

// IsScheduledRun reports whether a schedule started the current run.
func IsScheduledRun(ctx context.Context) bool {
	// Unit tests and background hooks may pass no context.
	if ctx == nil {
		return false
	}
	scheduled, _ := ctx.Value(scheduledRunKey{}).(bool)
	return scheduled
}
