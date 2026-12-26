// Package assets removes session uploads by authoritative ownership, including after restart.
package assets

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// DeleteSessionAssets reclaims only the requested owner's assets under the store lock.
func (s *MemoryAssetStore) DeleteSessionAssets(ctx context.Context, sessionID, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, rec := range s.items {
		// Match both dimensions even when an ID is reused by a different owner.
		if rec.OwnedBy(sessionID, userID) {
			s.removeLocked(id)
		}
	}
	return nil
}

// DeleteSessionAssets finds persisted owner metadata without reading uploaded contents.
func (s *FilesystemAssetStore) DeleteSessionAssets(ctx context.Context, sessionID, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.root)
	// Leave the session intact if membership cannot be determined.
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// A cancelled scan is safe to retry after partial cleanup.
		if err := ctx.Err(); err != nil {
			return err
		}
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		// Only validated asset sidecars in the store root describe uploads.
		if !ok || entry.IsDir() || validateAssetID(id) != nil {
			continue
		}
		// Propagate failures so the caller can retry before discarding the session.
		if err := s.removeOwnedLocked(id, sessionID, userID); err != nil {
			return err
		}
	}
	return nil
}

// removeOwnedLocked checks identity and both owner fields before removing a file pair.
func (s *FilesystemAssetStore) removeOwnedLocked(id, sessionID, userID string) error {
	dataPath, metaPath, err := s.assetPaths(id)
	// Keep path validation identical to individual deletion.
	if err != nil {
		return err
	}
	meta, err := readAssetMetaFile(metaPath, id)
	// A concurrently removed file is already clean.
	if err != nil || meta == nil {
		return err
	}
	// Refuse ambiguous sidecars instead of deleting data under another identity.
	if meta.ID != id {
		return fmt.Errorf("inconsistent asset metadata")
	}
	// An upload belonging to another session or user must survive.
	if meta.SessionID != sessionID || meta.UserID != userID {
		return nil
	}
	return s.removeAssetFilesLocked(id, dataPath, metaPath)
}
