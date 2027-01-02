// Generates deterministic Python types for the same data models as the Go and TypeScript SDKs.
package agentir

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var pythonIdentifier = regexp.MustCompile("^[a-zA-Z_][a-zA-Z_0-9]*$")

// pythonSymbol prevents a model key from becoming executable Python syntax.
func pythonSymbol(name string) string {
	// Escape keywords and arbitrary resource keys with a deterministic, valid identifier.
	if !pythonIdentifier.MatchString(name) || strings.Contains(" False None True and as assert async await break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield _t __debug__ ", " "+name+" ") {
		return fmt.Sprintf("_model_%x", name)
	}
	return name
}

// GeneratePythonModels uses functional TypedDict syntax to preserve arbitrary JSON keys.
func GeneratePythonModels(models map[string]map[string]any) string {
	var b strings.Builder
	b.WriteString("\"\"\"Generated model types for Harnest dataModels.\"\"\"\nimport typing as _t\n")
	for _, name := range sortedModelKeys(models) {
		schema := models[name]
		name = pythonSymbol(name)
		fields, _ := schema["properties"].(map[string]any)
		// Use a type alias when there are no statically named fields.
		if len(fields) == 0 {
			fmt.Fprintf(&b, "\n%s: _t.TypeAlias = %s\n", name, pythonType(schema))
			continue
		}
		required := requiredFieldSet(schema)
		fmt.Fprintf(&b, "\n%s = _t.TypedDict(%q, {\n", name, name)
		for _, key := range sortedAnyKeys(fields) {
			field, _ := fields[key].(map[string]any)
			typ := pythonType(field)
			// An omitted property differs from a property explicitly set to null.
			if !required[key] {
				typ = "_t.NotRequired[" + typ + "]"
			}
			fmt.Fprintf(&b, "    %q: %s,\n", key, typ)
		}
		b.WriteString("})\n")
	}
	return b.String()
}

// pythonType keeps references lazy for recursive declarations and supports heterogeneous unions.
func pythonType(schema map[string]any) string {
	// References can point forward or back to the current model.
	if ref, ok := schema["$ref"].(string); ok {
		return "_t.ForwardRef(" + strconv.Quote(pythonSymbol(refBaseName(ref))) + ")"
	}
	for _, key := range []string{"type", "anyOf", "oneOf"} {
		items, _ := schema[key].([]any)
		// Only arrays denote union types.
		if len(items) == 0 {
			continue
		}
		types := make([]string, 0, len(items))
		for _, item := range items {
			// String entries share the parent schema's array or map constraints.
			if typ, ok := item.(string); ok {
				types = append(types, pythonScalar(typ, schema))
				continue
			}
			node, _ := item.(map[string]any)
			types = append(types, pythonType(node))
		}
		return "_t.Union[" + strings.Join(types, ", ") + "]"
	}
	typ, _ := schema["type"].(string)
	return pythonScalar(typ, schema)
}

// pythonScalar handles JSON containers recursively without evaluating schema text as code.
func pythonScalar(typ string, schema map[string]any) string {
	// Known primitives map directly to Python's native types.
	if value, ok := map[string]string{"string": "str", "integer": "int", "number": "float", "boolean": "bool", "null": "None"}[typ]; ok {
		return value
	}
	switch typ {
	case "array":
		item, _ := schema["items"].(map[string]any)
		return "list[" + pythonType(item) + "]"
	case "object":
		item, _ := schema["additionalProperties"].(map[string]any)
		return "dict[str, " + pythonType(item) + "]"
	default:
		return "_t.Any"
	}
}
