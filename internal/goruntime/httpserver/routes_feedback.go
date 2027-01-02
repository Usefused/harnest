// Package httpserver feedback routes expose the v0.5.1 owner-scoped response/session feedback
// API and the reviewer inbox (/responses/{responseId}/feedback, /sessions/{sessionId}/feedback,
// and /feedback/inbox[/{responseId}]).
package httpserver

import (
	"crypto/rand"
	"crypto/sha3"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/feedback"
	"harnest.dev/harnest/internal/goruntime/security"
)

const (
	feedbackRetentionDuration = 30 * 24 * time.Hour
	feedbackAnonCookieName    = "_harnest_fb_anon"
	maxBatchFeedbackIDs       = 50
)

// validFeedbackReasons enumerates the reason codes advertised by defaultFeedbackForm per rating.
var validFeedbackReasons = map[string]map[string]bool{
	"positive": {"helpful": true, "resolved": true},
	"negative": {"incorrect_answer": true, "incomplete": true, "wrong_tool": true, "too_slow": true},
}

// feedbackVoteWire models the v0.5.1 user feedback vote object rendered by feedback.js.
type feedbackVoteWire struct {
	Rating     string `json:"rating"`
	Reason     string `json:"reason,omitempty"`
	Comment    string `json:"comment,omitempty"`
	Correction string `json:"correction,omitempty"`
}

// feedbackStateEntry tracks revision, expiry, vote, and reviewer status for one responseId.
type feedbackStateEntry struct {
	ResponseID string
	SessionID  string
	UserID     string
	Vote       *feedbackVoteWire
	Revision   int
	ExpiresAt  int64
	UpdatedAt  int64
	Reviewed   bool
}

// feedbackStateStore maintains thread-safe v0.5.1 feedback states bridged with optional contract.FeedbackStore.
type feedbackStateStore struct {
	mu        sync.Mutex
	byResp    map[string]*feedbackStateEntry
	retention time.Duration
	form      map[string]any
}

// newFeedbackStateStoreWithConfig constructs a feedback state tracker applying custom TTL and form overrides when set.
func newFeedbackStateStoreWithConfig(cfg *contract.FeedbackConfig) *feedbackStateStore {
	retention := feedbackRetentionDuration
	// Override default 30-day retention when a positive TTLSeconds is configured.
	if cfg != nil && cfg.TTLSeconds > 0 {
		retention = time.Duration(cfg.TTLSeconds * float64(time.Second))
	}
	var customForm map[string]any
	// Copy custom form metadata when supplied via FeedbackConfig or PhaseFeedbackConfigure.
	if cfg != nil && len(cfg.Form) > 0 {
		customForm = shallowCopyMap(cfg.Form)
	}
	return &feedbackStateStore{
		byResp:    map[string]*feedbackStateEntry{},
		retention: retention,
		form:      customForm,
	}
}

// activeForm returns a copy of the configured custom feedback form or the canonical v0.5.1 default form.
func (fs *feedbackStateStore) activeForm() map[string]any {
	// Return custom configured form metadata when present.
	if fs != nil && len(fs.form) > 0 {
		return shallowCopyMap(fs.form)
	}
	return defaultFeedbackForm()
}

// expiryUnix computes the Unix expiry timestamp from now using configured retention duration.
func (fs *feedbackStateStore) expiryUnix(now time.Time) int64 {
	dur := feedbackRetentionDuration
	// Use per-store retention duration when positive.
	if fs != nil && fs.retention > 0 {
		dur = fs.retention
	}
	return now.Add(dur).Unix()
}

// register ensures an eligible feedback state entry exists for (userID, sessionID, responseID).
func (fs *feedbackStateStore) register(userID, sessionID, responseID string) {
	// Skip blank response IDs.
	if responseID == "" {
		return
	}
	now := time.Now().UTC()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	// Keep existing vote/revision intact when responseID was already registered.
	if existing, ok := fs.byResp[responseID]; ok {
		// Fill session ID if the entry was initialized before session linkage was known.
		if existing.SessionID == "" {
			existing.SessionID = sessionID
		}
		return
	}
	fs.byResp[responseID] = &feedbackStateEntry{
		ResponseID: responseID,
		SessionID:  sessionID,
		UserID:     userID,
		Revision:   0,
		ExpiresAt:  fs.expiryUnix(now),
		UpdatedAt:  now.UnixMilli(),
	}
}

// readOrInit returns a cloned feedbackStateEntry for responseID owned by userID, or false on owner mismatch.
func (fs *feedbackStateStore) readOrInit(userID, sessionID, responseID string) (feedbackStateEntry, bool) {
	now := time.Now().UTC()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	entry, ok := fs.byResp[responseID]
	// Initialize a revision-0 entry when the response has no prior feedback state.
	if !ok {
		entry = &feedbackStateEntry{
			ResponseID: responseID,
			SessionID:  sessionID,
			UserID:     userID,
			Revision:   0,
			ExpiresAt:  fs.expiryUnix(now),
			UpdatedAt:  now.UnixMilli(),
		}
		fs.byResp[responseID] = entry
		return cloneFeedbackEntry(entry), true
	}
	// Enforce strict owner isolation while letting an anonymous browser cookie read an unvoted neutral response.
	if entry.UserID != "" && entry.UserID != userID && !canClaimAnonymousEntry(entry, userID) {
		return feedbackStateEntry{}, false
	}
	// Enforce session isolation when both stored and requested session IDs are non-empty.
	if sessionID != "" && entry.SessionID != "" && entry.SessionID != sessionID {
		return feedbackStateEntry{}, false
	}
	return cloneFeedbackEntry(entry), true
}

// mutate atomically updates or clears a vote when expectedRev is nil or matches current Revision.
func (fs *feedbackStateStore) mutate(userID, sessionID, responseID string, vote *feedbackVoteWire, expectedRev *int) (feedbackStateEntry, int) {
	now := time.Now().UTC()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	entry, ok := fs.byResp[responseID]
	// Create initial revision-0 entry when mutating a response for the first time.
	if !ok {
		entry = &feedbackStateEntry{
			ResponseID: responseID,
			SessionID:  sessionID,
			UserID:     userID,
			Revision:   0,
			ExpiresAt:  fs.expiryUnix(now),
			UpdatedAt:  now.UnixMilli(),
		}
		fs.byResp[responseID] = entry
	}
	// Claim ownership of an unvoted anonymous neutral entry on first cookie-scoped mutation.
	if canClaimAnonymousEntry(entry, userID) {
		entry.UserID = userID
	}
	// Hide foreign response feedback entries with 404.
	if (entry.UserID != "" && entry.UserID != userID) || (sessionID != "" && entry.SessionID != "" && entry.SessionID != sessionID) {
		return feedbackStateEntry{}, http.StatusNotFound
	}
	// Enforce optimistic concurrency control when If-Match was supplied.
	if expectedRev != nil && entry.Revision != *expectedRev {
		return feedbackStateEntry{}, http.StatusPreconditionFailed
	}
	entry.Vote = cloneFeedbackVote(vote)
	entry.Revision++
	entry.UpdatedAt = now.UnixMilli()
	entry.Reviewed = false
	return cloneFeedbackEntry(entry), http.StatusOK
}

// getForInbox fetches one feedback entry for reviewer inspection.
func (fs *feedbackStateStore) getForInbox(responseID, scopedUser string) (feedbackStateEntry, bool) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	entry, ok := fs.byResp[responseID]
	// Return false when missing or outside non-global caller scope.
	if !ok || (scopedUser != "" && entry.UserID != scopedUser) {
		return feedbackStateEntry{}, false
	}
	return cloneFeedbackEntry(entry), true
}

// updateReview updates reviewed status on an inbox entry with mandatory revision checking; vote mutations are rejected.
func (fs *feedbackStateStore) updateReview(responseID, scopedUser string, expectedRev int, reviewed *bool) (feedbackStateEntry, int) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	entry, ok := fs.byResp[responseID]
	// Hide missing or out-of-scope entries with 404.
	if !ok || (scopedUser != "" && entry.UserID != scopedUser) {
		return feedbackStateEntry{}, http.StatusNotFound
	}
	// Reject stale reviewer mutations when revision does not match.
	if entry.Revision != expectedRev {
		return feedbackStateEntry{}, http.StatusPreconditionFailed
	}
	// Apply reviewed toggle when provided.
	if reviewed != nil {
		entry.Reviewed = *reviewed
	}
	entry.UpdatedAt = time.Now().UTC().UnixMilli()
	return cloneFeedbackEntry(entry), http.StatusOK
}

// snapshotAll returns all tracked entries matching optional scopedUser, ordered newest-first.
func (fs *feedbackStateStore) snapshotAll(scopedUser string) []feedbackStateEntry {
	fs.mu.Lock()
	out := make([]feedbackStateEntry, 0, len(fs.byResp))
	for _, entry := range fs.byResp {
		// Scope to user when caller lacks global reviewer privileges.
		if scopedUser != "" && entry.UserID != scopedUser {
			continue
		}
		out = append(out, cloneFeedbackEntry(entry))
	}
	fs.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		// Tie-break equal timestamps by ResponseID ascending for stable keyset pagination.
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].ResponseID < out[j].ResponseID
	})
	return out
}

// hydrate stores a snapshot read from DurableFeedbackStore in the in-memory tracker cache.
func (fs *feedbackStateStore) hydrate(entry feedbackStateEntry) {
	// Skip entries lacking a response identifier.
	if entry.ResponseID == "" {
		return
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	cp := entry
	cp.Vote = cloneFeedbackVote(entry.Vote)
	fs.byResp[entry.ResponseID] = &cp
}

// canMutate reports whether (userID, sessionID) is allowed to mutate responseID based on any cached entry.
func (fs *feedbackStateStore) canMutate(userID, sessionID, responseID string) bool {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	entry, ok := fs.byResp[responseID]
	// Permit mutation when no conflicting cached entry exists yet.
	if !ok {
		return true
	}
	// Permit mutation by the owning principal or by an anonymous cookie claiming an unvoted neutral response.
	return (entry.UserID == "" || entry.UserID == userID || canClaimAnonymousEntry(entry, userID)) &&
		(sessionID == "" || entry.SessionID == "" || entry.SessionID == sessionID)
}

// isAnonymousFeedbackOwner reports whether uid represents an unauthenticated neutral/anonymous identity.
func isAnonymousFeedbackOwner(uid string) bool {
	trimmed := strings.TrimSpace(uid)
	// Match empty and canonical neutral/anonymous identifiers used when no auth hook is configured.
	return trimmed == "" || trimmed == security.AnonymousUserID || strings.EqualFold(trimmed, "anonymous") || strings.EqualFold(trimmed, "default")
}

// canClaimAnonymousEntry reports whether an anon:-scoped browser cookie may claim an unvoted neutral entry.
func canClaimAnonymousEntry(entry *feedbackStateEntry, userID string) bool {
	// Only unvoted revision-0 neutral entries may be claimed by a cookie-scoped anonymous caller.
	return entry != nil && entry.Revision == 0 && isAnonymousFeedbackOwner(entry.UserID) && strings.HasPrefix(userID, "anon:")
}

// cloneFeedbackEntry deep-copies a feedbackStateEntry and its optional vote pointer.
func cloneFeedbackEntry(src *feedbackStateEntry) feedbackStateEntry {
	cp := *src
	cp.Vote = cloneFeedbackVote(src.Vote)
	return cp
}

// cloneFeedbackVote copies a non-nil feedbackVoteWire pointer.
func cloneFeedbackVote(v *feedbackVoteWire) *feedbackVoteWire {
	// Preserve nil when no vote is currently active.
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// defaultFeedbackForm returns the canonical v0.5.1 language-independent feedback form metadata.
func defaultFeedbackForm() map[string]any {
	return map[string]any{
		"prompt": "Was this helpful?",
		"positive": map[string]any{
			"label": "Helpful",
			"reasons": []map[string]any{
				{"code": "helpful", "label": "Helpful"},
				{"code": "resolved", "label": "Resolved my issue"},
			},
			"requireReason": false,
		},
		"negative": map[string]any{
			"label": "Not helpful",
			"reasons": []map[string]any{
				{"code": "incorrect_answer", "label": "Incorrect answer"},
				{"code": "incomplete", "label": "Incomplete answer"},
				{"code": "wrong_tool", "label": "Wrong tool"},
				{"code": "too_slow", "label": "Too slow"},
			},
			"requireReason": false,
		},
		"maxCommentLength":    0,
		"maxCorrectionLength": 0,
		"playground":          true,
	}
}

// mountFeedbackRoutes registers the canonical v0.5.1 response, session, and reviewer inbox feedback routes.
func (s *Server) mountFeedbackRoutes() {
	s.mux.HandleFunc("GET /responses/{responseId}/feedback", s.handleGetResponseFeedback)
	s.mux.HandleFunc("PUT /responses/{responseId}/feedback", s.handlePutResponseFeedback)
	s.mux.HandleFunc("DELETE /responses/{responseId}/feedback", s.handleDeleteResponseFeedback)
	s.mux.HandleFunc("GET /sessions/{sessionId}/feedback", s.handleGetSessionFeedback)
	s.mux.HandleFunc("HEAD /feedback/inbox", s.handleHeadFeedbackInbox)
	s.mux.HandleFunc("GET /feedback/inbox", s.handleGetFeedbackInbox)
	s.mux.HandleFunc("GET /feedback/inbox/{responseId}", s.handleGetFeedbackInboxItem)
	s.mux.HandleFunc("PUT /feedback/inbox/{responseId}", s.handlePutFeedbackInboxItem)
}

// requireFeedbackSameOrigin rejects cross-origin browser requests with HTTP 403 to prevent CSRF.
func requireFeedbackSameOrigin(w http.ResponseWriter, r *http.Request) bool {
	// Reuse the server's Origin / Sec-Fetch-Site validator matching v0.5.1 feedback_http.py.
	if !sameWorkOrigin(r) {
		writeErrorJSON(w, http.StatusForbidden, "Cross-origin feedback is unavailable")
		return false
	}
	return true
}

// newPQOpaqueToken mints a 256-bit CSPRNG hex token for post-quantum resistant anonymous session cookies.
func newPQOpaqueToken() string {
	var raw [32]byte
	// crypto/rand uses OS CSPRNG; fall back to newUUIDHex doubled only on impossible read error.
	if _, err := rand.Read(raw[:]); err != nil {
		return newUUIDHex() + newUUIDHex()
	}
	return hex.EncodeToString(raw[:])
}

// hashAnonFeedbackCookie converts an opaque cookie token into a SHA3-256 owner key digest.
func hashAnonFeedbackCookie(raw string) string {
	sum := sha3.Sum256([]byte(strings.TrimSpace(raw)))
	return "anon:" + hex.EncodeToString(sum[:16])
}

// isAuthenticatedFeedbackPrincipal reports whether principal identifies a verified non-anonymous user.
func (s *Server) isAuthenticatedFeedbackPrincipal(principal contract.Principal) bool {
	// Treat requests as anonymous when no authenticator is installed.
	if s.auth == nil {
		return false
	}
	return !isAnonymousFeedbackOwner(principal.UserID)
}

// resolveFeedbackOwnerKey scopes anonymous local feedback by an opaque cookie digest when present.
func (s *Server) resolveFeedbackOwnerKey(r *http.Request, principal contract.Principal) string {
	// Keep authenticated principals isolated strictly by their verified UserID.
	if s.isAuthenticatedFeedbackPrincipal(principal) {
		return principal.UserID
	}
	cookie, err := r.Cookie(feedbackAnonCookieName)
	// Fall back to the neutral anonymous principal when no browser cookie was supplied.
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return principal.UserID
	}
	return hashAnonFeedbackCookie(cookie.Value)
}

// ensureFeedbackWriteOwnerKey resolves the owner key for mutating calls, minting _harnest_fb_anon when anonymous.
func (s *Server) ensureFeedbackWriteOwnerKey(w http.ResponseWriter, r *http.Request, principal contract.Principal) string {
	// Authenticated callers are always scoped by their verified UserID without anon cookies.
	if s.isAuthenticatedFeedbackPrincipal(principal) {
		return principal.UserID
	}
	cookie, err := r.Cookie(feedbackAnonCookieName)
	// Reuse an existing non-empty anonymous cookie without overwriting it.
	if err == nil && strings.TrimSpace(cookie.Value) != "" {
		return hashAnonFeedbackCookie(cookie.Value)
	}
	token := newPQOpaqueToken()
	http.SetCookie(w, &http.Cookie{
		Name:     feedbackAnonCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
		MaxAge:   int(feedbackRetentionDuration.Seconds()),
	})
	return hashAnonFeedbackCookie(token)
}

// feedbackKey builds the scoped FeedbackKey for the active agent, owner, and response ID.
func (s *Server) feedbackKey(ownerKey, respID string) feedback.FeedbackKey {
	return feedback.FeedbackKey{
		Agent:      s.doc.Metadata.Name,
		ResponseID: respID,
		Owner:      ownerKey,
	}
}

// durableStateToEntry converts a feedback.FeedbackState into the HTTP layer's feedbackStateEntry.
func durableStateToEntry(st feedback.FeedbackState, sessionID string) feedbackStateEntry {
	var vote *feedbackVoteWire
	// Copy vote fields when the durable record carries an active vote.
	if st.Vote != nil {
		vote = &feedbackVoteWire{
			Rating:     st.Vote.Rating,
			Reason:     st.Vote.Reason,
			Comment:    st.Vote.Comment,
			Correction: st.Vote.Correction,
		}
	}
	return feedbackStateEntry{
		ResponseID: st.Key.ResponseID,
		SessionID:  sessionID,
		UserID:     st.Key.Owner,
		Vote:       vote,
		Revision:   st.Revision,
		ExpiresAt:  st.ExpiresAt.UTC().Unix(),
		UpdatedAt:  st.UpdatedAt.UTC().UnixMilli(),
		Reviewed:   st.Reviewed,
	}
}

// redactedFeedbackAfterPayload strips free-text comment and correction fields from PhaseFeedbackAfter events.
func redactedFeedbackAfterPayload(src map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range []string{"action", "response_id", "session_id", "rating", "reason", "revision"} {
		// Copy only structured code-level metadata so user prose never leaks to after-hooks.
		if val, exists := src[key]; exists {
			out[key] = val
		}
	}
	return out
}

// handleGetResponseFeedback returns {form, vote, revision, expiresAt} with strong ETag for an owned response.
func (s *Server) handleGetResponseFeedback(w http.ResponseWriter, r *http.Request) {
	// Reject cross-origin feedback reads to prevent CSRF probing.
	if !requireFeedbackSameOrigin(w, r) {
		return
	}
	respID := strings.TrimSpace(r.PathValue("responseId"))
	principal, sessID, ok := s.verifyResponseFeedbackOwner(w, r, respID)
	// Abort when authentication or ownership check failed.
	if !ok {
		return
	}
	ownerKey := s.resolveFeedbackOwnerKey(r, principal)
	entry, code := s.readFeedbackEntry(r, ownerKey, sessID, respID)
	// Surface storage failures with a sanitized 500 or cross-owner probes with 404.
	if code != http.StatusOK {
		if code >= http.StatusInternalServerError {
			writeErrorJSON(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		writeErrorJSON(w, http.StatusNotFound, "Response not found")
		return
	}
	writeFeedbackStateJSON(w, http.StatusOK, entry, s.feedbackState.activeForm())
}

// readFeedbackEntry reads from DurableFeedbackStore when configured, falling back to feedbackState for new slots.
func (s *Server) readFeedbackEntry(r *http.Request, ownerKey, sessID, respID string) (feedbackStateEntry, int) {
	// Prefer the durable store as the authoritative read source when configured.
	if s.durableFeedback != nil {
		st, err := s.durableFeedback.Read(r.Context(), s.feedbackKey(ownerKey, respID))
		if err == nil {
			entry := durableStateToEntry(st, sessID)
			s.feedbackState.hydrate(entry)
			return entry, http.StatusOK
		}
		if !errors.Is(err, feedback.ErrFeedbackNotFound) {
			return feedbackStateEntry{}, http.StatusInternalServerError
		}
	}
	entry, allowed := s.feedbackState.readOrInit(ownerKey, sessID, respID)
	// Hide cross-owner or cross-session probes behind HTTP 404.
	if !allowed {
		return feedbackStateEntry{}, http.StatusNotFound
	}
	return entry, http.StatusOK
}

// handlePutResponseFeedback validates and stores a replacement vote on /responses/{responseId}/feedback.
func (s *Server) handlePutResponseFeedback(w http.ResponseWriter, r *http.Request) {
	// Reject cross-origin mutating feedback requests before touching state or hooks.
	if !requireFeedbackSameOrigin(w, r) {
		return
	}
	respID := strings.TrimSpace(r.PathValue("responseId"))
	principal, sessID, ok := s.verifyResponseFeedbackOwner(w, r, respID)
	// Abort when authentication or ownership check failed.
	if !ok {
		return
	}
	expectedRev, ok := parseIfMatchRevision(w, r.Header.Get("If-Match"))
	// Reject malformed If-Match headers with HTTP 412.
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	// Reject invalid JSON bodies.
	if !ok {
		return
	}
	activeForm := s.feedbackState.activeForm()
	vote, ok := parseV051FeedbackVoteWithForm(w, body, activeForm)
	// Stop if vote fields failed validation against the active form rules.
	if !ok {
		return
	}
	hookPayload := map[string]any{
		"action":      "put",
		"response_id": respID,
		"session_id":  sessID,
		"rating":      vote.Rating,
		"reason":      vote.Reason,
		"comment":     vote.Comment,
		"correction":  vote.Correction,
	}
	// Allow PhaseFeedbackBefore hooks to audit or reject feedback mutations.
	if !s.runFeedbackBefore(w, r, principal, sessID, hookPayload) {
		return
	}
	ownerKey := s.ensureFeedbackWriteOwnerKey(w, r, principal)
	entry, code := s.mutateFeedbackEntry(r, ownerKey, sessID, respID, vote, expectedRev)
	// Surface 404, 412, or sanitized 500 conflicts before writing outbox/mirror state.
	if code != http.StatusOK {
		s.runFeedbackError(r, principal, sessID, hookPayload, code, feedbackMutationErrorDetail(code))
		writeFeedbackMutationError(w, code)
		return
	}
	s.mirrorVoteToFeedbackStore(r, ownerKey, sessID, respID, vote)
	hookPayload["revision"] = entry.Revision
	s.enqueueFeedbackOutbox(r, respID, entry.Revision, redactedFeedbackAfterPayload(hookPayload))
	s.runFeedbackAfter(r, principal, sessID, redactedFeedbackAfterPayload(hookPayload))
	writeFeedbackStateJSON(w, http.StatusOK, entry, activeForm)
}

// mutateFeedbackEntry applies a vote replacement or withdrawal against DurableFeedbackStore (when wired) and feedbackState.
func (s *Server) mutateFeedbackEntry(r *http.Request, ownerKey, sessID, respID string, vote *feedbackVoteWire, expectedRev *int) (feedbackStateEntry, int) {
	// Reject cross-owner or cross-session writes before registering anything in DurableFeedbackStore.
	if !s.feedbackState.canMutate(ownerKey, sessID, respID) {
		return feedbackStateEntry{}, http.StatusNotFound
	}
	// Use DurableFeedbackStore as the authoritative write path when configured.
	if s.durableFeedback != nil {
		return s.replaceDurableFeedbackEntry(r, ownerKey, sessID, respID, vote, expectedRev)
	}
	return s.feedbackState.mutate(ownerKey, sessID, respID, vote, expectedRev)
}

// replaceDurableFeedbackEntry registers if needed and atomically replaces or clears a vote in DurableFeedbackStore.
func (s *Server) replaceDurableFeedbackEntry(r *http.Request, ownerKey, sessID, respID string, vote *feedbackVoteWire, expectedRev *int) (feedbackStateEntry, int) {
	key := s.feedbackKey(ownerKey, respID)
	exp := time.Now().UTC().Add(time.Duration(s.feedbackState.expiryUnix(time.Now().UTC())-time.Now().UTC().Unix()) * time.Second)
	if _, err := s.durableFeedback.Register(r.Context(), key, exp); err != nil {
		return feedbackStateEntry{}, http.StatusInternalServerError
	}
	var fv *feedback.FeedbackVote
	// Convert wire vote into durable FeedbackVote; nil signals withdrawal.
	if vote != nil {
		fv = &feedback.FeedbackVote{Rating: vote.Rating, Reason: vote.Reason, Comment: vote.Comment, Correction: vote.Correction}
	}
	st, err := s.durableFeedback.Replace(r.Context(), key, fv, expectedRev)
	// Map durable concurrency/lookup errors onto exact HTTP status codes.
	if err != nil {
		return feedbackStateEntry{}, mapDurableFeedbackErr(err)
	}
	entry := durableStateToEntry(st, sessID)
	s.feedbackState.hydrate(entry)
	return entry, http.StatusOK
}

// mapDurableFeedbackErr maps DurableFeedbackStore sentinel errors to HTTP status codes.
func mapDurableFeedbackErr(err error) int {
	if errors.Is(err, feedback.ErrStaleFeedback) {
		return http.StatusPreconditionFailed
	}
	if errors.Is(err, feedback.ErrFeedbackNotFound) {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

// feedbackMutationErrorDetail returns a safe status-scoped description for PhaseFeedbackOnError hooks.
func feedbackMutationErrorDetail(code int) string {
	if code >= http.StatusInternalServerError {
		return "internal error"
	}
	return "feedback mutation conflict"
}

// handleDeleteResponseFeedback withdraws the caller's vote and increments the revision tag without running before hooks.
func (s *Server) handleDeleteResponseFeedback(w http.ResponseWriter, r *http.Request) {
	// Reject cross-origin feedback withdrawals before modifying state.
	if !requireFeedbackSameOrigin(w, r) {
		return
	}
	respID := strings.TrimSpace(r.PathValue("responseId"))
	principal, sessID, ok := s.verifyResponseFeedbackOwner(w, r, respID)
	// Abort when authentication or ownership check failed.
	if !ok {
		return
	}
	expectedRev, ok := parseIfMatchRevision(w, r.Header.Get("If-Match"))
	// Reject malformed If-Match headers with HTTP 412.
	if !ok {
		return
	}
	hookPayload := map[string]any{
		"action":      "delete",
		"response_id": respID,
		"session_id":  sessID,
	}
	ownerKey := s.resolveFeedbackOwnerKey(r, principal)
	entry, code := s.mutateFeedbackEntry(r, ownerKey, sessID, respID, nil, expectedRev)
	// Surface 404, 412, or sanitized 500 errors cleanly.
	if code != http.StatusOK {
		s.runFeedbackError(r, principal, sessID, hookPayload, code, feedbackMutationErrorDetail(code))
		writeFeedbackMutationError(w, code)
		return
	}
	hookPayload["revision"] = entry.Revision
	s.enqueueFeedbackOutbox(r, respID, entry.Revision, redactedFeedbackAfterPayload(hookPayload))
	s.runFeedbackAfter(r, principal, sessID, redactedFeedbackAfterPayload(hookPayload))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", fmt.Sprintf("%q", strconv.Itoa(entry.Revision)))
	w.WriteHeader(http.StatusNoContent)
}

// handleGetSessionFeedback returns a map of responseId -> {form, vote, revision, expiresAt} for a session.
func (s *Server) handleGetSessionFeedback(w http.ResponseWriter, r *http.Request) {
	// Reject cross-origin batch feedback hydration requests.
	if !requireFeedbackSameOrigin(w, r) {
		return
	}
	sessID := strings.TrimSpace(r.PathValue("sessionId"))
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	// Enforce session ownership when a SessionStore is wired.
	if _, ok := s.checkSessionAccess(w, r, sessID, principal); !ok {
		return
	}
	ids := r.URL.Query()["responseId"]
	// Enforce v0.5.1 batch bounds of 1..50 responseId query parameters.
	if len(ids) == 0 || len(ids) > maxBatchFeedbackIDs {
		writeValidationError(w, []any{"query", "responseId"}, "value_error", "responseId count must be between 1 and 50", len(ids))
		return
	}
	ownerKey := s.resolveFeedbackOwnerKey(r, principal)
	out := s.collectSessionFeedbackResults(r, principal.UserID, ownerKey, sessID, ids)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// collectSessionFeedbackResults formats feedback state maps for explicit responseIds owned by the caller.
func (s *Server) collectSessionFeedbackResults(r *http.Request, runOwner, ownerKey, sessID string, ids []string) map[string]any {
	out := map[string]any{}
	form := s.feedbackState.activeForm()
	durableMap := s.readManyDurableFeedback(r, ownerKey, ids)
	for _, id := range ids {
		// Skip foreign or cross-session responseIds during batch hydration.
		if !s.canReadSessionResponseFeedback(r, runOwner, sessID, id) {
			continue
		}
		if st, found := durableMap[id]; found {
			entry := durableStateToEntry(st, sessID)
			s.feedbackState.hydrate(entry)
			out[id] = formatFeedbackResultMap(entry, form)
			continue
		}
		entry, allowed := s.feedbackState.readOrInit(ownerKey, sessID, id)
		// Include only entries owned by the requesting principal/cookie and session.
		if allowed {
			out[id] = formatFeedbackResultMap(entry, form)
		}
	}
	return out
}

// readManyDurableFeedback batch-loads existing durable feedback states for ids when DurableFeedbackStore is configured.
func (s *Server) readManyDurableFeedback(r *http.Request, ownerKey string, ids []string) map[string]feedback.FeedbackState {
	// Skip durable batch read when no DurableFeedbackStore is wired.
	if s.durableFeedback == nil || len(ids) == 0 {
		return nil
	}
	states, err := s.durableFeedback.ReadMany(r.Context(), s.doc.Metadata.Name, ownerKey, ids)
	// Return nil on lookup error so per-item checks degrade gracefully to feedbackState.
	if err != nil {
		return nil
	}
	return states
}

// canReadSessionResponseFeedback checks DurabilityStore ownership for a batch session feedback lookup.
func (s *Server) canReadSessionResponseFeedback(r *http.Request, userID, sessID, respID string) bool {
	// Allow tracker lookup when DurabilityStore has no record for respID.
	if s.durability == nil {
		return true
	}
	rec, err := s.durability.GetRunStatus(r.Context(), respID)
	// Allow fallback to feedbackState when not present in DurabilityStore.
	if err != nil || rec == nil {
		return true
	}
	return rec.UserID == userID && (rec.SessionID == "" || rec.SessionID == sessID)
}

// handleHeadFeedbackInbox checks reviewer access for the Playground feedback inbox tab.
func (s *Server) handleHeadFeedbackInbox(w http.ResponseWriter, r *http.Request) {
	// Reject cross-origin inbox access probes.
	if !requireFeedbackSameOrigin(w, r) {
		return
	}
	// Abort when authentication or reviewer claim check rejects access.
	if _, ok := s.authorizeFeedbackInbox(w, r); !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// handleGetFeedbackInbox lists filtered feedback votes and aggregate totals for the reviewer inbox.
func (s *Server) handleGetFeedbackInbox(w http.ResponseWriter, r *http.Request) {
	// Reject cross-origin inbox list requests.
	if !requireFeedbackSameOrigin(w, r) {
		return
	}
	scopedUser, ok := s.authorizeFeedbackInbox(w, r)
	// Abort when authentication or reviewer permission check failed.
	if !ok {
		return
	}
	sinceMilli, untilMilli, ok := parseInboxWindowParams(w, r)
	// Abort when since/until query bounds are malformed or inverted.
	if !ok {
		return
	}
	cursorTime, cursorID, err := feedback.DecodeInboxCursor(r.URL.Query().Get("cursor"))
	// Reject malformed pagination tokens cleanly before building the page.
	if err != nil {
		writeErrorJSON(w, http.StatusBadRequest, "Invalid feedback cursor")
		return
	}
	all, err := s.loadInboxEntries(r, scopedUser)
	// Return sanitized 500 if backing durable inbox read fails.
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	page := buildFeedbackInboxPage(r, all, s.feedbackState.activeForm(), cursorTime, cursorID, sinceMilli, untilMilli)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"items":      page.items,
		"nextCursor": page.nextCursor,
		"eligible":   page.eligible,
		"positive":   page.pos,
		"negative":   page.neg,
		"pending":    page.pending,
	})
}

// loadInboxEntries reads all voted entries from DurableFeedbackStore when configured, or from feedbackState otherwise.
func (s *Server) loadInboxEntries(r *http.Request, scopedUser string) ([]feedbackStateEntry, error) {
	// Fall back to in-memory tracker when no DurableFeedbackStore is configured.
	if s.durableFeedback == nil {
		return s.feedbackState.snapshotAll(scopedUser), nil
	}
	out := []feedbackStateEntry{}
	cursor := ""
	for {
		page, err := s.durableFeedback.Inbox(r.Context(), feedback.InboxQuery{
			Agent:  s.doc.Metadata.Name,
			Cursor: cursor,
			Limit:  500,
		})
		if err != nil {
			return nil, err
		}
		for _, st := range page.Items {
			// Enforce per-owner isolation for anonymous cookie-scoped inbox callers.
			if scopedUser != "" && st.Key.Owner != scopedUser {
				continue
			}
			entry := durableStateToEntry(st, "")
			out = append(out, entry)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	sort.Slice(out, func(i, j int) bool {
		// Tie-break equal timestamps by ResponseID ascending for stable keyset pagination.
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].ResponseID < out[j].ResponseID
	})
	return out, nil
}

// parseInboxWindowParams parses optional since/until epoch bounds (seconds or milliseconds) and rejects since >= until.
func parseInboxWindowParams(w http.ResponseWriter, r *http.Request) (*int64, *int64, bool) {
	q := r.URL.Query()
	since, ok := parseOptionalEpochMillis(w, q.Get("since"))
	if !ok {
		return nil, nil, false
	}
	until, ok := parseOptionalEpochMillis(w, q.Get("until"))
	if !ok {
		return nil, nil, false
	}
	// Match v0.5.1 validation rejecting empty or inverted [since, until) windows with 422.
	if since != nil && until != nil && *since >= *until {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Invalid completion window")
		return nil, nil, false
	}
	return since, until, true
}

// parseOptionalEpochMillis parses an optional non-negative Unix timestamp in seconds or milliseconds.
func parseOptionalEpochMillis(w http.ResponseWriter, raw string) (*int64, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, true
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || n < 0 {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Invalid completion window")
		return nil, false
	}
	// Convert Unix-second values (< 1e12, prior to 2001 in ms) into milliseconds to match UpdatedAt.
	if n < 1_000_000_000_000 {
		n *= 1000
	}
	return &n, true
}

// feedbackInboxPageResult captures filtered inbox rows, keyset cursor, and non-withdrawn cohort totals.
type feedbackInboxPageResult struct {
	items      []map[string]any
	nextCursor any
	eligible   int
	pos        int
	neg        int
	pending    int
}

// buildFeedbackInboxPage computes cohort totals (excluding withdrawn votes) and keyset-paginated inbox rows.
func buildFeedbackInboxPage(r *http.Request, all []feedbackStateEntry, form map[string]any, cursorTime time.Time, cursorID string, sinceMilli, untilMilli *int64) feedbackInboxPageResult {
	q := r.URL.Query()
	wantRating := strings.TrimSpace(q.Get("rating"))
	wantReason := strings.TrimSpace(q.Get("reason"))
	wantReviewed := strings.TrimSpace(q.Get("reviewed"))
	limit := parseQueryInt(q.Get("limit"), 25)
	// Clamp invalid or zero limits to 25.
	if limit <= 0 {
		limit = 25
	}
	res := feedbackInboxPageResult{items: []map[string]any{}}
	var lastEntry feedbackStateEntry
	for _, entry := range all {
		// Exclude withdrawn votes and entries outside the requested [since, until] window from cohort totals.
		if entry.Vote == nil || !withinInboxWindow(entry.UpdatedAt, sinceMilli, untilMilli) {
			continue
		}
		res.eligible++
		countInboxVoteTotals(entry, &res.pos, &res.neg, &res.pending)
		if !matchesInboxFilters(entry, wantRating, wantReason, wantReviewed) {
			continue
		}
		if !isAfterInboxCursor(entry, cursorTime, cursorID) {
			continue
		}
		if len(res.items) < limit {
			res.items = append(res.items, formatInboxItemMap(entry, form))
			lastEntry = entry
		} else if res.nextCursor == nil {
			// Record nextCursor on the first overflow item without breaking so cohort totals count the full window.
			res.nextCursor = feedback.EncodeInboxCursor(time.UnixMilli(lastEntry.UpdatedAt).UTC(), lastEntry.ResponseID)
		}
	}
	return res
}

// withinInboxWindow reports whether updatedAtMillis falls inside the optional [since, until] bounds.
func withinInboxWindow(updatedAtMillis int64, sinceMilli, untilMilli *int64) bool {
	if sinceMilli != nil && updatedAtMillis < *sinceMilli {
		return false
	}
	if untilMilli != nil && updatedAtMillis > *untilMilli {
		return false
	}
	return true
}

// isAfterInboxCursor reports whether entry falls strictly after the (cursorTime, cursorID) keyset boundary.
func isAfterInboxCursor(entry feedbackStateEntry, cursorTime time.Time, cursorID string) bool {
	if cursorID == "" {
		return true
	}
	cursorMilli := cursorTime.UnixMilli()
	if entry.UpdatedAt < cursorMilli {
		return true
	}
	return entry.UpdatedAt == cursorMilli && entry.ResponseID > cursorID
}

// countInboxVoteTotals increments positive, negative, and unreviewed counters for one voted entry.
func countInboxVoteTotals(entry feedbackStateEntry, pos, neg, pending *int) {
	// Tally positive versus negative ratings.
	if entry.Vote.Rating == "positive" {
		*pos++
	} else {
		*neg++
	}
	// Tally votes still awaiting human review.
	if !entry.Reviewed {
		*pending++
	}
}

// matchesInboxFilters checks rating, reason, and reviewed query filters against a voted entry.
func matchesInboxFilters(entry feedbackStateEntry, rating, reason, reviewed string) bool {
	// Filter by rating when specified.
	if rating != "" && entry.Vote.Rating != rating {
		return false
	}
	// Filter by reason code when specified.
	if reason != "" && entry.Vote.Reason != reason {
		return false
	}
	// Filter to reviewed entries when reviewed=true.
	if reviewed == "true" && !entry.Reviewed {
		return false
	}
	// Filter to unreviewed entries when reviewed=false.
	if reviewed == "false" && entry.Reviewed {
		return false
	}
	return true
}

// handleGetFeedbackInboxItem returns one inbox feedback entry by responseId.
func (s *Server) handleGetFeedbackInboxItem(w http.ResponseWriter, r *http.Request) {
	// Reject cross-origin inbox item reads.
	if !requireFeedbackSameOrigin(w, r) {
		return
	}
	scopedUser, ok := s.authorizeFeedbackInbox(w, r)
	// Abort if authentication or reviewer check failed.
	if !ok {
		return
	}
	entry, found := s.findInboxItem(r, r.PathValue("responseId"), scopedUser)
	// Return 404 when the response has no feedback entry in scope.
	if !found {
		writeErrorJSON(w, http.StatusNotFound, "Feedback not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, formatInboxItemMap(entry, s.feedbackState.activeForm()))
}

// findInboxItem locates a single inbox feedback entry from DurableFeedbackStore (when wired) or feedbackState.
func (s *Server) findInboxItem(r *http.Request, respID, scopedUser string) (feedbackStateEntry, bool) {
	// Prefer DurableFeedbackStore as the authoritative read source when configured.
	if s.durableFeedback != nil {
		if entry, found := s.findDurableInboxItem(r, respID, scopedUser); found {
			s.feedbackState.hydrate(entry)
			return entry, true
		}
	}
	return s.feedbackState.getForInbox(respID, scopedUser)
}

// findDurableInboxItem locates respID in DurableFeedbackStore within optional scopedUser boundaries.
func (s *Server) findDurableInboxItem(r *http.Request, respID, scopedUser string) (feedbackStateEntry, bool) {
	if scopedUser != "" {
		st, err := s.durableFeedback.Read(r.Context(), s.feedbackKey(scopedUser, respID))
		if err != nil {
			return feedbackStateEntry{}, false
		}
		return durableStateToEntry(st, ""), true
	}
	entries, err := s.loadInboxEntries(r, "")
	if err != nil {
		return feedbackStateEntry{}, false
	}
	for _, entry := range entries {
		if entry.ResponseID == respID {
			return entry, true
		}
	}
	return feedbackStateEntry{}, false
}

// handlePutFeedbackInboxItem updates reviewed status (or vote) for one feedback inbox entry.
func (s *Server) handlePutFeedbackInboxItem(w http.ResponseWriter, r *http.Request) {
	// Reject cross-origin reviewer mutation requests.
	if !requireFeedbackSameOrigin(w, r) {
		return
	}
	scopedUser, ok := s.authorizeFeedbackInbox(w, r)
	// Abort if authentication or reviewer check failed.
	if !ok {
		return
	}
	body, ok := s.readJSONObject(w, r)
	// Reject invalid JSON bodies.
	if !ok {
		return
	}
	expectedRev, reviewedPtr, valid := parseInboxReviewBody(w, body)
	// Abort when body fields failed validation or tried to mutate vote fields.
	if !valid {
		return
	}
	respID := r.PathValue("responseId")
	code := s.reviewInboxItem(r, respID, scopedUser, expectedRev, reviewedPtr)
	// Report 404, 412, or sanitized 500 conflicts cleanly.
	if code != http.StatusOK {
		writeFeedbackMutationError(w, code)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// reviewInboxItem updates review state in DurableFeedbackStore (when wired) and keeps feedbackState synchronized.
func (s *Server) reviewInboxItem(r *http.Request, respID, scopedUser string, expectedRev int, reviewedPtr *bool) int {
	// Hydrate cold in-memory cache from DurableFeedbackStore before checking revision.
	if s.durableFeedback != nil {
		existing, found := s.findInboxItem(r, respID, scopedUser)
		if !found {
			return http.StatusNotFound
		}
		reviewed := existing.Reviewed
		if reviewedPtr != nil {
			reviewed = *reviewedPtr
		}
		key := s.feedbackKey(existing.UserID, respID)
		st, err := s.durableFeedback.Review(r.Context(), key, reviewed, expectedRev)
		if err != nil {
			return mapDurableFeedbackErr(err)
		}
		s.feedbackState.hydrate(durableStateToEntry(st, existing.SessionID))
		return http.StatusOK
	}
	_, code := s.feedbackState.updateReview(respID, scopedUser, expectedRev, reviewedPtr)
	return code
}

// parseInboxReviewBody validates mandatory revision and optional reviewed flag on PUT /feedback/inbox/{responseId}.
func parseInboxReviewBody(w http.ResponseWriter, body map[string]any) (int, *bool, bool) {
	// Reject unknown keys and any attempt to mutate the user's vote from the reviewer inbox.
	if !hasOnlyKeys(body, "revision", "reviewed") {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Invalid review fields")
		return 0, nil, false
	}
	expectedRev, ok := parseRequiredReviewRevision(w, body)
	// Abort if revision is missing, null, non-integer, or negative.
	if !ok {
		return 0, nil, false
	}
	var reviewedPtr *bool
	// Extract optional boolean reviewed toggle.
	if revBool, isBool := body["reviewed"].(bool); isBool {
		reviewedPtr = &revBool
	}
	return expectedRev, reviewedPtr, true
}

// parseRequiredReviewRevision requires a non-negative integer revision on inbox review mutations.
func parseRequiredReviewRevision(w http.ResponseWriter, body map[string]any) (int, bool) {
	rawRev, exists := body["revision"]
	// Reject missing or null revisions so reviewer updates always carry optimistic concurrency guards.
	if !exists || rawRev == nil {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Invalid review fields")
		return 0, false
	}
	rev, ok := strictNonNegativeInt(rawRev)
	// Reject negative, fractional, or non-numeric revisions with 422.
	if !ok {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Invalid review fields")
		return 0, false
	}
	return rev, true
}

// authorizeFeedbackInbox requires harnest:feedback:review when authenticated and scopes anonymous callers by cookie digest.
func (s *Server) authorizeFeedbackInbox(w http.ResponseWriter, r *http.Request) (string, bool) {
	principal, ok := s.authenticate(w, r)
	// Abort on authentication failure.
	if !ok {
		return "", false
	}
	// Check explicit harnest:feedback:review boolean claim when present on principal.
	if rawClaim, exists := principal.Claims["harnest:feedback:review"]; exists {
		granted, isBool := rawClaim.(bool)
		// Reject principals carrying a non-true harnest:feedback:review claim.
		if !isBool || !granted {
			writeErrorJSON(w, http.StatusForbidden, "Feedback reviewer permission required")
			return "", false
		}
		return "", true
	}
	// Authenticated callers without harnest:feedback:review must be rejected with 403 Forbidden.
	if s.isAuthenticatedFeedbackPrincipal(principal) {
		writeErrorJSON(w, http.StatusForbidden, "Feedback reviewer permission required")
		return "", false
	}
	// Scope anonymous local callers to their opaque cookie digest (or neutral principal when no cookie is set).
	return s.resolveFeedbackOwnerKey(r, principal), true
}

// verifyResponseFeedbackOwner authenticates and checks optional RunStatusRecord ownership and ?sessionId matching.
func (s *Server) verifyResponseFeedbackOwner(w http.ResponseWriter, r *http.Request, respID string) (contract.Principal, string, bool) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return contract.Principal{}, "", false
	}
	qSess := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	// Skip durability cross-check when DurabilityStore is absent.
	if s.durability == nil {
		return principal, qSess, true
	}
	rec, err := s.durability.GetRunStatus(r.Context(), respID)
	// Surface storage errors with a sanitized HTTP 500 so backing store details never leak.
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "Internal Server Error")
		return contract.Principal{}, "", false
	}
	// Allow direct feedback submission keyed by principal when no RunStatusRecord was persisted yet.
	if rec == nil {
		return principal, qSess, true
	}
	// Hide cross-user or cross-session response IDs with HTTP 404.
	if rec.UserID != principal.UserID || (qSess != "" && rec.SessionID != "" && rec.SessionID != qSess) {
		writeErrorJSON(w, http.StatusNotFound, "Response not found")
		return contract.Principal{}, "", false
	}
	return principal, firstNonEmptyStr(qSess, rec.SessionID), true
}

// parseIfMatchRevision parses an optional strong ETag header like `"0"` or `"2"`.
func parseIfMatchRevision(w http.ResponseWriter, headerVal string) (*int, bool) {
	trimmed := strings.TrimSpace(headerVal)
	// Return nil revision guard when If-Match was not provided.
	if trimmed == "" {
		return nil, true
	}
	// Require quoted non-negative integer ETag syntax matching v0.5.1 feedback_http.py.
	if len(trimmed) < 3 || trimmed[0] != '"' || trimmed[len(trimmed)-1] != '"' {
		writeErrorJSON(w, http.StatusPreconditionFailed, "Refresh feedback before editing")
		return nil, false
	}
	rev, err := strconv.Atoi(trimmed[1 : len(trimmed)-1])
	// Reject non-integer or negative revision tags with HTTP 412.
	if err != nil || rev < 0 {
		writeErrorJSON(w, http.StatusPreconditionFailed, "Refresh feedback before editing")
		return nil, false
	}
	return &rev, true
}

// parseV051FeedbackVoteWithForm validates Vote fields against configured reason choices, requireReason, and length bounds.
func parseV051FeedbackVoteWithForm(w http.ResponseWriter, body map[string]any, form map[string]any) (*feedbackVoteWire, bool) {
	// Reject unknown fields (pydantic extra="forbid").
	if !hasOnlyKeys(body, "rating", "reason", "comment", "correction") {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Invalid feedback fields")
		return nil, false
	}
	rating, isStr := body["rating"].(string)
	// Accept only the canonical v0.5.1 "positive" and "negative" rating literals.
	if !isStr || (rating != "positive" && rating != "negative") {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Invalid feedback fields")
		return nil, false
	}
	reason, ok := parseFeedbackReasonForForm(w, body, rating, form)
	// Abort if reason failed type, requireReason, or choice-code validation.
	if !ok {
		return nil, false
	}
	comment, ok := parseFeedbackText(w, body, "comment", formMaxLength(form, "maxCommentLength", 0))
	// Abort if comment failed disabled, length, or non-whitespace validation.
	if !ok {
		return nil, false
	}
	correction, ok := parseFeedbackText(w, body, "correction", formMaxLength(form, "maxCorrectionLength", 0))
	// Abort if correction failed disabled, length, or non-whitespace validation.
	if !ok {
		return nil, false
	}
	return &feedbackVoteWire{Rating: rating, Reason: reason, Comment: comment, Correction: correction}, true
}

// formMaxLength reads a non-negative integer max-length rule from form metadata, preserving explicit 0 as disabled.
func formMaxLength(form map[string]any, key string, fallback int) int {
	val, exists := form[key]
	// Fall back when the form omits the field.
	if !exists {
		return fallback
	}
	n, ok := strictNonNegativeInt(val)
	// Honor explicit 0 (disabled) instead of falling back to 2000; fall back only on malformed values.
	if !ok {
		return fallback
	}
	return n
}

// formRatingRules extracts allowed reason codes and requireReason flag for rating, honoring explicit empty slices.
func formRatingRules(form map[string]any, rating string) (map[string]bool, bool) {
	section, ok := form[rating].(map[string]any)
	// Fall back to default reasons when the form omits this rating block.
	if !ok {
		return validFeedbackReasons[rating], false
	}
	reqReason, _ := section["requireReason"].(bool)
	rawReasons, hasReasons := section["reasons"]
	// Preserve explicit reasons slices verbatim (including empty []) instead of restoring defaults.
	if hasReasons {
		return extractFormReasonCodes(rawReasons), reqReason
	}
	return validFeedbackReasons[rating], reqReason
}

// extractFormReasonCodes collects reason code strings from a form reasons slice.
func extractFormReasonCodes(raw any) map[string]bool {
	items, ok := raw.([]any)
	// Also accept typed []map[string]any slices produced by defaultFeedbackForm().
	if !ok {
		return extractTypedReasonCodes(raw)
	}
	out := make(map[string]bool, len(items))
	for _, item := range items {
		if m, isMap := item.(map[string]any); isMap {
			if code := firstString(m, "code"); code != "" {
				out[code] = true
			}
		}
	}
	return out
}

// extractTypedReasonCodes collects code strings from []map[string]any reason definitions.
func extractTypedReasonCodes(raw any) map[string]bool {
	typed, ok := raw.([]map[string]any)
	// Return nil when reasons are absent or not a slice of maps.
	if !ok {
		return nil
	}
	out := make(map[string]bool, len(typed))
	for _, m := range typed {
		if code := firstString(m, "code"); code != "" {
			out[code] = true
		}
	}
	return out
}

// parseFeedbackReasonForForm validates an optional or required reason code against form rules for rating.
func parseFeedbackReasonForForm(w http.ResponseWriter, body map[string]any, rating string, form map[string]any) (string, bool) {
	allowed, reqReason := formRatingRules(form, rating)
	raw, present := body["reason"]
	// Reject omitted or null reasons when the configured form marks requireReason=true.
	if !present || raw == nil {
		if reqReason {
			writeErrorJSON(w, http.StatusUnprocessableEntity, "Reason is required for this rating")
			return "", false
		}
		return "", true
	}
	reason, isStr := raw.(string)
	// Reject non-string or overlong reason values as invalid feedback fields.
	if !isStr || len(reason) > 64 {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Invalid feedback fields")
		return "", false
	}
	// Reject reason codes that do not belong to the selected rating's choices.
	if !allowed[reason] {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Unknown reason for this rating")
		return "", false
	}
	return reason, true
}

// parseFeedbackText validates an optional non-whitespace text field bounded by maxLen.
func parseFeedbackText(w http.ResponseWriter, body map[string]any, key string, maxLen int) (string, bool) {
	raw, present := body[key]
	// Generated clients may omit optional text fields or pass JSON null.
	if !present || raw == nil {
		return "", true
	}
	text, isStr := raw.(string)
	// Reject non-strings or whitespace-only text matching Vote pattern=r"\S".
	if !isStr || strings.TrimSpace(text) == "" {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Invalid feedback fields")
		return "", false
	}
	// Reject text when the field is disabled (maxLen <= 0) or exceeds the advertised character limit.
	if maxLen <= 0 || len(text) > maxLen {
		writeErrorJSON(w, http.StatusUnprocessableEntity, "Invalid "+key+" for this form")
		return "", false
	}
	return text, true
}

// strictNonNegativeInt extracts a whole non-negative integer from a JSON-decoded number.
func strictNonNegativeInt(raw any) (int, bool) {
	// Accept whole float64 values produced by normalizeJSONNumbers or native int values.
	switch n := raw.(type) {
	case float64:
		asInt := int(n)
		return asInt, n >= 0 && float64(asInt) == n
	case int:
		return n, n >= 0
	default:
		return 0, false
	}
}

// mirrorVoteToFeedbackStore writes a FeedbackRecord to s.feedback only when no DurableFeedbackStore handles persistence.
func (s *Server) mirrorVoteToFeedbackStore(r *http.Request, userID, sessID, respID string, vote *feedbackVoteWire) {
	// Skip legacy mirroring when DurableFeedbackStore already persisted the vote, no legacy FeedbackStore is wired, or vote is nil.
	if s.durableFeedback != nil || s.feedback == nil || vote == nil {
		return
	}
	meta := map[string]any{}
	// Retain optional suggested correction inside FeedbackRecord.Metadata.
	if vote.Correction != "" {
		meta["correction"] = vote.Correction
	}
	_, _ = s.feedback.Save(r.Context(), contract.FeedbackRecord{
		ID:         newRandomID("fb_"),
		ResponseID: respID,
		SessionID:  sessID,
		UserID:     userID,
		Vote:       vote.Rating,
		Reason:     vote.Reason,
		Comment:    vote.Comment,
		Metadata:   meta,
		CreatedAt:  time.Now().UTC(),
	})
}

// enqueueFeedbackOutbox appends a redacted feedback event to FeedbackOutbox when configured.
func (s *Server) enqueueFeedbackOutbox(r *http.Request, respID string, newRev int, outboxPayload map[string]any) {
	if s.feedbackOutbox != nil {
		_, _ = s.feedbackOutbox.Enqueue(r.Context(), respID, newRev, outboxPayload)
	}
}

// writeFeedbackMutationError writes 404, 412, or sanitized 500 JSON errors for feedback state mutations.
func writeFeedbackMutationError(w http.ResponseWriter, status int) {
	// Mask unexpected durable storage errors behind a generic 500 response.
	if status >= http.StatusInternalServerError {
		writeErrorJSON(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	// Distinguish stale ETag conflicts from missing response IDs.
	if status == http.StatusPreconditionFailed {
		writeErrorJSON(w, http.StatusPreconditionFailed, "Refresh feedback before editing")
		return
	}
	writeErrorJSON(w, http.StatusNotFound, "Response not found")
}

// writeFeedbackStateJSON writes {form, vote, revision, expiresAt} with Cache-Control: no-store and ETag.
func writeFeedbackStateJSON(w http.ResponseWriter, status int, entry feedbackStateEntry, form map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", fmt.Sprintf("%q", strconv.Itoa(entry.Revision)))
	writeJSON(w, status, formatFeedbackResultMap(entry, form))
}

// formatFeedbackResultMap formats {form, vote, revision, expiresAt} matching feedback.js expectations.
func formatFeedbackResultMap(entry feedbackStateEntry, form map[string]any) map[string]any {
	var voteAny any
	// Serialize nil votes as JSON null rather than a typed nil pointer.
	if entry.Vote != nil {
		voteAny = entry.Vote
	}
	// Fall back to defaultFeedbackForm when callers omit form metadata.
	if len(form) == 0 {
		form = defaultFeedbackForm()
	}
	return map[string]any{
		"form":      form,
		"vote":      voteAny,
		"revision":  entry.Revision,
		"expiresAt": entry.ExpiresAt,
	}
}

// formatInboxItemMap formats one reviewer inbox row carrying both inbox metadata and {form, vote, revision, expiresAt}.
func formatInboxItemMap(entry feedbackStateEntry, form map[string]any) map[string]any {
	var voteAny any
	// Serialize nil votes as JSON null.
	if entry.Vote != nil {
		voteAny = entry.Vote
	}
	// Fall back to defaultFeedbackForm when callers omit form metadata.
	if len(form) == 0 {
		form = defaultFeedbackForm()
	}
	return map[string]any{
		"responseId": entry.ResponseID,
		"form":       form,
		"vote":       voteAny,
		"revision":   entry.Revision,
		"expiresAt":  entry.ExpiresAt,
		"updatedAt":  entry.UpdatedAt,
		"reviewed":   entry.Reviewed,
	}
}
