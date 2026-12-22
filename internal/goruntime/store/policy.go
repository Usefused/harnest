// Package store provides session policy helpers for idle TTL expiry, timestamp stamping, and protected state key stripping.
package store

import (
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// MandatoryProtectedStatePrefix reserves all "_harnest*" state keys for trusted runtime use.
const MandatoryProtectedStatePrefix = "_harnest"

// StripProtectedStateKeys returns a shallow copy of state removing "_harnest*" keys and any exact protected keys.
func StripProtectedStateKeys(state map[string]any, protected []string) map[string]any {
	return StripProtectedStateKeysAndPrefixes(state, protected, nil)
}

// StripProtectedStateKeysAndPrefixes returns a shallow copy of state removing "_harnest*" keys,
// exact protected keys, and any keys matching configured protected prefixes.
func StripProtectedStateKeysAndPrefixes(state map[string]any, protectedKeys []string, protectedPrefixes []string) map[string]any {
	// Preserve nil maps so callers can distinguish omitted state from empty state objects.
	if state == nil {
		return nil
	}
	blocked := buildBlockedKeySet(protectedKeys)
	prefixes := buildProtectedPrefixes(protectedPrefixes)
	out := make(map[string]any, len(state))
	for k, v := range state {
		// Drop client-supplied keys reserved for trusted server-side state policies.
		if isProtectedStateKey(k, blocked, prefixes) {
			continue
		}
		out[k] = v
	}
	return out
}

// buildBlockedKeySet normalizes exact-match protected keys into a fast lookup set.
func buildBlockedKeySet(protected []string) map[string]struct{} {
	blocked := make(map[string]struct{}, len(protected))
	for _, key := range protected {
		trimmed := strings.TrimSpace(key)
		// Record non-empty protected state keys for exact-match stripping.
		if trimmed != "" {
			blocked[key] = struct{}{}
			blocked[trimmed] = struct{}{}
		}
	}
	return blocked
}

// buildProtectedPrefixes always includes MandatoryProtectedStatePrefix plus any non-empty configured prefixes.
func buildProtectedPrefixes(configured []string) []string {
	prefixes := make([]string, 0, len(configured)+1)
	prefixes = append(prefixes, MandatoryProtectedStatePrefix)
	for _, p := range configured {
		trimmed := strings.TrimSpace(p)
		// Skip empty or duplicate entries so prefix matching stays minimal and unambiguous.
		if trimmed == "" || trimmed == MandatoryProtectedStatePrefix {
			continue
		}
		prefixes = append(prefixes, trimmed)
	}
	return prefixes
}

// isProtectedStateKey reports whether key matches an exact blocked key or a protected prefix.
func isProtectedStateKey(key string, blocked map[string]struct{}, prefixes []string) bool {
	// Exact-match check covers explicitly enumerated protected keys.
	if _, isProtected := blocked[key]; isProtected {
		return true
	}
	trimmed := strings.TrimSpace(key)
	if _, isProtected := blocked[trimmed]; isProtected {
		return true
	}
	// Prefix check enforces mandatory "_harnest*" isolation and configured prefixes.
	for _, prefix := range prefixes {
		if strings.HasPrefix(key, prefix) || strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

// isSessionExpired reports whether rec carries an ExpiresAt deadline strictly before now.
func isSessionExpired(rec *contract.SessionRecord, now time.Time) bool {
	return rec != nil && rec.ExpiresAt != nil && now.After(*rec.ExpiresAt)
}

// prepareSessionForSave clones rec, stamps CreatedAt/UpdatedAt, and refreshes idle TTL ExpiresAt when TTLSeconds > 0.
func prepareSessionForSave(rec *contract.SessionRecord, prevCreated time.Time, now time.Time) *contract.SessionRecord {
	cp := cloneSessionRecord(rec)
	// Preserve prior creation time across updates unless the record already carries an explicit timestamp.
	if !prevCreated.IsZero() && cp.CreatedAt.IsZero() {
		cp.CreatedAt = prevCreated
	}
	// Stamp initial creation time on brand-new sessions.
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	// Keep revisions distinct even when a clock tick spans multiple writes.
	if !now.Truncate(time.Microsecond).After(rec.UpdatedAt) {
		now = rec.UpdatedAt.Add(time.Microsecond)
	}
	cp.UpdatedAt = now
	// Refresh sliding idle expiry window whenever a positive TTLSeconds policy is configured.
	if cp.TTLSeconds != nil && *cp.TTLSeconds > 0 {
		exp := now.Add(time.Duration(*cp.TTLSeconds * float64(time.Second)))
		cp.ExpiresAt = &exp
	}
	return cp
}
