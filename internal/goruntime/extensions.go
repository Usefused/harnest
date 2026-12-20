// Package goruntime manages extension dependency ordering, lifecycle hooks, and capability enforcement for Harnest by Fused.
package goruntime

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/schemas"
)

// ExtensionFactory resolves a declared IR extension spec into a contract.ExtensionRuntime instance.
type ExtensionFactory func(ctx context.Context, name string, spec agentir.ExtensionSpec) (contract.ExtensionRuntime, error)

// ExtensionManager coordinates topological startup, LIFO shutdown, and capability checks for IR extensions.
type ExtensionManager struct {
	mu           sync.RWMutex
	specs        map[string]agentir.ExtensionSpec
	capabilities map[string]map[string]bool
	runtimes     map[string]contract.ExtensionRuntime
	order        []string
	started      []string
}

// NewExtensionManager validates dependencies, computes topological order, and resolves runtimes for specs.
func NewExtensionManager(
	ctx context.Context,
	specs map[string]agentir.ExtensionSpec,
	supplied map[string]contract.ExtensionRuntime,
	factory ExtensionFactory,
) (*ExtensionManager, error) {
	order, err := topoSortExtensions(specs)
	if err != nil {
		return nil, err
	}
	mgr := &ExtensionManager{
		specs:        make(map[string]agentir.ExtensionSpec, len(specs)),
		capabilities: make(map[string]map[string]bool, len(specs)),
		runtimes:     make(map[string]contract.ExtensionRuntime, len(specs)),
		order:        order,
	}
	for _, name := range order {
		spec := specs[name]
		// Reject capability tokens outside the canonical closed 30-item extension capability enum.
		if err := validateExtensionCapabilities(name, spec.Capabilities); err != nil {
			return nil, err
		}
		mgr.specs[name] = spec
		mgr.capabilities[name] = normalizeCapabilitySet(spec.Capabilities)
		rt, err := resolveExtensionRuntime(ctx, name, spec, supplied, factory)
		if err != nil {
			return nil, fmt.Errorf("resolve extension %q: %w", name, err)
		}
		mgr.runtimes[name] = rt
	}
	return mgr, nil
}

// resolveExtensionRuntime prefers host-supplied runtimes, then factory results, then a manifest-only default.
func resolveExtensionRuntime(
	ctx context.Context,
	name string,
	spec agentir.ExtensionSpec,
	supplied map[string]contract.ExtensionRuntime,
	factory ExtensionFactory,
) (contract.ExtensionRuntime, error) {
	// Prefer explicit host-provided extension runtimes so tests and launchers can override behavior.
	if rt, ok := supplied[name]; ok && rt != nil {
		return rt, nil
	}
	// Defer to the optional dynamic ExtensionFactory when no static runtime was provided.
	if factory != nil {
		rt, err := factory(ctx, name, spec)
		if err != nil {
			return nil, err
		}
		if rt != nil {
			return rt, nil
		}
	}
	return newManifestExtension(name, spec), nil
}

// topoSortExtensions returns extension names ordered so every requires dependency precedes its dependent.
func topoSortExtensions(specs map[string]agentir.ExtensionSpec) ([]string, error) {
	// Return immediately when the document declares no extensions.
	if len(specs) == 0 {
		return nil, nil
	}
	names := sortedExtensionNames(specs)
	state := make(map[string]uint8, len(names))
	order := make([]string, 0, len(names))
	var visit func(name string) error
	visit = func(name string) error {
		// Reject cyclic requires graphs before starting any extension side effects.
		if state[name] == 1 {
			return fmt.Errorf("cyclic extension dependency involving %q", name)
		}
		// Skip nodes that have already been placed in the output order.
		if state[name] == 2 {
			return nil
		}
		state[name] = 1
		if err := visitExtensionDeps(specs, name, visit); err != nil {
			return err
		}
		state[name] = 2
		order = append(order, name)
		return nil
	}
	for _, name := range names {
		if err := visit(name); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// visitExtensionDeps validates and visits each required extension dependency in deterministic order.
func visitExtensionDeps(specs map[string]agentir.ExtensionSpec, name string, visit func(string) error) error {
	spec := specs[name]
	deps := append([]string(nil), spec.Requires...)
	sort.Strings(deps)
	for _, dep := range deps {
		trimmed := strings.TrimSpace(dep)
		// Ignore blank dependency entries defensively.
		if trimmed == "" {
			continue
		}
		// Fail closed when a required extension is absent from the IR document.
		if _, exists := specs[trimmed]; !exists {
			return fmt.Errorf("extension %q requires unknown extension %q", name, trimmed)
		}
		if err := visit(trimmed); err != nil {
			return err
		}
	}
	return nil
}

// sortedExtensionNames returns all keys from specs sorted lexicographically for deterministic traversal.
func sortedExtensionNames(specs map[string]agentir.ExtensionSpec) []string {
	names := make([]string, 0, len(specs))
	for name := range specs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Start initializes every resolved extension in topological order and rolls back started extensions on error.
func (m *ExtensionManager) Start(ctx context.Context, workDir string, baseMeta map[string]any) error {
	// Skip startup cleanly when the manager is nil or has no extensions.
	if m == nil || len(m.order) == 0 {
		return nil
	}
	for _, name := range m.order {
		// Enforce declared manifest capabilities and contributions before activating the extension runtime.
		if err := m.validateOneContribution(name, m.specs[name].Contributes); err != nil {
			_ = m.Stop(ctx)
			return err
		}
		for _, capName := range m.specs[name].Capabilities {
			if err := m.RequireCapability(name, capName); err != nil {
				_ = m.Stop(ctx)
				return err
			}
		}
		startCtx := m.buildStartContext(name, workDir, baseMeta)
		rt := m.runtimes[name]
		if err := rt.Start(ctx, startCtx); err != nil {
			_ = m.Stop(ctx)
			return fmt.Errorf("start extension %q: %w", name, err)
		}
		m.mu.Lock()
		m.started = append(m.started, name)
		m.mu.Unlock()
	}
	return nil
}

// buildStartContext constructs contract.ExtensionStartContext carrying identity, metadata, config, and declared capabilities.
func (m *ExtensionManager) buildStartContext(name, workDir string, baseMeta map[string]any) contract.ExtensionStartContext {
	spec := m.specs[name]
	meta := copyAnyMap(baseMeta)
	// Ensure metadata is non-nil so extension identity attributes are always populated.
	if meta == nil {
		meta = make(map[string]any, 2)
	}
	meta["version"] = spec.Version
	meta["path"] = spec.Path
	cfg := map[string]any{
		"version":     spec.Version,
		"path":        spec.Path,
		"language":    spec.Language,
		"entrypoint":  spec.Entrypoint,
		"digest":      spec.Digest,
		"contributes": spec.Contributes,
	}
	return contract.ExtensionStartContext{
		ExtensionContext: contract.ExtensionContext{
			Name:     name,
			Metadata: meta,
		},
		Config:       cfg,
		Capabilities: append([]string(nil), spec.Capabilities...),
		WorkDir:      workDir,
	}
}

// Stop shuts down started extensions in reverse topological order and preserves the first error.
func (m *ExtensionManager) Stop(ctx context.Context) error {
	// Skip shutdown cleanly when nothing has started.
	if m == nil {
		return nil
	}
	m.mu.Lock()
	started := m.started
	m.started = nil
	m.mu.Unlock()
	var firstErr error
	for i := len(started) - 1; i >= 0; i-- {
		rt := m.runtimes[started[i]]
		// Skip nil runtimes defensively during shutdown.
		if rt == nil {
			continue
		}
		if err := rt.Stop(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Order returns a copy of the resolved topological startup order.
func (m *ExtensionManager) Order() []string {
	// Return nil when no manager is initialized.
	if m == nil {
		return nil
	}
	return append([]string(nil), m.order...)
}

// Get returns the loaded ExtensionRuntime registered under name.
func (m *ExtensionManager) Get(name string) (contract.ExtensionRuntime, bool) {
	// Return not-found when no manager is initialized.
	if m == nil {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt, ok := m.runtimes[name]
	return rt, ok
}

// HasCapability enforces that capability is declared on the IR spec and supported by the extension runtime.
func (m *ExtensionManager) HasCapability(extName, capability string) bool {
	// Deny capability checks when manager or capability name is absent.
	if m == nil || strings.TrimSpace(capability) == "" {
		return false
	}
	m.mu.RLock()
	declared := m.capabilities[extName]
	rt := m.runtimes[extName]
	m.mu.RUnlock()
	// Deny when the extension is unknown or did not declare this capability in its manifest.
	if rt == nil || !hasNormalizedCapability(declared, capability) {
		return false
	}
	return rt.HasCapability(capability)
}

// RequireCapability fails with a descriptive error if extName does not hold capability.
func (m *ExtensionManager) RequireCapability(extName, capability string) error {
	if !m.HasCapability(extName, capability) {
		return fmt.Errorf("extension %q lacks required capability %q", extName, capability)
	}
	return nil
}

// ValidateContributions verifies every extension contributing hooks, routes, storage, or tools holds the matching capability.
func (m *ExtensionManager) ValidateContributions() error {
	// Skip validation cleanly when no manager is initialized.
	if m == nil {
		return nil
	}
	for _, name := range m.order {
		if err := m.validateOneContribution(name, m.specs[name].Contributes); err != nil {
			return err
		}
	}
	return nil
}

// validateOneContribution checks canonical schema capabilities for one extension's contributed categories.
func (m *ExtensionManager) validateOneContribution(extName string, contributes map[string][]string) error {
	// Allow extensions with no declared contributions immediately.
	if len(contributes) == 0 {
		return nil
	}
	exactChecks := []struct {
		key string
		cap string
	}{
		{key: "tools", cap: "content.tools"},
		{key: "mcp", cap: "content.mcp"},
		{key: "skills", cap: "content.skills"},
		{key: "subagents", cap: "content.subagents"},
		{key: "routes", cap: "http.routes"},
	}
	for _, chk := range exactChecks {
		if len(contributes[chk.key]) == 0 {
			continue
		}
		if err := m.RequireCapability(extName, chk.cap); err != nil {
			return err
		}
	}
	if len(contributes["storage"]) > 0 && !m.hasMatchingCapability(extName, isStorageCapability) {
		return fmt.Errorf("extension %q lacks required storage.* capability", extName)
	}
	if (len(contributes["hooks"]) > 0 || len(contributes["lifecycle"]) > 0) && !m.hasMatchingCapability(extName, isLifecycleCapability) {
		return fmt.Errorf("extension %q lacks required lifecycle capability", extName)
	}
	return nil
}

// hasMatchingCapability reports whether extName holds any declared capability accepted by match.
func (m *ExtensionManager) hasMatchingCapability(extName string, match func(string) bool) bool {
	m.mu.RLock()
	declared := m.capabilities[extName]
	m.mu.RUnlock()
	for capName := range declared {
		// Delegate to HasCapability so wildcard and runtime capability checks still apply.
		if match(capName) && m.HasCapability(extName, capName) {
			return true
		}
	}
	return false
}

// isStorageCapability matches canonical storage.* capability identifiers.
func isStorageCapability(capName string) bool {
	return capName == "*" || strings.HasPrefix(capName, "storage.")
}

// isLifecycleCapability matches the canonical capabilities allowed for lifecycle/hook contributions.
func isLifecycleCapability(capName string) bool {
	// Match wildcard, lifecycle.*, and storage.* capability namespaces.
	if capName == "*" || strings.HasPrefix(capName, "lifecycle.") || strings.HasPrefix(capName, "storage.") {
		return true
	}
	switch capName {
	case "http.routes", "policy.output", "sandbox.provider", "telemetry.exporter", "framework.extension":
		return true
	default:
		return false
	}
}

// validateExtensionCapabilities rejects capability strings not present in schemas.KnownExtensionCapability.
func validateExtensionCapabilities(extName string, caps []string) error {
	for _, capName := range caps {
		trimmed := strings.TrimSpace(capName)
		if trimmed == "" {
			continue
		}
		if !schemas.KnownExtensionCapability(trimmed) {
			return fmt.Errorf("extension %q declares unknown capability %q", extName, trimmed)
		}
	}
	return nil
}

// normalizeCapabilitySet converts declared capability strings to a lower-cased lookup set.
func normalizeCapabilitySet(caps []string) map[string]bool {
	set := make(map[string]bool, len(caps))
	for _, capName := range caps {
		norm := strings.ToLower(strings.TrimSpace(capName))
		// Skip empty capability tokens defensively.
		if norm != "" {
			set[norm] = true
		}
	}
	return set
}

// hasNormalizedCapability checks exact match or wildcard "*" inside a normalized capability set.
func hasNormalizedCapability(set map[string]bool, capability string) bool {
	if len(set) == 0 {
		return false
	}
	if set["*"] {
		return true
	}
	return set[strings.ToLower(strings.TrimSpace(capability))]
}

// manifestExtension provides a default ExtensionRuntime for IR-declared extensions without a host runtime.
type manifestExtension struct {
	name string
	caps []string
	set  map[string]bool
}

// newManifestExtension constructs a lightweight ExtensionRuntime backed only by manifest metadata.
func newManifestExtension(name string, spec agentir.ExtensionSpec) contract.ExtensionRuntime {
	return &manifestExtension{
		name: name,
		caps: append([]string(nil), spec.Capabilities...),
		set:  normalizeCapabilitySet(spec.Capabilities),
	}
}

// Name returns the extension identifier.
func (e *manifestExtension) Name() string { return e.name }

// Capabilities returns a copy of the declared capability list.
func (e *manifestExtension) Capabilities() []string { return append([]string(nil), e.caps...) }

// HasCapability reports whether capability appears in the extension's declared capability set.
func (e *manifestExtension) HasCapability(capability string) bool {
	return hasNormalizedCapability(e.set, capability)
}

// Start is a no-op for manifest-only extensions.
func (e *manifestExtension) Start(context.Context, contract.ExtensionStartContext) error { return nil }

// Stop is a no-op for manifest-only extensions.
func (e *manifestExtension) Stop(context.Context) error { return nil }
