// File judges_error.go defines the typed JudgeError and judge failure classification helpers.
package decisions

import (
	"context"
	"errors"
	"fmt"
)

// ErrUnknownJudgeFactory is wrapped by ConfiguredJudge when no factory is registered for a name.
var ErrUnknownJudgeFactory = errors.New("no configured judge in this application")

// JudgeError reports that a judge declaration could not be built or that a judge evaluation failed.
// It wraps the underlying cause so errors.Is and errors.As keep working through the chain.
type JudgeError struct {
	Name  string
	Cause error
}

// Error describes which judge failed while preserving the underlying cause message.
func (e *JudgeError) Error() string {
	if e == nil {
		return "judge error"
	}
	switch {
	case e.Name != "" && e.Cause != nil:
		return fmt.Sprintf("judge %q failed: %v", e.Name, e.Cause)
	case e.Name != "":
		return fmt.Sprintf("judge %q failed", e.Name)
	case e.Cause != nil:
		return "judge failed: " + e.Cause.Error()
	default:
		return "judge failed"
	}
}

// Unwrap exposes the underlying cause so errors.Is and errors.As can classify judge failures.
func (e *JudgeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// wrapJudgeError wraps err with judge name context unless it already contains a *JudgeError.
func wrapJudgeError(name string, err error) error {
	if err == nil {
		return nil
	}
	var existing *JudgeError
	if errors.As(err, &existing) {
		return err
	}
	return &JudgeError{Name: name, Cause: err}
}

// judgeConfigError builds a *JudgeError for invalid judge declarations or factory input.
func judgeConfigError(name, format string, args ...any) error {
	return &JudgeError{Name: name, Cause: fmt.Errorf(format, args...)}
}

// judgeDecisionCallError classifies a decision-provider failure into timeout, validation, or
// provider-error categories and wraps it in JudgeError.
func judgeDecisionCallError(ctx context.Context, name string, err error) error {
	if err == nil {
		return nil
	}
	var timeoutErr *DecisionTimeoutError
	if errors.As(err, &timeoutErr) {
		return wrapJudgeError(name, err)
	}
	var validationErr *DecisionValidationError
	if errors.As(err, &validationErr) {
		return wrapJudgeError(name, err)
	}
	var providerErr *DecisionProviderError
	if errors.As(err, &providerErr) {
		return wrapJudgeError(name, err)
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return wrapJudgeError(name, &DecisionTimeoutError{Name: name, Cause: err})
	}
	return wrapJudgeError(name, &DecisionProviderError{Cause: err})
}

// judgeLLMCallError classifies an LLM transport failure as a timeout or provider error.
func judgeLLMCallError(ctx context.Context, name string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return wrapJudgeError(name, &DecisionTimeoutError{Name: name, Cause: err})
	}
	return wrapJudgeError(name, &DecisionProviderError{Cause: err})
}
