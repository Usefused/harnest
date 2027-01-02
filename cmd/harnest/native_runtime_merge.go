// Carries runtime settings declared by lifecycle code into agents that are otherwise defined by config.yaml.
package main

import (
	"encoding/json"
	"fmt"
	"reflect"

	"harnest.dev/harnest/internal/agentir"
)

// mergeAuthoredRuntime overlays every runtime setting that lifecycle code declared.
// Hooks from both sides are kept, and the compiler alone decides the Python runtime.
func mergeAuthoredRuntime(dst *agentir.RuntimeSpec, src agentir.RuntimeSpec) {
	mergeRuntimeHooksMap(&dst.Hooks, src.Hooks)
	mergeLifecycleFeatures(dst, src)
	src.Hooks, src.Python = nil, agentir.PythonRuntimeSpec{}
	src.Features, src.ModelRoles = nil, nil
	src.Bindings, src.OutputPolicy, src.FeedbackConfig, src.ProtectedStateKeys = nil, nil, nil, nil
	base, overlay := runtimeFields(*dst), runtimeFields(src)
	mergeSetFields(base, overlay)
	raw, err := json.Marshal(base)
	// Both sides came from RuntimeSpec, so this only guards against a future incompatible field.
	if err != nil {
		return
	}
	var merged agentir.RuntimeSpec
	if json.Unmarshal(raw, &merged) == nil {
		*dst = merged
	}
}

// mergeLifecycleFeatures copies whole features, because a setting left out of code must not come back from elsewhere.
func mergeLifecycleFeatures(dst *agentir.RuntimeSpec, src agentir.RuntimeSpec) {
	// Whole policies preserve explicit false and zero values through folder overlays.
	if src.OutputPolicy != nil {
		dst.OutputPolicy = src.OutputPolicy
	}
	if src.FeedbackConfig != nil {
		dst.FeedbackConfig = src.FeedbackConfig
	}
	dst.ProtectedStateKeys = append(dst.ProtectedStateKeys, src.ProtectedStateKeys...)
	copyAbsentMapEntries(&dst.Bindings, src.Bindings)
	copyAbsentMapEntries(&dst.Features, src.Features)
	// Most projects declare no background models.
	if src.ModelRoles == nil {
		return
	}
	roles := agentir.ModelRolesSpec{}
	if dst.ModelRoles != nil {
		roles = *dst.ModelRoles
	}
	// Each connection is registered on its own, so files may declare one each.
	if src.ModelRoles.Small != "" {
		roles.Small = src.ModelRoles.Small
	}
	if src.ModelRoles.Decision != "" {
		roles.Decision = src.ModelRoles.Decision
	}
	dst.ModelRoles = &roles
}

// checkAuthoredConflicts reports lifecycle declarations that would silently replace each other.
func checkAuthoredConflicts(dst, src *agentir.Document) error {
	// A mixed-language application can only have one owner for each global policy.
	if dst.Runtime.OutputPolicy != nil && src.Runtime.OutputPolicy != nil {
		return fmt.Errorf("runtime.outputPolicy is registered more than once")
	}
	if dst.Runtime.FeedbackConfig != nil && src.Runtime.FeedbackConfig != nil {
		return fmt.Errorf("runtime.feedbackConfig is registered more than once")
	}
	return checkBindingAndFeatureConflicts(dst, src)
}

// checkBindingAndFeatureConflicts rejects duplicate names before combining private unit registries.
func checkBindingAndFeatureConflicts(dst, src *agentir.Document) error {
	for name := range src.Runtime.Bindings {
		// Services from different language overlays must never silently replace one another.
		if _, exists := dst.Runtime.Bindings[name]; exists {
			return fmt.Errorf("runtime.bindings.%s is registered more than once", name)
		}
	}
	for name := range src.Runtime.Features {
		if _, exists := dst.Runtime.Features[name]; exists {
			return fmt.Errorf("runtime.features.%s is registered more than once", name)
		}
	}
	for _, role := range []string{agentir.RoleSmall, agentir.RoleDecision} {
		id := src.Runtime.ModelRoles.ID(role)
		existing, taken := dst.Models[id]
		// Sharing an ID would send background work, with its key, to another model's address.
		if id != "" && taken && !reflect.DeepEqual(existing, src.Models[id]) {
			return fmt.Errorf("the %s model uses ID %q, which another model already has", role, id)
		}
	}
	return nil
}

// runtimeFields projects a RuntimeSpec onto its IR fields so new sections merge without extra code.
func runtimeFields(spec agentir.RuntimeSpec) map[string]any {
	out := map[string]any{}
	raw, err := json.Marshal(spec)
	// An unencodable value cannot reach the IR in any case.
	if err != nil {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	return out
}

// mergeSetFields copies set values from src and descends into objects that both sides declare.
func mergeSetFields(dst, src map[string]any) {
	for key, value := range src {
		// The IR omits most defaults. The few it writes must not erase a configured value.
		if isUnsetField(value) {
			continue
		}
		child, isObject := value.(map[string]any)
		existing, hasObject := dst[key].(map[string]any)
		if isObject && hasObject {
			mergeSetFields(existing, child)
			continue
		}
		dst[key] = value
	}
}

// isUnsetField reports whether an IR value equals its default.
func isUnsetField(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case bool:
		return !v
	case float64:
		return v == 0
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	default:
		return false
	}
}
