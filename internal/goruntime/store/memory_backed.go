// Package store layers revisions, expiry and substring search over any persistent contract.MemoryStore.
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// BackedLongTermStore keeps one source of truth: values live in the configured MemoryStore,
// while revisions, metadata and expiry are tracked in process.
type BackedLongTermStore struct {
	mu   sync.Mutex
	kv   contract.MemoryStore
	meta *InMemoryLongTermStore
}

var _ FullMemoryStore = (*BackedLongTermStore)(nil)

// NewBackedLongTermStore wraps kv with the long-term memory contract and an optional value size cap.
func NewBackedLongTermStore(kv contract.MemoryStore, maxValueBytes int) *BackedLongTermStore {
	return &BackedLongTermStore{kv: kv, meta: NewInMemoryLongTermStore(maxValueBytes)}
}

// Backs reports whether kv is the persistent store behind s, so callers never write it twice.
func (s *BackedLongTermStore) Backs(kv contract.MemoryStore) bool {
	return s != nil && s.kv == kv
}

// StorageKey names the MemoryStore scope of a MemoryScope. Namespace-only scopes keep their plain name.
func (s MemoryScope) StorageKey() string {
	// Units and older data address a namespace directly.
	if strings.TrimSpace(s.ApplicationID) == "" && strings.TrimSpace(s.UserID) == "" {
		return s.Namespace
	}
	return s.String()
}

// Put checks size and revision first, then persists the value.
func (s *BackedLongTermStore) Put(ctx context.Context, rec MemoryRecord, opts *MemoryPutOptions) (*MemoryRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Reject blank keys before asking the backend about them.
	if strings.TrimSpace(rec.Key) == "" {
		return nil, fmt.Errorf("memory key must be non-empty")
	}
	if err := s.refresh(ctx, rec.Scope, rec.Key); err != nil {
		return nil, err
	}
	saved, err := s.meta.Put(ctx, rec, opts)
	if err != nil {
		return nil, err
	}
	// The next refresh discards the bookkeeping again if the backend refused the value.
	if err := s.kv.Put(ctx, rec.Scope.StorageKey(), rec.Key, rec.Value); err != nil {
		return nil, err
	}
	return saved, nil
}

// Get returns the persisted value with its known metadata, or nil when absent or expired.
func (s *BackedLongTermStore) Get(ctx context.Context, scope MemoryScope, key string) (*MemoryRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Reject blank keys before asking the backend about them.
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("memory key must be non-empty")
	}
	if err := s.refresh(ctx, scope, key); err != nil {
		return nil, err
	}
	return s.meta.Get(ctx, scope, key)
}

// List returns one sorted page of persisted records.
func (s *BackedLongTermStore) List(ctx context.Context, scope MemoryScope, opts MemoryListOptions) (MemoryPage, error) {
	return s.query(ctx, scope, opts)
}

// Search returns one sorted page of persisted records matching the prefix and substring query.
func (s *BackedLongTermStore) Search(ctx context.Context, scope MemoryScope, opts MemoryListOptions) (MemoryPage, error) {
	return s.query(ctx, scope, opts)
}

// Delete removes the record from both layers after its revision check.
func (s *BackedLongTermStore) Delete(ctx context.Context, scope MemoryScope, key string, expectedRevision *int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Reject blank keys before asking the backend about them.
	if strings.TrimSpace(key) == "" {
		return false, fmt.Errorf("memory key must be non-empty")
	}
	if err := s.refresh(ctx, scope, key); err != nil {
		return false, err
	}
	removed, err := s.meta.Delete(ctx, scope, key, expectedRevision)
	// A missing record or a revision conflict leaves the backend untouched.
	if err != nil || !removed {
		return false, err
	}
	return true, s.kv.Delete(ctx, scope.StorageKey(), key)
}

// refresh aligns one record's bookkeeping with the backend, which other writers and restarts may have changed.
func (s *BackedLongTermStore) refresh(ctx context.Context, scope MemoryScope, key string) error {
	value, found, err := s.kv.Get(ctx, scope.StorageKey(), key)
	if err != nil {
		return err
	}
	// The backend no longer has the value, so its metadata is stale.
	if !found {
		s.forget(scope, key)
		return nil
	}
	return s.adopt(ctx, scope, key, value)
}

// adopt records a persisted value, or removes it from the backend once it has expired.
func (s *BackedLongTermStore) adopt(ctx context.Context, scope MemoryScope, key string, value any) error {
	known, ok := s.known(scope, key)
	// Expiry is only known in this process, so apply it before the value is served again.
	if ok && isMemoryExpired(known, s.meta.now()) {
		s.forget(scope, key)
		return s.kv.Delete(ctx, scope.StorageKey(), key)
	}
	if ok && sameJSON(known.Value, value) {
		return nil
	}
	// Keep the known metadata when another writer replaced only the value.
	known.Scope, known.Key, known.Value = scope, key, value
	_, err := s.meta.Put(ctx, known, nil)
	return err
}

// known returns the tracked record, including one that has expired.
func (s *BackedLongTermStore) known(scope MemoryScope, key string) (MemoryRecord, bool) {
	s.meta.mu.RLock()
	defer s.meta.mu.RUnlock()
	rec, ok := s.meta.buckets[scope.String()][key]
	return rec, ok
}

// forget drops the bookkeeping of one record.
func (s *BackedLongTermStore) forget(scope MemoryScope, key string) {
	s.meta.mu.Lock()
	defer s.meta.mu.Unlock()
	delete(s.meta.buckets[scope.String()], key)
}

// query reads values from the backend so entries written before a restart are always included.
func (s *BackedLongTermStore) query(ctx context.Context, scope MemoryScope, opts MemoryListOptions) (MemoryPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	values, err := s.kv.Search(ctx, scope.StorageKey(), opts.Prefix, backendLimit(opts))
	if err != nil {
		return MemoryPage{}, err
	}
	bucket := make(map[string]MemoryRecord, len(values))
	for key, value := range values {
		if err := s.adopt(ctx, scope, key, value); err != nil {
			return MemoryPage{}, err
		}
		// Expired entries were just removed and have no record left.
		if rec, ok := s.known(scope, key); ok {
			bucket[key] = rec
		}
	}
	needle := strings.ToLower(strings.TrimSpace(opts.Query))
	matched := collectMemoryRecords(bucket, opts.Prefix, needle, opts.Cursor, s.meta.now())
	sort.Slice(matched, func(i, j int) bool { return matched[i].Key < matched[j].Key })
	return paginateMemoryRecords(matched, opts.Limit), nil
}

// backendLimit lets the datastore cap a plain page and reads everything only when filtering happens here.
func backendLimit(opts MemoryListOptions) int {
	// A cursor or substring filter is applied after loading.
	if opts.Cursor != "" || strings.TrimSpace(opts.Query) != "" || opts.Limit <= 0 {
		return 0
	}
	// One extra entry tells the caller whether another page exists.
	return opts.Limit + 1
}

// sameJSON compares values the way a persistent backend returns them.
func sameJSON(a, b any) bool {
	left, errA := json.Marshal(a)
	right, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(left, right)
}
