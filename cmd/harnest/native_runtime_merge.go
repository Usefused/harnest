// Carries runtime settings declared by lifecycle code into agents that are otherwise defined by config.yaml.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"

	"harnest.dev/harnest/internal/agentir"
)

// mergeAuthoredRuntime overlays every runtime setting that lifecycle code declared.
// Hooks from both sides are kept, and the compiler alone decides the Python runtime.
func mergeAuthoredRuntime(dst *agentir.RuntimeSpec, src agentir.RuntimeSpec) {
	mergeRuntimeHooksMap(&dst.Hooks, src.Hooks)
	src.Hooks, src.Python = nil, agentir.PythonRuntimeSpec{}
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

// decodeAppIR rejects fields this CLI does not know instead of dropping what the author declared.
func decodeAppIR(raw []byte) (*agentir.Document, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var doc agentir.Document
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode app IR fields: %w", err)
	}
	return &doc, nil
}
