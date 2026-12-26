// Package durability adds signal wait/deliver coordination and checkpoint rewind/fork support to RunCoordinator.
package durability

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrSignalNotAwaited is returned when a signal is delivered to a run with no active waiter for that name.
var ErrSignalNotAwaited = errors.New("signal is not currently awaited")

// ErrCheckpointNotFound is returned when a rewind or fork references an unknown checkpoint ID.
var ErrCheckpointNotFound = errors.New("checkpoint not found")

// signalKey uniquely identifies an active signal waiter by run ID and signal name.
type signalKey struct {
	runID string
	name  string
}

// CheckpointSnapshot records a restorable point-in-time run checkpoint supporting rewind and fork.
type CheckpointSnapshot struct {
	ID        string         `json:"id"`
	RunID     string         `json:"run_id"`
	ParentID  string         `json:"parent_id,omitempty"`
	SessionID string         `json:"session_id,omitempty"`
	Step      int            `json:"step"`
	State     map[string]any `json:"state,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

// coordinatorExtras lazily stores signal waiters and checkpoint timelines inside RunCoordinator.
func (c *RunCoordinator) ensureExtrasLocked() {
	if c.signalWaiters == nil {
		c.signalWaiters = make(map[signalKey]chan map[string]any)
	}
	if c.checkpoints == nil {
		c.checkpoints = make(map[string][]CheckpointSnapshot)
	}
}

// WaitForSignal registers a waiter for (runID, name) and blocks until delivered, canceled, or timed out.
func (c *RunCoordinator) WaitForSignal(ctx context.Context, runID, name string, timeout time.Duration) (map[string]any, error) {
	key, err := newSignalKey(runID, name)
	if err != nil {
		return nil, err
	}
	ch := make(chan map[string]any, 1)
	c.mu.Lock()
	c.ensureExtrasLocked()
	// Reject duplicate concurrent waiters on the exact same (runID, signal) pair.
	if _, exists := c.signalWaiters[key]; exists {
		c.mu.Unlock()
		return nil, fmt.Errorf("signal %q already awaited on run %q", key.name, key.runID)
	}
	c.signalWaiters[key] = ch
	c.mu.Unlock()

	defer c.clearSignalWaiter(key, ch)
	return awaitSignalChannel(ctx, ch, timeout)
}

// DeliverSignal sends payload to an active waiter for (runID, name), rejecting unawaited signals.
func (c *RunCoordinator) DeliverSignal(runID, name string, payload map[string]any) error {
	key, err := newSignalKey(runID, name)
	if err != nil {
		return err
	}
	cloned := cloneSignalPayload(payload)
	c.mu.Lock()
	c.ensureExtrasLocked()
	ch, exists := c.signalWaiters[key]
	// Reject signals when no execution is actively awaiting them instead of buffering blindly.
	if !exists {
		c.mu.Unlock()
		return ErrSignalNotAwaited
	}
	delete(c.signalWaiters, key)
	c.mu.Unlock()
	ch <- cloned
	return nil
}

// HasSignalWaiter reports whether an active waiter is registered for (runID, name).
func (c *RunCoordinator) HasSignalWaiter(runID, name string) bool {
	key, err := newSignalKey(runID, name)
	if err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.signalWaiters == nil {
		return false
	}
	_, ok := c.signalWaiters[key]
	return ok
}

// clearSignalWaiter removes ch from the waiter registry if it is still the registered waiter.
func (c *RunCoordinator) clearSignalWaiter(key signalKey, ch chan map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok := c.signalWaiters[key]; ok && cur == ch {
		delete(c.signalWaiters, key)
	}
}

// awaitSignalChannel blocks until payload arrives, ctx cancels, or optional timeout fires.
func awaitSignalChannel(ctx context.Context, ch <-chan map[string]any, timeout time.Duration) (map[string]any, error) {
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case payload := <-ch:
			return payload, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, context.DeadlineExceeded
		}
	}
	select {
	case payload := <-ch:
		return payload, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SaveCheckpoint appends a deep-copied checkpoint snapshot to its run timeline.
func (c *RunCoordinator) SaveCheckpoint(snap CheckpointSnapshot) (CheckpointSnapshot, error) {
	if strings.TrimSpace(snap.RunID) == "" {
		return CheckpointSnapshot{}, fmt.Errorf("checkpoint run_id must be non-empty")
	}
	if strings.TrimSpace(snap.ID) == "" {
		snap.ID = newCheckpointID()
	}
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = time.Now().UTC()
	}
	cloned := cloneCheckpoint(snap)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureExtrasLocked()
	c.checkpoints[cloned.RunID] = append(c.checkpoints[cloned.RunID], cloned)
	return cloneCheckpoint(cloned), nil
}

// ListCheckpoints returns cloned checkpoints recorded for runID in chronological order.
func (c *RunCoordinator) ListCheckpoints(runID string) []CheckpointSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	snaps := c.checkpoints[runID]
	out := make([]CheckpointSnapshot, len(snaps))
	for i, s := range snaps {
		out[i] = cloneCheckpoint(s)
	}
	return out
}

// RewindCheckpoint restores checkpointID as the tail of runID's timeline, discarding later snapshots.
func (c *RunCoordinator) RewindCheckpoint(runID, checkpointID string) (CheckpointSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	snaps := c.checkpoints[runID]
	idx := findCheckpointIndex(snaps, checkpointID)
	if idx < 0 {
		return CheckpointSnapshot{}, ErrCheckpointNotFound
	}
	c.checkpoints[runID] = append([]CheckpointSnapshot(nil), snaps[:idx+1]...)
	return cloneCheckpoint(c.checkpoints[runID][idx]), nil
}

// ForkCheckpoint creates a new run timeline seeded with a cloned snapshot derived from sourceRunID/checkpointID.
func (c *RunCoordinator) ForkCheckpoint(sourceRunID, checkpointID, newRunID string) (CheckpointSnapshot, error) {
	if strings.TrimSpace(newRunID) == "" {
		return CheckpointSnapshot{}, fmt.Errorf("fork target new_run_id must be non-empty")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureExtrasLocked()
	if _, exists := c.checkpoints[newRunID]; exists {
		return CheckpointSnapshot{}, fmt.Errorf("target run %q already has checkpoints", newRunID)
	}
	snaps := c.checkpoints[sourceRunID]
	idx := findCheckpointIndex(snaps, checkpointID)
	if idx < 0 {
		return CheckpointSnapshot{}, ErrCheckpointNotFound
	}
	forked := cloneCheckpoint(snaps[idx])
	forked.ID = newCheckpointID()
	forked.ParentID = checkpointID
	forked.RunID = newRunID
	forked.CreatedAt = time.Now().UTC()
	c.checkpoints[newRunID] = []CheckpointSnapshot{forked}
	return cloneCheckpoint(forked), nil
}

// newSignalKey validates non-empty runID and signal name before indexing waiters.
func newSignalKey(runID, name string) (signalKey, error) {
	r := strings.TrimSpace(runID)
	n := strings.TrimSpace(name)
	if r == "" || n == "" {
		return signalKey{}, fmt.Errorf("run_id and signal name must be non-empty")
	}
	return signalKey{runID: r, name: n}, nil
}

// findCheckpointIndex locates checkpointID inside snaps, returning -1 when missing.
func findCheckpointIndex(snaps []CheckpointSnapshot, checkpointID string) int {
	for i, s := range snaps {
		if s.ID == checkpointID {
			return i
		}
	}
	return -1
}

// cloneSignalPayload deep-copies a signal payload map via JSON round-trip.
func cloneSignalPayload(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// cloneCheckpoint deep-copies a CheckpointSnapshot's state and metadata maps.
func cloneCheckpoint(s CheckpointSnapshot) CheckpointSnapshot {
	s.State = cloneSignalPayload(s.State)
	s.Metadata = cloneSignalPayload(s.Metadata)
	return s
}

// newCheckpointID generates a random hex checkpoint identifier prefixed with "ckpt_".
func newCheckpointID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "ckpt_" + hex.EncodeToString(buf[:])
}
