// File session_lease.go implements the exclusive session lease protocol and the
// server-state / application-data mutation surfaces Python exposes on SessionLease.
package contract

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// MandatoryLeaseProtectedPrefix reserves all "_harnest*" state keys for trusted runtime use.
const MandatoryLeaseProtectedPrefix = "_harnest"

// SessionLease provides scoped, snapshot-returning access to one session for the
// duration of an execution. It mirrors Python's SessionLease protocol.
type SessionLease interface {
	// Record returns a detached snapshot of the leased session.
	Record() *SessionRecord
	// PatchState merges delta into the framework/application state.
	PatchState(ctx context.Context, delta map[string]any) (*SessionRecord, error)
	// ReplaceState replaces the framework/application state.
	ReplaceState(ctx context.Context, state map[string]any) (*SessionRecord, error)
	// ReplaceApplicationData replaces public application data while preserving protected keys.
	ReplaceApplicationData(ctx context.Context, data map[string]any) (*SessionRecord, error)
	// PatchServerState merges delta into trusted server_state without touching public state.
	PatchServerState(ctx context.Context, delta map[string]any) (*SessionRecord, error)
	// ReplaceServerState replaces trusted server_state without touching public state.
	ReplaceServerState(ctx context.Context, serverState map[string]any) (*SessionRecord, error)
}

// StoreSessionLease is the SessionStore-backed SessionLease implementation.
// Mutations commit through UpdateSession so concurrent writers merge by revision
// rather than clobbering newer work.
type StoreSessionLease struct {
	store             SessionStore
	sessionID         string
	userID            string
	protectedKeys     []string
	protectedPrefixes []string

	mu     sync.Mutex
	record *SessionRecord
}

// AcquireSessionLease loads sessionID, verifies ownership, and returns a lease handle.
// The session must already exist; acquire never creates a session implicitly.
func AcquireSessionLease(ctx context.Context, store SessionStore, sessionID, userID string) (*StoreSessionLease, error) {
	if store == nil {
		return nil, errors.New("session store is nil")
	}
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("session id must be non-empty")
	}
	rec, err := store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, fmt.Errorf("session %q not found", sessionID)
	}
	if userID != "" && rec.UserID != "" && rec.UserID != userID {
		return nil, fmt.Errorf("session %q does not belong to user", sessionID)
	}
	return &StoreSessionLease{
		store:     store,
		sessionID: sessionID,
		// Pin the observed owner, including anonymous sessions, across every mutation.
		userID: rec.UserID,
		record: cloneLeaseRecord(rec),
	}, nil
}

// WithProtectedState configures additional protected state keys and prefixes preserved
// by ReplaceApplicationData. The mandatory "_harnest*" prefix is always protected.
func (l *StoreSessionLease) WithProtectedState(keys, prefixes []string) *StoreSessionLease {
	if l == nil {
		return nil
	}
	l.protectedKeys = append([]string(nil), keys...)
	l.protectedPrefixes = append([]string(nil), prefixes...)
	return l
}

// Record returns a detached snapshot of the leased session.
func (l *StoreSessionLease) Record() *SessionRecord {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return cloneLeaseRecord(l.record)
}

// PatchState merges delta into the session state and returns the updated snapshot.
func (l *StoreSessionLease) PatchState(ctx context.Context, delta map[string]any) (*SessionRecord, error) {
	return l.mutate(ctx, func(rec *SessionRecord) error {
		rec.State = mergeLeaseMap(rec.State, delta)
		return nil
	})
}

// ReplaceState replaces framework/application state without disturbing server_state.
func (l *StoreSessionLease) ReplaceState(ctx context.Context, state map[string]any) (*SessionRecord, error) {
	return l.mutate(ctx, func(rec *SessionRecord) error {
		rec.State = cloneLeaseMap(state)
		return nil
	})
}

// ReplaceApplicationData replaces public application data while preserving protected keys.
func (l *StoreSessionLease) ReplaceApplicationData(ctx context.Context, data map[string]any) (*SessionRecord, error) {
	return l.mutate(ctx, func(rec *SessionRecord) error {
		rec.State = mergeLeaseMap(replaceLeasePublicState(rec.State, data, l.protectedKeys, l.protectedPrefixes), nil)
		return nil
	})
}

// PatchServerState merges delta into trusted server_state without modifying public state.
func (l *StoreSessionLease) PatchServerState(ctx context.Context, delta map[string]any) (*SessionRecord, error) {
	return l.mutate(ctx, func(rec *SessionRecord) error {
		rec.ServerState = mergeLeaseMap(rec.ServerState, delta)
		return nil
	})
}

// ReplaceServerState replaces trusted server_state without modifying public state.
func (l *StoreSessionLease) ReplaceServerState(ctx context.Context, serverState map[string]any) (*SessionRecord, error) {
	return l.mutate(ctx, func(rec *SessionRecord) error {
		rec.ServerState = cloneLeaseMap(serverState)
		return nil
	})
}

// mutate applies edit through UpdateSession and refreshes the leased snapshot.
func (l *StoreSessionLease) mutate(ctx context.Context, edit func(*SessionRecord) error) (*SessionRecord, error) {
	if l == nil || l.store == nil {
		return nil, errors.New("session lease has no store")
	}
	if err := UpdateSession(ctx, l.store, l.sessionID, l.applyLeaseEdit(edit)); err != nil {
		return nil, err
	}
	fresh, err := l.store.GetSession(ctx, l.sessionID)
	if err != nil {
		return nil, err
	}
	if fresh == nil {
		return nil, fmt.Errorf("session %q not found after update", l.sessionID)
	}
	// Returning a snapshot owned by another principal would leak the replacement session.
	if fresh.UserID != l.userID {
		return nil, errors.New("session owner changed")
	}
	l.mu.Lock()
	l.record = cloneLeaseRecord(fresh)
	l.mu.Unlock()
	return cloneLeaseRecord(fresh), nil
}

// applyLeaseEdit returns the UpdateSession edit callback that rechecks ownership and applies edit.
func (l *StoreSessionLease) applyLeaseEdit(edit func(*SessionRecord) error) func(*SessionRecord) (*SessionRecord, error) {
	return func(current *SessionRecord) (*SessionRecord, error) {
		if current == nil {
			return nil, fmt.Errorf("session %q not found", l.sessionID)
		}
		// A session can be reassigned or recreated after the lease was acquired.
		if current.UserID != l.userID {
			return nil, fmt.Errorf("session %q does not belong to user", l.sessionID)
		}
		next := cloneLeaseRecord(current)
		if err := edit(next); err != nil {
			return nil, err
		}
		next.UpdatedAt = time.Now().UTC()
		return next, nil
	}
}

// replaceLeasePublicState replaces public keys in current with data while retaining protected keys.
func replaceLeasePublicState(current, data map[string]any, keys, prefixes []string) map[string]any {
	next := make(map[string]any, len(data)+len(current))
	for k, v := range data {
		// Never let application data overwrite a server-protected key.
		if isLeaseProtectedKey(k, keys, prefixes) {
			continue
		}
		next[k] = v
	}
	for k, v := range current {
		if isLeaseProtectedKey(k, keys, prefixes) {
			next[k] = v
		}
	}
	return next
}

// isLeaseProtectedKey reports whether key is reserved by the runtime or configured protection.
func isLeaseProtectedKey(key string, keys, prefixes []string) bool {
	if strings.HasPrefix(key, MandatoryLeaseProtectedPrefix) {
		return true
	}
	for _, candidate := range keys {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" && key == trimmed {
			return true
		}
	}
	for _, prefix := range prefixes {
		if trimmed := strings.TrimSpace(prefix); trimmed != "" && strings.HasPrefix(key, trimmed) {
			return true
		}
	}
	return false
}

// mergeLeaseMap returns a shallow union of base and overlay, allocating lazily.
func mergeLeaseMap(base, overlay map[string]any) map[string]any {
	out := cloneLeaseMap(base)
	if out == nil && len(overlay) > 0 {
		out = make(map[string]any, len(overlay))
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

// cloneLeaseMap shallow-copies a string-keyed map, preserving nil.
func cloneLeaseMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// cloneLeaseRecord deep-copies the mutable maps and slices of a session snapshot.
func cloneLeaseRecord(rec *SessionRecord) *SessionRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	cp.Messages = append([]Message(nil), rec.Messages...)
	cp.State = cloneLeaseMap(rec.State)
	cp.ServerState = cloneLeaseMap(rec.ServerState)
	cp.Metadata = cloneLeaseMap(rec.Metadata)
	if rec.ExpiresAt != nil {
		exp := *rec.ExpiresAt
		cp.ExpiresAt = &exp
	}
	if rec.Checkpoint != nil {
		ckpt := *rec.Checkpoint
		cp.Checkpoint = &ckpt
	}
	return &cp
}
