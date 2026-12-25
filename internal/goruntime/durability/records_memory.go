// File records_memory.go implements the in-memory tier-3 durability record store.
package durability

import (
	"context"
	"sort"
	"strings"
	"sync"
)

// Compile-time confirmation that the memory store implements all three tiers.
var _ ControlledDurabilityStore = (*MemoryDurabilityStore)(nil)

// memoryStoredRecord keeps one record's encoded value so every read returns a fresh copy.
type memoryStoredRecord struct {
	kind           string
	key            string
	value          []byte
	version        int64
	dueAt          *float64
	leaseToken     string
	leaseExpiresAt *float64
	expiresAt      *float64
}

// MemoryDurabilityStore is a concurrency-safe in-memory implementation of every record-store tier.
type MemoryDurabilityStore struct {
	mu    sync.RWMutex
	codec Codec
	rows  map[string]map[string]*memoryStoredRecord
	now   func() float64
}

// NewMemoryDurabilityStore creates an empty in-memory record store with an optional custom Codec.
func NewMemoryDurabilityStore(codec Codec) *MemoryDurabilityStore {
	return &MemoryDurabilityStore{
		codec: normalizeCodec(codec),
		rows:  make(map[string]map[string]*memoryStoredRecord),
		now:   defaultEpochSeconds,
	}
}

// alive reports whether the stored row's retention has not passed at now.
func (r *memoryStoredRecord) alive(now float64) bool {
	return expiresAlive(r.expiresAt, now)
}

// claimable reports whether the stored row is due, retained and not held by an unexpired lease.
func (r *memoryStoredRecord) claimable(now float64) bool {
	if r.dueAt == nil || *r.dueAt > now || !r.alive(now) {
		return false
	}
	return r.leaseExpiresAt == nil || *r.leaseExpiresAt <= now
}

// snapshot copies a stored row and its optional time pointers without decoding its value.
func (r *memoryStoredRecord) snapshot() memoryStoredRecord {
	return memoryStoredRecord{
		kind:           r.kind,
		key:            r.key,
		value:          r.value,
		version:        r.version,
		dueAt:          cloneFloatPtr(r.dueAt),
		leaseToken:     r.leaseToken,
		leaseExpiresAt: cloneFloatPtr(r.leaseExpiresAt),
		expiresAt:      cloneFloatPtr(r.expiresAt),
	}
}

// publicRecord decodes a stored snapshot into a detached caller-visible record.
func (m *MemoryDurabilityStore) publicRecord(snapshot memoryStoredRecord) (Record, error) {
	value, err := decodeValue(m.codec, snapshot.value)
	if err != nil {
		return Record{}, err
	}
	return Record{
		Kind:           snapshot.kind,
		Key:            snapshot.key,
		Value:          value,
		Version:        snapshot.version,
		DueAt:          cloneFloatPtr(snapshot.dueAt),
		LeaseToken:     snapshot.leaseToken,
		LeaseExpiresAt: cloneFloatPtr(snapshot.leaseExpiresAt),
		ExpiresAt:      cloneFloatPtr(snapshot.expiresAt),
	}, nil
}

// liveRowLocked returns the physically stored row only while its retention has not passed.
func (m *MemoryDurabilityStore) liveRowLocked(kind, key string, now float64) *memoryStoredRecord {
	rows := m.rows[kind]
	if rows == nil {
		return nil
	}
	row := rows[key]
	if row == nil || !row.alive(now) {
		return nil
	}
	return row
}

// GetRecord returns a detached copy of the live record, or nil when missing or expired.
func (m *MemoryDurabilityStore) GetRecord(ctx context.Context, kind, key string) (*Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	if err := requireKey(key); err != nil {
		return nil, err
	}
	now := m.now()
	m.mu.RLock()
	row := m.liveRowLocked(kind, key, now)
	var snapshot *memoryStoredRecord
	if row != nil {
		copied := row.snapshot()
		snapshot = &copied
	}
	m.mu.RUnlock()
	if snapshot == nil {
		return nil, nil
	}
	record, err := m.publicRecord(*snapshot)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// PutRecord conditionally writes the complete record state and returns the written record.
func (m *MemoryDurabilityStore) PutRecord(ctx context.Context, kind, key string, value any, opts PutRecordOptions) (*Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	if err := requireKey(key); err != nil {
		return nil, err
	}
	if err := validatePutOptions(opts); err != nil {
		return nil, err
	}
	raw, err := encodeValue(m.codec, value)
	if err != nil {
		return nil, err
	}
	now := m.now()
	m.mu.Lock()
	rows := m.rows[kind]
	var stored *memoryStoredRecord
	if rows != nil {
		stored = rows[key]
	}
	var current *Record
	if stored != nil && stored.alive(now) {
		current = &Record{Version: stored.version}
	}
	if !conditionHolds(current, opts.IfAbsent, opts.ExpectedVersion) {
		m.mu.Unlock()
		return nil, nil
	}
	var storedRecord *Record
	if stored != nil {
		storedRecord = &Record{Version: stored.version}
	}
	row := &memoryStoredRecord{
		kind:           kind,
		key:            key,
		value:          raw,
		version:        nextVersion(storedRecord),
		dueAt:          cloneFloatPtr(opts.DueAt),
		leaseToken:     opts.LeaseToken,
		leaseExpiresAt: cloneFloatPtr(opts.LeaseExpiresAt),
		expiresAt:      cloneFloatPtr(opts.ExpiresAt),
	}
	if rows == nil {
		rows = make(map[string]*memoryStoredRecord)
		m.rows[kind] = rows
	}
	rows[key] = row
	snapshot := row.snapshot()
	m.mu.Unlock()
	record, err := m.publicRecord(snapshot)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// DeleteRecord deletes a live record, optionally only when its version still matches.
func (m *MemoryDurabilityStore) DeleteRecord(ctx context.Context, kind, key string, expectedVersion *int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := requireKind(kind); err != nil {
		return false, err
	}
	if err := requireKey(key); err != nil {
		return false, err
	}
	if err := requireExpectedVersion(expectedVersion); err != nil {
		return false, err
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.rows[kind]
	if rows == nil {
		return false, nil
	}
	row := rows[key]
	if row == nil || !row.alive(now) {
		return false, nil
	}
	if !versionMatches(Record{Version: row.version}, expectedVersion) {
		return false, nil
	}
	delete(rows, key)
	if len(rows) == 0 {
		delete(m.rows, kind)
	}
	return true, nil
}

// ListRecords returns live records with the prefix in key order after the cursor.
func (m *MemoryDurabilityStore) ListRecords(ctx context.Context, kind, prefix string, limit int, cursor string) (Page, error) {
	if err := ctx.Err(); err != nil {
		return Page{}, err
	}
	if err := requireListOptions(kind, prefix, limit, cursor); err != nil {
		return Page{}, err
	}
	now := m.now()
	m.mu.RLock()
	rows := m.rows[kind]
	keys := make([]string, 0, len(rows))
	for key, row := range rows {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if cursor != "" && key <= cursor {
			continue
		}
		if !row.alive(now) {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	selected := keys
	if len(selected) > limit {
		selected = selected[:limit]
	}
	snapshots := make([]memoryStoredRecord, 0, len(selected))
	for _, key := range selected {
		snapshots = append(snapshots, rows[key].snapshot())
	}
	m.mu.RUnlock()
	page := Page{Records: make([]Record, 0, len(snapshots))}
	for _, snapshot := range snapshots {
		record, err := m.publicRecord(snapshot)
		if err != nil {
			return Page{}, err
		}
		page.Records = append(page.Records, record)
	}
	if len(keys) > limit {
		page.NextCursor = selected[len(selected)-1]
	}
	return page, nil
}

// ClaimDueRecords atomically leases the earliest due unowned records inside one critical section.
func (m *MemoryDurabilityStore) ClaimDueRecords(ctx context.Context, kind string, now, leaseSeconds float64, limit int) ([]Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	if err := requireTime(now, "now"); err != nil {
		return nil, err
	}
	if err := requirePositive(leaseSeconds, "lease_seconds"); err != nil {
		return nil, err
	}
	if err := requireLimit(limit); err != nil {
		return nil, err
	}
	m.mu.Lock()
	rows := m.rows[kind]
	due := make([]*memoryStoredRecord, 0, len(rows))
	for _, row := range rows {
		if row.claimable(now) {
			due = append(due, row)
		}
	}
	sort.Slice(due, func(i, j int) bool {
		left, right := due[i], due[j]
		if *left.dueAt != *right.dueAt {
			return *left.dueAt < *right.dueAt
		}
		return left.key < right.key
	})
	if len(due) > limit {
		due = due[:limit]
	}
	snapshots := make([]memoryStoredRecord, 0, len(due))
	leaseExpiresAt := now + leaseSeconds
	for _, row := range due {
		leased := *row
		leased.version = row.version + 1
		leased.leaseToken = randomToken()
		expiry := leaseExpiresAt
		leased.leaseExpiresAt = &expiry
		rows[row.key] = &leased
		snapshots = append(snapshots, leased.snapshot())
	}
	m.mu.Unlock()
	claimed := make([]Record, 0, len(snapshots))
	for _, snapshot := range snapshots {
		record, err := m.publicRecord(snapshot)
		if err != nil {
			return nil, err
		}
		claimed = append(claimed, record)
	}
	return claimed, nil
}

// RenewRecordLease extends a matching, unexpired lease and bumps the record version.
func (m *MemoryDurabilityStore) RenewRecordLease(ctx context.Context, kind, key, leaseToken string, now, leaseSeconds float64) (*Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	if err := requireKey(key); err != nil {
		return nil, err
	}
	if err := requireLeaseToken(leaseToken); err != nil {
		return nil, err
	}
	if err := requireTime(now, "now"); err != nil {
		return nil, err
	}
	if err := requirePositive(leaseSeconds, "lease_seconds"); err != nil {
		return nil, err
	}
	m.mu.Lock()
	var snapshot *memoryStoredRecord
	rows := m.rows[kind]
	if rows != nil {
		row := rows[key]
		if row != nil && row.alive(now) && row.leaseToken == leaseToken && row.leaseExpiresAt != nil && *row.leaseExpiresAt > now {
			renewed := *row
			renewed.version = row.version + 1
			expiry := now + leaseSeconds
			renewed.leaseExpiresAt = &expiry
			rows[key] = &renewed
			copied := renewed.snapshot()
			snapshot = &copied
		}
	}
	m.mu.Unlock()
	if snapshot == nil {
		return nil, nil
	}
	record, err := m.publicRecord(*snapshot)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// PurgeExpiredRecords deletes up to limit records whose retention has passed.
func (m *MemoryDurabilityStore) PurgeExpiredRecords(ctx context.Context, now float64, limit int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := requireTime(now, "now"); err != nil {
		return 0, err
	}
	if err := requireLimit(limit); err != nil {
		return 0, err
	}
	type expiredKey struct {
		kind string
		key  string
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	expired := make([]expiredKey, 0)
	for kind, rows := range m.rows {
		for key, row := range rows {
			if row.expiresAt != nil && *row.expiresAt <= now {
				expired = append(expired, expiredKey{kind: kind, key: key})
			}
		}
	}
	sort.Slice(expired, func(i, j int) bool {
		if expired[i].kind != expired[j].kind {
			return expired[i].kind < expired[j].kind
		}
		return expired[i].key < expired[j].key
	})
	if len(expired) > limit {
		expired = expired[:limit]
	}
	removed := 0
	for _, item := range expired {
		rows := m.rows[item.kind]
		if rows == nil {
			continue
		}
		if _, ok := rows[item.key]; !ok {
			continue
		}
		delete(rows, item.key)
		if len(rows) == 0 {
			delete(m.rows, item.kind)
		}
		removed++
	}
	return removed, nil
}

// ClaimDueRecordsControlled reserves shared concurrency and rate capacity before leasing jobs.
func (m *MemoryDurabilityStore) ClaimDueRecordsControlled(ctx context.Context, kind string, now, leaseSeconds float64, limit int, controls ClaimControls) ([]Record, error) {
	return claimDueRecordsControlled(ctx, m, m.ClaimDueRecords, kind, now, leaseSeconds, limit, controls)
}

// UpdateClaimPermit extends or releases a matching concurrency permit.
func (m *MemoryDurabilityStore) UpdateClaimPermit(ctx context.Context, kind string, controls ClaimControls, leaseToken string, now float64, expiresAt *float64) (bool, error) {
	return updateClaimPermitState(ctx, m, kind, controls, leaseToken, now, expiresAt)
}
