// Defines the private units that implement application services across SDKs.
package agentir

import (
	"fmt"
	"slices"
	"strings"
)

// BindingSpec selects the runtime interface a private unit implements.
type BindingSpec struct {
	Kind string `json:"kind" yaml:"kind"`
	Name string `json:"name" yaml:"name"`
}

// BindingKinds names the interfaces understood by this runtime and the SDK generator.
var BindingKinds = []string{"modelProvider", "modelLifecycle", "sessionStore", "assetStore", "memoryStore", "durabilityStore", "durabilityCodec", "mcpOAuthStore", "customStore", "credentialProvider", "skillSource", "spanExporter", "sandboxProvider", "httpRoute", "resource", "tokenCounter", "tokenObserver", "toolSelector", "requestTransform", "tokenScope", "interaction", "onlineEvaluator", "evalExporter"}

// IsPrivateCallback distinguishes raw provider and lifecycle results from phase mutations.
func (d *Document) IsPrivateCallback(id string) bool {
	// Service callbacks are never ordinary listeners.
	if _, ok := d.Runtime.Bindings[id]; ok {
		return true
	}
	for _, f := range d.Runtime.Features {
		for _, s := range f.Steps {
			// Only replaced steps have a unit.
			if s.Unit == id && id != "" {
				return true
			}
		}
	}
	return false
}

// HasBinding lets slim builds retain only the services requested by the application.
func (d *Document) HasBinding(kind string) bool {
	for _, b := range d.Runtime.Bindings {
		// A single registration requires the service.
		if b.Kind == kind {
			return true
		}
	}
	return false
}

// validateBindings rejects missing executors and competing owners before starting workers.
func (d *Document) validateBindings() error {
	seen := map[BindingSpec]bool{}
	for _, id := range sortedNames(d.Runtime.Bindings) {
		b := d.Runtime.Bindings[id]
		// Require a unique program unit for each registration.
		if _, ok := d.Hooks[id]; !ok || id == "" {
			return fmt.Errorf("runtime.bindings.%s: missing hook unit", id)
		}
		// Public tools must never become provider executors.
		if d.conflictsWithCallable(id) {
			return fmt.Errorf("runtime.bindings.%s: conflicts with a tool, task, cron or phase listener", id)
		}
		// Unsupported providers cannot fall back to defaults.
		if !b.validName() {
			return fmt.Errorf("invalid runtime binding %q (%s)", id, b.Kind)
		}
		// Validate the target before comparing registrations.
		if err := d.checkBindingTarget(b); err != nil {
			return err
		}
		// Case differences must not shadow a provider registered by another SDK.
		if b.Kind == "modelProvider" {
			b.Name = strings.ToLower(b.Name)
		}
		// The same interface and target must have one owner across mixed SDKs.
		if seen[b] {
			return fmt.Errorf("%s %q is registered more than once", b.Kind, b.Name)
		}
		seen[b] = true
	}
	return nil
}

// conflictsWithCallable prevents a public executor or phase listener from impersonating a private service.
func (d *Document) conflictsWithCallable(id string) bool {
	_, tool := d.Tools[id]
	_, task := d.Tasks[id]
	_, cron := d.Crons[id]
	// Check global and agent-specific listeners because both use the same executor namespace.
	if tool || task || cron || hasHookTarget(d.Runtime.Hooks, id) {
		return true
	}
	for _, a := range d.Agents {
		if hasHookTarget(a.Hooks, id) {
			return true
		}
	}
	return false
}

// hasHookTarget checks every phase for a reference to a reserved unit.
func hasHookTarget(hooks map[string]HookList, id string) bool {
	for _, refs := range hooks {
		for _, ref := range refs {
			// Trim names exactly as the hook resolver does.
			if strings.TrimSpace(ref.Unit) == id {
				return true
			}
		}
	}
	return false
}

// validName prevents ambiguous names after provider lookup normalizes whitespace.
func (b BindingSpec) validName() bool {
	return slices.Contains(BindingKinds, b.Kind) && b.Name != "" && strings.TrimSpace(b.Name) == b.Name
}

// checkBindingTarget rejects callbacks with no corresponding runtime target.
func (d *Document) checkBindingTarget(b BindingSpec) error {
	switch b.Kind {
	// Singletons have a canonical name so two units cannot compete for one slot.
	case "sessionStore", "assetStore", "memoryStore", "durabilityStore", "durabilityCodec", "mcpOAuthStore", "credentialProvider", "spanExporter", "interaction", "onlineEvaluator", "evalExporter":
		if b.Name != "default" {
			return fmt.Errorf("%s requires name default", b.Kind)
		}
	// A lifecycle belongs to a model ID, independent of provider model aliases.
	case "modelLifecycle":
		if _, ok := d.Models[b.Name]; !ok {
			return fmt.Errorf("modelLifecycle: unknown model %q", b.Name)
		}
	// Token callbacks are per-agent so one agent's policy never changes a sibling.
	case "tokenCounter", "tokenObserver", "toolSelector", "requestTransform", "tokenScope":
		if _, ok := d.Agents[b.Name]; !ok {
			return fmt.Errorf("%s: unknown agent %q", b.Kind, b.Name)
		}
	}
	return nil
}
