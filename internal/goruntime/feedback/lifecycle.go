// Package feedback implements durable v0.5.1 feedback vote/revision/expiry/review state, form validation, and inbox pagination.
package feedback

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrStaleFeedback indicates an optimistic revision mismatch during Replace or Review.
var ErrStaleFeedback = errors.New("stale feedback revision")

// ErrFeedbackNotFound indicates the requested feedback entry is missing or expired.
var ErrFeedbackNotFound = errors.New("feedback entry not found")

// DefaultMaxFeedbackTextLen matches the v0.5.1 ceiling for comments and corrections.
const DefaultMaxFeedbackTextLen = 2000

// FeedbackVote carries a complete user rating replacement with optional reason, comment, and correction.
type FeedbackVote struct {
	Rating     string `json:"rating"`
	Reason     string `json:"reason,omitempty"`
	Comment    string `json:"comment,omitempty"`
	Correction string `json:"correction,omitempty"`
}

// FeedbackFormRules configures allowed reason codes, requirement toggles, and text length bounds.
type FeedbackFormRules struct {
	PositiveReasons         []string `json:"positive_reasons,omitempty"`
	NegativeReasons         []string `json:"negative_reasons,omitempty"`
	RequireReasonOnPositive bool     `json:"require_reason_on_positive,omitempty"`
	RequireReasonOnNegative bool     `json:"require_reason_on_negative,omitempty"`
	AllowComments           bool     `json:"allow_comments,omitempty"`
	AllowCorrections        bool     `json:"allow_corrections,omitempty"`
	MaxCommentLen           int      `json:"max_comment_len,omitempty"`
	MaxCorrectionLen        int      `json:"max_correction_len,omitempty"`
}

// DefaultFeedbackFormRules returns privacy-safe feedback validation rules with free-text fields off by default.
func DefaultFeedbackFormRules() FeedbackFormRules {
	return FeedbackFormRules{
		PositiveReasons:  []string{"helpful", "resolved"},
		NegativeReasons:  []string{"incorrect_answer", "incomplete", "wrong_tool", "too_slow"},
		AllowComments:    false,
		AllowCorrections: false,
		MaxCommentLen:    0,
		MaxCorrectionLen: 0,
	}
}

// ValidateVote enforces rating, reason membership/requirement, and comment/correction rules.
func (r FeedbackFormRules) ValidateVote(vote *FeedbackVote) error {
	// Nil vote represents withdrawal and is always valid.
	if vote == nil {
		return nil
	}
	reasons, required, err := r.rulesForRating(vote.Rating)
	if err != nil {
		return err
	}
	if err := validateVoteReason(vote.Reason, reasons, required); err != nil {
		return err
	}
	return r.validateVoteTexts(vote)
}

// rulesForRating resolves allowed reasons and requirement flags for positive or negative ratings.
func (r FeedbackFormRules) rulesForRating(rating string) ([]string, bool, error) {
	switch strings.ToLower(strings.TrimSpace(rating)) {
	case "positive":
		return r.PositiveReasons, r.RequireReasonOnPositive, nil
	case "negative":
		return r.NegativeReasons, r.RequireReasonOnNegative, nil
	default:
		return nil, false, fmt.Errorf("invalid feedback rating %q", rating)
	}
}

// validateVoteReason enforces required and allowlisted reason codes.
func validateVoteReason(reason string, allowed []string, required bool) error {
	trimmed := strings.TrimSpace(reason)
	if trimmed == "" {
		if required {
			return fmt.Errorf("feedback reason is required for this rating")
		}
		return nil
	}
	// Honor an explicit empty reasons slice by rejecting every non-empty reason instead of allowing all.
	if allowed == nil {
		return nil
	}
	for _, candidate := range allowed {
		if trimmed == candidate {
			return nil
		}
	}
	return fmt.Errorf("feedback reason %q is not allowed", trimmed)
}

// validateVoteTexts enforces allow toggles and max length ceilings, treating maxLen <= 0 as disabled.
func (r FeedbackFormRules) validateVoteTexts(vote *FeedbackVote) error {
	if vote.Comment != "" {
		// Reject comments when disabled or configured with max length 0.
		if !r.AllowComments || r.MaxCommentLen <= 0 {
			return fmt.Errorf("feedback comments are disabled")
		}
		if len([]rune(vote.Comment)) > r.MaxCommentLen {
			return fmt.Errorf("feedback comment exceeds max length %d", r.MaxCommentLen)
		}
	}
	if vote.Correction != "" {
		// Reject corrections when disabled or configured with max length 0.
		if !r.AllowCorrections || r.MaxCorrectionLen <= 0 {
			return fmt.Errorf("feedback corrections are disabled")
		}
		if len([]rune(vote.Correction)) > r.MaxCorrectionLen {
			return fmt.Errorf("feedback correction exceeds max length %d", r.MaxCorrectionLen)
		}
	}
	return nil
}

// FeedbackKey scopes a feedback entry to an agent, response, owner, and optional audience.
type FeedbackKey struct {
	Agent      string `json:"agent"`
	ResponseID string `json:"response_id"`
	Owner      string `json:"owner"`
	Audience   string `json:"audience,omitempty"`
}

// keyString produces an unambiguous composite map key for FeedbackKey.
func (k FeedbackKey) keyString() string {
	return k.Agent + "\x00" + k.Audience + "\x00" + k.Owner + "\x00" + k.ResponseID
}

// FeedbackState stores authoritative durable vote, revision, expiry, and review metadata.
type FeedbackState struct {
	Key       FeedbackKey   `json:"key"`
	Vote      *FeedbackVote `json:"vote,omitempty"`
	Revision  int           `json:"revision"`
	ExpiresAt time.Time     `json:"expires_at"`
	UpdatedAt time.Time     `json:"updated_at"`
	Reviewed  bool          `json:"reviewed"`
}

// InboxQuery filters reviewable votes with completion-window bounds and keyset cursor pagination.
type InboxQuery struct {
	Agent    string     `json:"agent"`
	Audience string     `json:"audience,omitempty"`
	Rating   string     `json:"rating,omitempty"`
	Reason   string     `json:"reason,omitempty"`
	Reviewed *bool      `json:"reviewed,omitempty"`
	Since    *time.Time `json:"since,omitempty"`
	Until    *time.Time `json:"until,omitempty"`
	Cursor   string     `json:"cursor,omitempty"`
	Limit    int        `json:"limit,omitempty"`
}

// InboxPage holds a newest-first page of reviewable votes, an optional opaque
// continuation cursor, and cohort totals across the selected response cohort.
type InboxPage struct {
	Items      []FeedbackState `json:"items"`
	NextCursor string          `json:"next_cursor,omitempty"`
	// More reports whether additional items exist beyond this page.
	More bool `json:"more"`
	// Eligible counts every unexpired response in the selected cohort.
	Eligible int `json:"eligible"`
	// Positive and Negative count votes by rating across the cohort.
	Positive int `json:"positive"`
	Negative int `json:"negative"`
	// Pending counts unexpired cohort votes that have not been reviewed.
	Pending int `json:"pending"`
}

// EncodeInboxCursor encodes a (updatedAtUnixNano, responseID) keyset boundary into an opaque URL-safe token.
func EncodeInboxCursor(updatedAt time.Time, responseID string) string {
	raw := fmt.Sprintf("%d:%s", updatedAt.UTC().UnixNano(), responseID)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeInboxCursor parses an opaque inbox cursor back into (updatedAt, responseID).
func DecodeInboxCursor(cursor string) (time.Time, string, error) {
	if strings.TrimSpace(cursor) == "" {
		return time.Time{}, "", nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid inbox cursor")
	}
	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 || parts[1] == "" {
		return time.Time{}, "", fmt.Errorf("invalid inbox cursor")
	}
	nanos, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid inbox cursor timestamp")
	}
	return time.Unix(0, nanos).UTC(), parts[1], nil
}

// DurableFeedbackStore defines the full v0.5.1 durable feedback lifecycle contract.
type DurableFeedbackStore interface {
	Register(ctx context.Context, key FeedbackKey, expiresAt time.Time) (bool, error)
	Read(ctx context.Context, key FeedbackKey) (FeedbackState, error)
	ReadMany(ctx context.Context, agent, owner string, responseIDs []string) (map[string]FeedbackState, error)
	Replace(ctx context.Context, key FeedbackKey, vote *FeedbackVote, expectedRevision *int) (FeedbackState, error)
	Review(ctx context.Context, key FeedbackKey, reviewed bool, expectedRevision int) (FeedbackState, error)
	Inbox(ctx context.Context, q InboxQuery) (InboxPage, error)
	Delete(ctx context.Context, key FeedbackKey) error
}

// MemoryStateStore is a concurrency-safe in-memory DurableFeedbackStore.
type MemoryStateStore struct {
	mu      sync.RWMutex
	now     func() time.Time
	entries map[string]FeedbackState
}

// NewMemoryStateStore initializes an empty in-memory durable feedback state store.
func NewMemoryStateStore() *MemoryStateStore {
	return &MemoryStateStore{
		now:     func() time.Time { return time.Now().UTC() },
		entries: make(map[string]FeedbackState),
	}
}

// Register inserts a never-before-seen feedback slot and returns whether a new entry was created.
func (s *MemoryStateStore) Register(_ context.Context, key FeedbackKey, expiresAt time.Time) (bool, error) {
	if strings.TrimSpace(key.ResponseID) == "" {
		return false, fmt.Errorf("response_id must be non-empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := key.keyString()
	if _, exists := s.entries[id]; exists {
		return false, nil
	}
	s.entries[id] = FeedbackState{
		Key:       key,
		Revision:  0,
		ExpiresAt: expiresAt.UTC(),
		UpdatedAt: s.now(),
	}
	return true, nil
}

// Read returns an unexpired FeedbackState or ErrFeedbackNotFound.
func (s *MemoryStateStore) Read(_ context.Context, key FeedbackKey) (FeedbackState, error) {
	now := s.now()
	s.mu.RLock()
	st, ok := s.entries[key.keyString()]
	s.mu.RUnlock()
	if !ok || isFeedbackExpired(st, now) {
		return FeedbackState{}, ErrFeedbackNotFound
	}
	return cloneFeedbackState(st), nil
}

// ReadMany fetches unexpired states for the requested responseIDs belonging to (agent, owner).
func (s *MemoryStateStore) ReadMany(_ context.Context, agent, owner string, responseIDs []string) (map[string]FeedbackState, error) {
	now := s.now()
	wanted := make(map[string]bool, len(responseIDs))
	for _, id := range responseIDs {
		wanted[id] = true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]FeedbackState)
	for _, st := range s.entries {
		if st.Key.Agent != agent || st.Key.Owner != owner || !wanted[st.Key.ResponseID] || isFeedbackExpired(st, now) {
			continue
		}
		out[st.Key.ResponseID] = cloneFeedbackState(st)
	}
	return out, nil
}

// Replace atomically replaces or withdraws a vote with CAS revision checks and identical-vote revision preservation.
func (s *MemoryStateStore) Replace(_ context.Context, key FeedbackKey, vote *FeedbackVote, expectedRevision *int) (FeedbackState, error) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	id := key.keyString()
	st, ok := s.entries[id]
	if !ok || isFeedbackExpired(st, now) {
		return FeedbackState{}, ErrFeedbackNotFound
	}
	if expectedRevision != nil && st.Revision != *expectedRevision {
		return FeedbackState{}, ErrStaleFeedback
	}
	// Preserve revision when the submitted vote is identical to the stored vote.
	if votesEqual(st.Vote, vote) {
		return cloneFeedbackState(st), nil
	}
	st.Vote = cloneVote(vote)
	st.Revision++
	st.Reviewed = false
	st.UpdatedAt = now
	s.entries[id] = st
	return cloneFeedbackState(st), nil
}

// Review marks a feedback item reviewed/unreviewed using strict CAS revision matching.
func (s *MemoryStateStore) Review(_ context.Context, key FeedbackKey, reviewed bool, expectedRevision int) (FeedbackState, error) {
	if expectedRevision <= 0 {
		return FeedbackState{}, ErrStaleFeedback
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	id := key.keyString()
	st, ok := s.entries[id]
	if !ok || isFeedbackExpired(st, now) || st.Vote == nil {
		return FeedbackState{}, ErrFeedbackNotFound
	}
	if st.Revision != expectedRevision {
		return FeedbackState{}, ErrStaleFeedback
	}
	st.Reviewed = reviewed
	st.UpdatedAt = now
	s.entries[id] = st
	return cloneFeedbackState(st), nil
}

// Inbox returns unexpired voted items matching q ordered newest-first with keyset cursor pagination.
func (s *MemoryStateStore) Inbox(_ context.Context, q InboxQuery) (InboxPage, error) {
	cursorTime, cursorID, err := DecodeInboxCursor(q.Cursor)
	if err != nil {
		return InboxPage{}, err
	}
	now := s.now()
	s.mu.RLock()
	matched := make([]FeedbackState, 0)
	eligible, positive, negative, pending := 0, 0, 0, 0
	for _, st := range s.entries {
		// Cohort totals cover the scope + window regardless of vote and inbox filters.
		if matchesInboxCohort(st, q, now) {
			eligible, positive, negative, pending = accumulateInboxCohort(eligible, positive, negative, pending, st)
		}
		if matchesInboxQuery(st, q, now, cursorTime, cursorID) {
			matched = append(matched, cloneFeedbackState(st))
		}
	}
	s.mu.RUnlock()
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].UpdatedAt.Equal(matched[j].UpdatedAt) {
			return matched[i].UpdatedAt.After(matched[j].UpdatedAt)
		}
		return matched[i].Key.ResponseID > matched[j].Key.ResponseID
	})
	page := paginateInbox(matched, q.Limit)
	page.Eligible, page.Positive, page.Negative, page.Pending = eligible, positive, negative, pending
	return page, nil
}

// Delete removes a feedback state entry explicitly.
func (s *MemoryStateStore) Delete(_ context.Context, key FeedbackKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, key.keyString())
	return nil
}

// isFeedbackExpired reports whether st carries a non-zero ExpiresAt at or before now.
func isFeedbackExpired(st FeedbackState, now time.Time) bool {
	return !st.ExpiresAt.IsZero() && !now.Before(st.ExpiresAt)
}

// matchesInboxQuery filters out withdrawn/expired items and applies scope, time window, and cursor predicates.
func matchesInboxQuery(st FeedbackState, q InboxQuery, now, cursorTime time.Time, cursorID string) bool {
	// Hide withdrawn and retention-expired entries from the reviewer inbox.
	if st.Vote == nil || isFeedbackExpired(st, now) {
		return false
	}
	if !matchesInboxScope(st, q) || !matchesInboxVoteMeta(st, q) {
		return false
	}
	return matchesInboxWindowAndCursor(st, q, cursorTime, cursorID)
}

// matchesInboxScope checks agent and audience ownership filters.
func matchesInboxScope(st FeedbackState, q InboxQuery) bool {
	if q.Agent != "" && st.Key.Agent != q.Agent {
		return false
	}
	if q.Audience != "" && st.Key.Audience != q.Audience {
		return false
	}
	return true
}

// matchesInboxVoteMeta checks rating, reason, and reviewed status filters.
func matchesInboxVoteMeta(st FeedbackState, q InboxQuery) bool {
	if q.Rating != "" && st.Vote.Rating != q.Rating {
		return false
	}
	if q.Reason != "" && st.Vote.Reason != q.Reason {
		return false
	}
	if q.Reviewed != nil && st.Reviewed != *q.Reviewed {
		return false
	}
	return true
}

// matchesInboxWindowAndCursor applies since/until bounds and strict newest-first keyset cursor filtering.
func matchesInboxWindowAndCursor(st FeedbackState, q InboxQuery, cursorTime time.Time, cursorID string) bool {
	if q.Since != nil && st.UpdatedAt.Before(*q.Since) {
		return false
	}
	if q.Until != nil && st.UpdatedAt.After(*q.Until) {
		return false
	}
	if cursorID == "" {
		return true
	}
	if st.UpdatedAt.After(cursorTime) {
		return false
	}
	return !st.UpdatedAt.Equal(cursorTime) || st.Key.ResponseID < cursorID
}

// matchesInboxCohort reports whether st belongs to the selected response cohort:
// unexpired, scoped to agent/audience, and inside the since/until window.
// It deliberately ignores vote presence, rating, reason, reviewed, and cursor filters.
func matchesInboxCohort(st FeedbackState, q InboxQuery, now time.Time) bool {
	if isFeedbackExpired(st, now) || !matchesInboxScope(st, q) {
		return false
	}
	if q.Since != nil && st.UpdatedAt.Before(*q.Since) {
		return false
	}
	if q.Until != nil && st.UpdatedAt.After(*q.Until) {
		return false
	}
	return true
}

// accumulateInboxCohort adds one cohort member to the running eligible/positive/negative/pending totals.
func accumulateInboxCohort(eligible, positive, negative, pending int, st FeedbackState) (int, int, int, int) {
	eligible++
	if st.Vote == nil {
		return eligible, positive, negative, pending
	}
	switch st.Vote.Rating {
	case "positive":
		positive++
	case "negative":
		negative++
	}
	if !st.Reviewed {
		pending++
	}
	return eligible, positive, negative, pending
}

// paginateInbox caps sorted inbox items to limit and populates NextCursor when additional items exist.
func paginateInbox(items []FeedbackState, limit int) InboxPage {
	if limit <= 0 {
		limit = 25
	}
	if len(items) == 0 {
		return InboxPage{Items: []FeedbackState{}}
	}
	if len(items) <= limit {
		return InboxPage{Items: items}
	}
	page := items[:limit]
	last := page[len(page)-1]
	return InboxPage{
		Items:      page,
		NextCursor: EncodeInboxCursor(last.UpdatedAt, last.Key.ResponseID),
		More:       true,
	}
}

// votesEqual reports whether two optional votes carry identical rating, reason, comment, and correction.
func votesEqual(a, b *FeedbackVote) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// cloneVote returns a copy of an optional FeedbackVote pointer.
func cloneVote(v *FeedbackVote) *FeedbackVote {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// cloneFeedbackState deep-copies FeedbackState including its optional Vote pointer.
func cloneFeedbackState(st FeedbackState) FeedbackState {
	st.Vote = cloneVote(st.Vote)
	return st
}

// encodeVoteJSON marshals an optional FeedbackVote into nullable JSON bytes.
func encodeVoteJSON(v *FeedbackVote) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	return json.Marshal(v)
}

// decodeVoteJSON unmarshals nullable JSON bytes back into an optional FeedbackVote.
func decodeVoteJSON(raw []byte) (*FeedbackVote, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var v FeedbackVote
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return &v, nil
}
