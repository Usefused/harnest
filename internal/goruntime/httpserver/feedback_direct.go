// Package httpserver direct feedback methods execute user feedback without HTTP transport for embedded Runtime.Run callers.
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/feedback"
	"harnest.dev/harnest/internal/goruntime/security"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// RecordDirectResponse records a completed direct Runtime.Run or Runtime.Resume turn so feedback can bind ownership.
func (s *Server) RecordDirectResponse(ctx context.Context, responseID, userID, sessionID string) {
	id := strings.TrimSpace(responseID)
	// Ignore blank response IDs that cannot be addressed by subsequent feedback calls.
	if s == nil || id == "" {
		return
	}
	owner := normalizeDirectFeedbackUser(userID)
	sessID := strings.TrimSpace(sessionID)
	payload := map[string]any{"id": id, "sessionId": sessID, "status": "completed"}
	s.recordResponse(ctx, id, owner, sessID, "completed", payload, "")
}

// GetFeedbackDirect reads the active feedback form, stored vote, revision, and expiry for a direct turn without HTTP.
func (s *Server) GetFeedbackDirect(ctx context.Context, req contract.FeedbackGetRequest) (contract.FeedbackStateResult, error) {
	// Refuse direct feedback reads when feedback support is disabled or unlinked.
	if err := s.requireDirectFeedbackEnabled(); err != nil {
		return contract.FeedbackStateResult{}, err
	}
	respID := strings.TrimSpace(req.ResponseID)
	owner, sessID, err := s.verifyDirectFeedbackOwner(ctx, respID, req.SessionID, req.UserID)
	if err != nil {
		return contract.FeedbackStateResult{}, err
	}
	entry, code := s.readDirectFeedbackEntry(ctx, owner, sessID, respID)
	// Map internal storage or ownership conflicts onto typed sentinel errors.
	if code != http.StatusOK {
		return contract.FeedbackStateResult{}, directFeedbackCodeError(code)
	}
	return directFeedbackResult(entry, s.feedbackState.activeForm()), nil
}

// SubmitFeedbackDirect validates, hooks, persists, and outboxes a user vote directly without HTTP framing.
func (s *Server) SubmitFeedbackDirect(ctx context.Context, req contract.FeedbackSubmitRequest) (contract.FeedbackStateResult, error) {
	// Refuse direct feedback submissions when feedback support is disabled or unlinked.
	if err := s.requireDirectFeedbackEnabled(); err != nil {
		return contract.FeedbackStateResult{}, err
	}
	respID := strings.TrimSpace(req.ResponseID)
	owner, sessID, err := s.verifyDirectFeedbackOwner(ctx, respID, req.SessionID, req.UserID)
	if err != nil {
		return contract.FeedbackStateResult{}, err
	}
	activeForm := s.feedbackState.activeForm()
	vote, err := validateDirectFeedbackVote(req, activeForm)
	if err != nil {
		return contract.FeedbackStateResult{}, err
	}
	principal := contract.Principal{UserID: owner, Claims: req.Claims}
	hookPayload := buildDirectFeedbackPayload("put", respID, sessID, vote)
	// Allow PhaseFeedbackBefore hooks to audit or reject programmatic votes.
	if err := s.runDirectFeedbackBefore(ctx, principal, sessID, hookPayload); err != nil {
		return contract.FeedbackStateResult{}, err
	}
	entry, code := s.mutateDirectFeedbackEntry(ctx, owner, sessID, respID, vote, req.ExpectedRevision)
	// Emit PhaseFeedbackOnError hooks and return sentinel errors on conflict or storage failures.
	if code != http.StatusOK {
		s.runDirectFeedbackError(ctx, principal, sessID, hookPayload, code, feedbackMutationErrorDetail(code))
		return contract.FeedbackStateResult{}, directFeedbackCodeError(code)
	}
	s.finalizeDirectFeedbackMutation(ctx, principal, sessID, respID, entry.Revision, hookPayload)
	return directFeedbackResult(entry, activeForm), nil
}

// DeleteFeedbackDirect withdraws an existing user vote directly without HTTP framing and returns the new revision.
func (s *Server) DeleteFeedbackDirect(ctx context.Context, req contract.FeedbackDeleteRequest) (int, error) {
	// Refuse direct feedback withdrawals when feedback support is disabled or unlinked.
	if err := s.requireDirectFeedbackEnabled(); err != nil {
		return 0, err
	}
	respID := strings.TrimSpace(req.ResponseID)
	owner, sessID, err := s.verifyDirectFeedbackOwner(ctx, respID, req.SessionID, req.UserID)
	if err != nil {
		return 0, err
	}
	principal := contract.Principal{UserID: owner, Claims: req.Claims}
	hookPayload := map[string]any{"action": "delete", "response_id": respID, "session_id": sessID}
	entry, code := s.mutateDirectFeedbackEntry(ctx, owner, sessID, respID, nil, req.ExpectedRevision)
	// Emit PhaseFeedbackOnError hooks and surface conflict or not-found errors cleanly.
	if code != http.StatusOK {
		s.runDirectFeedbackError(ctx, principal, sessID, hookPayload, code, feedbackMutationErrorDetail(code))
		return 0, directFeedbackCodeError(code)
	}
	s.finalizeDirectFeedbackMutation(ctx, principal, sessID, respID, entry.Revision, hookPayload)
	return entry.Revision, nil
}

// requireDirectFeedbackEnabled verifies the server has feedback compiled in and enabled.
func (s *Server) requireDirectFeedbackEnabled() error {
	// Reject calls when the feedback feature is unlinked or disabled in runtime configuration.
	if s == nil || !features.Feedback || !s.feedbackEnabled() || s.feedbackState == nil {
		return contract.ErrFeedbackDisabled
	}
	return nil
}

// normalizeDirectFeedbackUser defaults omitted host user IDs to security.AnonymousUserID for consistent ownership.
func normalizeDirectFeedbackUser(userID string) string {
	trimmed := strings.TrimSpace(userID)
	// Keep omitted user IDs aligned with the runtime's neutral anonymous principal.
	if trimmed == "" {
		return security.AnonymousUserID
	}
	return trimmed
}

// verifyDirectFeedbackOwner validates responseID presence and checks durable run-status ownership when available.
func (s *Server) verifyDirectFeedbackOwner(ctx context.Context, respID, sessionID, userID string) (string, string, error) {
	// Require a non-empty response ID on every programmatic feedback operation.
	if respID == "" {
		return "", "", fmt.Errorf("%w: response_id is required", contract.ErrFeedbackInvalid)
	}
	owner := normalizeDirectFeedbackUser(userID)
	sessID := strings.TrimSpace(sessionID)
	// Skip durability cross-check when no DurabilityStore is configured.
	if s.durability == nil {
		return owner, sessID, nil
	}
	rec, err := s.durability.GetRunStatus(ctx, respID)
	if err != nil {
		return "", "", fmt.Errorf("internal feedback error")
	}
	// Allow feedback keyed by caller identity when no RunStatusRecord was persisted for this response.
	if rec == nil {
		return owner, sessID, nil
	}
	// Reject cross-user or cross-session feedback access consistently with HTTP endpoints.
	if rec.UserID != owner || (sessID != "" && rec.SessionID != "" && rec.SessionID != sessID) {
		return "", "", contract.ErrFeedbackNotFound
	}
	return owner, firstNonEmptyStr(sessID, rec.SessionID), nil
}

// readDirectFeedbackEntry loads feedback state from DurableFeedbackStore when configured or from feedbackState.
func (s *Server) readDirectFeedbackEntry(ctx context.Context, owner, sessID, respID string) (feedbackStateEntry, int) {
	// Prefer the durable store as the authoritative read source when configured.
	if s.durableFeedback != nil {
		st, err := s.durableFeedback.Read(ctx, s.feedbackKey(owner, respID))
		if err == nil {
			entry := durableStateToEntry(st, sessID)
			s.feedbackState.hydrate(entry)
			return entry, http.StatusOK
		}
		if !errors.Is(err, feedback.ErrFeedbackNotFound) {
			return feedbackStateEntry{}, http.StatusInternalServerError
		}
	}
	entry, allowed := s.feedbackState.readOrInit(owner, sessID, respID)
	// Reject cross-owner or cross-session reads when in-memory eligibility denies access.
	if !allowed {
		return feedbackStateEntry{}, http.StatusNotFound
	}
	return entry, http.StatusOK
}

// mutateDirectFeedbackEntry persists a vote replacement or withdrawal through DurableFeedbackStore or feedbackState.
func (s *Server) mutateDirectFeedbackEntry(ctx context.Context, owner, sessID, respID string, vote *feedbackVoteWire, expectedRev *int) (feedbackStateEntry, int) {
	// Guard against cross-owner or cross-session writes before mutating durable state.
	if !s.feedbackState.canMutate(owner, sessID, respID) {
		return feedbackStateEntry{}, http.StatusNotFound
	}
	// Write directly to DurableFeedbackStore when wired.
	if s.durableFeedback != nil {
		return s.replaceDirectDurableFeedbackEntry(ctx, owner, sessID, respID, vote, expectedRev)
	}
	return s.feedbackState.mutate(owner, sessID, respID, vote, expectedRev)
}

// replaceDirectDurableFeedbackEntry registers the feedback slot if absent and applies CAS vote replacement.
func (s *Server) replaceDirectDurableFeedbackEntry(ctx context.Context, owner, sessID, respID string, vote *feedbackVoteWire, expectedRev *int) (feedbackStateEntry, int) {
	key := s.feedbackKey(owner, respID)
	exp := time.Now().UTC().Add(time.Duration(s.feedbackState.expiryUnix(time.Now().UTC())-time.Now().UTC().Unix()) * time.Second)
	if _, err := s.durableFeedback.Register(ctx, key, exp); err != nil {
		return feedbackStateEntry{}, http.StatusInternalServerError
	}
	var fv *feedback.FeedbackVote
	// Preserve nil for vote withdrawals while copying structured fields for active votes.
	if vote != nil {
		fv = &feedback.FeedbackVote{Rating: vote.Rating, Reason: vote.Reason, Comment: vote.Comment, Correction: vote.Correction}
	}
	st, err := s.durableFeedback.Replace(ctx, key, fv, expectedRev)
	if err != nil {
		return feedbackStateEntry{}, mapDurableFeedbackErr(err)
	}
	entry := durableStateToEntry(st, sessID)
	s.feedbackState.hydrate(entry)
	return entry, http.StatusOK
}

// validateDirectFeedbackVote enforces the active form's rating, reason, comment, and correction rules.
func validateDirectFeedbackVote(req contract.FeedbackSubmitRequest, form map[string]any) (*feedbackVoteWire, error) {
	// Accept only canonical "positive" and "negative" rating values.
	if req.Rating != "positive" && req.Rating != "negative" {
		return nil, fmt.Errorf("%w: rating must be positive or negative", contract.ErrFeedbackInvalid)
	}
	if err := validateDirectFeedbackReason(req.Rating, req.Reason, form); err != nil {
		return nil, err
	}
	if err := validateDirectFeedbackText("comment", req.Comment, formMaxLength(form, "maxCommentLength", 0)); err != nil {
		return nil, err
	}
	if err := validateDirectFeedbackText("correction", req.Correction, formMaxLength(form, "maxCorrectionLength", 0)); err != nil {
		return nil, err
	}
	return &feedbackVoteWire{
		Rating:     req.Rating,
		Reason:     req.Reason,
		Comment:    req.Comment,
		Correction: req.Correction,
	}, nil
}

// validateDirectFeedbackReason checks requireReason, length bounds, and allowed choice codes for rating.
func validateDirectFeedbackReason(rating, reason string, form map[string]any) error {
	allowed, reqReason := formRatingRules(form, rating)
	// Require a reason code whenever the active form marks requireReason=true.
	if reason == "" {
		if reqReason {
			return fmt.Errorf("%w: reason is required for this rating", contract.ErrFeedbackInvalid)
		}
		return nil
	}
	// Reject overlong or unlisted reason codes consistently with HTTP validation.
	if len(reason) > 64 {
		return fmt.Errorf("%w: reason exceeds 64 characters", contract.ErrFeedbackInvalid)
	}
	if !allowed[reason] {
		return fmt.Errorf("%w: unknown reason for this rating", contract.ErrFeedbackInvalid)
	}
	return nil
}

// validateDirectFeedbackText enforces non-whitespace and max-length rules for optional comment or correction text.
func validateDirectFeedbackText(field, text string, maxLen int) error {
	// Allow omitted text fields unconditionally.
	if text == "" {
		return nil
	}
	// Reject whitespace-only text and enforce form max-length limits (0 means disabled).
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: %s must contain non-whitespace text", contract.ErrFeedbackInvalid, field)
	}
	if maxLen <= 0 || len(text) > maxLen {
		return fmt.Errorf("%w: invalid %s for this form", contract.ErrFeedbackInvalid, field)
	}
	return nil
}

// buildDirectFeedbackPayload constructs the canonical hook payload for a direct feedback write.
func buildDirectFeedbackPayload(action, respID, sessID string, vote *feedbackVoteWire) map[string]any {
	return map[string]any{
		"action":      action,
		"response_id": respID,
		"session_id":  sessID,
		"rating":      vote.Rating,
		"reason":      vote.Reason,
		"comment":     vote.Comment,
		"correction":  vote.Correction,
	}
}

// buildDirectFeedbackHookRequest constructs a transport-free HookRequest for direct feedback lifecycle phases.
func (s *Server) buildDirectFeedbackHookRequest(phase string, principal contract.Principal, sessID string, payload map[string]any) contract.HookRequest {
	req := s.buildHTTPHookRequest(phase, nil, principal, payload)
	req.SessionID = sessID
	return req
}

// runDirectFeedbackBefore invokes PhaseFeedbackBefore hooks and surfaces rejections as ErrFeedbackRejected.
func (s *Server) runDirectFeedbackBefore(ctx context.Context, principal contract.Principal, sessID string, payload map[string]any) error {
	// Allow immediately when no lifecycle HookExecutor is wired.
	if s.hooks == nil {
		return nil
	}
	resp, err := s.hooks.RunPhase(ctx, s.buildDirectFeedbackHookRequest(contract.PhaseFeedbackBefore, principal, sessID, payload))
	if err == nil && resp.Error == "" && resp.StatusCode < http.StatusBadRequest {
		return nil
	}
	status := resolveHookErrorStatus(resp.StatusCode, err, http.StatusBadRequest)
	detail := "Feedback rejected"
	// Preserve explicit hook rejection messages while masking unexpected Go transport errors.
	if err == nil && resp.Error != "" {
		detail = resp.Error
	}
	s.runDirectFeedbackError(ctx, principal, sessID, payload, status, detail)
	return fmt.Errorf("%w: %s", contract.ErrFeedbackRejected, sanitizeFeedbackErrorText(status, detail))
}

// runDirectFeedbackAfter invokes PhaseFeedbackAfter hooks best-effort after a committed feedback mutation.
func (s *Server) runDirectFeedbackAfter(ctx context.Context, principal contract.Principal, sessID string, payload map[string]any) {
	if s.hooks == nil {
		return
	}
	_, _ = s.hooks.RunPhase(ctx, s.buildDirectFeedbackHookRequest(contract.PhaseFeedbackAfter, principal, sessID, payload))
}

// runDirectFeedbackError invokes PhaseFeedbackOnError hooks best-effort when direct feedback fails.
func (s *Server) runDirectFeedbackError(ctx context.Context, principal contract.Principal, sessID string, basePayload map[string]any, status int, errMsg string) {
	if s.hooks == nil {
		return
	}
	payload := shallowCopyMap(basePayload)
	payload["status_code"] = status
	payload["error"] = sanitizeFeedbackErrorText(status, errMsg)
	_, _ = s.hooks.RunPhase(ctx, s.buildDirectFeedbackHookRequest(contract.PhaseFeedbackOnError, principal, sessID, payload))
}

// finalizeDirectFeedbackMutation records the committed revision to the feedback outbox and runs PhaseFeedbackAfter.
func (s *Server) finalizeDirectFeedbackMutation(ctx context.Context, principal contract.Principal, sessID, respID string, revision int, hookPayload map[string]any) {
	hookPayload["revision"] = revision
	redacted := redactedFeedbackAfterPayload(hookPayload)
	if s.feedbackOutbox != nil {
		_, _ = s.feedbackOutbox.Enqueue(ctx, respID, revision, redacted)
	}
	s.runDirectFeedbackAfter(ctx, principal, sessID, redacted)
}

// directFeedbackResult converts an internal feedbackStateEntry and active form into contract.FeedbackStateResult.
func directFeedbackResult(entry feedbackStateEntry, form map[string]any) contract.FeedbackStateResult {
	var vote *contract.FeedbackVote
	if entry.Vote != nil {
		vote = &contract.FeedbackVote{
			Rating:     entry.Vote.Rating,
			Reason:     entry.Vote.Reason,
			Comment:    entry.Vote.Comment,
			Correction: entry.Vote.Correction,
		}
	}
	return contract.FeedbackStateResult{
		ResponseID: entry.ResponseID,
		Form:       form,
		Vote:       vote,
		Revision:   entry.Revision,
		ExpiresAt:  entry.ExpiresAt,
	}
}

// directFeedbackCodeError translates internal status codes from feedbackState or DurableFeedbackStore into sentinel errors.
func directFeedbackCodeError(code int) error {
	// Preserve distinct sentinel errors for stale optimistic-lock conflicts and missing responses.
	switch {
	case code == http.StatusPreconditionFailed:
		return contract.ErrFeedbackStale
	case code == http.StatusNotFound:
		return contract.ErrFeedbackNotFound
	default:
		return fmt.Errorf("internal feedback error")
	}
}
