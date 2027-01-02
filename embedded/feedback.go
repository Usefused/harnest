// Package embedded exposes programmatic user feedback methods on Runtime for direct Run and Resume turns without HTTP.
package embedded

import (
	"context"
	"errors"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Feedback sentinel errors distinguish disabled feedback, missing responses, stale revisions, validation errors, and hook rejections.
var (
	ErrFeedbackDisabled = contract.ErrFeedbackDisabled
	ErrFeedbackNotFound = contract.ErrFeedbackNotFound
	ErrFeedbackStale    = contract.ErrFeedbackStale
	ErrFeedbackInvalid  = contract.ErrFeedbackInvalid
	ErrFeedbackRejected = contract.ErrFeedbackRejected
)

// FeedbackVote holds a user rating and optional reason, comment, and correction text.
type FeedbackVote = contract.FeedbackVote

// FeedbackState holds the active feedback form, stored vote, revision, and expiry for one response.
type FeedbackState = contract.FeedbackStateResult

// FeedbackGetRequest identifies a direct Runtime.Run response whose feedback state should be read.
type FeedbackGetRequest = contract.FeedbackGetRequest

// FeedbackSubmitRequest submits or replaces user feedback for a direct Runtime.Run response.
type FeedbackSubmitRequest = contract.FeedbackSubmitRequest

// FeedbackDeleteRequest withdraws user feedback for a direct Runtime.Run response.
type FeedbackDeleteRequest = contract.FeedbackDeleteRequest

// GetFeedback returns the feedback form, current vote, revision, and expiry for a direct turn without HTTP.
func (r *Runtime) GetFeedback(ctx context.Context, req FeedbackGetRequest) (FeedbackState, error) {
	// Refuse feedback reads against nil or uninitialized runtimes.
	if r == nil || r.wired == nil {
		return FeedbackState{}, errors.New("embedded agent runtime is not initialized")
	}
	return r.wired.GetFeedback(ctx, req)
}

// SubmitFeedback validates, runs feedback hooks, and stores a vote for a direct turn without HTTP.
func (r *Runtime) SubmitFeedback(ctx context.Context, req FeedbackSubmitRequest) (FeedbackState, error) {
	// Refuse feedback writes against nil or uninitialized runtimes.
	if r == nil || r.wired == nil {
		return FeedbackState{}, errors.New("embedded agent runtime is not initialized")
	}
	return r.wired.SubmitFeedback(ctx, req)
}

// DeleteFeedback withdraws a vote for a direct turn without HTTP and returns the new revision.
func (r *Runtime) DeleteFeedback(ctx context.Context, req FeedbackDeleteRequest) (int, error) {
	// Refuse feedback withdrawals against nil or uninitialized runtimes.
	if r == nil || r.wired == nil {
		return 0, errors.New("embedded agent runtime is not initialized")
	}
	return r.wired.DeleteFeedback(ctx, req)
}
