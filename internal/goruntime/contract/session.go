// Package contract coordinates revision-aware session updates across runtime and transport writers.
package contract

import (
	"context"
	"fmt"
	"hash/maphash"
	"sync"
)

// ConditionalSessionStore atomically compares the observed revision or inserts only when absent.
type ConditionalSessionStore interface {
	CompareAndSwapSession(ctx context.Context, expected, next *SessionRecord) (bool, error)
}

// SameSession checks ownership and creation identity separately from the mutable revision.
func SameSession(base, current *SessionRecord, userID string) bool {
	// A missing initial session may be created by either of two simultaneous turns.
	if base == nil {
		return current == nil || current.UserID == userID
	}
	return current != nil && current.UserID == base.UserID && current.CreatedAt.Equal(base.CreatedAt)
}

// Limit lock storage even for applications that accept arbitrary session IDs.
var sessionLocks [128]sync.Mutex
var sessionSeed = maphash.MakeSeed()

// LockSession serializes short local commits and cleanup without holding locks during inference.
func LockSession(id string) func() {
	lock := &sessionLocks[maphash.String(sessionSeed, id)%uint64(len(sessionLocks))]
	lock.Lock()
	return lock.Unlock
}

// UpdateSession retries only the pure record merge when a different worker wins the revision.
func UpdateSession(ctx context.Context, store SessionStore, id string, edit func(*SessionRecord) (*SessionRecord, error)) error {
	defer LockSession(id)()
	conditional, ok := store.(ConditionalSessionStore)
	// Bound contention retries without ever replaying the model or tool calls.
	for range 8 {
		before, err := store.GetSession(ctx, id)
		// Read errors must never look like permission to create a new session.
		if err != nil {
			return err
		}
		next, err := edit(before)
		// Returning no record explicitly abandons a stale update.
		if err != nil || next == nil {
			return err
		}
		// Existing custom stores retain process-local serialization.
		if !ok {
			return store.PutSession(ctx, next)
		}
		saved, err := conditional.CompareAndSwapSession(ctx, before, next)
		// Retry only revision conflicts, never failed I/O.
		if saved || err != nil {
			return err
		}
	}
	return fmt.Errorf("session was concurrently updated too many times")
}

// LoadRunSession reserves a live owner before a scheduling-enabled graph or agent starts work.
func LoadRunSession(ctx context.Context, store SessionStore, req RunRequest, bindOwner bool) (*SessionRecord, error) {
	// Stateless runs have no persistent identity for a job to inherit.
	if store == nil || req.SessionID == "" {
		return nil, nil
	}
	rec, err := store.GetSession(ctx, req.SessionID)
	// Read-only hydration remains sufficient for existing, stateless or scheduled turns.
	if err != nil || rec != nil || !bindOwner || req.CronOwner != nil {
		return rec, err
	}
	// Never run tools without a committed owner when storage fails.
	if err := reserveRunSession(ctx, store, req); err != nil {
		return nil, err
	}
	rec, err = store.GetSession(ctx, req.SessionID)
	// Concurrent deletion must stop this run before a tool can create a job.
	if err == nil && rec == nil {
		return nil, fmt.Errorf("session unavailable after reservation")
	}
	return rec, err
}

// reserveRunSession inserts an owner only if another turn has not already claimed the ID.
func reserveRunSession(ctx context.Context, store SessionStore, req RunRequest) error {
	// Commit the owner before the first tool can schedule any work.
	return UpdateSession(ctx, store, req.SessionID, func(current *SessionRecord) (*SessionRecord, error) {
		// A simultaneous first turn may already have acquired the session.
		if current != nil {
			return nil, nil
		}
		return &SessionRecord{ID: req.SessionID, UserID: req.Principal.UserID}, nil
	})
}
