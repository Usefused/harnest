// Keeps each feature's progress next to the conversation it belongs to.
package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Journal keys. They are deleted together with the session.
const (
	memoryKey  = "harnest.lifecycle.memory"
	summaryKey = "harnest.lifecycle.summary"
)

// SavedSummary shortens the first messages of a conversation. The messages themselves stay stored.
type SavedSummary struct {
	Text     string `json:"text"`
	Messages int    `json:"messages"`
}

// Sessions reads conversations and stores progress without changing them.
type Sessions struct {
	store contract.SessionStore
}

// NewSessions wraps the runtime's session store.
func NewSessions(store contract.SessionStore) *Sessions {
	return &Sessions{store: store}
}

// Open loads the conversation of a job. The owner comes from the record, so a forged job cannot name another user.
func (s *Sessions) Open(ctx context.Context, job Job) (*contract.SessionRecord, Call, error) {
	call := Call{InvocationID: job.RunID, SessionID: job.SessionID}
	rec, err := s.store.GetSession(ctx, job.SessionID)
	if err != nil || rec == nil {
		return nil, call, err
	}
	call.Principal = contract.Principal{UserID: rec.UserID}
	return rec, call, nil
}

// MemoryState is how far memory has read a conversation.
type MemoryState struct {
	Messages int              `json:"messages"`
	Pending  *PendingSnapshot `json:"pending,omitempty"`
}

// PendingSnapshot is extracted but not confirmed as saved, so a retry sends the same data again.
type PendingSnapshot struct {
	To       int            `json:"to"`
	Snapshot MemorySnapshot `json:"snapshot"`
	Summary  string         `json:"summary,omitempty"`
}

// MemoryState returns the saved progress, starting from the first message.
func (s *Sessions) MemoryState(ctx context.Context, sessionID string) (MemoryState, error) {
	var state MemoryState
	err := s.read(ctx, sessionID, memoryKey, &state)
	return state, err
}

// SaveMemoryState records the progress.
func (s *Sessions) SaveMemoryState(ctx context.Context, sessionID string, state MemoryState) error {
	return s.write(ctx, sessionID, memoryKey, state)
}

// Summary returns the saved summary, or an empty one.
func (s *Sessions) Summary(ctx context.Context, sessionID string) (SavedSummary, error) {
	var saved SavedSummary
	err := s.read(ctx, sessionID, summaryKey, &saved)
	return saved, err
}

// SaveSummary stores a summary unless a longer one arrived in the meantime.
func (s *Sessions) SaveSummary(ctx context.Context, sessionID string, summary SavedSummary) error {
	current, err := s.Summary(ctx, sessionID)
	if err != nil || current.Messages > summary.Messages {
		return err
	}
	return s.write(ctx, sessionID, summaryKey, summary)
}

// read decodes one journal entry. A missing entry leaves out unchanged.
func (s *Sessions) read(ctx context.Context, sessionID, key string, out any) error {
	value, found, err := s.store.GetJournal(ctx, sessionID, key)
	if err != nil || !found {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("read %s: %w", key, err)
	}
	return json.Unmarshal(raw, out)
}

// write stores one journal entry for a conversation that still exists.
func (s *Sessions) write(ctx context.Context, sessionID, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var plain any
	// Stores receive plain JSON values so every backend returns the same types.
	if err := json.Unmarshal(raw, &plain); err != nil {
		return err
	}
	if exists, err := s.exists(ctx, sessionID); err != nil || !exists {
		return err
	}
	if err := s.store.PutJournal(ctx, sessionID, key, plain); err != nil {
		return err
	}
	exists, err := s.exists(ctx, sessionID)
	// The user deleted the conversation during the write. Its text must not stay behind.
	if err == nil && !exists {
		return s.store.PutJournal(ctx, sessionID, key, map[string]any{})
	}
	return err
}

// exists reports whether the conversation is still stored.
func (s *Sessions) exists(ctx context.Context, sessionID string) (bool, error) {
	rec, err := s.store.GetSession(ctx, sessionID)
	return rec != nil, err
}
