// File records_common.go shares validation, permit, and controlled-claim helpers for the durability record stores.
package durability

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// recordPermitsKind stores the shared admission-control permits for tier-three claims.
const recordPermitsKind = "permits"

// defaultEpochSeconds returns the current UTC time as epoch seconds.
func defaultEpochSeconds() float64 {
	return float64(time.Now().UTC().UnixNano()) / 1e9
}

// requireNamedKey validates a bounded text key allowing optional empty prefixes.
func requireNamedKey(name, value string, allowEmpty bool) error {
	if value == "" {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("durability %s must be non-empty text: %w", name, ErrDurabilityKey)
	}
	if len(value) > maxRecordKeyLength || strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("durability %s must be at most %d characters without NUL: %w", name, maxRecordKeyLength, ErrDurabilityKey)
	}
	return nil
}

// requireListOptions validates the shared list arguments before a backend scans records.
func requireListOptions(kind, prefix string, limit int, cursor string) error {
	if err := requireKind(kind); err != nil {
		return err
	}
	if err := requireNamedKey("prefix", prefix, true); err != nil {
		return err
	}
	if err := requireLimit(limit); err != nil {
		return err
	}
	if cursor != "" {
		if err := requireNamedKey("cursor", cursor, false); err != nil {
			return err
		}
	}
	return nil
}

// requireExpectedVersion validates an optional delete compare-and-swap version.
func requireExpectedVersion(expectedVersion *int64) error {
	if expectedVersion != nil && *expectedVersion < 1 {
		return errors.New("durability expected_version must be a positive integer")
	}
	return nil
}

// requireLeaseToken validates a required renewal token with the shared put message.
func requireLeaseToken(token string) error {
	if err := requireKey(token); err != nil {
		return errors.New("durability lease_token must be non-empty text")
	}
	return nil
}

// cloneFloatPtr copies an optional epoch-seconds pointer so callers never share it with a store.
func cloneFloatPtr(value *float64) *float64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// expiresAlive reports whether retention has not passed at now, delegating to the shared rule.
func expiresAlive(expiresAt *float64, now float64) bool {
	return recordAlive(Record{ExpiresAt: expiresAt}, now)
}

// normalizeClaimControls applies Go zero-value defaults and validates admission controls.
func normalizeClaimControls(controls ClaimControls) (ClaimControls, error) {
	limit, err := concurrencyLimit(controls)
	if err != nil {
		return ClaimControls{}, err
	}
	controls.ConcurrencyLimit = limit
	if controls.RateLimit != nil {
		if err := requireLimit(*controls.RateLimit); err != nil {
			return ClaimControls{}, err
		}
	}
	if controls.PeriodSeconds == 0 {
		controls.PeriodSeconds = 1
	}
	if math.IsNaN(controls.PeriodSeconds) || math.IsInf(controls.PeriodSeconds, 0) || controls.PeriodSeconds < 0 {
		return ClaimControls{}, errors.New("durability rate limit period must be positive")
	}
	return controls, nil
}

// concurrencyLimit returns the number of parallel leases, which only a key can raise above one.
func concurrencyLimit(controls ClaimControls) (int, error) {
	limit := controls.ConcurrencyLimit
	if limit == 0 {
		limit = 1
	}
	if controls.ConcurrencyKey == "" {
		if limit != 1 {
			return 0, errors.New("durability concurrency_limit requires concurrency_key")
		}
		return limit, nil
	}
	if strings.TrimSpace(controls.ConcurrencyKey) == "" {
		return 0, errors.New("durability concurrency_key must be nonempty text")
	}
	return limit, requireLimit(limit)
}

// claimGroupKey derives the opaque permit key shared by lanes in one control group.
func claimGroupKey(kind string, controls ClaimControls) string {
	seed := controls.ConcurrencyKey
	if seed == "" {
		seed = kind
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// permitState records active leases and rolling rate-window starts as expiry epoch seconds.
type permitState struct {
	Leases map[string]float64 `json:"leases"`
	Starts map[string]float64 `json:"starts"`
}

// emptyPermitState returns a permit document with initialized maps.
func emptyPermitState() permitState {
	return permitState{Leases: map[string]float64{}, Starts: map[string]float64{}}
}

// decodePermitState converts a decoded record value into a permit document.
func decodePermitState(value any) (permitState, error) {
	state := emptyPermitState()
	if value == nil {
		return state, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return permitState{}, err
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return permitState{}, err
	}
	if state.Leases == nil {
		state.Leases = map[string]float64{}
	}
	if state.Starts == nil {
		state.Starts = map[string]float64{}
	}
	return state, nil
}

// live drops permit entries whose deadline has passed at now.
func (state permitState) live(now float64) permitState {
	out := emptyPermitState()
	for ticket, expiresAt := range state.Leases {
		if expiresAt > now {
			out.Leases[ticket] = expiresAt
		}
	}
	for ticket, expiresAt := range state.Starts {
		if expiresAt > now {
			out.Starts[ticket] = expiresAt
		}
	}
	return out
}

// permitCapacity bounds one reservation by both concurrency slots and rolling rate permits.
func permitCapacity(state permitState, controls ClaimControls, limit int) int {
	if controls.ConcurrencyKey != "" {
		if room := controls.ConcurrencyLimit - len(state.Leases); limit > room {
			limit = room
		}
	}
	if controls.RateLimit != nil {
		if room := *controls.RateLimit - len(state.Starts); limit > room {
			limit = room
		}
	}
	if limit < 0 {
		return 0
	}
	return limit
}

// commitPermit serializes one permit decision with a conditional permit-record write.
func commitPermit(ctx context.Context, store DurabilityStore, key string, row *Record, state permitState) (bool, error) {
	opts := PutRecordOptions{IfAbsent: row == nil}
	if row != nil {
		version := row.Version
		opts.ExpectedVersion = &version
	}
	written, err := store.PutRecord(ctx, recordPermitsKind, key, state, opts)
	if err != nil {
		return false, err
	}
	return written != nil, nil
}

// changePermits edits the newest permits and starts again when another server was faster.
// It reports false when edit decides to leave the stored permits as they are.
func changePermits(ctx context.Context, store DurabilityStore, key string, edit func(stored bool, state *permitState) bool) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		row, err := store.GetRecord(ctx, recordPermitsKind, key)
		if err != nil {
			return false, err
		}
		state := emptyPermitState()
		if row != nil {
			if state, err = decodePermitState(row.Value); err != nil {
				return false, err
			}
		}
		if !edit(row != nil, &state) {
			return false, nil
		}
		if committed, err := commitPermit(ctx, store, key, row, state); committed || err != nil {
			return committed, err
		}
	}
}

// reservePermits reserves capacity before any jobs are leased so replicas cannot exceed limits.
func reservePermits(ctx context.Context, store DurabilityStore, key string, controls ClaimControls, limit int, now, leaseSeconds float64) ([]string, error) {
	var tickets []string
	reserved, err := changePermits(ctx, store, key, func(_ bool, state *permitState) bool {
		*state = state.live(now)
		// A repeated attempt must not keep the tickets of the attempt before.
		tickets = make([]string, permitCapacity(*state, controls, limit))
		for index := range tickets {
			ticket := randomToken()
			tickets[index] = ticket
			state.Leases[ticket] = now + leaseSeconds
			if controls.RateLimit != nil {
				state.Starts[ticket] = now + controls.PeriodSeconds
			}
		}
		return len(tickets) > 0
	})
	if err != nil {
		return nil, err
	}
	if !reserved {
		return []string{}, nil
	}
	return tickets, nil
}

// assignPermits binds reserved tickets to actual job lease tokens and undoes unused capacity.
func assignPermits(ctx context.Context, store DurabilityStore, key string, tickets []string, jobs []Record) (bool, error) {
	return changePermits(ctx, store, key, func(stored bool, state *permitState) bool {
		if !stored || !state.holds(tickets) {
			return false
		}
		for index, ticket := range tickets {
			expiry := state.Leases[ticket]
			delete(state.Leases, ticket)
			if index < len(jobs) {
				state.Leases[jobs[index].LeaseToken] = expiry
			} else {
				delete(state.Starts, ticket)
			}
		}
		return true
	})
}

// holds reports whether every ticket is still reserved.
func (s permitState) holds(tickets []string) bool {
	for _, ticket := range tickets {
		if _, ok := s.Leases[ticket]; !ok {
			return false
		}
	}
	return true
}

// claimDueRecordsFunc claims due jobs for one kind; it lets both backends share tier-three logic.
type claimDueRecordsFunc func(ctx context.Context, kind string, now, leaseSeconds float64, limit int) ([]Record, error)

// claimDueRecordsControlled implements tier-three admission control over a backend's own store.
func claimDueRecordsControlled(ctx context.Context, store DurabilityStore, claim claimDueRecordsFunc, kind string, now, leaseSeconds float64, limit int, controls ClaimControls) ([]Record, error) {
	if err := requireClaimOptions(kind, now, leaseSeconds, limit); err != nil {
		return nil, err
	}
	normalized, err := normalizeClaimControls(controls)
	if err != nil {
		return nil, err
	}
	if !normalized.limited() {
		return claim(ctx, kind, now, leaseSeconds, limit)
	}
	key := claimGroupKey(kind, normalized)
	tickets, err := reservePermits(ctx, store, key, normalized, limit, now, leaseSeconds)
	if err != nil {
		return nil, err
	}
	if len(tickets) == 0 {
		return []Record{}, nil
	}
	jobs, err := claim(ctx, kind, now, leaseSeconds, len(tickets))
	if err != nil {
		return nil, err
	}
	assigned, err := assignPermits(ctx, store, key, tickets, jobs)
	if err != nil {
		return nil, err
	}
	if !assigned {
		return []Record{}, nil
	}
	return jobs, nil
}

// limited reports whether claims need permits at all.
func (c ClaimControls) limited() bool {
	return c.ConcurrencyKey != "" || c.RateLimit != nil
}

// updateClaimPermitState extends or releases one live concurrency permit while keeping rate charges.
func updateClaimPermitState(ctx context.Context, store DurabilityStore, kind string, controls ClaimControls, leaseToken string, now float64, expiresAt *float64) (bool, error) {
	normalized, err := normalizeClaimControls(controls)
	if err := firstError(err, requireKind(kind), requireTime(now, "now"), requireOptionalTime(expiresAt, "expires_at")); err != nil {
		return false, err
	}
	if !normalized.limited() {
		return true, nil
	}
	return changePermits(ctx, store, claimGroupKey(kind, normalized), func(_ bool, state *permitState) bool {
		*state = state.live(now)
		// An expired or unknown lease cannot be extended.
		if !state.holds([]string{leaseToken}) {
			return false
		}
		if expiresAt == nil {
			delete(state.Leases, leaseToken)
		} else {
			state.Leases[leaseToken] = *expiresAt
		}
		return true
	})
}
