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
	if err := firstError(ctx.Err(), requireKind(kind), requireKey(key), validatePutOptions(opts)); err != nil {
		return nil, err
	}
	raw, err := encodeValue(m.codec, value)
	if err != nil {
		return nil, err
	}
	return m.publicOrNil(m.store(&memoryStoredRecord{
		kind:           kind,
		key:            key,
		value:          raw,
		dueAt:          cloneFloatPtr(opts.DueAt),
		leaseToken:     opts.LeaseToken,
		leaseExpiresAt: cloneFloatPtr(opts.LeaseExpiresAt),
		expiresAt:      cloneFloatPtr(opts.ExpiresAt),
	}, opts))
}

// store saves row as the next version and returns a copy, or nil when the caller's condition does not hold.
func (m *MemoryDurabilityStore) store(row *memoryStoredRecord, opts PutRecordOptions) *memoryStoredRecord {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	var current, physical *Record
	if stored := m.rows[row.kind][row.key]; stored != nil {
		physical = &Record{Version: stored.version}
		// An expired record counts as absent, but its version still moves on.
		if stored.alive(now) {
			current = physical
		}
	}
	if !conditionHolds(current, opts.IfAbsent, opts.ExpectedVersion) {
		return nil
	}
	row.version = nextVersion(physical)
	if m.rows[row.kind] == nil {
		m.rows[row.kind] = make(map[string]*memoryStoredRecord)
	}
	m.rows[row.kind][row.key] = row
	snapshot := row.snapshot()
	return &snapshot
}

// publicOrNil converts a stored copy for callers. A missing one stays nil.
func (m *MemoryDurabilityStore) publicOrNil(snapshot *memoryStoredRecord) (*Record, error) {
	if snapshot == nil {
		return nil, nil
	}
	record, err := m.publicRecord(*snapshot)
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// publicRecords converts stored copies for callers.
func (m *MemoryDurabilityStore) publicRecords(snapshots []memoryStoredRecord) ([]Record, error) {
	records := make([]Record, 0, len(snapshots))
	for _, snapshot := range snapshots {
		record, err := m.publicRecord(snapshot)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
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
	if err := firstError(ctx.Err(), requireListOptions(kind, prefix, limit, cursor)); err != nil {
		return Page{}, err
	}
	snapshots, next := m.selectRecords(kind, prefix, limit, cursor)
	records, err := m.publicRecords(snapshots)
	if err != nil {
		return Page{}, err
	}
	return Page{Records: records, NextCursor: next}, nil
}

// selectRecords copies one page of live records and returns the cursor of the next page, if there is one.
func (m *MemoryDurabilityStore) selectRecords(kind, prefix string, limit int, cursor string) ([]memoryStoredRecord, string) {
	now := m.now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	rows := m.rows[kind]
	keys := make([]string, 0, len(rows))
	for key, row := range rows {
		if strings.HasPrefix(key, prefix) && (cursor == "" || key > cursor) && row.alive(now) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	next := ""
	if len(keys) > limit {
		keys = keys[:limit]
		next = keys[limit-1]
	}
	snapshots := make([]memoryStoredRecord, 0, len(keys))
	for _, key := range keys {
		snapshots = append(snapshots, rows[key].snapshot())
	}
	return snapshots, next
}

// ClaimDueRecords atomically leases the earliest due unowned records inside one critical section.
func (m *MemoryDurabilityStore) ClaimDueRecords(ctx context.Context, kind string, now, leaseSeconds float64, limit int) ([]Record, error) {
	if err := firstError(ctx.Err(), requireClaimOptions(kind, now, leaseSeconds, limit)); err != nil {
		return nil, err
	}
	return m.publicRecords(m.leaseDue(kind, now, now+leaseSeconds, limit))
}

// leaseDue leases the earliest due records and returns copies of them.
func (m *MemoryDurabilityStore) leaseDue(kind string, now, leaseExpiresAt float64, limit int) []memoryStoredRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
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
	snapshots := make([]memoryStoredRecord, 0, min(limit, len(due)))
	for _, row := range due[:min(limit, len(due))] {
		leased := *row
		leased.version = row.version + 1
		leased.leaseToken = randomToken()
		leased.leaseExpiresAt = cloneFloatPtr(&leaseExpiresAt)
		rows[row.key] = &leased
		snapshots = append(snapshots, leased.snapshot())
	}
	return snapshots
}

// RenewRecordLease extends a matching, unexpired lease and bumps the record version.
func (m *MemoryDurabilityStore) RenewRecordLease(ctx context.Context, kind, key, leaseToken string, now, leaseSeconds float64) (*Record, error) {
	err := firstError(
		ctx.Err(), requireKind(kind), requireKey(key), requireLeaseToken(leaseToken),
		requireTime(now, "now"), requirePositive(leaseSeconds, "lease_seconds"),
	)
	if err != nil {
		return nil, err
	}
	return m.publicOrNil(m.extendLease(kind, key, leaseToken, now, now+leaseSeconds))
}

// extendLease moves a lease's expiry and returns a copy, or nil when the caller no longer holds the lease.
func (m *MemoryDurabilityStore) extendLease(kind, key, leaseToken string, now, leaseExpiresAt float64) *memoryStoredRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.rows[kind][key]
	if row == nil || !row.alive(now) || !row.leasedBy(leaseToken, now) {
		return nil
	}
	renewed := *row
	renewed.version = row.version + 1
	renewed.leaseExpiresAt = &leaseExpiresAt
	m.rows[kind][key] = &renewed
	snapshot := renewed.snapshot()
	return &snapshot
}

// leasedBy reports whether token still holds the record's lease.
func (r *memoryStoredRecord) leasedBy(token string, now float64) bool {
	return r.leaseToken == token && r.leaseExpiresAt != nil && *r.leaseExpiresAt > now
}

// PurgeExpiredRecords deletes up to limit records whose retention has passed.
func (m *MemoryDurabilityStore) PurgeExpiredRecords(ctx context.Context, now float64, limit int) (int, error) {
	if err := firstError(ctx.Err(), requireTime(now, "now"), requireLimit(limit)); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	expired := m.expiredLocked(now)
	expired = expired[:min(limit, len(expired))]
	for _, row := range expired {
		delete(m.rows[row.kind], row.key)
		if len(m.rows[row.kind]) == 0 {
			delete(m.rows, row.kind)
		}
	}
	return len(expired), nil
}

// expiredLocked lists the records whose retention has passed, ordered by kind and key.
func (m *MemoryDurabilityStore) expiredLocked(now float64) []*memoryStoredRecord {
	var expired []*memoryStoredRecord
	for _, rows := range m.rows {
		for _, row := range rows {
			if row.expiresAt != nil && *row.expiresAt <= now {
				expired = append(expired, row)
			}
		}
	}
	sort.Slice(expired, func(i, j int) bool {
		if expired[i].kind != expired[j].kind {
			return expired[i].kind < expired[j].kind
		}
		return expired[i].key < expired[j].key
	})
	return expired
}

// ClaimDueRecordsControlled reserves shared concurrency and rate capacity before leasing jobs.
func (m *MemoryDurabilityStore) ClaimDueRecordsControlled(ctx context.Context, kind string, now, leaseSeconds float64, limit int, controls ClaimControls) ([]Record, error) {
	return claimDueRecordsControlled(ctx, m, m.ClaimDueRecords, kind, now, leaseSeconds, limit, controls)
}

// UpdateClaimPermit extends or releases a matching concurrency permit.
func (m *MemoryDurabilityStore) UpdateClaimPermit(ctx context.Context, kind string, controls ClaimControls, leaseToken string, now float64, expiresAt *float64) (bool, error) {
	return updateClaimPermitState(ctx, m, kind, controls, leaseToken, now, expiresAt)
}
