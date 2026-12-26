// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// validateOutputSchema parses rawText as JSON and validates it against an IR JSON Schema map.
func validateOutputSchema(schema map[string]any, rawText string) (any, error) {
	// Skip validation when the agent did not declare an outputSchema.
	if len(schema) == 0 {
		return nil, nil
	}
	cleaned := stripJSONCodeFence(rawText)
	var val any
	// Require valid JSON when outputSchema is active.
	if err := json.Unmarshal([]byte(cleaned), &val); err != nil {
		return nil, fmt.Errorf("output is not valid JSON: %w", err)
	}
	if err := validateSchemaValue(schema, val, "$"); err != nil {
		return nil, err
	}
	return val, nil
}

// stripJSONCodeFence unwraps optional markdown ```json fences around structured model responses.
func stripJSONCodeFence(raw string) string {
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

// validateSchemaValue validates a decoded JSON value recursively against JSON Schema constraints.
func validateSchemaValue(schema map[string]any, val any, path string) error {
	// Enforce enum membership first when declared as either []any or []string.
	if enumVals, hasEnum := extractEnumValues(schema["enum"]); hasEnum {
		if !inEnum(enumVals, val) {
			return fmt.Errorf("%s: value %v not in enum", path, val)
		}
	}
	expectedType, _ := schema["type"].(string)
	// Dispatch structural validation based on declared JSON Schema type.
	switch expectedType {
	case "object":
		return validateObjectSchema(schema, val, path)
	case "array":
		return validateArraySchema(schema, val, path)
	case "string":
		return validateStringSchema(schema, val, path)
	case "number", "integer":
		return validateNumberSchema(schema, expectedType, val, path)
	case "boolean":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("%s: expected boolean", path)
		}
	}
	return nil
}

// validateObjectSchema validates object type, required properties, and nested property schemas.
func validateObjectSchema(schema map[string]any, val any, path string) error {
	obj, ok := val.(map[string]any)
	// Reject non-object JSON values when schema specifies type=object.
	if !ok {
		return fmt.Errorf("%s: expected object", path)
	}
	if err := checkRequiredKeys(schema["required"], obj, path); err != nil {
		return err
	}
	props, _ := schema["properties"].(map[string]any)
	for key, subSchemaRaw := range props {
		propVal, exists := obj[key]
		if !exists {
			continue
		}
		subSchema, ok := subSchemaRaw.(map[string]any)
		if ok {
			if err := validateSchemaValue(subSchema, propVal, path+"."+key); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkRequiredKeys checks that every key in required exists on obj.
func checkRequiredKeys(rawReq any, obj map[string]any, path string) error {
	switch req := rawReq.(type) {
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

// validateArraySchema validates array type and optional element item schemas.
func validateArraySchema(schema map[string]any, val any, path string) error {
	arr, ok := val.([]any)
	if !ok {
		return fmt.Errorf("%s: expected array", path)
	}
	itemSchema, ok := schema["items"].(map[string]any)
	if !ok {
		return nil
	}
	for i, item := range arr {
		if err := validateSchemaValue(itemSchema, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

// validateStringSchema validates string type and rune-based minLength/maxLength bounds.
func validateStringSchema(schema map[string]any, val any, path string) error {
	s, ok := val.(string)
	if !ok {
		return fmt.Errorf("%s: expected string", path)
	}
	runeCount := float64(utf8.RuneCountInString(s))
	// Measure string bounds in Unicode code points per JSON Schema specification.
	if minL, ok := toFloat(schema["minLength"]); ok && runeCount < minL {
		return fmt.Errorf("%s: string shorter than minLength %.0f", path, minL)
	}
	if maxL, ok := toFloat(schema["maxLength"]); ok && runeCount > maxL {
		return fmt.Errorf("%s: string longer than maxLength %.0f", path, maxL)
	}
	return nil
}

// validateNumberSchema validates number/integer types and minimum/maximum bounds.
func validateNumberSchema(schema map[string]any, expectedType string, val any, path string) error {
	num, ok := toFloat(val)
	if !ok {
		return fmt.Errorf("%s: expected %s", path, expectedType)
	}
	// Reject fractional numbers (and non-finite values) without risking int64 overflow.
	if expectedType == "integer" && math.Trunc(num) != num {
		return fmt.Errorf("%s: expected integer", path)
	}
	if minV, ok := toFloat(schema["minimum"]); ok && num < minV {
		return fmt.Errorf("%s: value %v < minimum %v", path, num, minV)
	}
	if maxV, ok := toFloat(schema["maximum"]); ok && num > maxV {
		return fmt.Errorf("%s: value %v > maximum %v", path, num, maxV)
	}
	return nil
}

// extractEnumValues normalizes []any or []string enum declarations into a common slice.
func extractEnumValues(raw any) ([]any, bool) {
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

// inEnum checks JSON equality against an enum candidate slice.
func inEnum(candidates []any, val any) bool {
	valRaw, _ := json.Marshal(val)
	for _, cand := range candidates {
		candRaw, _ := json.Marshal(cand)
		if string(candRaw) == string(valRaw) {
			return true
		}
	}
	return false
}

// toFloat converts numeric schema bounds or decoded JSON numbers into float64.
func toFloat(v any) (float64, bool) {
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
