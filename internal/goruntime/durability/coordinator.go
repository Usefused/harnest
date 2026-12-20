// Package durability manages detached background runs that outlive caller HTTP request contexts.
package durability

import (
	"context"
	"fmt"
	"sync"
)

// RunCoordinator tracks detached background runs, active signal waiters, and checkpoint timelines.
type RunCoordinator struct {
	mu            sync.Mutex
	cancels       map[string]context.CancelFunc
	signalWaiters map[signalKey]chan map[string]any
	checkpoints   map[string][]CheckpointSnapshot
	wg            sync.WaitGroup
}

// NewRunCoordinator creates an empty coordinator for detached background executions.
func NewRunCoordinator() *RunCoordinator {
	return &RunCoordinator{
		cancels: make(map[string]context.CancelFunc),
	}
}

// StartDetached launches fn on a detached context derived from values in ctx, surviving caller cancellation.
func (c *RunCoordinator) StartDetached(ctx context.Context, runID string, fn func(context.Context)) error {
	// Reject empty run IDs or nil work functions before spawning a goroutine.
	if runID == "" || fn == nil {
		return fmt.Errorf("run_id and fn must be non-nil/non-empty")
	}
	// Preserve context values (trace IDs, metadata) while detaching cancellation/deadlines.
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.mu.Lock()
	// Prevent duplicate concurrent detached runs from overwriting an active cancel handle.
	if _, exists := c.cancels[runID]; exists {
		c.mu.Unlock()
		cancel()
		return fmt.Errorf("detached run %q already active", runID)
	}
	c.cancels[runID] = cancel
	c.wg.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.wg.Done()
		defer c.finish(runID, cancel)
		fn(runCtx)
	}()
	return nil
}

// finish releases context resources and removes runID from the active coordinator map.
func (c *RunCoordinator) finish(runID string, cancel context.CancelFunc) {
	cancel()
	c.mu.Lock()
	delete(c.cancels, runID)
	c.mu.Unlock()
}

// Cancel requests cancellation of the active detached run identified by runID.
func (c *RunCoordinator) Cancel(runID string) bool {
	c.mu.Lock()
	cancel, ok := c.cancels[runID]
	c.mu.Unlock()
	if !ok {
		return false
	}
	cancel()
	return true
}

// Active reports whether a detached run with runID is currently running.
func (c *RunCoordinator) Active(runID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.cancels[runID]
	return ok
}

// Wait blocks until all currently launched detached runs have finished.
func (c *RunCoordinator) Wait() {
	c.wg.Wait()
}
