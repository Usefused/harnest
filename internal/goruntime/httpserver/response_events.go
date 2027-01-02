// Package httpserver exposes the native Go HTTP, SSE, A2A, AG-UI, and live runtime endpoints.
package httpserver

import (
	"context"
	"sync"
	"time"
)

// recordedSSEFrame stores one named SSE frame for GET /responses/{id}/events replay.
type recordedSSEFrame struct {
	Event    string         `json:"event"`
	Sequence int            `json:"sequence"`
	Data     map[string]any `json:"data"`
}

// recordedStepEntry stores one completed step name and UTC epoch-seconds timestamp for GET /responses/{id}/steps.
type recordedStepEntry struct {
	Name        string  `json:"name"`
	CompletedAt float64 `json:"completedAt"`
}

// responseEventEntry holds buffered replay events, steps, signals, session ownership, and an active cancel handle for one run.
type responseEventEntry struct {
	sessionID string
	frames    []recordedSSEFrame
	steps     []recordedStepEntry
	signals   map[string][]any
	cancel    context.CancelFunc
}

// responseEventStore retains bounded per-response event logs, step records, signals, and foreground cancel handles.
type responseEventStore struct {
	mu    sync.Mutex
	limit int
	order []string
	byID  map[string]*responseEventEntry
}

// newResponseEventStore creates a thread-safe bounded store of per-response event logs and step journals.
func newResponseEventStore(limit int) *responseEventStore {
	// Default to 200 tracked responses when limit is zero or negative.
	if limit <= 0 {
		limit = 200
	}
	return &responseEventStore{
		limit: limit,
		byID:  make(map[string]*responseEventEntry, limit),
	}
}

// ensureLocked returns or allocates the responseEventEntry for runID; caller must hold es.mu.
func (es *responseEventStore) ensureLocked(runID string) *responseEventEntry {
	entry, ok := es.byID[runID]
	// Reuse existing entry when already allocated for this run ID.
	if ok {
		return entry
	}
	entry = &responseEventEntry{
		signals: map[string][]any{},
	}
	es.byID[runID] = entry
	es.order = append(es.order, runID)
	// Evict oldest inactive response buffers once capacity is exceeded.
	for len(es.order) > es.limit {
		evicted := es.order[0]
		es.order = es.order[1:]
		delete(es.byID, evicted)
	}
	return entry
}

// registerCancel attaches an active cancellation function for runID so POST /responses/{id}/cancel can stop it.
func (es *responseEventStore) registerCancel(runID string, cancel context.CancelFunc) {
	// Skip registration for empty run IDs or nil cancel functions.
	if runID == "" || cancel == nil {
		return
	}
	es.mu.Lock()
	entry := es.ensureLocked(runID)
	entry.cancel = cancel
	es.mu.Unlock()
}

// clearCancel removes the active cancellation function once runID finishes.
func (es *responseEventStore) clearCancel(runID string) {
	// Ignore empty run IDs.
	if runID == "" {
		return
	}
	es.mu.Lock()
	if entry, ok := es.byID[runID]; ok {
		entry.cancel = nil
	}
	es.mu.Unlock()
}

// cancel invokes the active cancellation function for runID when one is registered.
func (es *responseEventStore) cancel(runID string) bool {
	es.mu.Lock()
	entry, ok := es.byID[runID]
	var fn context.CancelFunc
	// Extract and clear the cancel handle atomically under lock.
	if ok && entry.cancel != nil {
		fn = entry.cancel
		entry.cancel = nil
	}
	es.mu.Unlock()
	// Report false when no active foreground/live cancel handle was registered.
	if fn == nil {
		return false
	}
	fn()
	return true
}

// appendFrame records an emitted SSE/stream frame for runID.
func (es *responseEventStore) appendFrame(runID, event string, seq int, payload map[string]any) {
	// Skip recording when runID is blank.
	if runID == "" {
		return
	}
	cloned := shallowCopyMap(payload)
	es.mu.Lock()
	entry := es.ensureLocked(runID)
	entry.frames = append(entry.frames, recordedSSEFrame{
		Event:    event,
		Sequence: seq,
		Data:     cloned,
	})
	es.mu.Unlock()
}

// framesAfter returns recorded frames for runID whose sequence is strictly greater than after.
func (es *responseEventStore) framesAfter(runID string, after int) []recordedSSEFrame {
	es.mu.Lock()
	defer es.mu.Unlock()
	entry, ok := es.byID[runID]
	// Return an empty slice when no frames were buffered for runID.
	if !ok {
		return []recordedSSEFrame{}
	}
	out := make([]recordedSSEFrame, 0, len(entry.frames))
	for _, fr := range entry.frames {
		// Replay only frames newer than the caller's cursor sequence.
		if fr.Sequence > after {
			out = append(out, recordedSSEFrame{
				Event:    fr.Event,
				Sequence: fr.Sequence,
				Data:     shallowCopyMap(fr.Data),
			})
		}
	}
	return out
}

// recordStep appends a completed step entry with a fractional UTC epoch-seconds timestamp onto runID.
func (es *responseEventStore) recordStep(runID, stepName string) {
	// Ignore blank run IDs or empty step names.
	if runID == "" || stepName == "" {
		return
	}
	es.mu.Lock()
	entry := es.ensureLocked(runID)
	entry.steps = append(entry.steps, recordedStepEntry{
		Name:        stepName,
		CompletedAt: float64(time.Now().UTC().UnixNano()) / 1e9,
	})
	es.mu.Unlock()
}

// listSteps returns a snapshot of recorded steps for runID.
func (es *responseEventStore) listSteps(runID string) []recordedStepEntry {
	es.mu.Lock()
	defer es.mu.Unlock()
	entry, ok := es.byID[runID]
	// Return an empty slice so JSON encodes [] rather than null.
	if !ok || len(entry.steps) == 0 {
		return []recordedStepEntry{}
	}
	cp := make([]recordedStepEntry, len(entry.steps))
	copy(cp, entry.steps)
	return cp
}

// bindSession records which session owns runID so session deletion can purge its buffered events.
func (es *responseEventStore) bindSession(runID, sessionID string) {
	// Ignore blank run or session identifiers.
	if es == nil || runID == "" || sessionID == "" {
		return
	}
	es.mu.Lock()
	entry := es.ensureLocked(runID)
	entry.sessionID = sessionID
	es.mu.Unlock()
}

// deleteSession removes buffered event logs, steps, and signals for every run bound to sessionID.
func (es *responseEventStore) deleteSession(sessionID string) {
	// Ignore blank session identifiers.
	if es == nil || sessionID == "" {
		return
	}
	es.mu.Lock()
	defer es.mu.Unlock()
	kept := es.order[:0]
	for _, runID := range es.order {
		entry, ok := es.byID[runID]
		// Drop entries belonging to the deleted session and cancel any still-active foreground handle.
		if ok && entry.sessionID == sessionID {
			if entry.cancel != nil {
				entry.cancel()
			}
			delete(es.byID, runID)
			continue
		}
		kept = append(kept, runID)
	}
	es.order = kept
}

// hasActiveCancel reports whether runID currently has a live foreground or WebSocket execution handle.
func (es *responseEventStore) hasActiveCancel(runID string) bool {
	// Treat missing stores or empty run IDs as inactive.
	if es == nil || runID == "" {
		return false
	}
	es.mu.Lock()
	defer es.mu.Unlock()
	entry, ok := es.byID[runID]
	return ok && entry.cancel != nil
}

// recordSignal queues a delivered named signal payload on runID.
func (es *responseEventStore) recordSignal(runID, name string, value any) {
	// Ignore empty run or signal names.
	if runID == "" || name == "" {
		return
	}
	es.mu.Lock()
	entry := es.ensureLocked(runID)
	entry.signals[name] = append(entry.signals[name], value)
	es.mu.Unlock()
}
