// Package assets tests memory and filesystem asset stores, quotas, path-traversal protection, and leases.
package assets

import (
	"context"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time assertions that both backends satisfy contract.AssetStore.
var (
	_ contract.AssetStore = (*MemoryAssetStore)(nil)
	_ contract.AssetStore = (*FilesystemAssetStore)(nil)
)

// TestMemoryAssetStoreQuotasAndLeases verifies limits, overwrite accounting, traversal guards, and leases.
func TestMemoryAssetStoreQuotasAndLeases(t *testing.T) {
	store := NewMemoryAssetStore(Config{MaxAssetBytes: 10, MaxTotalBytes: 15})
	runAssetStoreSuite(t, store)

	ctx := context.Background()
	assertTransientLeaseDeletion(t, ctx, store, store.MarkTransient)
	assertPersistentLeaseSurvival(t, ctx, store)
}

// TestFilesystemAssetStorePersistenceAndGuards verifies disk persistence, quota recovery, and traversal rejection.
func TestFilesystemAssetStorePersistenceAndGuards(t *testing.T) {
	root := t.TempDir()
	fs, err := NewFilesystemAssetStore(root, Config{MaxAssetBytes: 10, MaxTotalBytes: 15})
	if err != nil {
		t.Fatalf("NewFilesystemAssetStore: %v", err)
	}
	runAssetStoreSuite(t, fs)

	ctx := context.Background()
	if _, err := fs.Put(ctx, contract.AssetPutRequest{ID: "keep-1", MimeType: "application/octet-stream", Data: []byte("0123456789")}); err != nil {
		t.Fatalf("Put keep-1: %v", err)
	}
	reopened, err := NewFilesystemAssetStore(root, Config{MaxAssetBytes: 10, MaxTotalBytes: 15})
	if err != nil {
		t.Fatalf("reopen NewFilesystemAssetStore: %v", err)
	}
	if _, err := reopened.Put(ctx, contract.AssetPutRequest{ID: "over-1", Data: []byte("123456")}); err == nil {
		t.Fatalf("expected reopened quota check to reject exceeding total limit")
	}
	got, err := reopened.Get(ctx, "keep-1")
	if err != nil || got == nil || string(got.Data) != "0123456789" {
		t.Fatalf("unexpected reopened asset: %+v err=%v", got, err)
	}
	// Clean keep-1 so lease regression assets fit comfortably inside the 15-byte quota.
	if err := reopened.Delete(ctx, "keep-1"); err != nil {
		t.Fatalf("Delete keep-1: %v", err)
	}
	assertTransientLeaseDeletion(t, ctx, reopened, reopened.MarkTransient)
	assertPersistentLeaseSurvival(t, ctx, reopened)
}

// assertTransientLeaseDeletion verifies transient assets (both Put and MarkTransient) are deleted on final lease release.
func assertTransientLeaseDeletion(t *testing.T, ctx context.Context, s statURLStore, markTransient func(string) error) {
	t.Helper()
	assertMultiLeaseTransientDelete(t, ctx, s)
	assertMarkedTransientDelete(t, ctx, s, markTransient)
}

// assertMultiLeaseTransientDelete checks a Put(Transient: true) asset survives partial release and deletes on final release.
func assertMultiLeaseTransientDelete(t *testing.T, ctx context.Context, s statURLStore) {
	t.Helper()
	rec, err := s.Put(ctx, contract.AssetPutRequest{ID: "tmp-1", MimeType: "text/plain", Data: []byte("abc"), Transient: true})
	if err != nil {
		t.Fatalf("Put tmp-1: %v", err)
	}
	if err := s.BindLease(ctx, rec.ID, "lease-a"); err != nil {
		t.Fatalf("BindLease lease-a: %v", err)
	}
	if err := s.BindLease(ctx, rec.ID, "lease-b"); err != nil {
		t.Fatalf("BindLease lease-b: %v", err)
	}
	if err := s.ReleaseLease(ctx, "lease-a"); err != nil {
		t.Fatalf("ReleaseLease lease-a: %v", err)
	}
	// Asset must stay readable while another active lease still holds a reference.
	if got, _ := s.Get(ctx, rec.ID); got == nil {
		t.Fatalf("expected transient asset retained while lease-b remains active")
	}
	if err := s.ReleaseLease(ctx, "lease-b"); err != nil {
		t.Fatalf("ReleaseLease lease-b: %v", err)
	}
	if got, _ := s.Get(ctx, rec.ID); got != nil {
		t.Fatalf("expected transient asset deleted once last lease released")
	}
}

// assertMarkedTransientDelete verifies MarkTransient flips an existing asset to be deleted on lease release.
func assertMarkedTransientDelete(t *testing.T, ctx context.Context, s statURLStore, markTransient func(string) error) {
	t.Helper()
	marked, err := s.Put(ctx, contract.AssetPutRequest{ID: "tmp-2", MimeType: "text/plain", Data: []byte("xyz")})
	if err != nil {
		t.Fatalf("Put tmp-2: %v", err)
	}
	if err := markTransient(marked.ID); err != nil {
		t.Fatalf("MarkTransient tmp-2: %v", err)
	}
	if err := s.BindLease(ctx, marked.ID, "lease-m"); err != nil {
		t.Fatalf("BindLease lease-m: %v", err)
	}
	if err := s.ReleaseLease(ctx, "lease-m"); err != nil {
		t.Fatalf("ReleaseLease lease-m: %v", err)
	}
	if got, _ := s.Get(ctx, marked.ID); got != nil {
		t.Fatalf("expected marked transient asset deleted once last lease released")
	}
}

// assertPersistentLeaseSurvival verifies non-transient uploaded session assets survive BindLease -> ReleaseLease.
func assertPersistentLeaseSurvival(t *testing.T, ctx context.Context, s statURLStore) {
	t.Helper()
	rec, err := s.Put(ctx, contract.AssetPutRequest{ID: "perm-1", SessionID: "sess-1", MimeType: "text/plain", Data: []byte("keep")})
	if err != nil {
		t.Fatalf("Put perm-1: %v", err)
	}
	if err := s.BindLease(ctx, rec.ID, "turn-1"); err != nil {
		t.Fatalf("BindLease turn-1: %v", err)
	}
	if err := s.ReleaseLease(ctx, "turn-1"); err != nil {
		t.Fatalf("ReleaseLease turn-1: %v", err)
	}
	// Persistent user-uploaded asset must remain readable after its turn lease finishes.
	got, err := s.Get(ctx, rec.ID)
	if err != nil || got == nil || string(got.Data) != "keep" || got.Transient {
		t.Fatalf("expected persistent asset retained after ReleaseLease, got %+v err=%v", got, err)
	}
}

// runAssetStoreSuite tests CRUD, quotas, overwrites, and path-traversal rejection.
func runAssetStoreSuite(t *testing.T, s contract.AssetStore) {
	t.Helper()
	ctx := context.Background()
	for _, bad := range []string{"../escape", "a/b", `a\b`, "..", "."} {
		if _, err := s.Put(ctx, contract.AssetPutRequest{ID: bad, Data: []byte("x")}); err == nil {
			t.Fatalf("expected traversal rejection for ID %q", bad)
		}
	}
	if _, err := s.Put(ctx, contract.AssetPutRequest{ID: "too-big", Data: []byte("0123456789A")}); err == nil {
		t.Fatalf("expected per-asset byte limit error")
	}
	if _, err := s.Put(ctx, contract.AssetPutRequest{ID: "a1", MimeType: "text/plain", Data: []byte("1234567890")}); err != nil {
		t.Fatalf("Put a1: %v", err)
	}
	// Overwriting a1 with the same length must succeed without double-counting quota.
	if _, err := s.Put(ctx, contract.AssetPutRequest{ID: "a1", MimeType: "text/plain", Data: []byte("abcdefghij")}); err != nil {
		t.Fatalf("Overwrite a1: %v", err)
	}
	if _, err := s.Put(ctx, contract.AssetPutRequest{ID: "a2", Data: []byte("123456")}); err == nil {
		t.Fatalf("expected total quota error")
	}
	if err := s.Delete(ctx, "a1"); err != nil {
		t.Fatalf("Delete a1: %v", err)
	}
	if got, _ := s.Get(ctx, "a1"); got != nil {
		t.Fatalf("expected a1 deleted")
	}
}
