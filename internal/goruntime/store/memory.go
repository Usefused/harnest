// Package store implements contract.SessionStore backends for memory, PostgreSQL, and Redis.
package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// MemoryStore is a concurrency-safe in-memory implementation of contract.SessionStore.
type MemoryStore struct {
	expiryCleanup
	mu       sync.RWMutex
	sessions map[string]*contract.SessionRecord
	journal  map[string]map[string]any
}

// NewMemoryStore initializes an empty in-memory session and journal store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		sessions: make(map[string]*contract.SessionRecord),
		journal:  make(map[string]map[string]any),
	}
}

// GetSession returns a cloned SessionRecord for sessionID, or nil when absent or expired.
func (s *MemoryStore) GetSession(ctx context.Context, sessionID string) (*contract.SessionRecord, error) {
	// Reject blank session IDs so callers do not silently share an empty key.
	if sessionID == "" {
		return nil, fmt.Errorf("session_id must be non-empty")
	}
	now := time.Now().UTC()
	s.mu.RLock()
	rec, ok := s.sessions[sessionID]
	expired := ok && isSessionExpired(rec, now)
	var cloned *contract.SessionRecord
	// Clone under read lock only when the record exists and has not expired.
	if ok && !expired {
		cloned = cloneSessionRecord(rec)
	}
	s.mu.RUnlock()
	// Evict expired sessions lazily under write lock and report absent (nil, nil).
	if expired {
		s.evictIfExpired(ctx, sessionID, now)
		return nil, nil
	}
	return cloned, nil
}

// evictIfExpired removes sessionID and its journal entries if the stored record is still past its ExpiresAt deadline.
func (s *MemoryStore) evictIfExpired(ctx context.Context, sessionID string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Re-check under write lock in case a concurrent PutSession refreshed the TTL.
	if rec, ok := s.sessions[sessionID]; ok && isSessionExpired(rec, now) && s.reclaim(ctx, rec) == nil {
		delete(s.sessions, sessionID)
		delete(s.journal, sessionID)
	}
}

// PutSession inserts or replaces a SessionRecord using a deep copy, stamping timestamps and refreshing idle TTL.
func (s *MemoryStore) PutSession(_ context.Context, rec *contract.SessionRecord) error {
	// Validate record identity before storing.
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("session record and id must be non-empty")
	}
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	var prevCreated time.Time
	// Retain original CreatedAt only from an active non-expired session with the same ID.
	if prev, ok := s.sessions[rec.ID]; ok && !isSessionExpired(prev, now) {
		prevCreated = prev.CreatedAt
	}
	s.sessions[rec.ID] = prepareSessionForSave(rec, prevCreated, now)
	return nil
}

// CompareAndSwapSession compares timestamps and writes under the same lock as deletion.
func (s *MemoryStore) CompareAndSwapSession(_ context.Context, expected, next *contract.SessionRecord) (bool, error) {
	// Only a valid record may select a session lock and revision.
	if next == nil || next.ID == "" {
		return false, fmt.Errorf("session record and id must be non-empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.sessions[next.ID]
	// A deleted or newly inserted row invalidates the old snapshot.
	if (current == nil) != (expected == nil) {
		return false, nil
	}
	now := time.Now().UTC()
	var created time.Time
	// Existing records must still be live and unchanged.
	if current != nil {
		if !current.UpdatedAt.Equal(expected.UpdatedAt) || !current.CreatedAt.Equal(expected.CreatedAt) || isSessionExpired(current, now) {
			return false, nil
		}
		created = current.CreatedAt
	}
	s.sessions[next.ID] = prepareSessionForSave(next, created, now)
	return true, nil
}

// DeleteSession removes a session and its associated durable journal entries.
func (s *MemoryStore) DeleteSession(_ context.Context, sessionID string) error {
	// Reject blank session IDs consistently across store methods.
	if sessionID == "" {
		return fmt.Errorf("session_id must be non-empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, sessionID)
	delete(s.journal, sessionID)
	return nil
}

// ListSessions returns sorted cloned non-expired sessions filtered by userID (or all sessions if userID is empty).
func (s *MemoryStore) ListSessions(ctx context.Context, userID string) ([]*contract.SessionRecord, error) {
	now := time.Now().UTC()
	s.mu.RLock()
	var out []*contract.SessionRecord
	var expiredIDs []string
	for id, rec := range s.sessions {
		// Skip and queue lazy eviction for sessions past their idle TTL expiry.
		if isSessionExpired(rec, now) {
			expiredIDs = append(expiredIDs, id)
			continue
		}
		// Filter by owner when a specific userID is requested.
		if userID != "" && rec.UserID != userID {
			continue
		}
		out = append(out, cloneSessionRecord(rec))
	}
	s.mu.RUnlock()
	for _, id := range expiredIDs {
		s.evictIfExpired(ctx, id, now)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// GetJournal retrieves a durable step/tool journal entry for sessionID and key.
func (s *MemoryStore) GetJournal(_ context.Context, sessionID string, key string) (any, bool, error) {
	// Reject empty keys before reading the journal map.
	if sessionID == "" || key == "" {
		return nil, false, fmt.Errorf("session_id and journal key must be non-empty")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries, ok := s.journal[sessionID]
	// Missing session bucket implies cache miss.
	if !ok {
		return nil, false, nil
	}
	val, exists := entries[key]
	// Report miss cleanly when key is absent.
	if !exists {
		return nil, false, nil
	}
	return cloneValue(val), true, nil
}

// PutJournal stores a durable step/tool journal value under sessionID and key.
func (s *MemoryStore) PutJournal(_ context.Context, sessionID string, key string, value any) error {
	// Reject empty identifiers so durable entries stay unambiguously scoped.
	if sessionID == "" || key == "" {
		return fmt.Errorf("session_id and journal key must be non-empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, ok := s.journal[sessionID]
	// Lazily initialize the per-session journal map on first write.
	if !ok {
		entries = make(map[string]any)
		s.journal[sessionID] = entries
	}
	entries[key] = cloneValue(value)
	return nil
}

// cloneSessionRecord performs a JSON round-trip copy to isolate caller mutations from stored state.
func cloneSessionRecord(rec *contract.SessionRecord) *contract.SessionRecord {
	raw, err := json.Marshal(rec)
	// Return shallow fallback only if unencodable values were injected (should not happen in IR/contract).
	if err != nil {
		cp := *rec
		return &cp
	}
	var out contract.SessionRecord
	if err := json.Unmarshal(raw, &out); err != nil {
		cp := *rec
		return &cp
	}
	// Ensure State map is non-nil for ergonomic caller updates.
	if out.State == nil {
		out.State = map[string]any{}
	}
	return &out
}

// cloneValue deep-copies arbitrary JSON-serializable journal values.
func cloneValue(v any) any {
	// Preserve nil values without marshaling.
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	// Return original value if non-JSON types are supplied by Go-native tools.
	if err != nil {
		return v
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return v
	}
	return out
}
