// File records_memory_test.go verifies the in-memory durability record store contract and tier detection.
package durability

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
)

// recordStoreFactory builds a fresh empty tier-three store for one conformance subtest.
type recordStoreFactory func(t *testing.T) ControlledDurabilityStore

// recordInt64Ptr returns a pointer to a copy of value.
func recordInt64Ptr(value int64) *int64 { return &value }

// recordFloatPtr returns a pointer to a copy of value.
func recordFloatPtr(value float64) *float64 { return &value }

// recordTestNow returns current UTC time in epoch seconds.
func recordTestNow() float64 { return defaultEpochSeconds() }

// putResult is what one of several competing writers got back.
type putResult struct {
	record *Record
	err    error
}

// mustPutRecord writes a record and fails the test on error or an unexpected condition miss.
func mustPutRecord(t *testing.T, ctx context.Context, store DurabilityStore, kind, key string, value any, opts PutRecordOptions) *Record {
	t.Helper()
	record, err := store.PutRecord(ctx, kind, key, value, opts)
	if err != nil {
		t.Fatalf("PutRecord(%q, %q) error: %v", kind, key, err)
	}
	if record == nil {
		t.Fatalf("PutRecord(%q, %q) returned nil", kind, key)
	}
	return record
}

// requireRecordKeys asserts the ordered keys of a record slice.
func requireRecordKeys(t *testing.T, records []Record, want ...string) {
	t.Helper()
	got := make([]string, 0, len(records))
	for _, record := range records {
		got = append(got, record.Key)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("record keys = %v, want %v", got, want)
	}
}

// requireErrorIs asserts that err is non-nil and optionally matches a sentinel.
func requireErrorIs(t *testing.T, name string, err error, target error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected an error, got nil", name)
	}
	if target != nil && !errors.Is(err, target) {
		t.Fatalf("%s: error = %v, want errors.Is(%v)", name, err, target)
	}
}

// TestMemoryDurabilityRecordStore runs the shared tier-three conformance suite against memory.
func TestMemoryDurabilityRecordStore(t *testing.T) {
	runControlledRecordStoreSuite(t, func(t *testing.T) ControlledDurabilityStore {
		return NewMemoryDurabilityStore(nil)
	})
}

// TestMemoryDurabilityStoreClockAndCodec covers injected-time expiry and custom codec storage.
func TestMemoryDurabilityStoreClockAndCodec(t *testing.T) {
	ctx := context.Background()
	checkInjectedClock(t, ctx)
	checkCustomCodec(t, ctx)
}

// checkCustomCodec stores a value in another encoding.
func checkCustomCodec(t *testing.T, ctx context.Context) {
	t.Helper()
	t.Run("custom codec round trip", func(t *testing.T) {
		store := NewMemoryDurabilityStore(base64JSONCodec{})
		value := map[string]any{"secret": "4111", "nested": map[string]any{"ok": true}}
		written, err := store.PutRecord(ctx, "tool", "key", value, PutRecordOptions{})
		if err != nil {
			t.Fatalf("PutRecord: %v", err)
		}
		if !reflect.DeepEqual(written.Value, value) {
			t.Fatalf("written value = %#v, want %#v", written.Value, value)
		}
		store.mu.RLock()
		raw := store.rows["tool"]["key"].value
		store.mu.RUnlock()
		if len(raw) == 0 || raw[0] == '{' {
			t.Fatalf("expected codec-encoded stored bytes, got %q", raw)
		}
		read, err := store.GetRecord(ctx, "tool", "key")
		if err != nil || read == nil || !reflect.DeepEqual(read.Value, value) {
			t.Fatalf("GetRecord = %+v err=%v, want value %#v", read, err, value)
		}
	})
}

// checkInjectedClock moves the time past the expiry.
func checkInjectedClock(t *testing.T, ctx context.Context) {
	t.Helper()
	t.Run("injected clock controls expiry and purge", func(t *testing.T) {
		store := NewMemoryDurabilityStore(nil)
		moment := 100.0
		store.now = func() float64 { return moment }
		mustPutRecord(t, ctx, store, "tool", "k", "v", PutRecordOptions{ExpiresAt: recordFloatPtr(150)})
		live, err := store.GetRecord(ctx, "tool", "k")
		if err != nil || live == nil {
			t.Fatalf("GetRecord at 100: record=%+v err=%v", live, err)
		}
		moment = 150
		expired, err := store.GetRecord(ctx, "tool", "k")
		if err != nil || expired != nil {
			t.Fatalf("GetRecord at expiry should be nil, got %+v err=%v", expired, err)
		}
		replaced := mustPutRecord(t, ctx, store, "tool", "k", "v2", PutRecordOptions{IfAbsent: true})
		if replaced.Version != 2 {
			t.Fatalf("replacement version = %d, want 2", replaced.Version)
		}
		mustPutRecord(t, ctx, store, "tool", "old", "expired", PutRecordOptions{ExpiresAt: recordFloatPtr(120)})
		removed, err := store.PurgeExpiredRecords(ctx, 150, 10)
		if err != nil || removed != 1 {
			t.Fatalf("PurgeExpiredRecords = %d, err=%v, want 1", removed, err)
		}
	})
}

// runControlledRecordStoreSuite verifies the portable record-store contract on both backends.
func runControlledRecordStoreSuite(t *testing.T, newStore recordStoreFactory) {
	t.Helper()
	ctx := context.Background()

	checkTier(t, newStore)

	checkPutAndGet(t, ctx, newStore)

	checkConditionalWrites(t, ctx, newStore)

	checkConcurrentWrites(t, ctx, newStore)

	checkLeaseFields(t, ctx, newStore)

	checkExpiredRecords(t, ctx, newStore)

	checkPagination(t, ctx, newStore)

	checkDelete(t, ctx, newStore)

	checkClaims(t, ctx, newStore)

	checkRenewal(t, ctx, newStore)

	checkPurge(t, ctx, newStore)

	checkConcurrencyLimit(t, ctx, newStore)

	checkSharedRateLimit(t, ctx, newStore)

	checkRateLimitDefaults(t, ctx, newStore)

	checkIsolation(t, ctx, newStore)

	checkValidation(t, ctx, newStore)
}

// checkTier checks that a store offers every tier.
func checkTier(t *testing.T, newStore recordStoreFactory) {
	t.Helper()
	t.Run("tier detection", func(t *testing.T) {
		store := newStore(t)
		if tier := DurabilityTier(store); tier != 3 {
			t.Fatalf("DurabilityTier = %d, want 3", tier)
		}
		if _, ok := any(store).(DurabilityStore); !ok {
			t.Fatalf("store does not implement DurabilityStore")
		}
		if _, ok := any(store).(LeasedDurabilityStore); !ok {
			t.Fatalf("store does not implement LeasedDurabilityStore")
		}
	})
}

// checkPutAndGet checks reads, version numbers and that kinds do not mix.
func checkPutAndGet(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("put get and version increments", func(t *testing.T) {
		store := newStore(t)
		first := mustPutRecord(t, ctx, store, "journal", "a", "first", PutRecordOptions{})
		if first.Version != 1 || first.Value != "first" {
			t.Fatalf("first record = %+v", first)
		}
		dueAt := 5.0
		second := mustPutRecord(t, ctx, store, "journal", "a", "second", PutRecordOptions{DueAt: &dueAt})
		if second.Version != 2 || second.Value != "second" || second.DueAt == nil || *second.DueAt != dueAt {
			t.Fatalf("second record = %+v", second)
		}
		checkStoredRecord(t, ctx, store, dueAt)
		checkKindsAreSeparate(t, ctx, store)
	})
}

// checkKindsAreSeparate stores the same key under two kinds.
func checkKindsAreSeparate(t *testing.T, ctx context.Context, store ControlledDurabilityStore) {
	t.Helper()
	mustPutRecord(t, ctx, store, "journal", "same", "journal-value", PutRecordOptions{})
	mustPutRecord(t, ctx, store, "step", "same", "step-value", PutRecordOptions{})
	journal, _ := store.GetRecord(ctx, "journal", "same")
	step, _ := store.GetRecord(ctx, "step", "same")
	if journal == nil || step == nil || journal.Value != "journal-value" || step.Value != "step-value" {
		t.Fatalf("kinds did not isolate identical keys: journal=%+v step=%+v", journal, step)
	}
}

// checkStoredRecord reads a record back and looks for a missing one.
func checkStoredRecord(t *testing.T, ctx context.Context, store ControlledDurabilityStore, dueAt float64) {
	t.Helper()
	read, err := store.GetRecord(ctx, "journal", "a")
	if err != nil || read == nil || read.Version != 2 || read.Value != "second" || read.DueAt == nil || *read.DueAt != dueAt {
		t.Fatalf("GetRecord = %+v err=%v", read, err)
	}
	missing, err := store.GetRecord(ctx, "journal", "missing")
	if err != nil || missing != nil {
		t.Fatalf("GetRecord missing = %+v err=%v", missing, err)
	}
}

// checkConditionalWrites checks writes that depend on the stored version.
func checkConditionalWrites(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("conditional writes", func(t *testing.T) {
		store := newStore(t)
		first := mustPutRecord(t, ctx, store, "journal", "k", "one", PutRecordOptions{IfAbsent: true})
		if first.Version != 1 {
			t.Fatalf("if_absent first version = %d, want 1", first.Version)
		}
		lost, err := store.PutRecord(ctx, "journal", "k", "two", PutRecordOptions{IfAbsent: true})
		if err != nil || lost != nil {
			t.Fatalf("conflicting if_absent = %+v err=%v, want nil, nil", lost, err)
		}
		versionOne := int64(1)
		updated := mustPutRecord(t, ctx, store, "journal", "k", "two", PutRecordOptions{ExpectedVersion: &versionOne})
		if updated.Version != 2 {
			t.Fatalf("expected_version update version = %d, want 2", updated.Version)
		}
		stale, err := store.PutRecord(ctx, "journal", "k", "stale", PutRecordOptions{ExpectedVersion: &versionOne})
		if err != nil || stale != nil {
			t.Fatalf("stale expected_version = %+v err=%v, want nil, nil", stale, err)
		}
		missing, err := store.PutRecord(ctx, "journal", "missing", "value", PutRecordOptions{ExpectedVersion: &versionOne})
		if err != nil || missing != nil {
			t.Fatalf("missing expected_version = %+v err=%v, want nil, nil", missing, err)
		}
		unconditional := mustPutRecord(t, ctx, store, "journal", "k", "three", PutRecordOptions{})
		if unconditional.Version != 3 {
			t.Fatalf("unconditional overwrite version = %d, want 3", unconditional.Version)
		}
	})
}

// checkConcurrentWrites lets several writers compete for one record.
func checkConcurrentWrites(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("concurrent conditional writes", func(t *testing.T) {
		store := newStore(t)
		const writers = 8
		checkOneCreator(t, ctx, store)

		created := mustPutRecord(t, ctx, store, "journal", "versioned", "base", PutRecordOptions{})
		checkOneUpdater(t, ctx, store, created)
	})
}

// checkOneUpdater lets several writers update the same version.
func checkOneUpdater(t *testing.T, ctx context.Context, store ControlledDurabilityStore, created *Record) {
	t.Helper()
	var updaters sync.WaitGroup
	version := created.Version
	versionResults := make(chan putResult, writers)
	for index := 0; index < writers; index++ {
		index := index
		updaters.Add(1)
		go func() {
			defer updaters.Done()
			record, err := store.PutRecord(ctx, "journal", "versioned", fmt.Sprintf("writer-%d", index), PutRecordOptions{ExpectedVersion: &version})
			versionResults <- putResult{record: record, err: err}
		}()
	}
	updaters.Wait()
	close(versionResults)
	versionWinners := 0
	for result := range versionResults {
		if result.err != nil {
			t.Fatalf("concurrent expected_version error: %v", result.err)
		}
		if result.record != nil {
			versionWinners++
		}
	}
	if versionWinners != 1 {
		t.Fatalf("concurrent expected_version winners = %d, want 1", versionWinners)
	}
	read, err := store.GetRecord(ctx, "journal", "versioned")
	if err != nil || read == nil || read.Version != created.Version+1 {
		t.Fatalf("final versioned record = %+v err=%v", read, err)
	}
}

// checkOneCreator lets several writers create the same record.
func checkOneCreator(t *testing.T, ctx context.Context, store ControlledDurabilityStore) {
	t.Helper()
	var wg sync.WaitGroup
	absentResults := make(chan putResult, writers)
	for index := 0; index < writers; index++ {
		index := index
		wg.Add(1)
		go func() {
			defer wg.Done()
			record, err := store.PutRecord(ctx, "journal", "once", fmt.Sprintf("writer-%d", index), PutRecordOptions{IfAbsent: true})
			absentResults <- putResult{record: record, err: err}
		}()
	}
	wg.Wait()
	close(absentResults)
	absentWinners := 0
	for result := range absentResults {
		if result.err != nil {
			t.Fatalf("concurrent if_absent error: %v", result.err)
		}
		if result.record != nil {
			absentWinners++
		}
	}
	if absentWinners != 1 {
		t.Fatalf("concurrent if_absent winners = %d, want 1", absentWinners)
	}
}

// checkLeaseFields checks that a write replaces the lease.
func checkLeaseFields(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("lease fields replaced and cleared", func(t *testing.T) {
		store := newStore(t)
		leaseExpiry := 30.0
		leased := mustPutRecord(t, ctx, store, "run", "l", "v1", PutRecordOptions{LeaseToken: "owner", LeaseExpiresAt: &leaseExpiry})
		if leased.LeaseToken != "owner" || leased.LeaseExpiresAt == nil || *leased.LeaseExpiresAt != leaseExpiry {
			t.Fatalf("leased record = %+v", leased)
		}
		version := leased.Version
		cleared := mustPutRecord(t, ctx, store, "run", "l", "v2", PutRecordOptions{ExpectedVersion: &version})
		if cleared.LeaseToken != "" || cleared.LeaseExpiresAt != nil {
			t.Fatalf("lease not cleared: %+v", cleared)
		}
	})
}

// checkExpiredRecords checks that expired records count as absent.
func checkExpiredRecords(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("expired records invisible and replaceable", func(t *testing.T) {
		store := newStore(t)
		past := recordTestNow() - 60
		old := mustPutRecord(t, ctx, store, "journal", "old", "v1", PutRecordOptions{DueAt: &past, ExpiresAt: &past})
		if old.Version != 1 {
			t.Fatalf("expired put version = %d, want 1", old.Version)
		}
		checkInvisible(t, ctx, store)
		removed, err := store.DeleteRecord(ctx, "journal", "old", nil)
		if err != nil || removed {
			t.Fatalf("expired delete = %v err=%v, want false", removed, err)
		}
		replaced := mustPutRecord(t, ctx, store, "journal", "old", "v2", PutRecordOptions{IfAbsent: true})
		if replaced.Version != 2 || replaced.Value != "v2" || replaced.ExpiresAt != nil {
			t.Fatalf("replacement = %+v", replaced)
		}
	})
}

// checkInvisible looks for an expired record in every way.
func checkInvisible(t *testing.T, ctx context.Context, store ControlledDurabilityStore) {
	t.Helper()
	missing, err := store.GetRecord(ctx, "journal", "old")
	if err != nil || missing != nil {
		t.Fatalf("expired GetRecord = %+v err=%v", missing, err)
	}
	page, err := store.ListRecords(ctx, "journal", "", 10, "")
	if err != nil || len(page.Records) != 0 {
		t.Fatalf("expired list = %+v err=%v", page, err)
	}
	claimed, err := store.ClaimDueRecords(ctx, "journal", recordTestNow(), 30, 10)
	if err != nil || len(claimed) != 0 {
		t.Fatalf("expired claim = %+v err=%v", claimed, err)
	}
}

// checkPagination checks pages, prefixes and cursors.
func checkPagination(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("list prefix pagination", func(t *testing.T) {
		store := newStore(t)
		entries := []struct {
			key   string
			value string
		}{
			{"p/run/b", "run/b"},
			{"p/run/a", "run/a"},
			{"p/run/c", "run/c"},
			{"p/runner/x", "runner/x"},
			{"p/run/%", "run/%"},
		}
		for _, entry := range entries {
			mustPutRecord(t, ctx, store, "event", entry.key, entry.value, PutRecordOptions{})
		}
		past := recordTestNow() - 1
		mustPutRecord(t, ctx, store, "event", "p/run/gone", "gone", PutRecordOptions{ExpiresAt: &past})
		mustPutRecord(t, ctx, store, "step", "p/run/other-kind", "other", PutRecordOptions{})
		first, err := store.ListRecords(ctx, "event", "p/run/", 2, "")
		if err != nil || len(first.Records) != 2 || first.NextCursor != "p/run/a" {
			t.Fatalf("first page = %+v err=%v", first, err)
		}
		requireRecordKeys(t, first.Records, "p/run/%", "p/run/a")
		second, err := store.ListRecords(ctx, "event", "p/run/", 2, first.NextCursor)
		if err != nil || len(second.Records) != 2 || second.NextCursor != "" {
			t.Fatalf("second page = %+v err=%v", second, err)
		}
		requireRecordKeys(t, second.Records, "p/run/b", "p/run/c")
		checkSimilarPrefix(t, ctx, store)
	})
}

// checkSimilarPrefix checks that a prefix does not match longer names.
func checkSimilarPrefix(t *testing.T, ctx context.Context, store ControlledDurabilityStore) {
	t.Helper()
	runner, err := store.ListRecords(ctx, "event", "p/runner/", 10, "")
	if err != nil || len(runner.Records) != 1 || runner.NextCursor != "" {
		t.Fatalf("runner page = %+v err=%v", runner, err)
	}
	requireRecordKeys(t, runner.Records, "p/runner/x")
}

// checkDelete checks deletes that depend on the stored version.
func checkDelete(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("delete at expected version", func(t *testing.T) {
		store := newStore(t)
		created := mustPutRecord(t, ctx, store, "wait", "d", "1", PutRecordOptions{})
		wrong := created.Version + 1
		removed, err := store.DeleteRecord(ctx, "wait", "d", &wrong)
		if err != nil || removed {
			t.Fatalf("delete wrong version = %v err=%v", removed, err)
		}
		correct := created.Version
		removed, err = store.DeleteRecord(ctx, "wait", "d", &correct)
		if err != nil || !removed {
			t.Fatalf("delete matching version = %v err=%v", removed, err)
		}
		removed, err = store.DeleteRecord(ctx, "wait", "d", nil)
		if err != nil || removed {
			t.Fatalf("delete missing = %v err=%v", removed, err)
		}
		past := recordTestNow() - 10
		mustPutRecord(t, ctx, store, "wait", "expired", "x", PutRecordOptions{ExpiresAt: &past})
		removed, err = store.DeleteRecord(ctx, "wait", "expired", nil)
		if err != nil || removed {
			t.Fatalf("delete expired = %v err=%v", removed, err)
		}
	})
}

// checkClaims checks the order of claims and that expired leases can be claimed again.
func checkClaims(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("claim due ordering leases and reclaim", func(t *testing.T) {
		store := newStore(t)
		kind := "task"
		now := recordTestNow()
		mustPutRecord(t, ctx, store, kind, "later", "later", PutRecordOptions{DueAt: recordFloatPtr(now + 3600)})
		mustPutRecord(t, ctx, store, kind, "second", "second", PutRecordOptions{DueAt: recordFloatPtr(now - 5)})
		mustPutRecord(t, ctx, store, kind, "first", "first", PutRecordOptions{DueAt: recordFloatPtr(now - 10)})
		mustPutRecord(t, ctx, store, kind, "never", "never", PutRecordOptions{})
		mustPutRecord(t, ctx, store, kind, "expired", "expired", PutRecordOptions{DueAt: recordFloatPtr(now - 20), ExpiresAt: recordFloatPtr(now - 1)})
		mustPutRecord(t, ctx, store, kind, "tie-b", "tie-b", PutRecordOptions{DueAt: recordFloatPtr(now - 3)})
		mustPutRecord(t, ctx, store, kind, "tie-a", "tie-a", PutRecordOptions{DueAt: recordFloatPtr(now - 3)})

		claimed, err := store.ClaimDueRecords(ctx, kind, now, 30, 1)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("first claim = %+v err=%v", claimed, err)
		}
		requireRecordKeys(t, claimed, "first")
		if claimed[0].Version != 2 || claimed[0].LeaseToken == "" || claimed[0].LeaseExpiresAt == nil {
			t.Fatalf("first claimed record = %+v", claimed[0])
		}
		if math.Abs(*claimed[0].LeaseExpiresAt-(now+30)) > 1e-6 {
			t.Fatalf("lease expiry = %v, want %v", *claimed[0].LeaseExpiresAt, now+30)
		}
		again, err := store.ClaimDueRecords(ctx, kind, now, 30, 10)
		if err != nil {
			t.Fatalf("second claim error: %v", err)
		}
		requireRecordKeys(t, again, "second", "tie-a", "tie-b")
		checkReclaim(t, ctx, store, kind, now, claimed)
	})
}

// checkReclaim checks that a lease blocks other claims until it expires.
func checkReclaim(t *testing.T, ctx context.Context, store ControlledDurabilityStore, kind string, now float64, claimed []Record) {
	t.Helper()
	none, err := store.ClaimDueRecords(ctx, kind, now, 30, 10)
	if err != nil || len(none) != 0 {
		t.Fatalf("immediate lease claim = %+v err=%v", none, err)
	}
	stillNone, err := store.ClaimDueRecords(ctx, kind, now+0.5, 30, 10)
	if err != nil || len(stillNone) != 0 {
		t.Fatalf("active lease claim = %+v err=%v", stillNone, err)
	}
	reclaimed, err := store.ClaimDueRecords(ctx, kind, now+31, 30, 1)
	if err != nil || len(reclaimed) != 1 {
		t.Fatalf("reclaim = %+v err=%v", reclaimed, err)
	}
	requireRecordKeys(t, reclaimed, "first")
	if reclaimed[0].Version != 3 {
		t.Fatalf("reclaimed version = %d, want 3", reclaimed[0].Version)
	}
	if reclaimed[0].LeaseToken == claimed[0].LeaseToken {
		t.Fatalf("reclaimed lease token was not rotated")
	}
}

// checkRenewal checks that only the current owner can extend a lease.
func checkRenewal(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("renew lease rejects stale tokens", func(t *testing.T) {
		store := newStore(t)
		now := recordTestNow()
		mustPutRecord(t, ctx, store, "task", "hb", "1", PutRecordOptions{DueAt: recordFloatPtr(now - 1)})
		claimed, err := store.ClaimDueRecords(ctx, "task", now, 30, 1)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim = %+v err=%v", claimed, err)
		}
		token := claimed[0].LeaseToken
		checkForeignRenewal(t, ctx, store, now, token)
		checkOwnerRenewal(t, ctx, store, now, claimed, token)
	})
}

// checkOwnerRenewal extends a lease, and tries again after it has expired.
func checkOwnerRenewal(t *testing.T, ctx context.Context, store ControlledDurabilityStore, now float64, claimed []Record, token string) {
	t.Helper()
	renewed, err := store.RenewRecordLease(ctx, "task", "hb", token, now+1, 60)
	if err != nil || renewed == nil {
		t.Fatalf("renew = %+v err=%v", renewed, err)
	}
	if renewed.Version != claimed[0].Version+1 || renewed.LeaseToken != token || renewed.LeaseExpiresAt == nil {
		t.Fatalf("renewed record = %+v", renewed)
	}
	if math.Abs(*renewed.LeaseExpiresAt-(now+61)) > 1e-6 {
		t.Fatalf("renewed expiry = %v, want %v", *renewed.LeaseExpiresAt, now+61)
	}
	expired, err := store.RenewRecordLease(ctx, "task", "hb", token, now+61, 60)
	if err != nil || expired != nil {
		t.Fatalf("expired-token renew = %+v err=%v", expired, err)
	}
}

// checkForeignRenewal tries to extend a lease with the wrong token or key.
func checkForeignRenewal(t *testing.T, ctx context.Context, store ControlledDurabilityStore, now float64, token string) {
	t.Helper()
	wrong, err := store.RenewRecordLease(ctx, "task", "hb", "not-owner", now+1, 60)
	if err != nil || wrong != nil {
		t.Fatalf("wrong-token renew = %+v err=%v", wrong, err)
	}
	missing, err := store.RenewRecordLease(ctx, "task", "missing", token, now+1, 60)
	if err != nil || missing != nil {
		t.Fatalf("missing-key renew = %+v err=%v", missing, err)
	}
}

// checkPurge checks that a purge removes only expired records, up to its limit.
func checkPurge(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("purge expired bounded", func(t *testing.T) {
		store := newStore(t)
		now := recordTestNow()
		past := now - 10
		for index := 0; index < 3; index++ {
			mustPutRecord(t, ctx, store, "journal", fmt.Sprintf("old%d", index), "old", PutRecordOptions{ExpiresAt: &past})
		}
		mustPutRecord(t, ctx, store, "journal", "live", "live", PutRecordOptions{ExpiresAt: recordFloatPtr(now + 3600)})
		mustPutRecord(t, ctx, store, "journal", "forever", "forever", PutRecordOptions{})
		removed, err := store.PurgeExpiredRecords(ctx, now, 2)
		if err != nil || removed != 2 {
			t.Fatalf("purge first batch = %d err=%v, want 2", removed, err)
		}
		checkKeptRecords(t, ctx, store)
		rest, err := store.PurgeExpiredRecords(ctx, now, 1000)
		if err != nil || rest != 1 {
			t.Fatalf("purge remaining = %d err=%v, want 1", rest, err)
		}
		empty, err := store.PurgeExpiredRecords(ctx, now, 1000)
		if err != nil || empty != 0 {
			t.Fatalf("purge empty = %d err=%v, want 0", empty, err)
		}
	})
}

// checkKeptRecords checks that a purge keeps what has not expired.
func checkKeptRecords(t *testing.T, ctx context.Context, store ControlledDurabilityStore) {
	t.Helper()
	live, err := store.GetRecord(ctx, "journal", "live")
	if err != nil || live == nil {
		t.Fatalf("live record removed: %+v err=%v", live, err)
	}
	forever, err := store.GetRecord(ctx, "journal", "forever")
	if err != nil || forever == nil {
		t.Fatalf("non-expiring record removed: %+v err=%v", forever, err)
	}
}

// checkConcurrencyLimit checks that permits limit parallel claims.
func checkConcurrencyLimit(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("controlled concurrency limit and permit update", func(t *testing.T) {
		store := newStore(t)
		now := recordTestNow()
		controls := ClaimControls{ConcurrencyKey: "shared-group", ConcurrencyLimit: 1}
		mustPutRecord(t, ctx, store, "work", "a", "a", PutRecordOptions{DueAt: &now})
		mustPutRecord(t, ctx, store, "work", "b", "b", PutRecordOptions{DueAt: &now})
		claimed, err := store.ClaimDueRecordsControlled(ctx, "work", now, 10, 2, controls)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("first controlled claim = %+v err=%v", claimed, err)
		}
		job := claimed[0]
		if job.Version != 2 || job.LeaseToken == "" {
			t.Fatalf("controlled job = %+v", job)
		}
		blocked, err := store.ClaimDueRecordsControlled(ctx, "work", now, 10, 2, controls)
		if err != nil || len(blocked) != 0 {
			t.Fatalf("concurrency-blocked claim = %+v err=%v", blocked, err)
		}
		checkPermitUpdates(t, ctx, store, now, controls, job)
		recovered := claimAfterExpiry(t, ctx, store, now, controls)
		checkPermitRelease(t, ctx, store, now, controls, recovered)
	})
}

// claimAfterExpiry checks that an extended permit still blocks, and claims once it has expired.
func claimAfterExpiry(t *testing.T, ctx context.Context, store ControlledDurabilityStore, now float64, controls ClaimControls) []Record {
	t.Helper()
	stillBlocked, err := store.ClaimDueRecordsControlled(ctx, "work", now+15, 10, 2, controls)
	if err != nil || len(stillBlocked) != 0 {
		t.Fatalf("renewed permit claim = %+v err=%v", stillBlocked, err)
	}
	recovered, err := store.ClaimDueRecordsControlled(ctx, "work", now+20, 10, 2, controls)
	if err != nil || len(recovered) != 1 {
		t.Fatalf("expired permit claim = %+v err=%v", recovered, err)
	}
	return recovered
}

// checkPermitRelease gives a permit back, so the next job can start.
func checkPermitRelease(t *testing.T, ctx context.Context, store ControlledDurabilityStore, now float64, controls ClaimControls, recovered []Record) {
	t.Helper()
	released, err := store.UpdateClaimPermit(ctx, "work", controls, recovered[0].LeaseToken, now+20, nil)
	if err != nil || !released {
		t.Fatalf("permit release = %v err=%v", released, err)
	}
	next, err := store.ClaimDueRecordsControlled(ctx, "work", now+20, 10, 2, controls)
	if err != nil || len(next) != 1 {
		t.Fatalf("post-release claim = %+v err=%v", next, err)
	}
	noControls, err := store.UpdateClaimPermit(ctx, "work", ClaimControls{}, "anything", now, nil)
	if err != nil || !noControls {
		t.Fatalf("no-controls permit update = %v err=%v", noControls, err)
	}
}

// checkPermitUpdates extends a permit, which only its owner can do.
func checkPermitUpdates(t *testing.T, ctx context.Context, store ControlledDurabilityStore, now float64, controls ClaimControls, job Record) {
	t.Helper()
	stale, err := store.UpdateClaimPermit(ctx, "work", controls, "stale", now, nil)
	if err != nil || stale {
		t.Fatalf("stale permit update = %v err=%v", stale, err)
	}
	extended := now + 20
	updated, err := store.UpdateClaimPermit(ctx, "work", controls, job.LeaseToken, now, &extended)
	if err != nil || !updated {
		t.Fatalf("permit extend = %v err=%v", updated, err)
	}
}

// checkSharedRateLimit checks one rate limit for two kinds of work.
func checkSharedRateLimit(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("controlled rate limit shared across lanes", func(t *testing.T) {
		store := newStore(t)
		now := recordTestNow()
		rateLimit := 1
		controls := ClaimControls{ConcurrencyKey: "rate-group", ConcurrencyLimit: 1, RateLimit: &rateLimit, PeriodSeconds: 10}
		mustPutRecord(t, ctx, store, "work.a", "job", "a", PutRecordOptions{DueAt: &now})
		mustPutRecord(t, ctx, store, "work.b", "job", "b", PutRecordOptions{DueAt: &now})
		claimed := claimBothLanes(t, ctx, store, now, controls)
		job := claimed[0]
		otherKind := "work.b"
		if job.Kind == "work.b" {
			otherKind = "work.a"
		}
		checkRateWindow(t, ctx, store, now, controls, job, otherKind)
	})
}

// checkRateWindow checks that a released permit still counts until the period ends.
func checkRateWindow(t *testing.T, ctx context.Context, store ControlledDurabilityStore, now float64, controls ClaimControls, job Record, otherKind string) {
	t.Helper()
	stale, err := store.UpdateClaimPermit(ctx, job.Kind, controls, "stale", now, nil)
	if err != nil || stale {
		t.Fatalf("stale rate permit update = %v err=%v", stale, err)
	}
	released, err := store.UpdateClaimPermit(ctx, job.Kind, controls, job.LeaseToken, now, nil)
	if err != nil || !released {
		t.Fatalf("rate permit release = %v err=%v", released, err)
	}
	blocked, err := store.ClaimDueRecordsControlled(ctx, otherKind, now+5, 20, 2, controls)
	if err != nil || len(blocked) != 0 {
		t.Fatalf("rate-window claim = %+v err=%v", blocked, err)
	}
	allowed, err := store.ClaimDueRecordsControlled(ctx, otherKind, now+10, 20, 2, controls)
	if err != nil || len(allowed) != 1 {
		t.Fatalf("post-window claim = %+v err=%v", allowed, err)
	}
}

// claimBothLanes claims from both kinds of work at once.
func claimBothLanes(t *testing.T, ctx context.Context, store ControlledDurabilityStore, now float64, controls ClaimControls) []Record {
	t.Helper()
	type claimResult struct {
		records []Record
		err     error
	}
	results := make(chan claimResult, 2)
	var wg sync.WaitGroup
	for _, kind := range []string{"work.a", "work.b"} {
		kind := kind
		wg.Add(1)
		go func() {
			defer wg.Done()
			records, err := store.ClaimDueRecordsControlled(ctx, kind, now, 20, 2, controls)
			results <- claimResult{records: records, err: err}
		}()
	}
	wg.Wait()
	close(results)
	var claimed []Record
	for result := range results {
		if result.err != nil {
			t.Fatalf("controlled race error: %v", result.err)
		}
		claimed = append(claimed, result.records...)
	}
	if len(claimed) != 1 {
		t.Fatalf("rate-limited race claimed %d records, want 1", len(claimed))
	}
	return claimed
}

// checkRateLimitDefaults checks a rate limit alone and the default concurrency.
func checkRateLimitDefaults(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("controlled rate limit without concurrency key and default limit", func(t *testing.T) {
		store := newStore(t)
		now := recordTestNow()
		rateLimit := 2
		controls := ClaimControls{RateLimit: &rateLimit}
		for index := 0; index < 3; index++ {
			mustPutRecord(t, ctx, store, "limited", fmt.Sprintf("job%d", index), "v", PutRecordOptions{DueAt: &now})
		}
		claimed, err := store.ClaimDueRecordsControlled(ctx, "limited", now, 10, 5, controls)
		if err != nil || len(claimed) != 2 {
			t.Fatalf("rate-only claim = %+v err=%v", claimed, err)
		}
		blocked, err := store.ClaimDueRecordsControlled(ctx, "limited", now, 10, 5, controls)
		if err != nil || len(blocked) != 0 {
			t.Fatalf("rate-only second claim = %+v err=%v", blocked, err)
		}
		allowed, err := store.ClaimDueRecordsControlled(ctx, "limited", now+1, 10, 5, controls)
		if err != nil || len(allowed) != 1 {
			t.Fatalf("rate-only post-window claim = %+v err=%v", allowed, err)
		}
		checkDefaultConcurrency(t, ctx, store, now)
	})
}

// checkDefaultConcurrency checks that a key without a limit allows one job.
func checkDefaultConcurrency(t *testing.T, ctx context.Context, store ControlledDurabilityStore, now float64) {
	t.Helper()
	defaultControls := ClaimControls{ConcurrencyKey: "default-group"}
	mustPutRecord(t, ctx, store, "defaults", "a", "a", PutRecordOptions{DueAt: &now})
	mustPutRecord(t, ctx, store, "defaults", "b", "b", PutRecordOptions{DueAt: &now})
	first, err := store.ClaimDueRecordsControlled(ctx, "defaults", now, 10, 2, defaultControls)
	if err != nil || len(first) != 1 {
		t.Fatalf("default concurrency claim = %+v err=%v", first, err)
	}
	second, err := store.ClaimDueRecordsControlled(ctx, "defaults", now, 10, 2, defaultControls)
	if err != nil || len(second) != 0 {
		t.Fatalf("default concurrency second claim = %+v err=%v", second, err)
	}
}

// checkIsolation checks that callers cannot change stored values.
func checkIsolation(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("codec value and pointer isolation", func(t *testing.T) {
		store := newStore(t)
		value := map[string]any{"items": []any{"a"}}
		due := 123.0
		written := mustPutRecord(t, ctx, store, "journal", "detached", value, PutRecordOptions{DueAt: &due})
		value["items"].([]any)[0] = "caller-mutated"
		due = 456.0
		if written.Value.(map[string]any)["items"].([]any)[0] != "a" {
			t.Fatalf("written value shared caller input: %#v", written.Value)
		}
		if written.DueAt == nil || *written.DueAt != 123.0 {
			t.Fatalf("written due_at shared caller pointer: %+v", written.DueAt)
		}
		checkReturnedCopies(t, ctx, store, written)
	})
}

// checkReturnedCopies changes returned records and checks the stored one.
func checkReturnedCopies(t *testing.T, ctx context.Context, store ControlledDurabilityStore, written *Record) {
	t.Helper()
	written.Value.(map[string]any)["items"].([]any)[0] = "written-mutated"
	*written.DueAt = 789.0
	read1, err := store.GetRecord(ctx, "journal", "detached")
	if err != nil || read1 == nil {
		t.Fatalf("GetRecord read1 = %+v err=%v", read1, err)
	}
	if read1.Value.(map[string]any)["items"].([]any)[0] != "a" || read1.DueAt == nil || *read1.DueAt != 123.0 {
		t.Fatalf("stored record changed through returned value: %+v", read1)
	}
	read1.Value.(map[string]any)["items"].([]any)[0] = "read-mutated"
	*read1.DueAt = 555.0
	read2, err := store.GetRecord(ctx, "journal", "detached")
	if err != nil || read2 == nil {
		t.Fatalf("GetRecord read2 = %+v err=%v", read2, err)
	}
	if read2.Value.(map[string]any)["items"].([]any)[0] != "a" || *read2.DueAt != 123.0 {
		t.Fatalf("stored record changed through read value: %+v", read2)
	}
}

// checkValidation checks that bad input is refused.
func checkValidation(t *testing.T, ctx context.Context, newStore recordStoreFactory) {
	t.Helper()
	t.Run("input validation errors", func(t *testing.T) {
		store := newStore(t)
		now := recordTestNow()

		_, err := store.GetRecord(ctx, "Bad", "k")
		requireErrorIs(t, "get bad kind", err, ErrDurabilityKind)
		for _, key := range []string{"", "a\x00b", strings.Repeat("x", maxRecordKeyLength+1)} {
			_, err = store.GetRecord(ctx, "journal", key)
			requireErrorIs(t, "get bad key", err, ErrDurabilityKey)
		}
		_, err = store.PutRecord(ctx, "journal", "", "v", PutRecordOptions{})
		requireErrorIs(t, "put empty key", err, ErrDurabilityKey)
		_, err = store.PutRecord(ctx, "journal", "bad", make(chan int), PutRecordOptions{})
		requireErrorIs(t, "put non-JSON value", err, ErrDurabilityValue)
		_, err = store.PutRecord(ctx, "journal", "bad", math.NaN(), PutRecordOptions{})
		requireErrorIs(t, "put NaN value", err, ErrDurabilityValue)
		_, err = store.PutRecord(ctx, "journal", "huge", strings.Repeat("a", maxRecordValueBytes), PutRecordOptions{})
		requireErrorIs(t, "put oversized value", err, nil)
		if record, getErr := store.GetRecord(ctx, "journal", "bad"); getErr != nil || record != nil {
			t.Fatalf("failed put left record: %+v err=%v", record, getErr)
		}

		versionOne := int64(1)
		versionZero := int64(0)
		_, err = store.PutRecord(ctx, "journal", "opts", "v", PutRecordOptions{IfAbsent: true, ExpectedVersion: &versionOne})
		requireErrorIs(t, "put both conditions", err, nil)
		_, err = store.PutRecord(ctx, "journal", "opts", "v", PutRecordOptions{ExpectedVersion: &versionZero})
		requireErrorIs(t, "put zero expected version", err, nil)
		_, err = store.PutRecord(ctx, "journal", "opts", "v", PutRecordOptions{LeaseToken: "half"})
		requireErrorIs(t, "put half lease", err, nil)
		_, err = store.PutRecord(ctx, "journal", "opts", "v", PutRecordOptions{LeaseExpiresAt: recordFloatPtr(now)})
		requireErrorIs(t, "put lease expiry without token", err, nil)
		for _, badOption := range []PutRecordOptions{
			{DueAt: recordFloatPtr(math.NaN())},
			{DueAt: recordFloatPtr(math.Inf(1))},
			{ExpiresAt: recordFloatPtr(math.NaN())},
			{LeaseToken: "tok", LeaseExpiresAt: recordFloatPtr(math.Inf(-1))},
		} {
			_, err = store.PutRecord(ctx, "journal", "opts", "v", badOption)
			requireErrorIs(t, fmt.Sprintf("put bad time option %+v", badOption), err, nil)
		}

		for _, badList := range []struct {
			name   string
			prefix string
			limit  int
			cursor string
			target error
		}{
			{"bad kind", "", 10, "", ErrDurabilityKind},
			{"zero limit", "", 0, "", ErrDurabilityLimit},
			{"large limit", "", maxRecordLimit + 1, "", ErrDurabilityLimit},
			{"prefix NUL", "a\x00b", 10, "", ErrDurabilityKey},
			{"long prefix", strings.Repeat("p", maxRecordKeyLength+1), 10, "", ErrDurabilityKey},
			{"cursor NUL", "", 10, "c\x00", ErrDurabilityKey},
			{"long cursor", "", 10, strings.Repeat("c", maxRecordKeyLength+1), ErrDurabilityKey},
		} {
			kind := "journal"
			if badList.name == "bad kind" {
				kind = "Bad"
			}
			_, err = store.ListRecords(ctx, kind, badList.prefix, badList.limit, badList.cursor)
			requireErrorIs(t, "list "+badList.name, err, badList.target)
		}

		_, err = store.DeleteRecord(ctx, "Bad", "k", nil)
		requireErrorIs(t, "delete bad kind", err, ErrDurabilityKind)
		_, err = store.DeleteRecord(ctx, "journal", "", nil)
		requireErrorIs(t, "delete empty key", err, ErrDurabilityKey)
		_, err = store.DeleteRecord(ctx, "journal", "k", &versionZero)
		requireErrorIs(t, "delete zero expected version", err, nil)

		for _, badClaim := range []struct {
			name         string
			kind         string
			now          float64
			leaseSeconds float64
			limit        int
			target       error
		}{
			{"bad kind", "Bad", now, 1, 1, ErrDurabilityKind},
			{"NaN now", "task", math.NaN(), 1, 1, nil},
			{"Inf now", "task", math.Inf(1), 1, 1, nil},
			{"zero lease", "task", now, 0, 1, nil},
			{"negative lease", "task", now, -1, 1, nil},
			{"NaN lease", "task", now, math.NaN(), 1, nil},
			{"zero limit", "task", now, 1, 0, ErrDurabilityLimit},
			{"large limit", "task", now, 1, maxRecordLimit + 1, ErrDurabilityLimit},
		} {
			_, err = store.ClaimDueRecords(ctx, badClaim.kind, badClaim.now, badClaim.leaseSeconds, badClaim.limit)
			requireErrorIs(t, "claim "+badClaim.name, err, badClaim.target)
		}

		_, err = store.RenewRecordLease(ctx, "Bad", "k", "tok", now, 1)
		requireErrorIs(t, "renew bad kind", err, ErrDurabilityKind)
		_, err = store.RenewRecordLease(ctx, "task", "", "tok", now, 1)
		requireErrorIs(t, "renew empty key", err, ErrDurabilityKey)
		_, err = store.RenewRecordLease(ctx, "task", "k", "", now, 1)
		requireErrorIs(t, "renew empty token", err, nil)
		_, err = store.RenewRecordLease(ctx, "task", "k", "tok", math.NaN(), 1)
		requireErrorIs(t, "renew NaN now", err, nil)
		_, err = store.RenewRecordLease(ctx, "task", "k", "tok", now, 0)
		requireErrorIs(t, "renew zero lease", err, nil)

		_, err = store.PurgeExpiredRecords(ctx, math.NaN(), 1)
		requireErrorIs(t, "purge NaN now", err, nil)
		_, err = store.PurgeExpiredRecords(ctx, now, 0)
		requireErrorIs(t, "purge zero limit", err, ErrDurabilityLimit)

		_, err = store.ClaimDueRecordsControlled(ctx, "Bad", now, 1, 1, ClaimControls{})
		requireErrorIs(t, "controlled bad kind", err, ErrDurabilityKind)
		_, err = store.ClaimDueRecordsControlled(ctx, "task", now, 0, 1, ClaimControls{})
		requireErrorIs(t, "controlled zero lease", err, nil)
		_, err = store.ClaimDueRecordsControlled(ctx, "task", now, 1, 0, ClaimControls{})
		requireErrorIs(t, "controlled zero limit", err, ErrDurabilityLimit)
		for _, badControls := range []struct {
			name     string
			controls ClaimControls
			target   error
		}{
			{"blank key", ClaimControls{ConcurrencyKey: "   "}, nil},
			{"limit without key", ClaimControls{ConcurrencyLimit: 2}, nil},
			{"large concurrency", ClaimControls{ConcurrencyKey: "g", ConcurrencyLimit: maxRecordLimit + 1}, ErrDurabilityLimit},
			{"zero rate", ClaimControls{RateLimit: func() *int { zero := 0; return &zero }()}, ErrDurabilityLimit},
			{"negative period", ClaimControls{PeriodSeconds: -1}, nil},
			{"NaN period", ClaimControls{PeriodSeconds: math.NaN()}, nil},
		} {
			_, err = store.ClaimDueRecordsControlled(ctx, "task", now, 1, 1, badControls.controls)
			requireErrorIs(t, "controlled "+badControls.name, err, badControls.target)
		}
		_, err = store.UpdateClaimPermit(ctx, "task", ClaimControls{ConcurrencyLimit: 2}, "tok", now, nil)
		requireErrorIs(t, "update permit bad controls", err, nil)
		_, err = store.UpdateClaimPermit(ctx, "task", ClaimControls{ConcurrencyKey: "   "}, "tok", now, nil)
		requireErrorIs(t, "update permit blank key", err, nil)
	})
}

// Ensure sort import is used by tests that inspect unordered slices in backend-specific files.
var _ = sort.Strings
