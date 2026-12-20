// Package graph validates final graph output payloads against declared IR JSON Schemas.
package graph

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// validateGraphOutput validates output (or JSON-encoded text) against GraphSpec.OutputSchema.
func validateGraphOutput(schema map[string]any, output any, text string) (any, error) {
	// Skip validation when the graph declares no outputSchema.
	if len(schema) == 0 {
		return output, nil
	}
	candidate, err := normalizeGraphOutput(output, text)
	if err != nil {
		return nil, err
	}
	if err := validateValue(schema, candidate, "$"); err != nil {
		return nil, err
	}
	return candidate, nil
}

// normalizeGraphOutput parses JSON strings when structured output was returned only as text.
func normalizeGraphOutput(output any, text string) (any, error) {
	target := output
	// Fall back to text when no typed Output value was produced by the final node.
	if target == nil && strings.TrimSpace(text) != "" {
		target = text
	}
	if rawStr, ok := target.(string); ok {
		cleaned := stripFence(rawStr)
		var parsed any
		if err := json.Unmarshal([]byte(cleaned), &parsed); err == nil {
			return parsed, nil
		}
		return rawStr, nil
	}
	raw, err := json.Marshal(target)
	if err != nil {
		return nil, fmt.Errorf("graph output cannot be marshaled: %w", err)
	}
	var normalized any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	return normalized, nil
}

// stripFence unwraps optional markdown ```json fences around text output.
func stripFence(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) >= 2 && strings.HasPrefix(lines[len(lines)-1], "```") {
		return strings.TrimSpace(strings.Join(lines[1:len(lines)-1], "\n"))
	}
	return trimmed
}

// validateValue checks one decoded JSON value recursively against JSON Schema rules.
func validateValue(schema map[string]any, val any, path string) error {
	if enumVals, ok := enumList(schema["enum"]); ok && !containsJSON(enumVals, val) {
		return fmt.Errorf("%s: value %v not in enum", path, val)
	}
	expected, _ := schema["type"].(string)
	switch expected {
	case "object":
		return validateObject(schema, val, path)
	case "array":
		return validateArray(schema, val, path)
	case "string":
		return validateString(schema, val, path)
	case "number", "integer":
		return validateNumber(schema, expected, val, path)
	case "boolean":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("%s: expected boolean", path)
		}
	}
	return nil
}

// validateObject verifies object type, required keys, and nested property schemas.
func validateObject(schema map[string]any, val any, path string) error {
	obj, ok := val.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: expected object", path)
	}
	if err := requireFields(schema["required"], obj, path); err != nil {
		return err
	}
	props, _ := schema["properties"].(map[string]any)
	for key, subRaw := range props {
		propVal, exists := obj[key]
		if !exists {
			continue
		}
		if sub, ok := subRaw.(map[string]any); ok {
			if err := validateValue(sub, propVal, path+"."+key); err != nil {
				return err
			}
		}
	}
	return nil
}

// requireFields checks that every key listed in required exists in obj.
func requireFields(raw any, obj map[string]any, path string) error {
	switch req := raw.(type) {
	case []string:
		for _, k := range req {
			if _, ok := obj[k]; !ok {
				return fmt.Errorf("%s: missing required field %q", path, k)
			}
		}
	case []any:
		for _, item := range req {
			if k, ok := item.(string); ok {
				if _, exists := obj[k]; !exists {
					return fmt.Errorf("%s: missing required field %q", path, k)
				}
			}
		}
	}
	return nil
}

// validateArray checks array type and nested item schemas.
func validateArray(schema map[string]any, val any, path string) error {
	arr, ok := val.([]any)
	if !ok {
		return fmt.Errorf("%s: expected array", path)
	}
	itemSchema, ok := schema["items"].(map[string]any)
	if !ok {
		return nil
	}
	for i, item := range arr {
		if err := validateValue(itemSchema, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

// validateString checks string type and rune-based length bounds.
func validateString(schema map[string]any, val any, path string) error {
	s, ok := val.(string)
	if !ok {
		return fmt.Errorf("%s: expected string", path)
	}
	count := float64(utf8.RuneCountInString(s))
	if minL, ok := asFloat(schema["minLength"]); ok && count < minL {
		return fmt.Errorf("%s: string shorter than minLength %.0f", path, minL)
	}
	if maxL, ok := asFloat(schema["maxLength"]); ok && count > maxL {
		return fmt.Errorf("%s: string longer than maxLength %.0f", path, maxL)
	}
	return nil
}

// validateNumber checks number/integer type and numeric range bounds.
func validateNumber(schema map[string]any, expected string, val any, path string) error {
	num, ok := asFloat(val)
	if !ok {
		return fmt.Errorf("%s: expected %s", path, expected)
	}
	if expected == "integer" && math.Trunc(num) != num {
		return fmt.Errorf("%s: expected integer", path)
	}
	if minV, ok := asFloat(schema["minimum"]); ok && num < minV {
		return fmt.Errorf("%s: value %v < minimum %v", path, num, minV)
	}
	if maxV, ok := asFloat(schema["maximum"]); ok && num > maxV {
		return fmt.Errorf("%s: value %v > maximum %v", path, num, maxV)
	}
	return nil
}

// enumList normalizes []any and []string enums into a common slice.
func enumList(raw any) ([]any, bool) {
	switch vals := raw.(type) {
	case []any:
		return vals, true
	case []string:
		out := make([]any, len(vals))
		for i, v := range vals {
			out[i] = v
		}
		return out, true
	default:
		return nil, false
	}
}

// containsJSON checks JSON-serialized equality against enum candidates.
func containsJSON(candidates []any, val any) bool {
	target, _ := json.Marshal(val)
	for _, cand := range candidates {
		encoded, _ := json.Marshal(cand)
		if string(encoded) == string(target) {
			return true
		}
	}
	return false
}

// asFloat converts numeric schema bounds and JSON numbers into float64.
func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}
