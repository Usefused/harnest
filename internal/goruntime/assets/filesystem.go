// Package assets implements a filesystem-backed contract.AssetStore with path-traversal guards, quotas, and leases.
package assets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// assetMeta persists non-binary metadata alongside each raw asset blob file.
type assetMeta struct {
	ID        string    `json:"id"`
	SessionID string    `json:"session_id,omitempty"`
	UserID    string    `json:"user_id,omitempty"`
	Filename  string    `json:"filename,omitempty"`
	MimeType  string    `json:"mime_type"`
	SizeBytes int64     `json:"size_bytes"`
	Transient bool      `json:"transient,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// FilesystemAssetStore persists asset payloads and metadata JSON files under a root directory.
type FilesystemAssetStore struct {
	mu       sync.RWMutex
	root     string
	maxAsset int64
	maxTotal int64
	total    int64
	leases   *leaseTracker
}

// NewFilesystemAssetStore initializes root directory storage and computes existing disk quota usage.
func NewFilesystemAssetStore(root string, cfg Config) (*FilesystemAssetStore, error) {
	trimmed := strings.TrimSpace(root)
	// Require an explicit storage directory path before touching the filesystem.
	if trimmed == "" {
		return nil, fmt.Errorf("asset store root directory must be non-empty")
	}
	absRoot, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("resolve asset root %q: %w", trimmed, err)
	}
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return nil, fmt.Errorf("create asset root %q: %w", absRoot, err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("canonicalize asset root %q: %w", absRoot, err)
	}
	total, err := scanDirectoryBytes(realRoot)
	if err != nil {
		return nil, err
	}
	maxAsset, maxTotal := normalizedLimits(cfg)
	return &FilesystemAssetStore{
		root:     realRoot,
		maxAsset: maxAsset,
		maxTotal: maxTotal,
		total:    total,
		leases:   newLeaseTracker(),
	}, nil
}

// scanDirectoryBytes sums existing .bin blob sizes inside root so quotas survive restarts.
func scanDirectoryBytes(root string) (int64, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, fmt.Errorf("scan asset directory: %w", err)
	}
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".bin") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return 0, err
		}
		total += info.Size()
	}
	return total, nil
}

// Put writes a validated asset blob and metadata JSON file atomically within quota limits.
func (s *FilesystemAssetStore) Put(_ context.Context, req contract.AssetPutRequest) (*contract.AssetRecord, error) {
	id, err := resolveAssetID(req.ID)
	if err != nil {
		return nil, err
	}
	dataPath, metaPath, err := s.assetPaths(id)
	if err != nil {
		return nil, err
	}
	incoming := int64(len(req.Data))
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := fileSizeOrZero(dataPath)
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
	if err := writeAssetFiles(dataPath, metaPath, rec); err != nil {
		return nil, err
	}
	s.total = s.total - existing + incoming
	return rec, nil
}

// writeAssetFiles writes the raw payload and metadata JSON file for an asset.
func writeAssetFiles(dataPath, metaPath string, rec *contract.AssetRecord) error {
	if err := os.WriteFile(dataPath, rec.Data, 0o600); err != nil {
		return fmt.Errorf("write asset blob %q: %w", rec.ID, err)
	}
	metaRaw, err := json.Marshal(assetMeta{
		ID:        rec.ID,
		SessionID: rec.SessionID,
		UserID:    rec.UserID,
		Filename:  rec.Filename,
		MimeType:  rec.MimeType,
		SizeBytes: rec.SizeBytes,
		Transient: rec.Transient,
		CreatedAt: rec.CreatedAt,
	})
	if err != nil {
		return fmt.Errorf("encode asset metadata %q: %w", rec.ID, err)
	}
	if err := os.WriteFile(metaPath, metaRaw, 0o600); err != nil {
		return fmt.Errorf("write asset metadata %q: %w", rec.ID, err)
	}
	return nil
}

// Get reads an asset's metadata and payload bytes, returning nil, nil when absent.
func (s *FilesystemAssetStore) Get(_ context.Context, assetID string) (*contract.AssetRecord, error) {
	dataPath, metaPath, err := s.assetPaths(assetID)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	metaRaw, err := os.ReadFile(metaPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read asset metadata %q: %w", assetID, err)
	}
	data, err := os.ReadFile(dataPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read asset blob %q: %w", assetID, err)
	}
	var meta assetMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return nil, fmt.Errorf("decode asset metadata %q: %w", assetID, err)
	}
	return &contract.AssetRecord{
		ID:        meta.ID,
		SessionID: meta.SessionID,
		UserID:    meta.UserID,
		Filename:  meta.Filename,
		MimeType:  meta.MimeType,
		SizeBytes: int64(len(data)),
		Data:      data,
		Transient: meta.Transient,
		CreatedAt: meta.CreatedAt,
	}, nil
}

// Stat reads asset metadata JSON without loading the binary blob from disk, returning nil, nil when absent.
func (s *FilesystemAssetStore) Stat(_ context.Context, assetID string) (*contract.AssetRecord, error) {
	_, metaPath, err := s.assetPaths(assetID)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	metaRaw, err := os.ReadFile(metaPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read asset metadata %q: %w", assetID, err)
	}
	var meta assetMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return nil, fmt.Errorf("decode asset metadata %q: %w", assetID, err)
	}
	return &contract.AssetRecord{
		ID:        meta.ID,
		SessionID: meta.SessionID,
		UserID:    meta.UserID,
		Filename:  meta.Filename,
		MimeType:  meta.MimeType,
		SizeBytes: meta.SizeBytes,
		Transient: meta.Transient,
		CreatedAt: meta.CreatedAt,
	}, nil
}

// URL returns the canonical session-scoped download path for an existing asset on disk.
func (s *FilesystemAssetStore) URL(ctx context.Context, assetID string) (string, error) {
	meta, err := s.Stat(ctx, assetID)
	if err != nil {
		return "", err
	}
	if meta == nil {
		return "", fmt.Errorf("asset %q not found", assetID)
	}
	return formatAssetURL(meta.SessionID, meta.ID), nil
}

// HasLeases reports whether assetID currently holds any active transient lease bindings.
func (s *FilesystemAssetStore) HasLeases(assetID string) bool {
	return s.leases.hasLeases(assetID)
}

// Delete removes an asset blob and metadata file, reclaiming tracked quota space.
func (s *FilesystemAssetStore) Delete(_ context.Context, assetID string) error {
	dataPath, metaPath, err := s.assetPaths(assetID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removeAssetFilesLocked(assetID, dataPath, metaPath)
}

// removeAssetFilesLocked removes asset files from disk, updates quota, and clears lease bindings under s.mu.
func (s *FilesystemAssetStore) removeAssetFilesLocked(assetID, dataPath, metaPath string) error {
	existing := fileSizeOrZero(dataPath)
	if err := os.Remove(dataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove asset blob %q: %w", assetID, err)
	}
	if err := os.Remove(metaPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove asset metadata %q: %w", assetID, err)
	}
	// Never let quota tracking drift negative if files were removed externally.
	s.total -= existing
	if s.total < 0 {
		s.total = 0
	}
	s.leases.forgetAsset(assetID)
	return nil
}

// BindLease associates an existing stored asset with a transient lease ID.
func (s *FilesystemAssetStore) BindLease(_ context.Context, assetID, leaseID string) error {
	dataPath, _, err := s.assetPaths(assetID)
	if err != nil {
		return err
	}
	s.mu.RLock()
	_, statErr := os.Stat(dataPath)
	s.mu.RUnlock()
	if statErr != nil {
		return fmt.Errorf("asset %q not found", assetID)
	}
	return s.leases.bind(assetID, leaseID)
}

// MarkTransient persists Transient=true in asset metadata so ReleaseLease deletes it once unreferenced.
func (s *FilesystemAssetStore) MarkTransient(assetID string) error {
	_, metaPath, err := s.assetPaths(assetID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, err := readAssetMetaFile(metaPath, assetID)
	if err != nil {
		return err
	}
	// Reject marking nonexistent assets so transient flags stay aligned with stored files.
	if meta == nil {
		return fmt.Errorf("asset %q not found", assetID)
	}
	meta.Transient = true
	metaRaw, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("encode asset metadata %q: %w", assetID, err)
	}
	if err := os.WriteFile(metaPath, metaRaw, 0o600); err != nil {
		return fmt.Errorf("write asset metadata %q: %w", assetID, err)
	}
	return nil
}

// ReleaseLease releases leaseID and deletes only transient assets with no remaining active leases.
func (s *FilesystemAssetStore) ReleaseLease(_ context.Context, leaseID string) error {
	for _, assetID := range s.leases.release(leaseID) {
		if err := s.deleteIfTransient(assetID); err != nil {
			return err
		}
	}
	return nil
}

// deleteIfTransient removes assetID from disk only when its metadata marks it transient.
func (s *FilesystemAssetStore) deleteIfTransient(assetID string) error {
	dataPath, metaPath, err := s.assetPaths(assetID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, err := readAssetMetaFile(metaPath, assetID)
	if err != nil {
		return err
	}
	// Preserve persistent user-uploaded session assets across lease release boundaries.
	if meta == nil || !meta.Transient {
		return nil
	}
	return s.removeAssetFilesLocked(assetID, dataPath, metaPath)
}

// readAssetMetaFile loads and decodes metadata JSON from metaPath, returning nil, nil when absent.
func readAssetMetaFile(metaPath, assetID string) (*assetMeta, error) {
	metaRaw, err := os.ReadFile(metaPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read asset metadata %q: %w", assetID, err)
	}
	var meta assetMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return nil, fmt.Errorf("decode asset metadata %q: %w", assetID, err)
	}
	return &meta, nil
}

// assetPaths validates assetID and verifies resulting paths stay strictly contained under root.
func (s *FilesystemAssetStore) assetPaths(assetID string) (string, string, error) {
	if err := validateAssetID(assetID); err != nil {
		return "", "", err
	}
	dataPath := filepath.Join(s.root, assetID+".bin")
	metaPath := filepath.Join(s.root, assetID+".json")
	// Double-check resolved containment even after regex validation.
	prefix := s.root + string(os.PathSeparator)
	if !strings.HasPrefix(dataPath, prefix) || !strings.HasPrefix(metaPath, prefix) {
		return "", "", fmt.Errorf("asset path escapes root for id %q", assetID)
	}
	return dataPath, metaPath, nil
}

// fileSizeOrZero returns a file's byte size or 0 when the file does not exist.
func fileSizeOrZero(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
