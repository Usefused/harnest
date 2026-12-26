// Package assets defines shared asset validation, quota defaults, and transient lease tracking.
package assets

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"sync"
)

const (
	// DefaultMaxAssetBytes caps a single stored asset payload at 10 MiB (v0.5.1 default).
	DefaultMaxAssetBytes int64 = 10 << 20
	// DefaultMaxTotalBytes caps aggregate session asset storage at 100 MiB (v0.5.1 default).
	DefaultMaxTotalBytes int64 = 100 << 20
)

// validAssetIDPattern restricts IDs to safe single-segment tokens to prevent path traversal.
var validAssetIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Config tunes per-asset and aggregate byte limits for AssetStore implementations.
type Config struct {
	MaxAssetBytes int64
	MaxTotalBytes int64
}

// normalizedLimits returns effective positive byte limits, falling back to package defaults.
func normalizedLimits(cfg Config) (int64, int64) {
	maxAsset := cfg.MaxAssetBytes
	// Default single-asset limit when omitted or non-positive.
	if maxAsset <= 0 {
		maxAsset = DefaultMaxAssetBytes
	}
	maxTotal := cfg.MaxTotalBytes
	// Default total quota when omitted or non-positive.
	if maxTotal <= 0 {
		maxTotal = DefaultMaxTotalBytes
	}
	return maxAsset, maxTotal
}

// resolveAssetID validates a caller-supplied ID or generates a random safe identifier.
func resolveAssetID(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return generateAssetID()
	}
	if err := validateAssetID(raw); err != nil {
		return "", err
	}
	return raw, nil
}

// validateAssetID rejects traversal segments, separators, and unsafe characters in asset IDs.
func validateAssetID(id string) error {
	// Reject path separators and relative directory references before touching disk.
	if id == "" || id == "." || id == ".." || strings.Contains(id, "..") || strings.ContainsAny(id, `/\`) {
		return fmt.Errorf("invalid asset id %q", id)
	}
	if !validAssetIDPattern.MatchString(id) {
		return fmt.Errorf("invalid asset id %q", id)
	}
	return nil
}

// generateAssetID produces a random hex asset identifier prefixed with "asset_".
func generateAssetID() (string, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate asset id: %w", err)
	}
	return "asset_" + hex.EncodeToString(buf[:]), nil
}

// checkQuota verifies single-asset and aggregate storage quotas accounting for overwrites.
func checkQuota(incoming, existing, total, maxAsset, maxTotal int64) error {
	// Reject payloads larger than the configured per-asset ceiling.
	if incoming > maxAsset {
		return fmt.Errorf("asset size %d exceeds max_asset_bytes %d", incoming, maxAsset)
	}
	// Subtract any replaced asset size so overwriting an existing ID does not double-count.
	if total-existing+incoming > maxTotal {
		return fmt.Errorf("asset storage quota exceeded: %d > %d", total-existing+incoming, maxTotal)
	}
	return nil
}

// leaseTracker records transient media leases associating lease IDs to asset IDs.
type leaseTracker struct {
	mu      sync.Mutex
	byLease map[string]map[string]struct{}
	byAsset map[string]map[string]struct{}
}

// newLeaseTracker creates an empty bidirectional lease index.
func newLeaseTracker() *leaseTracker {
	return &leaseTracker{
		byLease: make(map[string]map[string]struct{}),
		byAsset: make(map[string]map[string]struct{}),
	}
}

// bind associates leaseID with assetID.
func (l *leaseTracker) bind(assetID, leaseID string) error {
	// Require both IDs so leases can be released deterministically.
	if err := validateAssetID(assetID); err != nil {
		return err
	}
	if strings.TrimSpace(leaseID) == "" {
		return fmt.Errorf("lease_id must be non-empty")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	addSetEntry(l.byLease, leaseID, assetID)
	addSetEntry(l.byAsset, assetID, leaseID)
	return nil
}

// release detaches leaseID and returns assets that now have zero remaining leases.
func (l *leaseTracker) release(leaseID string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	assets, ok := l.byLease[leaseID]
	if !ok {
		return nil
	}
	delete(l.byLease, leaseID)
	var unreferenced []string
	for assetID := range assets {
		if l.detachAssetLease(assetID, leaseID) {
			unreferenced = append(unreferenced, assetID)
		}
	}
	return unreferenced
}

// detachAssetLease removes leaseID from assetID's set and reports whether no leases remain.
func (l *leaseTracker) detachAssetLease(assetID, leaseID string) bool {
	leases, ok := l.byAsset[assetID]
	if !ok {
		return true
	}
	delete(leases, leaseID)
	if len(leases) == 0 {
		delete(l.byAsset, assetID)
		return true
	}
	return false
}

// hasLeases reports whether assetID currently has any active lease bindings.
func (l *leaseTracker) hasLeases(assetID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.byAsset[assetID]) > 0
}

// forgetAsset removes all lease bindings referencing assetID upon explicit deletion.
func (l *leaseTracker) forgetAsset(assetID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	leases, ok := l.byAsset[assetID]
	if !ok {
		return
	}
	delete(l.byAsset, assetID)
	for leaseID := range leases {
		if assets := l.byLease[leaseID]; assets != nil {
			delete(assets, assetID)
			if len(assets) == 0 {
				delete(l.byLease, leaseID)
			}
		}
	}
}

// addSetEntry lazily initializes a nested string set and inserts value.
func addSetEntry(m map[string]map[string]struct{}, key, value string) {
	s, ok := m[key]
	if !ok {
		s = make(map[string]struct{})
		m[key] = s
	}
	s[value] = struct{}{}
}

// formatAssetURL builds a canonical relative download path for an asset.
func formatAssetURL(sessionID, assetID string) string {
	// Include session prefix when the asset belongs to a specific session.
	if strings.TrimSpace(sessionID) != "" {
		return fmt.Sprintf("/sessions/%s/assets/%s", sessionID, assetID)
	}
	return fmt.Sprintf("/assets/%s", assetID)
}

// cloneBytes copies raw asset bytes so callers cannot mutate internal storage slices.
func cloneBytes(in []byte) []byte {
	if in == nil {
		return nil
	}
	out := make([]byte, len(in))
	copy(out, in)
	return out
}
