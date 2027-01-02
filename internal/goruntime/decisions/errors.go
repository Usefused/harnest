// File errors.go defines the closed error vocabulary for typed decision evaluations.
package decisions

import (
	"context"
	"errors"
	"fmt"
)

// DecisionError is the closed error hierarchy shared by typed decision evaluations.
// It lets callers classify failures without inspecting provider-specific text.
type DecisionError interface {
	error
	decisionError()
}

// DecisionTimeoutError reports that a decision exceeded its configured evaluation deadline.
type DecisionTimeoutError struct {
	Name  string
	Cause error
}

// Error describes which decision timed out.
func (e *DecisionTimeoutError) Error() string {
	if e == nil {
		return "decision evaluation timed out"
	}
	if e.Name != "" {
		return fmt.Sprintf("decision %q timed out", e.Name)
	}
	return "decision evaluation timed out"
}

// Unwrap exposes the underlying deadline error so errors.Is keeps working.
func (e *DecisionTimeoutError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (*DecisionTimeoutError) decisionError() {}

// DecisionProviderError reports that a provider failed without exposing its private error.
type DecisionProviderError struct {
	Cause error
}

// Error describes the provider failure.
func (e *DecisionProviderError) Error() string {
	if e == nil || e.Cause == nil {
		return "decision provider failed"
	}
	return "decision provider failed: " + e.Cause.Error()
}

// Unwrap exposes the provider error so errors.Is keeps working.
func (e *DecisionProviderError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (*DecisionProviderError) decisionError() {}

// classifyDecisionError turns a deadline failure into a typed DecisionTimeoutError and
// leaves already-typed or unrelated errors untouched.
func classifyDecisionError(ctx context.Context, name string, err error) error {
	if err == nil {
		return nil
	}
	var dte *DecisionTimeoutError
	if errors.As(err, &dte) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return &DecisionTimeoutError{Name: name, Cause: err}
	}
	return err
}
