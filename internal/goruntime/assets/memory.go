// Package assets implements an in-memory contract.AssetStore with quotas and transient lease tracking.
package assets

import (
	"context"
	"fmt"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// MemoryAssetStore is a concurrency-safe in-memory implementation of contract.AssetStore.
type MemoryAssetStore struct {
	mu       sync.RWMutex
	maxAsset int64
	maxTotal int64
	total    int64
	items    map[string]*contract.AssetRecord
	leases   *leaseTracker
}

// NewMemoryAssetStore initializes an in-memory asset store enforcing configured byte quotas.
func NewMemoryAssetStore(cfg Config) *MemoryAssetStore {
	maxAsset, maxTotal := normalizedLimits(cfg)
	return &MemoryAssetStore{
		maxAsset: maxAsset,
		maxTotal: maxTotal,
		items:    make(map[string]*contract.AssetRecord),
		leases:   newLeaseTracker(),
	}
}

// Put validates ID safety and storage quotas before storing a cloned AssetRecord.
func (s *MemoryAssetStore) Put(_ context.Context, req contract.AssetPutRequest) (*contract.AssetRecord, error) {
	id, err := resolveAssetID(req.ID)
	if err != nil {
		return nil, err
	}
	incoming := int64(len(req.Data))
	s.mu.Lock()
	defer s.mu.Unlock()
	var existing int64
	if prev, ok := s.items[id]; ok {
		existing = prev.SizeBytes
	}
	if err := checkQuota(incoming, existing, s.total, s.maxAsset, s.maxTotal); err != nil {
		return nil, err
	}
	rec := &contract.AssetRecord{
		ID:        id,
		SessionID: req.SessionID,
		UserID:    req.UserID,
		Filename:  req.Filename,
		MimeType:  req.MimeType,
		SizeBytes: incoming,
		Data:      cloneBytes(req.Data),
		Transient: req.Transient,
		CreatedAt: time.Now().UTC(),
	}
	s.items[id] = rec
	s.total = s.total - existing + incoming
	return cloneAssetRecord(rec), nil
}

// Get retrieves a cloned AssetRecord by ID, returning nil, nil when absent.
func (s *MemoryAssetStore) Get(_ context.Context, assetID string) (*contract.AssetRecord, error) {
	if err := validateAssetID(assetID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.items[assetID]
	if !ok {
		return nil, nil
	}
	return cloneAssetRecord(rec), nil
}

// Stat returns asset metadata without copying payload bytes, or nil, nil when absent.
func (s *MemoryAssetStore) Stat(_ context.Context, assetID string) (*contract.AssetRecord, error) {
	if err := validateAssetID(assetID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.items[assetID]
	if !ok {
		return nil, nil
	}
	cp := *rec
	cp.Data = nil
	return &cp, nil
}

// URL returns the canonical session-scoped download path for an existing asset, or an error when missing.
func (s *MemoryAssetStore) URL(_ context.Context, assetID string) (string, error) {
	if err := validateAssetID(assetID); err != nil {
		return "", err
	}
	s.mu.RLock()
	rec, ok := s.items[assetID]
	var sessionID string
	if ok {
		sessionID = rec.SessionID
	}
	s.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("asset %q not found", assetID)
	}
	return formatAssetURL(sessionID, assetID), nil
}

// Delete removes an asset by ID, reclaiming quota and clearing lease associations.
func (s *MemoryAssetStore) Delete(_ context.Context, assetID string) error {
	if err := validateAssetID(assetID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeLocked(assetID)
	return nil
}

// removeLocked keeps quota and leases consistent for single and session deletion.
func (s *MemoryAssetStore) removeLocked(assetID string) {
	// Missing IDs are harmless on retries.
	if prev, ok := s.items[assetID]; ok {
		s.total -= prev.SizeBytes
		delete(s.items, assetID)
	}
	s.leases.forgetAsset(assetID)
}

// BindLease associates an existing asset with a transient media lease ID.
func (s *MemoryAssetStore) BindLease(_ context.Context, assetID, leaseID string) error {
	if err := validateAssetID(assetID); err != nil {
		return err
	}
	s.mu.RLock()
	_, exists := s.items[assetID]
	s.mu.RUnlock()
	// Refuse binding leases to nonexistent assets so lease state matches storage.
	if !exists {
		return fmt.Errorf("asset %q not found", assetID)
	}
	return s.leases.bind(assetID, leaseID)
}

// MarkTransient marks an existing asset as transient so ReleaseLease deletes it once its last lease ends.
func (s *MemoryAssetStore) MarkTransient(assetID string) error {
	if err := validateAssetID(assetID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.items[assetID]
	// Reject marking nonexistent assets so transient flags stay aligned with stored records.
	if !ok {
		return fmt.Errorf("asset %q not found", assetID)
	}
	rec.Transient = true
	return nil
}

// ReleaseLease releases leaseID and deletes only transient assets whose lease count drops to zero.
func (s *MemoryAssetStore) ReleaseLease(_ context.Context, leaseID string) error {
	for _, assetID := range s.leases.release(leaseID) {
		s.deleteIfTransient(assetID)
	}
	return nil
}

// deleteIfTransient atomically removes assetID only when it exists and is marked transient.
func (s *MemoryAssetStore) deleteIfTransient(assetID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.items[assetID]
	// Preserve persistent user-uploaded session assets across lease release boundaries.
	if !ok || !prev.Transient {
		return
	}
	s.removeLocked(assetID)
}

// HasLeases reports whether assetID currently holds any active lease bindings.
func (s *MemoryAssetStore) HasLeases(assetID string) bool {
	return s.leases.hasLeases(assetID)
}

// cloneAssetRecord returns a deep copy of rec so callers cannot mutate stored bytes.
func cloneAssetRecord(rec *contract.AssetRecord) *contract.AssetRecord {
	cp := *rec
	cp.Data = cloneBytes(rec.Data)
	return &cp
}
