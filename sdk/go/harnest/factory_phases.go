// File factory_phases.go implements the compile/serve-time resource factory phases
// that Python exposes through @lifecycle.<factory_phase> decorators. Go callers
// register a FactoryFunc per phase; RunFactoryPhase executes factories in order and
// wires their typed results into the matching Registry resource slot.
package harnest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// Factory phase names matching Python's lifecycle _FACTORY_PHASES.
// framework_extension remains an intentional drop: the native loop has no foreign framework.
const (
	// PhaseSessionStore supplies a SessionStore resource.
	PhaseSessionStore = "session_store"
	// PhaseAssetStore supplies an AssetStore resource.
	PhaseAssetStore = "asset_store"
	// PhaseCredentialProvider supplies a credential provider function.
	PhaseCredentialProvider = "credential_provider"
	// PhaseHTTPRoutes supplies named custom HTTP routes.
	PhaseHTTPRoutes = "http_routes"
	// PhaseOutputPolicy supplies an OutputPolicy.
	PhaseOutputPolicy = "output_policy"
	// PhaseTelemetryExporter supplies a SpanExporter.
	PhaseTelemetryExporter = "telemetry_exporter"
	// PhaseResource supplies named ManagedResources.
	PhaseResource = "resource"
	// PhaseCustomStore supplies named CustomStores.
	PhaseCustomStore = "custom_store"
	// PhaseMemoryStore supplies a MemoryStore.
	PhaseMemoryStore = "memory_store"
	// PhaseDurabilityStore supplies a DurabilityStore.
	PhaseDurabilityStore = "durability_store"
	// PhaseDurabilityCodec supplies a DurabilityCodec.
	PhaseDurabilityCodec = "durability_codec"
	// PhaseSkillSource supplies named SkillSources.
	PhaseSkillSource = "skill_source"
)

// factoryPhaseNames lists every supported factory phase in deterministic order.
var factoryPhaseNames = []string{
	PhaseSessionStore,
	PhaseAssetStore,
	PhaseCredentialProvider,
	PhaseHTTPRoutes,
	PhaseOutputPolicy,
	PhaseTelemetryExporter,
	PhaseResource,
	PhaseCustomStore,
	PhaseMemoryStore,
	PhaseDurabilityStore,
	PhaseDurabilityCodec,
	PhaseSkillSource,
}

// IsFactoryPhase reports whether phase names a supported resource factory phase.
func IsFactoryPhase(phase string) bool {
	for _, candidate := range factoryPhaseNames {
		if candidate == phase {
			return true
		}
	}
	return false
}

// FactoryFunc builds one runtime resource during a factory phase dispatch.
// Returning a nil value is allowed and leaves the registry slot untouched.
type FactoryFunc func(ctx context.Context, r *Registry) (any, error)

// NamedFactoryValue carries the name required by named factory phases
// (custom_store, resource, http_routes).
type NamedFactoryValue struct {
	Name  string
	Value any
}

// RegisterFactory adds fn to phase's ordered factory list on r.
// It rejects unknown phases and nil functions so typos fail at registration time.
func (r *Registry) RegisterFactory(phase string, fn FactoryFunc, opts ...HookOption) error {
	if r == nil {
		return errors.New("registry is nil")
	}
	if !IsFactoryPhase(phase) {
		return fmt.Errorf("unsupported lifecycle factory phase %q", phase)
	}
	if fn == nil {
		return errors.New("factory function is nil")
	}
	var cfg hookConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextSeq++
	r.factories[phase] = append(r.factories[phase], registeredFactory{order: cfg.order, seq: r.nextSeq, fn: fn})
	return nil
}

// RegisterFactory adds a factory phase listener to DefaultRegistry.
func RegisterFactory(phase string, fn FactoryFunc, opts ...HookOption) error {
	return DefaultRegistry().RegisterFactory(phase, fn, opts...)
}

// FactoryCount returns how many factories are registered for phase.
func (r *Registry) FactoryCount(phase string) int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.factories[phase])
}

// FactoryPhases returns the sorted phases that currently have registered factories.
func (r *Registry) FactoryPhases() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	phases := make([]string, 0, len(r.factories))
	for phase, list := range r.factories {
		if len(list) > 0 {
			phases = append(phases, phase)
		}
	}
	sort.Strings(phases)
	return phases
}

// RunFactoryPhase executes every factory registered for phase in ascending order and
// wires each typed result into the matching Registry slot. It returns the raw results.
func (r *Registry) RunFactoryPhase(ctx context.Context, phase string) ([]any, error) {
	if r == nil {
		return nil, errors.New("registry is nil")
	}
	if !IsFactoryPhase(phase) {
		return nil, fmt.Errorf("unsupported lifecycle factory phase %q", phase)
	}
	factories := r.orderedFactories(phase)
	if len(factories) == 0 {
		return nil, nil
	}
	results := make([]any, 0, len(factories))
	for _, factory := range factories {
		value, err := factory.fn(ctx, r)
		if err != nil {
			return results, fmt.Errorf("runtime resource factory %s failed: %w", phase, err)
		}
		if err := r.applyFactoryResult(phase, value); err != nil {
			return results, err
		}
		results = append(results, value)
	}
	return results, nil
}

// RunAllFactoryPhases runs every phase that has registered factories in sorted phase order.
func (r *Registry) RunAllFactoryPhases(ctx context.Context) error {
	for _, phase := range r.FactoryPhases() {
		if _, err := r.RunFactoryPhase(ctx, phase); err != nil {
			return err
		}
	}
	return nil
}

// orderedFactories returns a snapshot of phase's factories sorted by order then registration sequence.
func (r *Registry) orderedFactories(phase string) []registeredFactory {
	r.mu.RLock()
	raw := r.factories[phase]
	if len(raw) == 0 {
		r.mu.RUnlock()
		return nil
	}
	cp := append([]registeredFactory(nil), raw...)
	r.mu.RUnlock()
	sort.SliceStable(cp, func(i, j int) bool {
		if cp[i].order != cp[j].order {
			return cp[i].order < cp[j].order
		}
		return cp[i].seq < cp[j].seq
	})
	return cp
}

// applyFactoryResult validates the phase's expected result type and stores it in the matching slot.
func (r *Registry) applyFactoryResult(phase string, value any) error {
	if value == nil {
		return nil
	}
	switch phase {
	case PhaseSessionStore:
		store, ok := value.(SessionStore)
		if !ok {
			return factoryResultTypeError(phase, value, "SessionStore")
		}
		r.RegisterSessionStore(store)
	case PhaseAssetStore:
		store, ok := value.(AssetStore)
		if !ok {
			return factoryResultTypeError(phase, value, "AssetStore")
		}
		r.RegisterAssetStore(store)
	case PhaseCredentialProvider:
		switch provider := value.(type) {
		case CredentialProviderFunc:
			r.RegisterCredentialProvider(provider)
		case ScopedCredentialProviderFunc:
			r.RegisterScopedCredentialProvider(provider)
		default:
			return factoryResultTypeError(phase, value, "CredentialProviderFunc or ScopedCredentialProviderFunc")
		}
	case PhaseOutputPolicy:
		switch policy := value.(type) {
		case OutputPolicy:
			r.RegisterOutputPolicy(policy)
		case *OutputPolicy:
			if policy == nil {
				return nil
			}
			r.RegisterOutputPolicy(*policy)
		default:
			return factoryResultTypeError(phase, value, "OutputPolicy")
		}
	case PhaseTelemetryExporter:
		exporter, ok := value.(SpanExporter)
		if !ok {
			return factoryResultTypeError(phase, value, "SpanExporter")
		}
		r.RegisterTelemetryExporter(exporter)
	case PhaseMemoryStore:
		store, ok := value.(MemoryStore)
		if !ok {
			return factoryResultTypeError(phase, value, "MemoryStore")
		}
		r.RegisterMemoryStore(store)
	case PhaseDurabilityStore:
		store, ok := value.(DurabilityStore)
		if !ok {
			return factoryResultTypeError(phase, value, "DurabilityStore")
		}
		r.RegisterDurabilityStore(store)
	case PhaseDurabilityCodec:
		codec, ok := value.(DurabilityCodec)
		if !ok {
			return factoryResultTypeError(phase, value, "DurabilityCodec")
		}
		r.RegisterDurabilityCodec(codec)
	case PhaseSkillSource:
		named, ok := value.(NamedFactoryValue)
		if !ok {
			return factoryResultTypeError(phase, value, "NamedFactoryValue{Value: SkillSource}")
		}
		source, ok := named.Value.(SkillSource)
		if !ok || strings.TrimSpace(named.Name) == "" {
			return factoryResultTypeError(phase, value, "NamedFactoryValue{Name, Value: SkillSource}")
		}
		r.RegisterSkillSource(named.Name, source)
	case PhaseCustomStore:
		named, ok := value.(NamedFactoryValue)
		if !ok {
			return factoryResultTypeError(phase, value, "NamedFactoryValue{Value: CustomStore}")
		}
		store, ok := named.Value.(CustomStore)
		if !ok || strings.TrimSpace(named.Name) == "" {
			return factoryResultTypeError(phase, value, "NamedFactoryValue{Name, Value: CustomStore}")
		}
		r.RegisterCustomStore(named.Name, store)
	case PhaseResource:
		named, ok := value.(NamedFactoryValue)
		if !ok {
			return factoryResultTypeError(phase, value, "NamedFactoryValue{Value: ManagedResource}")
		}
		resource, ok := named.Value.(ManagedResource)
		if !ok || strings.TrimSpace(named.Name) == "" {
			return factoryResultTypeError(phase, value, "NamedFactoryValue{Name, Value: ManagedResource}")
		}
		r.RegisterResource(named.Name, resource)
	case PhaseHTTPRoutes:
		named, ok := value.(NamedFactoryValue)
		if !ok {
			return factoryResultTypeError(phase, value, "NamedFactoryValue{Name: pattern, Value: http.Handler}")
		}
		handler, ok := named.Value.(http.Handler)
		if !ok || strings.TrimSpace(named.Name) == "" {
			return factoryResultTypeError(phase, value, "NamedFactoryValue{Name: pattern, Value: http.Handler}")
		}
		r.RegisterHTTPRoute(named.Name, handler)
	}
	return nil
}

// factoryResultTypeError builds a consistent type-mismatch error for factory results.
func factoryResultTypeError(phase string, value any, want string) error {
	return fmt.Errorf("factory phase %q returned %T, want %s", phase, value, want)
}
