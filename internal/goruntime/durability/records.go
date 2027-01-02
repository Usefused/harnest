// Package durability defines the generic versioned JSON-record store tiers that durable execution is built on.
//
// A record store only saves and reads JSON records atomically. Harnest owns
// everything else: which records exist, their keys, replay, recovery, leases and
// encryption. Stores declare one of three tiers by the methods they implement:
//
//   - DurabilityStore (tier 1): GetRecord and conditional PutRecord. Enough for
//     recording tool and model results.
//   - LeasedDurabilityStore (tier 2): adds listing, deletion, atomic claims of due
//     records, lease renewal and expiry purging. Needed for crash recovery, waits,
//     tasks and cron.
//   - ControlledDurabilityStore (tier 3): adds admission control across workers for
//     shared concurrency keys, rate limits and priority queues.
//
// Every successful write, claim or renewal increments a record's version, so a
// caller holding an older version or lease can never overwrite newer work.
// Records whose ExpiresAt has passed are invisible to reads, lists and claims, and
// may be replaced by PutRecord(IfAbsent=true).
package durability

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"regexp"
	"strings"
)

// Error values returned by the record-store tier contract.
var (
	// ErrDurabilityKind reports an invalid record kind.
	ErrDurabilityKind = errors.New("durability record kind is invalid")
	// ErrDurabilityKey reports an invalid record key.
	ErrDurabilityKey = errors.New("durability record key is invalid")
	// ErrDurabilityLimit reports an out-of-range list/claim limit.
	ErrDurabilityLimit = errors.New("durability limit must be an integer from 1 to 1000")
	// ErrDurabilityValue reports a value that cannot be encoded as a JSON record.
	ErrDurabilityValue = errors.New("durability value must be JSON-serializable")
)

// Record bounds mirror the Python reference so every backend can index records safely.
const (
	// maxRecordKeyLength caps key size so SQL and Redis treat keys identically.
	maxRecordKeyLength = 1024
	// maxRecordLimit caps every set-based operation inside the datastore.
	maxRecordLimit = 1000
	// maxRecordValueBytes caps one encoded record value at 4 MiB.
	maxRecordValueBytes = 4 * 1024 * 1024
)

// kindPattern accepts only short lowercase kinds so every backend can index them.
var kindPattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

// Record is one stored JSON record and the metadata used to schedule it.
//
// DueAt marks when a record becomes claimable, LeaseToken and LeaseExpiresAt
// identify the current owner, and ExpiresAt is when retention removes it. Times
// are UTC epoch seconds; nil means "not set".
type Record struct {
	Kind           string   `json:"kind"`
	Key            string   `json:"key"`
	Value          any      `json:"value"`
	Version        int64    `json:"version"`
	DueAt          *float64 `json:"due_at,omitempty"`
	LeaseToken     string   `json:"lease_token,omitempty"`
	LeaseExpiresAt *float64 `json:"lease_expires_at,omitempty"`
	ExpiresAt      *float64 `json:"expires_at,omitempty"`
}

// Page is one bounded list result; pass NextCursor back to continue the scan.
type Page struct {
	Records    []Record `json:"records"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

// PutRecordOptions carries the conditional and scheduling fields for PutRecord.
//
// IfAbsent writes only when no live record exists. ExpectedVersion writes only
// when the stored (live) version matches. The two conditions are mutually
// exclusive. The lease fields replace the stored lease; omitting them clears it.
type PutRecordOptions struct {
	IfAbsent        bool
	ExpectedVersion *int64
	DueAt           *float64
	ExpiresAt       *float64
	LeaseToken      string
	LeaseExpiresAt  *float64
}

// DurabilityStore is tier 1: atomic conditional JSON writes and reads.
type DurabilityStore interface {
	// GetRecord returns the live record, or nil when missing or expired.
	GetRecord(ctx context.Context, kind, key string) (*Record, error)
	// PutRecord writes the complete record state atomically, returning the written
	// record or nil when the condition failed.
	PutRecord(ctx context.Context, kind, key string, value any, opts PutRecordOptions) (*Record, error)
}

// LeasedDurabilityStore is tier 2: listing, deletion, due-record claims and leases.
type LeasedDurabilityStore interface {
	DurabilityStore
	// DeleteRecord deletes a live record, optionally only at one version.
	DeleteRecord(ctx context.Context, kind, key string, expectedVersion *int64) (bool, error)
	// ListRecords returns live records whose key starts with prefix, in key order.
	ListRecords(ctx context.Context, kind, prefix string, limit int, cursor string) (Page, error)
	// ClaimDueRecords atomically leases due, unleased (or lease-expired) records.
	ClaimDueRecords(ctx context.Context, kind string, now, leaseSeconds float64, limit int) ([]Record, error)
	// RenewRecordLease extends a matching, unexpired lease; stale owners receive nil.
	RenewRecordLease(ctx context.Context, kind, key, leaseToken string, now, leaseSeconds float64) (*Record, error)
	// PurgeExpiredRecords deletes up to limit records whose retention has passed.
	PurgeExpiredRecords(ctx context.Context, now float64, limit int) (int, error)
}

// ControlledDurabilityStore is tier 3: shared concurrency and rolling rate limits.
type ControlledDurabilityStore interface {
	LeasedDurabilityStore
	// ClaimDueRecordsControlled reserves capacity in the same scope as the leased jobs.
	ClaimDueRecordsControlled(ctx context.Context, kind string, now, leaseSeconds float64, limit int, controls ClaimControls) ([]Record, error)
	// UpdateClaimPermit extends or releases the matching concurrency permit.
	UpdateClaimPermit(ctx context.Context, kind string, controls ClaimControls, leaseToken string, now float64, expiresAt *float64) (bool, error)
}

// ClaimControls describes a shared concurrency group, rolling rate window, and queue priority.
type ClaimControls struct {
	// ConcurrencyKey scopes a shared concurrency group; empty means no group.
	ConcurrencyKey string
	// ConcurrencyLimit caps concurrent leases within ConcurrencyKey.
	ConcurrencyLimit int
	// RateLimit caps starts per PeriodSeconds within the group.
	RateLimit *int
	// PeriodSeconds is the rolling rate window; defaults to 1.
	PeriodSeconds float64
	// Priority orders queued work within a lane.
	Priority int
}

// DurabilityTier returns 3, 2, 1, or 0 for the highest tier the object implements.
func DurabilityTier(store any) int {
	if _, ok := store.(ControlledDurabilityStore); ok {
		return 3
	}
	if _, ok := store.(LeasedDurabilityStore); ok {
		return 2
	}
	if _, ok := store.(DurabilityStore); ok {
		return 1
	}
	return 0
}

// requireKind validates a record kind against the portable lowercase form.
func requireKind(kind string) error {
	if !kindPattern.MatchString(kind) {
		return ErrDurabilityKind
	}
	return nil
}

// requireKey validates a bounded, NUL-free record key.
func requireKey(key string) error {
	if key == "" || len(key) > maxRecordKeyLength || strings.IndexByte(key, 0) >= 0 {
		return ErrDurabilityKey
	}
	return nil
}

// requireLimit validates a bounded positive limit.
func requireLimit(limit int) error {
	if limit < 1 || limit > maxRecordLimit {
		return ErrDurabilityLimit
	}
	return nil
}

// requireTime validates a finite epoch-seconds value.
func requireTime(v float64, name string) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return errors.New("durability " + name + " must be finite epoch seconds")
	}
	return nil
}

// requirePositive validates a strictly positive finite value.
func requirePositive(v float64, name string) error {
	if err := requireTime(v, name); err != nil {
		return err
	}
	if v <= 0 {
		return errors.New("durability " + name + " must be greater than zero")
	}
	return nil
}

// firstError returns the first problem of several independent checks.
func firstError(problems ...error) error {
	for _, err := range problems {
		if err != nil {
			return err
		}
	}
	return nil
}

// requireOptionalTime validates a time that may be left out.
func requireOptionalTime(v *float64, name string) error {
	if v == nil {
		return nil
	}
	return requireTime(*v, name)
}

// requireClaimOptions enforces the claim arguments shared by every backend.
func requireClaimOptions(kind string, now, leaseSeconds float64, limit int) error {
	return firstError(requireKind(kind), requireLimit(limit), requireTime(now, "now"), requirePositive(leaseSeconds, "lease_seconds"))
}

// validatePutOptions enforces the portable put preconditions shared by every backend.
func validatePutOptions(opts PutRecordOptions) error {
	if opts.IfAbsent && opts.ExpectedVersion != nil {
		return errors.New("durability put accepts if_absent or expected_version, not both")
	}
	if opts.ExpectedVersion != nil && *opts.ExpectedVersion < 1 {
		return errors.New("durability expected_version must be a positive integer")
	}
	return firstError(
		requireOptionalTime(opts.DueAt, "due_at"),
		requireOptionalTime(opts.ExpiresAt, "expires_at"),
		requireOptionalTime(opts.LeaseExpiresAt, "lease_expires_at"),
		validateLeaseOptions(opts),
	)
}

// validateLeaseOptions requires a lease token and its expiry to be set together.
func validateLeaseOptions(opts PutRecordOptions) error {
	if (opts.LeaseToken == "") != (opts.LeaseExpiresAt == nil) {
		return errors.New("durability lease_token and lease_expires_at are set together")
	}
	if opts.LeaseToken != "" && requireKey(opts.LeaseToken) != nil {
		return errors.New("durability lease_token must be non-empty text")
	}
	return nil
}

// encodeValue serializes an arbitrary value through the codec, enforcing the shared byte cap.
func encodeValue(codec Codec, v any) ([]byte, error) {
	raw, err := codec.Encode(v)
	if err != nil {
		return nil, ErrDurabilityValue
	}
	if len(raw) > maxRecordValueBytes {
		return nil, errors.New("durability value exceeds 4194304 bytes")
	}
	return raw, nil
}

// decodeValue deserializes raw bytes into an arbitrary value.
func decodeValue(codec Codec, raw []byte) (any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out any
	if err := codec.Decode(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// cloneRecordValue round-trips a value through the codec so callers never share mutable state.
func cloneRecordValue(codec Codec, v any) (any, error) {
	raw, err := codec.Encode(v)
	if err != nil {
		return nil, ErrDurabilityValue
	}
	return decodeValue(codec, raw)
}

// cloneRecord deep-copies a record's value through the codec.
func cloneRecord(codec Codec, rec Record) (Record, error) {
	cloned, err := cloneRecordValue(codec, rec.Value)
	if err != nil {
		return Record{}, err
	}
	rec.Value = cloned
	return rec, nil
}

// recordAlive reports whether a record's retention has not passed at now (epoch seconds).
func recordAlive(rec Record, now float64) bool {
	return rec.ExpiresAt == nil || *rec.ExpiresAt > now
}

// conditionHolds evaluates PutRecord's optional condition against the live record.
func conditionHolds(current *Record, ifAbsent bool, expectedVersion *int64) bool {
	if ifAbsent {
		return current == nil
	}
	if expectedVersion != nil {
		return current != nil && current.Version == *expectedVersion
	}
	return true
}

// versionMatches reports whether an omitted version matches any live record.
func versionMatches(rec Record, expectedVersion *int64) bool {
	return expectedVersion == nil || rec.Version == *expectedVersion
}

// nextVersion continues from a physically present row, even an expired one.
func nextVersion(stored *Record) int64 {
	if stored == nil {
		return 1
	}
	return stored.Version + 1
}

// randomToken returns a random hex token with 16 bytes of entropy (32 hex characters).
func randomToken() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

// prefixUpperBound returns the smallest byte-lexicographic string greater than every key with the given prefix.
// An empty prefix has no upper bound (returns false).
func prefixUpperBound(prefix string) (string, bool) {
	if prefix == "" {
		return "", false
	}
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xFF {
			b[i]++
			return string(b[:i+1]), true
		}
	}
	// Prefix ends in 0xFF bytes; appending 0x00 yields the smallest greater string.
	return prefix + "\x00", true
}
