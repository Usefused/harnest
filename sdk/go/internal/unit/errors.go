// Errors that units return and how they map to protocol failures.
package unit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// retryable marks an error as worth retrying.
type retryable struct{ err error }

func (r retryable) Error() string { return r.err.Error() }
func (r retryable) Unwrap() error { return r.err }

// Retryable marks err as temporary, such as a timeout or rate limit. Other
// errors are reported as permanent.
func Retryable(err error) error {
	if err == nil {
		return nil
	}
	return retryable{err: err}
}

// IsRetryable reports whether err, or an error it wraps, was marked Retryable.
func IsRetryable(err error) bool {
	var marked retryable
	return errors.As(err, &marked)
}

// inputError reports input that does not match the unit's input type.
type inputError struct{ err error }

func (e inputError) Error() string { return "invalid input: " + e.err.Error() }
func (e inputError) Unwrap() error { return e.err }

// decodeInput accepts an absent input as an empty object, then decodes it.
func decodeInput(raw json.RawMessage, target any) error {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return inputError{err: err}
	}
	return nil
}

// panicError describes a recovered panic without leaking the stack to the model.
func panicError(unit string, value any) error {
	return fmt.Errorf("unit %q crashed: %v", unit, value)
}
