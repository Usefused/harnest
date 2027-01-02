// File session_lease_test.go verifies the SessionLease protocol and the
// server-state / application-data mutation surfaces.
package contract

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// leaseTestStore is a minimal in-memory SessionStore with conditional CAS semantics.
type leaseTestStore struct {
	mu       sync.Mutex
	sessions map[string]*SessionRecord
}

func newLeaseTestStore() *leaseTestStore {
	return &leaseTestStore{sessions: make(map[string]*SessionRecord)}
}

func (s *leaseTestStore) GetSession(_ context.Context, sessionID string) (*SessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.sessions[sessionID]
	if !ok {
		return nil, nil
	}
	cp := *rec
	return &cp, nil
}

func (s *leaseTestStore) PutSession(_ context.Context, rec *SessionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *rec
	s.sessions[rec.ID] = &cp
	return nil
}

func (s *leaseTestStore) DeleteSession(_ context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, sessionID)
	return nil
}

func (s *leaseTestStore) ListSessions(_ context.Context, userID string) ([]*SessionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*SessionRecord
	for _, rec := range s.sessions {
		if userID == "" || rec.UserID == userID {
			cp := *rec
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (s *leaseTestStore) GetJournal(_ context.Context, _, _ string) (any, bool, error) {
	return nil, false, nil
}

func (s *leaseTestStore) PutJournal(_ context.Context, _, _ string, _ any) error { return nil }

func (s *leaseTestStore) CompareAndSwapSession(_ context.Context, expected, next *SessionRecord) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.sessions[next.ID]
	if (current == nil) != (expected == nil) {
		return false, nil
	}
	if current != nil && (!current.UpdatedAt.Equal(expected.UpdatedAt) || !current.CreatedAt.Equal(expected.CreatedAt)) {
		return false, nil
	}
	now := time.Now().UTC()
	cp := *next
	cp.UpdatedAt = now
	if current == nil {
		cp.CreatedAt = now
	} else {
		cp.CreatedAt = current.CreatedAt
	}
	s.sessions[next.ID] = &cp
	return true, nil
}

// TestAcquireSessionLeaseOwnership verifies acquire rejects missing and foreign sessions.
func TestAcquireSessionLeaseOwnership(t *testing.T) {
	ctx := context.Background()
	st := newLeaseTestStore()
	if _, err := AcquireSessionLease(ctx, st, "missing", "u1"); err == nil {
		t.Fatalf("expected error for missing session")
	}
	now := time.Now().UTC()
	_ = st.PutSession(ctx, &SessionRecord{ID: "s1", UserID: "u1", CreatedAt: now, UpdatedAt: now, State: map[string]any{"k": "v"}})
	if _, err := AcquireSessionLease(ctx, st, "s1", "u2"); err == nil {
		t.Fatalf("expected ownership error for foreign user")
	}
	lease, err := AcquireSessionLease(ctx, st, "s1", "u1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if rec := lease.Record(); rec == nil || rec.ID != "s1" || rec.State["k"] != "v" {
		t.Fatalf("unexpected lease record: %+v", rec)
	}
}

// TestSessionLeaseStateMutations verifies patch/replace state and snapshot detachment.
func TestSessionLeaseStateMutations(t *testing.T) {
	ctx := context.Background()
	st := newLeaseTestStore()
	now := time.Now().UTC()
	_ = st.PutSession(ctx, &SessionRecord{ID: "s1", UserID: "u1", CreatedAt: now, UpdatedAt: now, State: map[string]any{"a": 1}})
	lease, err := AcquireSessionLease(ctx, st, "s1", "u1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}

	rec, err := lease.PatchState(ctx, map[string]any{"b": 2})
	if err != nil || rec.State["a"] != 1 || rec.State["b"] != 2 {
		t.Fatalf("PatchState = (%+v, %v)", rec, err)
	}
	rec, err = lease.ReplaceState(ctx, map[string]any{"c": 3})
	if err != nil || rec.State["a"] != nil || rec.State["c"] != 3 {
		t.Fatalf("ReplaceState = (%+v, %v)", rec, err)
	}
	// Mutating the returned snapshot must not affect the stored record.
	rec.State["mutated"] = true
	if got := lease.Record(); got.State["mutated"] != nil {
		t.Fatalf("expected detached snapshot, got %+v", got.State)
	}
}

// seedLeaseStateStore builds a store with protected and server state seeded for lease tests.
func seedLeaseStateStore(t *testing.T) (context.Context, *leaseTestStore, *StoreSessionLease) {
	t.Helper()
	ctx := context.Background()
	st := newLeaseTestStore()
	now := time.Now().UTC()
	_ = st.PutSession(ctx, &SessionRecord{
		ID: "s1", UserID: "u1", CreatedAt: now, UpdatedAt: now,
		State:       map[string]any{"public": "old", "_harnest_internal": "keep", "secret_exact": "keep2", "priv_meta": "keep3"},
		ServerState: map[string]any{"server": "old"},
	})
	lease, err := AcquireSessionLease(ctx, st, "s1", "u1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	lease.WithProtectedState([]string{"secret_exact"}, []string{"priv_"})
	return ctx, st, lease
}

// assertReplaceApplicationData verifies public data replacement preserves protected keys and server_state.
func assertReplaceApplicationData(t *testing.T, ctx context.Context, lease *StoreSessionLease) {
	t.Helper()
	rec, err := lease.ReplaceApplicationData(ctx, map[string]any{"public": "new", "_harnest_internal": "overwrite", "secret_exact": "overwrite"})
	if err != nil {
		t.Fatalf("ReplaceApplicationData: %v", err)
	}
	if rec.State["public"] != "new" {
		t.Fatalf("expected public data replaced, got %+v", rec.State)
	}
	if rec.State["_harnest_internal"] != "keep" || rec.State["secret_exact"] != "keep2" || rec.State["priv_meta"] != "keep3" {
		t.Fatalf("expected protected keys preserved, got %+v", rec.State)
	}
	if rec.ServerState["server"] != "old" {
		t.Fatalf("expected server_state untouched, got %+v", rec.ServerState)
	}
}

// assertPatchServerState verifies PatchServerState merges server state without touching public state.
func assertPatchServerState(t *testing.T, ctx context.Context, lease *StoreSessionLease) {
	t.Helper()
	rec, err := lease.PatchServerState(ctx, map[string]any{"extra": "v"})
	if err != nil || rec.ServerState["server"] != "old" || rec.ServerState["extra"] != "v" {
		t.Fatalf("PatchServerState = (%+v, %v)", rec, err)
	}
	if rec.State["public"] != "new" {
		t.Fatalf("expected public state untouched by PatchServerState, got %+v", rec.State)
	}
}

// assertReplaceServerState verifies ReplaceServerState replaces server state without touching public state.
func assertReplaceServerState(t *testing.T, ctx context.Context, lease *StoreSessionLease) {
	t.Helper()
	rec, err := lease.ReplaceServerState(ctx, map[string]any{"only": "this"})
	if err != nil || rec.ServerState["server"] != nil || rec.ServerState["only"] != "this" {
		t.Fatalf("ReplaceServerState = (%+v, %v)", rec, err)
	}
	if rec.State["public"] != "new" {
		t.Fatalf("expected public state untouched by ReplaceServerState, got %+v", rec.State)
	}
}

// TestSessionLeaseServerStateAndApplicationData verifies server_state isolation and protected-key preservation.
func TestSessionLeaseServerStateAndApplicationData(t *testing.T) {
	ctx, _, lease := seedLeaseStateStore(t)
	assertReplaceApplicationData(t, ctx, lease)
	assertPatchServerState(t, ctx, lease)
	assertReplaceServerState(t, ctx, lease)
}

// TestSessionLeaseProtectedPrefixAlways applies even when no extra protection is configured.
func TestSessionLeaseProtectedPrefixAlways(t *testing.T) {
	ctx := context.Background()
	st := newLeaseTestStore()
	now := time.Now().UTC()
	_ = st.PutSession(ctx, &SessionRecord{ID: "s1", UserID: "u1", CreatedAt: now, UpdatedAt: now, State: map[string]any{"_harnest_secret": "x", "public": 1}})
	lease, err := AcquireSessionLease(ctx, st, "s1", "u1")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	rec, err := lease.ReplaceApplicationData(ctx, map[string]any{"public": 2})
	if err != nil {
		t.Fatalf("ReplaceApplicationData: %v", err)
	}
	if rec.State["_harnest_secret"] != "x" {
		t.Fatalf("expected mandatory protected prefix preserved, got %+v", rec.State)
	}
	if strings.TrimSpace(rec.ID) != "s1" {
		t.Fatalf("unexpected record id %q", rec.ID)
	}
}
