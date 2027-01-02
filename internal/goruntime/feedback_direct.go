// Package goruntime exposes direct programmatic feedback helpers on WiredRuntime for embedded Runtime.Run callers.
package goruntime

import (
	"context"
	"errors"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// RecordDirectTurn registers a completed direct Runtime.Run or Runtime.Resume turn for programmatic feedback ownership.
func (rt *WiredRuntime) RecordDirectTurn(ctx context.Context, runID, userID, sessionID string, status contract.Status) {
	// Only finished turns with an active server and response ID are eligible for user feedback.
	if rt == nil || rt.Runtime == nil || rt.Server == nil || status != contract.StatusDone || runID == "" {
		return
	}
	rt.Server.RecordDirectResponse(ctx, runID, userID, sessionID)
}

// GetFeedback returns the feedback form, stored vote, revision, and expiry for one direct turn without HTTP.
func (rt *WiredRuntime) GetFeedback(ctx context.Context, req contract.FeedbackGetRequest) (contract.FeedbackStateResult, error) {
	// Refuse calls against uninitialized runtimes.
	if rt == nil || rt.Runtime == nil || rt.Server == nil {
		return contract.FeedbackStateResult{}, errors.New("embedded agent runtime is not initialized")
	}
	return rt.Server.GetFeedbackDirect(ctx, req)
}

// SubmitFeedback validates and stores a user feedback vote for one direct turn without HTTP.
func (rt *WiredRuntime) SubmitFeedback(ctx context.Context, req contract.FeedbackSubmitRequest) (contract.FeedbackStateResult, error) {
	// Refuse calls against uninitialized runtimes.
	if rt == nil || rt.Runtime == nil || rt.Server == nil {
		return contract.FeedbackStateResult{}, errors.New("embedded agent runtime is not initialized")
	}
	return rt.Server.SubmitFeedbackDirect(ctx, req)
}

// DeleteFeedback withdraws a user feedback vote for one direct turn without HTTP and returns the new revision.
func (rt *WiredRuntime) DeleteFeedback(ctx context.Context, req contract.FeedbackDeleteRequest) (int, error) {
	// Refuse calls against uninitialized runtimes.
	if rt == nil || rt.Runtime == nil || rt.Server == nil {
		return 0, errors.New("embedded agent runtime is not initialized")
	}
	return rt.Server.DeleteFeedbackDirect(ctx, req)
}
