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
	if controls.ConcurrencyKey != "" {
		if strings.TrimSpace(controls.ConcurrencyKey) == "" {
			return ClaimControls{}, errors.New("durability concurrency_key must be nonempty text")
		}
		if controls.ConcurrencyLimit == 0 {
			controls.ConcurrencyLimit = 1
		}
		if err := requireLimit(controls.ConcurrencyLimit); err != nil {
			return ClaimControls{}, err
		}
	} else {
		if controls.ConcurrencyLimit != 0 && controls.ConcurrencyLimit != 1 {
			return ClaimControls{}, errors.New("durability concurrency_limit requires concurrency_key")
		}
		controls.ConcurrencyLimit = 1
	}
	if controls.RateLimit != nil {
		if err := requireLimit(*controls.RateLimit); err != nil {
			return ClaimControls{}, err
		}
	}
	if controls.PeriodSeconds == 0 {
		controls.PeriodSeconds = 1
	} else if math.IsNaN(controls.PeriodSeconds) || math.IsInf(controls.PeriodSeconds, 0) || controls.PeriodSeconds <= 0 {
		return ClaimControls{}, errors.New("durability rate limit period must be positive")
	}
	return controls, nil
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

// reservePermits reserves capacity before any jobs are leased so replicas cannot exceed limits.
func reservePermits(ctx context.Context, store DurabilityStore, key string, controls ClaimControls, limit int, now, leaseSeconds float64) ([]string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		row, err := store.GetRecord(ctx, recordPermitsKind, key)
		if err != nil {
			return nil, err
		}
		state := emptyPermitState()
		if row != nil {
			state, err = decodePermitState(row.Value)
			if err != nil {
				return nil, err
			}
		}
		state = state.live(now)
		count := permitCapacity(state, controls, limit)
		if count == 0 {
			return []string{}, nil
		}
		tickets := make([]string, count)
		for index := range tickets {
			ticket := randomToken()
			tickets[index] = ticket
			state.Leases[ticket] = now + leaseSeconds
			if controls.RateLimit != nil {
				state.Starts[ticket] = now + controls.PeriodSeconds
			}
		}
		committed, err := commitPermit(ctx, store, key, row, state)
		if err != nil {
			return nil, err
		}
		if committed {
			return tickets, nil
		}
	}
}

// assignPermits binds reserved tickets to actual job lease tokens and undoes unused capacity.
func assignPermits(ctx context.Context, store DurabilityStore, key string, tickets []string, jobs []Record) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		row, err := store.GetRecord(ctx, recordPermitsKind, key)
		if err != nil {
			return false, err
		}
		if row == nil {
			return false, nil
		}
		state, err := decodePermitState(row.Value)
		if err != nil {
			return false, err
		}
		for _, ticket := range tickets {
			if _, ok := state.Leases[ticket]; !ok {
				return false, nil
			}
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
		committed, err := commitPermit(ctx, store, key, row, state)
		if err != nil {
			return false, err
		}
		if committed {
			return true, nil
		}
	}
}

// claimDueRecordsFunc claims due jobs for one kind; it lets both backends share tier-three logic.
type claimDueRecordsFunc func(ctx context.Context, kind string, now, leaseSeconds float64, limit int) ([]Record, error)

// claimDueRecordsControlled implements tier-three admission control over a backend's own store.
func claimDueRecordsControlled(ctx context.Context, store DurabilityStore, claim claimDueRecordsFunc, kind string, now, leaseSeconds float64, limit int, controls ClaimControls) ([]Record, error) {
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	if err := requireLimit(limit); err != nil {
		return nil, err
	}
	if err := requireTime(now, "now"); err != nil {
		return nil, err
	}
	if err := requirePositive(leaseSeconds, "lease_seconds"); err != nil {
		return nil, err
	}
	normalized, err := normalizeClaimControls(controls)
	if err != nil {
		return nil, err
	}
	if normalized.ConcurrencyKey == "" && normalized.RateLimit == nil {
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

// updateClaimPermitState extends or releases one live concurrency permit while keeping rate charges.
func updateClaimPermitState(ctx context.Context, store DurabilityStore, kind string, controls ClaimControls, leaseToken string, now float64, expiresAt *float64) (bool, error) {
	normalized, err := normalizeClaimControls(controls)
	if err != nil {
		return false, err
	}
	if err := requireKind(kind); err != nil {
		return false, err
	}
	if err := requireTime(now, "now"); err != nil {
		return false, err
	}
	if expiresAt != nil {
		if err := requireTime(*expiresAt, "expires_at"); err != nil {
			return false, err
		}
	}
	if normalized.ConcurrencyKey == "" && normalized.RateLimit == nil {
		return true, nil
	}
	key := claimGroupKey(kind, normalized)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		row, err := store.GetRecord(ctx, recordPermitsKind, key)
		if err != nil {
			return false, err
		}
		if row == nil {
			return false, nil
		}
		state, err := decodePermitState(row.Value)
		if err != nil {
			return false, err
		}
		state = state.live(now)
		if _, ok := state.Leases[leaseToken]; !ok {
			return false, nil
		}
		if expiresAt == nil {
			delete(state.Leases, leaseToken)
		} else {
			state.Leases[leaseToken] = *expiresAt
		}
		committed, err := commitPermit(ctx, store, key, row, state)
		if err != nil {
			return false, err
		}
		if committed {
			return true, nil
		}
	}
}
