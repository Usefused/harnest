// File types.go defines the typed feedback forms shared by hooks, outbox deliveries, and error observers.
package feedback

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// reasonCodePattern bounds client-facing reason codes to stable lowercase identifiers.
var reasonCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// Reason pairs a stable client-facing code with the fallback label shown for a rating choice.
type Reason struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// Validate enforces the code pattern and non-blank bounded label of a Reason.
func (r Reason) Validate() error {
	if !reasonCodePattern.MatchString(r.Code) {
		return errors.New("feedback reason code must match ^[a-z][a-z0-9_-]{0,63}$")
	}
	if strings.TrimSpace(r.Label) == "" {
		return errors.New("feedback reason label must be non-empty")
	}
	if len([]rune(r.Label)) > 200 {
		return errors.New("feedback reason label exceeds 200 characters")
	}
	return nil
}

// DefaultPositiveReasons mirrors the Python default positive rating choices.
func DefaultPositiveReasons() []Reason {
	return []Reason{
		{Code: "helpful", Label: "Helpful"},
		{Code: "resolved", Label: "Resolved my issue"},
	}
}

// DefaultNegativeReasons mirrors the Python default negative rating choices.
func DefaultNegativeReasons() []Reason {
	return []Reason{
		{Code: "incorrect_answer", Label: "Incorrect answer"},
		{Code: "incomplete", Label: "Incomplete answer"},
		{Code: "wrong_tool", Label: "Wrong tool"},
		{Code: "too_slow", Label: "Too slow"},
	}
}

// ValidateReasons rejects duplicate reason codes so a client cannot choose ambiguously.
func ValidateReasons(reasons []Reason) error {
	seen := make(map[string]struct{}, len(reasons))
	for _, reason := range reasons {
		if err := reason.Validate(); err != nil {
			return err
		}
		if _, dup := seen[reason.Code]; dup {
			return fmt.Errorf("duplicate feedback reason code %q", reason.Code)
		}
		seen[reason.Code] = struct{}{}
	}
	return nil
}

// FeedbackEventKind enumerates the committed vote transitions an after hook may observe.
type FeedbackEventKind string

const (
	// FeedbackEventCreated reports a first vote for a response.
	FeedbackEventCreated FeedbackEventKind = "created"
	// FeedbackEventUpdated reports a replacement vote for an existing response.
	FeedbackEventUpdated FeedbackEventKind = "updated"
	// FeedbackEventWithdrawn reports removal of a prior vote.
	FeedbackEventWithdrawn FeedbackEventKind = "withdrawn"
)

// FeedbackEvent is a committed vote change with stable codes and no user-supplied text.
type FeedbackEvent struct {
	Kind     FeedbackEventKind `json:"kind"`
	Revision int               `json:"revision"`
	Rating   string            `json:"rating,omitempty"`
	Reason   string            `json:"reason,omitempty"`
}

// FeedbackFailurePhase enumerates the sanitized failure phases reported to error observers.
type FeedbackFailurePhase string

const (
	// FeedbackFailureBefore reports a before-hook rejection or failure.
	FeedbackFailureBefore FeedbackFailurePhase = "before"
	// FeedbackFailureStore reports a storage failure while committing a vote.
	FeedbackFailureStore FeedbackFailurePhase = "store"
	// FeedbackFailureAfter reports an after-hook delivery failure.
	FeedbackFailureAfter FeedbackFailurePhase = "after"
)

// FeedbackFailure is a sanitized feedback processing failure passed to error observers.
type FeedbackFailure struct {
	Phase     FeedbackFailurePhase `json:"phase"`
	ErrorType string               `json:"error_type"`
}

// NewFeedbackFailure builds a sanitized failure record without carrying provider error text.
func NewFeedbackFailure(phase FeedbackFailurePhase, err error) FeedbackFailure {
	failure := FeedbackFailure{Phase: phase, ErrorType: "unknown"}
	if err != nil {
		failure.ErrorType = fmt.Sprintf("%T", err)
	}
	return failure
}

// FeedbackContext is the minimal callback context independent of the original HTTP request.
type FeedbackContext struct {
	Agent      string `json:"agent"`
	ResponseID string `json:"response_id"`
	EventID    string `json:"event_id,omitempty"`
	Attempt    int    `json:"attempt,omitempty"`
}

// FeedbackDelivery is one leased notification for one stable listener identity.
type FeedbackDelivery struct {
	Context  FeedbackContext `json:"context"`
	Event    FeedbackEvent   `json:"event"`
	Listener string          `json:"listener"`
	Lease    string          `json:"lease"`
}
