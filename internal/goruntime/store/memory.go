// Package store implements contract.SessionStore backends for memory, PostgreSQL, and Redis.
package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// MemoryStore is a concurrency-safe in-memory implementation of contract.SessionStore.
type MemoryStore struct {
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

// GetSession returns a cloned SessionRecord for sessionID, or nil when not found.
func (s *MemoryStore) GetSession(_ context.Context, sessionID string) (*contract.SessionRecord, error) {
	// Reject blank session IDs so callers do not silently share an empty key.
	if sessionID == "" {
		return nil, fmt.Errorf("session_id must be non-empty")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.sessions[sessionID]
	// Return nil, nil when session does not exist so callers can distinguish absent vs error.
	if !ok {
		return nil, nil
	}
	return cloneSessionRecord(rec), nil
}

// PutSession inserts or replaces a SessionRecord using a deep copy to preserve thread safety.
func (s *MemoryStore) PutSession(_ context.Context, rec *contract.SessionRecord) error {
	// Validate record identity before storing.
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("session record and id must be non-empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[rec.ID] = cloneSessionRecord(rec)
	return nil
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

// ListSessions returns sorted cloned sessions filtered by userID (or all sessions if userID is empty).
func (s *MemoryStore) ListSessions(_ context.Context, userID string) ([]*contract.SessionRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*contract.SessionRecord
	for _, rec := range s.sessions {
		// Filter by owner when a specific userID is requested.
		if userID != "" && rec.UserID != userID {
			continue
		}
		out = append(out, cloneSessionRecord(rec))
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
