// Package store implements the full long-term MemoryStore contract with scopes, revisions, expiry, substring search, and pagination.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrMemoryRevisionConflict indicates an optimistic CAS revision mismatch during Put or Delete.
var ErrMemoryRevisionConflict = errors.New("memory revision conflict")

// DefaultMemoryValueMaxBytes caps a single stored memory record payload at 256 KiB.
const DefaultMemoryValueMaxBytes = 256 << 10

// MemoryScope isolates long-term memories by application, user, and optional namespace.
type MemoryScope struct {
	ApplicationID string `json:"application_id,omitempty"`
	UserID        string `json:"user_id,omitempty"`
	Namespace     string `json:"namespace,omitempty"`
}

// String encodes MemoryScope into a deterministic composite scope key.
func (s MemoryScope) String() string {
	app := strings.TrimSpace(s.ApplicationID)
	user := strings.TrimSpace(s.UserID)
	ns := strings.TrimSpace(s.Namespace)
	// Return a compact canonical key that separates application, user, and namespace segments.
	return fmt.Sprintf("app=%s|user=%s|ns=%s", app, user, ns)
}

// MemoryRecord stores a versioned long-term memory entry with metadata, source, and optional expiry.
type MemoryRecord struct {
	Scope     MemoryScope    `json:"scope"`
	Key       string         `json:"key"`
	Value     any            `json:"value"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	Source    string         `json:"source,omitempty"`
	Revision  int64          `json:"revision"`
	ExpiresAt *time.Time     `json:"expires_at,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// MemoryPutOptions controls optimistic CAS revision checking on MemoryRecord writes.
type MemoryPutOptions struct {
	ExpectedRevision *int64
}

// MemoryListOptions configures prefix, substring query, cursor pagination, and limits for List/Search.
type MemoryListOptions struct {
	Prefix string
	Query  string
	Cursor string
	Limit  int
}

// MemoryPage holds a deterministic page of MemoryRecords and an optional continuation cursor.
type MemoryPage struct {
	Items      []MemoryRecord `json:"items"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// FullMemoryStore defines the v0.5.1 long-term memory interface with Put, Get, Search, Delete, and List.
type FullMemoryStore interface {
	Put(ctx context.Context, rec MemoryRecord, opts *MemoryPutOptions) (*MemoryRecord, error)
	Get(ctx context.Context, scope MemoryScope, key string) (*MemoryRecord, error)
	Search(ctx context.Context, scope MemoryScope, opts MemoryListOptions) (MemoryPage, error)
	List(ctx context.Context, scope MemoryScope, opts MemoryListOptions) (MemoryPage, error)
	Delete(ctx context.Context, scope MemoryScope, key string, expectedRevision *int64) (bool, error)
}

// InMemoryLongTermStore is a concurrency-safe FullMemoryStore implementation ready for runtime wiring.
type InMemoryLongTermStore struct {
	mu       sync.RWMutex
	maxBytes int
	now      func() time.Time
	buckets  map[string]map[string]MemoryRecord
}

// NewInMemoryLongTermStore creates an empty in-memory FullMemoryStore enforcing optional value size caps.
func NewInMemoryLongTermStore(maxValueBytes int) *InMemoryLongTermStore {
	// Default to 256 KiB cap when caller omits or passes a non-positive limit.
	if maxValueBytes <= 0 {
		maxValueBytes = DefaultMemoryValueMaxBytes
	}
	return &InMemoryLongTermStore{
		maxBytes: maxValueBytes,
		now:      func() time.Time { return time.Now().UTC() },
		buckets:  make(map[string]map[string]MemoryRecord),
	}
}

// Put stores or updates a MemoryRecord with size capping, timestamp stamping, and optional CAS revision checking.
func (s *InMemoryLongTermStore) Put(_ context.Context, rec MemoryRecord, opts *MemoryPutOptions) (*MemoryRecord, error) {
	// Require a non-empty memory key inside the scope.
	if strings.TrimSpace(rec.Key) == "" {
		return nil, fmt.Errorf("memory key must be non-empty")
	}
	if err := checkMemorySizeCap(rec.Value, s.maxBytes); err != nil {
		return nil, err
	}
	scopeKey := rec.Scope.String()
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket := s.ensureBucketLocked(scopeKey)
	prev, exists := bucket[rec.Key]
	// Treat expired records as absent for CAS and creation-time semantics.
	if exists && isMemoryExpired(prev, now) {
		delete(bucket, rec.Key)
		exists = false
	}
	if err := checkMemoryCAS(exists, prev.Revision, opts); err != nil {
		return nil, err
	}
	next := finalizeMemoryRecord(rec, prev, exists, now)
	bucket[next.Key] = next
	cp := cloneMemoryRecord(next)
	return &cp, nil
}

// Get retrieves a non-expired MemoryRecord by scope and key, returning nil, nil when absent.
func (s *InMemoryLongTermStore) Get(_ context.Context, scope MemoryScope, key string) (*MemoryRecord, error) {
	// Reject blank memory keys.
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("memory key must be non-empty")
	}
	scopeKey := scope.String()
	now := s.now()
	s.mu.RLock()
	bucket, ok := s.buckets[scopeKey]
	var rec MemoryRecord
	var found bool
	if ok {
		rec, found = bucket[key]
	}
	s.mu.RUnlock()
	// Return nil, nil for missing records.
	if !found {
		return nil, nil
	}
	// Evict expired memory lazily before returning absent.
	if isMemoryExpired(rec, now) {
		s.evictExpiredLocked(scopeKey, key, now)
		return nil, nil
	}
	cp := cloneMemoryRecord(rec)
	return &cp, nil
}

// List returns a cursor-paginated page of non-expired MemoryRecords filtered by prefix inside scope.
func (s *InMemoryLongTermStore) List(_ context.Context, scope MemoryScope, opts MemoryListOptions) (MemoryPage, error) {
	return s.query(scope, opts)
}

// Search returns a cursor-paginated page of non-expired MemoryRecords matching prefix and case-insensitive substring query.
func (s *InMemoryLongTermStore) Search(_ context.Context, scope MemoryScope, opts MemoryListOptions) (MemoryPage, error) {
	return s.query(scope, opts)
}

// Delete removes a MemoryRecord matching optional CAS expectedRevision and reports whether a row was removed.
func (s *InMemoryLongTermStore) Delete(_ context.Context, scope MemoryScope, key string, expectedRevision *int64) (bool, error) {
	// Reject blank memory keys.
	if strings.TrimSpace(key) == "" {
		return false, fmt.Errorf("memory key must be non-empty")
	}
	scopeKey := scope.String()
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket, ok := s.buckets[scopeKey]
	if !ok {
		return false, nil
	}
	prev, exists := bucket[key]
	// Expired records count as already absent.
	if !exists || isMemoryExpired(prev, now) {
		delete(bucket, key)
		return false, nil
	}
	// Enforce CAS revision check when supplied so concurrent writers never silently clobber updates.
	if expectedRevision != nil && prev.Revision != *expectedRevision {
		return false, ErrMemoryRevisionConflict
	}
	delete(bucket, key)
	return true, nil
}

// query filters, sorts, and cursor-paginates records inside one scope.
func (s *InMemoryLongTermStore) query(scope MemoryScope, opts MemoryListOptions) (MemoryPage, error) {
	scopeKey := scope.String()
	now := s.now()
	needle := strings.ToLower(strings.TrimSpace(opts.Query))
	s.mu.RLock()
	bucket := s.buckets[scopeKey]
	matched := collectMemoryRecords(bucket, opts.Prefix, needle, opts.Cursor, now)
	s.mu.RUnlock()
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].Key < matched[j].Key
	})
	return paginateMemoryRecords(matched, opts.Limit), nil
}

// ensureBucketLocked lazily allocates the key map for scopeKey.
func (s *InMemoryLongTermStore) ensureBucketLocked(scopeKey string) map[string]MemoryRecord {
	bucket, ok := s.buckets[scopeKey]
	if !ok {
		bucket = make(map[string]MemoryRecord)
		s.buckets[scopeKey] = bucket
	}
	return bucket
}

// evictExpiredLocked removes an expired entry under write lock after re-checking expiry.
func (s *InMemoryLongTermStore) evictExpiredLocked(scopeKey, key string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if bucket, ok := s.buckets[scopeKey]; ok {
		if rec, exists := bucket[key]; exists && isMemoryExpired(rec, now) {
			delete(bucket, key)
		}
	}
}

// checkMemorySizeCap rejects serialized values exceeding maxBytes.
func checkMemorySizeCap(value any, maxBytes int) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode memory value: %w", err)
	}
	// Reject oversized memory entries before storing them in memory or persistence.
	if len(raw) > maxBytes {
		return fmt.Errorf("memory value size %d exceeds max %d bytes", len(raw), maxBytes)
	}
	return nil
}

// checkMemoryCAS enforces ExpectedRevision against current existence and revision.
func checkMemoryCAS(exists bool, currentRev int64, opts *MemoryPutOptions) error {
	// Skip CAS verification when no preconditions were requested.
	if opts == nil || opts.ExpectedRevision == nil {
		return nil
	}
	expected := *opts.ExpectedRevision
	// ExpectedRevision 0 means insert-only (must not exist).
	if expected == 0 && exists {
		return ErrMemoryRevisionConflict
	}
	if expected > 0 && (!exists || currentRev != expected) {
		return ErrMemoryRevisionConflict
	}
	return nil
}

// finalizeMemoryRecord deep-copies fields and assigns revision and timestamps.
func finalizeMemoryRecord(rec, prev MemoryRecord, exists bool, now time.Time) MemoryRecord {
	cp := cloneMemoryRecord(rec)
	if exists {
		cp.Revision = prev.Revision + 1
		cp.CreatedAt = prev.CreatedAt
	} else {
		cp.Revision = 1
		cp.CreatedAt = now
	}
	cp.UpdatedAt = now
	return cp
}

// collectMemoryRecords gathers cloned non-expired records matching prefix, substring query, and cursor.
func collectMemoryRecords(bucket map[string]MemoryRecord, prefix, needle, cursor string, now time.Time) []MemoryRecord {
	if len(bucket) == 0 {
		return nil
	}
	var out []MemoryRecord
	for _, rec := range bucket {
		if isMemoryExpired(rec, now) {
			continue
		}
		if cursor != "" && rec.Key <= cursor {
			continue
		}
		if prefix != "" && !strings.HasPrefix(rec.Key, prefix) {
			continue
		}
		if needle != "" && !matchesMemoryQuery(rec, needle) {
			continue
		}
		out = append(out, cloneMemoryRecord(rec))
	}
	return out
}

// matchesMemoryQuery performs case-insensitive substring matching across key, source, and JSON value.
func matchesMemoryQuery(rec MemoryRecord, needle string) bool {
	if strings.Contains(strings.ToLower(rec.Key), needle) || strings.Contains(strings.ToLower(rec.Source), needle) {
		return true
	}
	raw, err := json.Marshal(rec.Value)
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(raw)), needle)
}

// paginateMemoryRecords slices sorted records to limit and emits NextCursor when more entries remain.
func paginateMemoryRecords(items []MemoryRecord, limit int) MemoryPage {
	// Default page size when omitted or non-positive.
	if limit <= 0 {
		limit = 50
	}
	if len(items) == 0 {
		return MemoryPage{Items: []MemoryRecord{}}
	}
	if len(items) <= limit {
		return MemoryPage{Items: items}
	}
	page := items[:limit]
	return MemoryPage{
		Items:      page,
		NextCursor: page[len(page)-1].Key,
	}
}

// isMemoryExpired reports whether rec carries an ExpiresAt deadline at or before now.
func isMemoryExpired(rec MemoryRecord, now time.Time) bool {
	return rec.ExpiresAt != nil && !now.Before(*rec.ExpiresAt)
}

// MemoryCleanupPage reports the physical removals performed by one bounded PurgeExpired sweep.
// Callers continue sweeping while NextCursor is non-empty, even when Deleted is zero.
type MemoryCleanupPage struct {
	Deleted    int    `json:"deleted"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// MemoryCleanupStore is the optional maintenance contract for physical erasure:
// delete one namespace, delete one application user across namespaces, and sweep
// expired records in bounded key-ordered pages. It mirrors Python's MemoryStore
// maintenance methods and is intentionally not model- or HTTP-facing.
type MemoryCleanupStore interface {
	// DeleteAll physically removes every record in scope, including expired ones.
	DeleteAll(ctx context.Context, scope MemoryScope) (int, error)
	// DeleteUser physically removes every namespace for one application user.
	DeleteUser(ctx context.Context, applicationID, userID string) (int, error)
	// PurgeExpired sweeps at most limit keys after the cursor and removes expired ones.
	PurgeExpired(ctx context.Context, scope MemoryScope, limit int, after string) (MemoryCleanupPage, error)
}

// DeleteAll physically erases every record in scope, including expired records, and returns the removed count.
func (s *InMemoryLongTermStore) DeleteAll(_ context.Context, scope MemoryScope) (int, error) {
	scopeKey := scope.String()
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket, ok := s.buckets[scopeKey]
	// Missing namespace has nothing to erase.
	if !ok {
		return 0, nil
	}
	removed := len(bucket)
	delete(s.buckets, scopeKey)
	return removed, nil
}

// DeleteUser physically erases every namespace belonging to one application user and returns the removed count.
func (s *InMemoryLongTermStore) DeleteUser(_ context.Context, applicationID, userID string) (int, error) {
	app := strings.TrimSpace(applicationID)
	user := strings.TrimSpace(userID)
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for scopeKey, bucket := range s.buckets {
		for key, rec := range bucket {
			// Match on the stored scope identity so namespaces never leak across users or apps.
			if strings.TrimSpace(rec.Scope.ApplicationID) == app && strings.TrimSpace(rec.Scope.UserID) == user {
				delete(bucket, key)
				removed++
			}
		}
		if len(bucket) == 0 {
			delete(s.buckets, scopeKey)
		}
	}
	return removed, nil
}

// PurgeExpired physically removes expired records from one bounded key page and returns the next cursor.
func (s *InMemoryLongTermStore) PurgeExpired(_ context.Context, scope MemoryScope, limit int, after string) (MemoryCleanupPage, error) {
	limit, err := normalizePurgeLimit(limit, after)
	if err != nil {
		return MemoryCleanupPage{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket := s.buckets[scope.String()]
	if bucket == nil {
		return MemoryCleanupPage{}, nil
	}
	keys := sortedCleanupKeys(bucket, after)
	pageKeys := keys
	if len(pageKeys) > limit {
		pageKeys = pageKeys[:limit]
	}
	page := MemoryCleanupPage{Deleted: purgeExpiredKeys(bucket, pageKeys, s.now())}
	// Only signal continuation when unscanned keys remain beyond this page.
	if len(keys) > limit {
		page.NextCursor = keys[limit-1]
	}
	return page, nil
}

// normalizePurgeLimit applies the default bound and validates the limit and cursor length.
func normalizePurgeLimit(limit int, after string) (int, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 100 {
		return 0, fmt.Errorf("limit must be an integer from 1 to 100")
	}
	if len(after) > 256 {
		return 0, fmt.Errorf("after exceeds its byte limit")
	}
	return limit, nil
}

// sortedCleanupKeys returns sorted keys strictly after cursor (all keys when cursor is empty).
func sortedCleanupKeys(bucket map[string]MemoryRecord, cursor string) []string {
	keys := make([]string, 0, len(bucket))
	for key := range bucket {
		if cursor == "" || key > cursor {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// purgeExpiredKeys deletes expired records among keys and returns how many were removed.
func purgeExpiredKeys(bucket map[string]MemoryRecord, keys []string, now time.Time) int {
	deleted := 0
	for _, key := range keys {
		rec, exists := bucket[key]
		if exists && isMemoryExpired(rec, now) {
			delete(bucket, key)
			deleted++
		}
	}
	return deleted
}

// cloneMemoryRecord deep-copies value, metadata, and expiry pointer to isolate caller mutations.
func cloneMemoryRecord(rec MemoryRecord) MemoryRecord {
	rec.Value = cloneValue(rec.Value)
	if rec.Metadata == nil {
		rec.Metadata = map[string]any{}
	} else if cloned, ok := cloneValue(rec.Metadata).(map[string]any); ok {
		rec.Metadata = cloned
	}
	if rec.ExpiresAt != nil {
		exp := *rec.ExpiresAt
		rec.ExpiresAt = &exp
	}
	return rec
}
