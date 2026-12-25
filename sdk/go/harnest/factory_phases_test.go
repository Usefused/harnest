// File factory_phases_test.go verifies registry factory-phase registration, ordering,
// typed wiring into resource slots, and failure behavior.
package harnest_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/usefused/harnest/sdk/go/harnest"
)

// factorySessionStore is a minimal SessionStore stub for factory-phase tests.
type factorySessionStore struct{}

func (factorySessionStore) GetSession(context.Context, string) (*harnest.SessionRecord, error) {
	return nil, nil
}
func (factorySessionStore) PutSession(context.Context, *harnest.SessionRecord) error { return nil }
func (factorySessionStore) DeleteSession(context.Context, string) error              { return nil }
func (factorySessionStore) ListSessions(context.Context, string) ([]*harnest.SessionRecord, error) {
	return nil, nil
}
func (factorySessionStore) GetJournal(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}
func (factorySessionStore) PutJournal(context.Context, string, string, any) error { return nil }

// factoryResource is a minimal ManagedResource stub.
type factoryResource struct{ started, closed bool }

func (r *factoryResource) Start(context.Context) error { r.started = true; return nil }
func (r *factoryResource) Close(context.Context) error { r.closed = true; return nil }

// TestFactoryPhaseRegistrationValidation verifies phase validation and nil guards.
func TestFactoryPhaseRegistrationValidation(t *testing.T) {
	reg := harnest.NewRegistry()
	fn := func(context.Context, *harnest.Registry) (any, error) { return nil, nil }
	if err := reg.RegisterFactory("bogus", fn); err == nil {
		t.Fatalf("expected unknown phase rejection")
	}
	if err := reg.RegisterFactory(harnest.PhaseSessionStore, nil); err == nil {
		t.Fatalf("expected nil factory rejection")
	}
	// framework_extension is intentionally absent from the native Go factory phases.
	if harnest.IsFactoryPhase("framework_extension") {
		t.Fatalf("framework_extension must not be a Go factory phase")
	}
	for _, phase := range []string{
		harnest.PhaseSessionStore, harnest.PhaseAssetStore, harnest.PhaseCredentialProvider,
		harnest.PhaseHTTPRoutes, harnest.PhaseOutputPolicy, harnest.PhaseTelemetryExporter,
		harnest.PhaseResource, harnest.PhaseCustomStore, harnest.PhaseMemoryStore,
		harnest.PhaseDurabilityStore, harnest.PhaseDurabilityCodec, harnest.PhaseSkillSource,
	} {
		if !harnest.IsFactoryPhase(phase) {
			t.Fatalf("expected %q to be a factory phase", phase)
		}
	}
}

// TestFactoryPhaseDispatchOrderAndWiring verifies ordering, results, and session store wiring.
func TestFactoryPhaseDispatchOrderAndWiring(t *testing.T) {
	ctx := context.Background()
	reg := harnest.NewRegistry()
	var order []string
	if err := reg.RegisterFactory(harnest.PhaseSessionStore, func(context.Context, *harnest.Registry) (any, error) {
		order = append(order, "late")
		return factorySessionStore{}, nil
	}, harnest.WithOrder(10)); err != nil {
		t.Fatalf("register late: %v", err)
	}
	if err := reg.RegisterFactory(harnest.PhaseSessionStore, func(context.Context, *harnest.Registry) (any, error) {
		order = append(order, "early")
		return factorySessionStore{}, nil
	}, harnest.WithOrder(-1)); err != nil {
		t.Fatalf("register early: %v", err)
	}
	if reg.FactoryCount(harnest.PhaseSessionStore) != 2 {
		t.Fatalf("FactoryCount = %d, want 2", reg.FactoryCount(harnest.PhaseSessionStore))
	}
	if phases := reg.FactoryPhases(); !reflect.DeepEqual(phases, []string{harnest.PhaseSessionStore}) {
		t.Fatalf("FactoryPhases = %v", phases)
	}
	results, err := reg.RunFactoryPhase(ctx, harnest.PhaseSessionStore)
	if err != nil {
		t.Fatalf("RunFactoryPhase: %v", err)
	}
	if !reflect.DeepEqual(order, []string{"early", "late"}) {
		t.Fatalf("factory order = %v, want [early late]", order)
	}
	if len(results) != 2 {
		t.Fatalf("results count = %d, want 2", len(results))
	}
	manifest, err := reg.BuildManifest(nil)
	if err != nil {
		t.Fatalf("BuildManifest: %v", err)
	}
	if !manifest.Capabilities.SessionStore {
		t.Fatalf("expected session store slot wired by factory")
	}
}

// TestFactoryPhasesWireNamedAndValueResources verifies named and value-typed factory results.
func TestFactoryPhasesWireNamedAndValueResources(t *testing.T) {
	ctx := context.Background()
	reg := harnest.NewRegistry()
	resource := &factoryResource{}
	if err := reg.RegisterFactory(harnest.PhaseResource, func(context.Context, *harnest.Registry) (any, error) {
		return harnest.NamedFactoryValue{Name: "cache", Value: resource}, nil
	}); err != nil {
		t.Fatalf("register resource: %v", err)
	}
	if err := reg.RegisterFactory(harnest.PhaseCustomStore, func(context.Context, *harnest.Registry) (any, error) {
		return harnest.NamedFactoryValue{Name: "kv", Value: harnest.CustomStoreFunc(func(context.Context, string, map[string]any) (any, error) {
			return "ok", nil
		})}, nil
	}); err != nil {
		t.Fatalf("register custom store: %v", err)
	}
	if err := reg.RegisterFactory(harnest.PhaseHTTPRoutes, func(context.Context, *harnest.Registry) (any, error) {
		return harnest.NamedFactoryValue{Name: "GET /healthz", Value: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}, nil
	}); err != nil {
		t.Fatalf("register http route: %v", err)
	}
	if err := reg.RegisterFactory(harnest.PhaseOutputPolicy, func(context.Context, *harnest.Registry) (any, error) {
		return harnest.OutputPolicy{}, nil
	}); err != nil {
		t.Fatalf("register output policy: %v", err)
	}
	if err := reg.RegisterFactory(harnest.PhaseCredentialProvider, func(context.Context, *harnest.Registry) (any, error) {
		return harnest.CredentialProviderFunc(func(context.Context, string, []string, harnest.AuthPrincipal) (string, error) {
			return "token", nil
		}), nil
	}); err != nil {
		t.Fatalf("register credential provider: %v", err)
	}
	if err := reg.RunAllFactoryPhases(ctx); err != nil {
		t.Fatalf("RunAllFactoryPhases: %v", err)
	}
	manifest, err := reg.BuildManifest(nil)
	if err != nil {
		t.Fatalf("BuildManifest: %v", err)
	}
	caps := manifest.Capabilities
	if !reflect.DeepEqual(caps.CustomStores, []string{"kv"}) {
		t.Fatalf("CustomStores = %v, want [kv]", caps.CustomStores)
	}
	if !reflect.DeepEqual(caps.Resources, []string{"cache"}) {
		t.Fatalf("Resources = %v, want [cache]", caps.Resources)
	}
	if !reflect.DeepEqual(caps.HTTPRoutes, []string{"GET /healthz"}) {
		t.Fatalf("HTTPRoutes = %v, want [GET /healthz]", caps.HTTPRoutes)
	}
	if !caps.CredentialProvider {
		t.Fatalf("expected credential provider wired")
	}
}

// TestFactoryPhaseFailures verifies error propagation and type mismatch reporting.
func TestFactoryPhaseFailures(t *testing.T) {
	ctx := context.Background()
	reg := harnest.NewRegistry()
	sentinel := errors.New("boom")
	_ = reg.RegisterFactory(harnest.PhaseMemoryStore, func(context.Context, *harnest.Registry) (any, error) {
		return nil, sentinel
	})
	if _, err := reg.RunFactoryPhase(ctx, harnest.PhaseMemoryStore); !errors.Is(err, sentinel) {
		t.Fatalf("expected wrapped sentinel error, got %v", err)
	}

	bad := harnest.NewRegistry()
	_ = bad.RegisterFactory(harnest.PhaseSessionStore, func(context.Context, *harnest.Registry) (any, error) {
		return "not a session store", nil
	})
	if _, err := bad.RunFactoryPhase(ctx, harnest.PhaseSessionStore); err == nil {
		t.Fatalf("expected type mismatch error")
	}
	if _, err := bad.RunFactoryPhase(ctx, "bogus"); err == nil {
		t.Fatalf("expected unknown phase error from RunFactoryPhase")
	}
	// A nil factory result is allowed and leaves slots untouched.
	empty := harnest.NewRegistry()
	_ = empty.RegisterFactory(harnest.PhaseAssetStore, func(context.Context, *harnest.Registry) (any, error) { return nil, nil })
	if _, err := empty.RunFactoryPhase(ctx, harnest.PhaseAssetStore); err != nil {
		t.Fatalf("nil factory result should be allowed: %v", err)
	}
}
