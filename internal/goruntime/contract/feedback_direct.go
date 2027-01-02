// Package contract defines transport-independent request, result, and sentinel error types for direct programmatic feedback.
package contract

import "errors"

// Sentinel errors classify programmatic feedback failures without coupling callers to HTTP status codes.
var (
	ErrFeedbackDisabled = errors.New("feedback is disabled")
	ErrFeedbackNotFound = errors.New("response not found")
	ErrFeedbackStale    = errors.New("refresh feedback before editing")
	ErrFeedbackInvalid  = errors.New("invalid feedback fields")
	ErrFeedbackRejected = errors.New("feedback rejected")
)

// FeedbackVote holds a user's rating and optional structured details on one response.
type FeedbackVote struct {
	Rating     string `json:"rating"`
	Reason     string `json:"reason,omitempty"`
	Comment    string `json:"comment,omitempty"`
	Correction string `json:"correction,omitempty"`
}

// FeedbackStateResult describes the active feedback form, stored vote, revision, and expiry for one response.
type FeedbackStateResult struct {
	ResponseID string         `json:"response_id,omitempty"`
	Form       map[string]any `json:"form"`
	Vote       *FeedbackVote  `json:"vote"`
	Revision   int            `json:"revision"`
	ExpiresAt  int64          `json:"expires_at"`
}

// FeedbackGetRequest identifies a response whose feedback state should be read programmatically.
type FeedbackGetRequest struct {
	ResponseID string         `json:"response_id"`
	SessionID  string         `json:"session_id,omitempty"`
	UserID     string         `json:"user_id,omitempty"`
	Claims     map[string]any `json:"claims,omitempty"`
}

// FeedbackSubmitRequest submits or replaces a user feedback vote directly without HTTP framing.
type FeedbackSubmitRequest struct {
	ResponseID       string         `json:"response_id"`
	SessionID        string         `json:"session_id,omitempty"`
	UserID           string         `json:"user_id,omitempty"`
	Claims           map[string]any `json:"claims,omitempty"`
	Rating           string         `json:"rating"`
	Reason           string         `json:"reason,omitempty"`
	Comment          string         `json:"comment,omitempty"`
	Correction       string         `json:"correction,omitempty"`
	ExpectedRevision *int           `json:"expected_revision,omitempty"`
}

// FeedbackDeleteRequest withdraws a previously submitted user feedback vote directly without HTTP framing.
type FeedbackDeleteRequest struct {
	ResponseID       string         `json:"response_id"`
	SessionID        string         `json:"session_id,omitempty"`
	UserID           string         `json:"user_id,omitempty"`
	Claims           map[string]any `json:"claims,omitempty"`
	ExpectedRevision *int           `json:"expected_revision,omitempty"`
}
