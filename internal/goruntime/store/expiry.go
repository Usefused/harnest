// Package store connects lazy session expiry to native asset reclamation.
package store

import (
	"context"
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// expiryCleanup keeps the optional asset backend independent of the session schema.
type expiryCleanup struct {
	mu     sync.RWMutex
	assets contract.SessionAssetCleaner
}

// SetSessionAssetCleaner registers the same ownership check used by explicit deletion.
func (c *expiryCleanup) SetSessionAssetCleaner(assets contract.SessionAssetCleaner) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.assets = assets
}

// reclaim leaves the expired session available for another sweep if cleanup fails.
func (c *expiryCleanup) reclaim(ctx context.Context, rec *contract.SessionRecord) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// Standalone stores may have no asset backend.
	if c.assets == nil {
		return nil
	}
	return c.assets.DeleteSessionAssets(ctx, rec.ID, rec.UserID)
}
