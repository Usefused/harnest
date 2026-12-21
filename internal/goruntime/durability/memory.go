// Package durability implements an in-memory contract.DurabilityStore for tests and local runs.
package durability

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// leaseEntry tracks an active run ownership lease and its UTC expiry time.
type leaseEntry struct {
	owner     string
	expiresAt time.Time
}

// MemoryStore is a concurrency-safe in-memory implementation of contract.DurabilityStore.
type MemoryStore struct {
	mu       sync.RWMutex
	codec    Codec
	runs     map[string]contract.RunStatusRecord
	waits    map[string]contract.WaitRecord
	leases   map[string]leaseEntry
	a2aTasks map[string]contract.A2ATaskRecord
	now      func() time.Time
}

// NewMemoryStore creates an empty in-memory DurabilityStore with an optional custom Codec.
func NewMemoryStore(codec Codec) *MemoryStore {
	return &MemoryStore{
		codec:    normalizeCodec(codec),
		runs:     make(map[string]contract.RunStatusRecord),
		waits:    make(map[string]contract.WaitRecord),
		leases:   make(map[string]leaseEntry),
		a2aTasks: make(map[string]contract.A2ATaskRecord),
		now:      func() time.Time { return time.Now().UTC() },
	}
}

// SaveRunStatus inserts or replaces a persisted run status record.
func (m *MemoryStore) SaveRunStatus(_ context.Context, rec contract.RunStatusRecord) error {
	// Require a non-empty run ID before storing status.
	if rec.RunID == "" {
		return fmt.Errorf("run_id must be non-empty")
	}
	// Stamp UpdatedAt when omitted so list ordering stays deterministic.
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = m.now()
	}
	cloned, err := cloneRunStatus(m.codec, rec)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs[cloned.RunID] = cloned
	return nil
}

// GetRunStatus returns the stored run status record for runID, or nil, nil when missing.
func (m *MemoryStore) GetRunStatus(_ context.Context, runID string) (*contract.RunStatusRecord, error) {
	// Reject blank run IDs.
	if runID == "" {
		return nil, fmt.Errorf("run_id must be non-empty")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.runs[runID]
	if !ok {
		return nil, nil
	}
	cloned, err := cloneRunStatus(m.codec, rec)
	if err != nil {
		return nil, err
	}
	return &cloned, nil
}

// ListRunStatuses returns up to limit run status records optionally filtered by userID.
func (m *MemoryStore) ListRunStatuses(ctx context.Context, userID string, limit int) ([]contract.RunStatusRecord, error) {
	return m.ListRunStatusesPage(ctx, userID, limit, 0)
}

// ListRunStatusesPage returns run status records matching userID with offset and limit pagination.
func (m *MemoryStore) ListRunStatusesPage(_ context.Context, userID string, limit, offset int) ([]contract.RunStatusRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]contract.RunStatusRecord, 0, len(m.runs))
	for _, rec := range m.runs {
		// Apply owner filter inside the store.
		if userID != "" && rec.UserID != userID {
			continue
		}
		cloned, err := cloneRunStatus(m.codec, rec)
		if err != nil {
			return nil, err
		}
		out = append(out, cloned)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].RunID < out[j].RunID
	})
	return slicePage(out, limit, offset), nil
}

// SaveWait persists an active continuation/approval/client-tool wait record.
func (m *MemoryStore) SaveWait(_ context.Context, rec contract.WaitRecord) error {
	// Require a non-empty continuation ID primary key.
	if rec.ContinuationID == "" {
		return fmt.Errorf("continuation_id must be non-empty")
	}
	// Stamp CreatedAt when unset so waits remain deterministically ordered.
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = m.now()
	}
	cloned, err := cloneWait(m.codec, rec)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.waits[cloned.ContinuationID] = cloned
	return nil
}

// GetWait returns a stored wait record by continuationID, or nil, nil when absent.
func (m *MemoryStore) GetWait(_ context.Context, continuationID string) (*contract.WaitRecord, error) {
	// Reject blank continuation IDs.
	if continuationID == "" {
		return nil, fmt.Errorf("continuation_id must be non-empty")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.waits[continuationID]
	if !ok {
		return nil, nil
	}
	cloned, err := cloneWait(m.codec, rec)
	if err != nil {
		return nil, err
	}
	return &cloned, nil
}

// ListWaits returns all waits optionally filtered by userID.
func (m *MemoryStore) ListWaits(ctx context.Context, userID string) ([]contract.WaitRecord, error) {
	return m.ListWaitsPage(ctx, userID, 0, 0)
}

// ListWaitsPage returns waits matching userID with limit and offset pagination.
func (m *MemoryStore) ListWaitsPage(_ context.Context, userID string, limit, offset int) ([]contract.WaitRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]contract.WaitRecord, 0, len(m.waits))
	for _, rec := range m.waits {
		// Apply owner filter inside the store.
		if userID != "" && rec.UserID != userID {
			continue
		}
		cloned, err := cloneWait(m.codec, rec)
		if err != nil {
			return nil, err
		}
		out = append(out, cloned)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ContinuationID < out[j].ContinuationID
	})
	return slicePage(out, limit, offset), nil
}

// DeleteWait removes a wait record by continuationID.
func (m *MemoryStore) DeleteWait(_ context.Context, continuationID string) error {
	// Reject blank continuation IDs.
	if continuationID == "" {
		return fmt.Errorf("continuation_id must be non-empty")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.waits, continuationID)
	return nil
}

// AcquireLease attempts to claim or renew an exclusive run lease for owner until ttl elapses.
func (m *MemoryStore) AcquireLease(_ context.Context, runID, owner string, ttl time.Duration) (bool, error) {
	// Validate lease inputs to prevent anonymous or non-expiring locks.
	if runID == "" || owner == "" || ttl <= 0 {
		return false, fmt.Errorf("run_id, owner, and positive ttl are required")
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.leases[runID]
	// Grant lease when absent, expired, or already held by the same owner (renewal).
	if !exists || !cur.expiresAt.After(now) || cur.owner == owner {
		m.leases[runID] = leaseEntry{owner: owner, expiresAt: now.Add(ttl)}
		return true, nil
	}
	return false, nil
}

// ReleaseLease releases a run lease only if currently held by owner.
func (m *MemoryStore) ReleaseLease(_ context.Context, runID, owner string) error {
	// Require non-empty lease identity on release.
	if runID == "" || owner == "" {
		return fmt.Errorf("run_id and owner must be non-empty")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.leases[runID]; ok && cur.owner == owner {
		delete(m.leases, runID)
	}
	return nil
}

// SaveA2ATask persists or updates an A2A task record.
func (m *MemoryStore) SaveA2ATask(_ context.Context, rec contract.A2ATaskRecord) error {
	// Require a non-empty task ID primary key.
	if rec.ID == "" {
		return fmt.Errorf("a2a task id must be non-empty")
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = m.now()
	}
	cloned, err := cloneA2ATask(m.codec, rec)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.a2aTasks[cloned.ID] = cloned
	return nil
}

// GetA2ATask retrieves an A2A task by ID, returning nil, nil when absent.
func (m *MemoryStore) GetA2ATask(_ context.Context, taskID string) (*contract.A2ATaskRecord, error) {
	// Reject blank task IDs.
	if taskID == "" {
		return nil, fmt.Errorf("a2a task id must be non-empty")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.a2aTasks[taskID]
	if !ok {
		return nil, nil
	}
	cloned, err := cloneA2ATask(m.codec, rec)
	if err != nil {
		return nil, err
	}
	return &cloned, nil
}

// ListA2ATasks returns A2A tasks filtered by userID with offset and limit pagination.
func (m *MemoryStore) ListA2ATasks(_ context.Context, userID string, limit, offset int) ([]contract.A2ATaskRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]contract.A2ATaskRecord, 0, len(m.a2aTasks))
	for _, rec := range m.a2aTasks {
		// Apply owner filter inside the store.
		if userID != "" && rec.UserID != userID {
			continue
		}
		cloned, err := cloneA2ATask(m.codec, rec)
		if err != nil {
			return nil, err
		}
		out = append(out, cloned)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return slicePage(out, limit, offset), nil
}

// cloneRunStatus deep-copies a RunStatusRecord through the configured Codec.
func cloneRunStatus(codec Codec, rec contract.RunStatusRecord) (contract.RunStatusRecord, error) {
	raw, err := encodeMap(codec, rec.Response)
	if err != nil {
		return contract.RunStatusRecord{}, err
	}
	resp, err := decodeMap(codec, raw)
	if err != nil {
		return contract.RunStatusRecord{}, err
	}
	rec.Response = resp
	return rec, nil
}

// cloneWait deep-copies WaitRecord maps through the configured Codec.
func cloneWait(codec Codec, rec contract.WaitRecord) (contract.WaitRecord, error) {
	pRaw, err := encodeMap(codec, rec.Payload)
	if err != nil {
		return contract.WaitRecord{}, err
	}
	sRaw, err := encodeMap(codec, rec.State)
	if err != nil {
		return contract.WaitRecord{}, err
	}
	rec.Payload, err = decodeMap(codec, pRaw)
	if err != nil {
		return contract.WaitRecord{}, err
	}
	rec.State, err = decodeMap(codec, sRaw)
	if err != nil {
		return contract.WaitRecord{}, err
	}
	return rec, nil
}

// cloneA2ATask deep-copies A2ATaskRecord payload through the configured Codec.
func cloneA2ATask(codec Codec, rec contract.A2ATaskRecord) (contract.A2ATaskRecord, error) {
	raw, err := encodeMap(codec, rec.Payload)
	if err != nil {
		return contract.A2ATaskRecord{}, err
	}
	payload, err := decodeMap(codec, raw)
	if err != nil {
		return contract.A2ATaskRecord{}, err
	}
	rec.Payload = payload
	return rec, nil
}

// DeleteSessionStatuses purges persisted run status records belonging to sessionID (and optional userID) upon session deletion.
func (m *MemoryStore) DeleteSessionStatuses(_ context.Context, sessionID, userID string) error {
	// Ignore blank session IDs so accidental empty calls never wipe unrelated runs.
	if sessionID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for runID, rec := range m.runs {
		// Delete run records matching sessionID and (when provided) userID.
		if rec.SessionID == sessionID && (userID == "" || rec.UserID == "" || rec.UserID == userID) {
			delete(m.runs, runID)
			delete(m.leases, runID)
		}
	}
	return nil
}

// slicePage applies non-negative offset and optional positive limit to an ordered slice.
func slicePage[T any](items []T, limit, offset int) []T {
	// Normalize negative offsets so callers cannot trigger slice panics.
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return []T{}
	}
	items = items[offset:]
	// Apply positive limit cap after offset slicing.
	if limit > 0 && len(items) > limit {
		return items[:limit]
	}
	return items
}
