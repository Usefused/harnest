// Package harnest provides the Go authoring SDK for Harnest by Fused.
package harnest

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"time"
)

var (
	schemaTimeType       = reflect.TypeOf(time.Time{})
	schemaRawMessageType = reflect.TypeOf(json.RawMessage(nil))
)

// SchemaFor reflects Go type T into a JSON Schema map compatible with Harnest IR and tool definitions.
func SchemaFor[T any]() map[string]any {
	return SchemaFromType(reflect.TypeOf((*T)(nil)).Elem())
}

// SchemaFromType reflects t into a JSON Schema map following encoding/json and Harnest struct tag rules.
func SchemaFromType(t reflect.Type) map[string]any {
	// Return an empty object schema when no concrete input type is supplied.
	if t == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	builder := &jsonSchemaBuilder{active: make(map[reflect.Type]bool)}
	return builder.build(t)
}

// jsonSchemaBuilder tracks active struct types so recursive Go types terminate cleanly.
type jsonSchemaBuilder struct {
	active map[reflect.Type]bool
}

// build unwraps pointers and dispatches reflection by scalar or composite Go kind.
func (b *jsonSchemaBuilder) build(t reflect.Type) map[string]any {
	// Dereference pointer layers because JSON Schema represents nullability via required lists.
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	// Map standard time.Time values to RFC 3339 date-time strings.
	if t == schemaTimeType {
		return map[string]any{"type": "string", "format": "date-time"}
	}
	// Leave json.RawMessage unconstrained because it accepts arbitrary JSON payloads.
	if t == schemaRawMessageType {
		return map[string]any{}
	}
	// Handle primitive JSON scalar types before inspecting composite containers.
	if scalar, ok := buildScalarSchema(t.Kind()); ok {
		return scalar
	}
	return b.buildComposite(t)
}

// buildScalarSchema maps primitive Go scalar kinds onto JSON Schema primitive types.
func buildScalarSchema(kind reflect.Kind) (map[string]any, bool) {
	// Match Go scalar kinds to their canonical JSON Schema representations.
	switch kind {
	case reflect.String:
		return map[string]any{"type": "string"}, true
	case reflect.Bool:
		return map[string]any{"type": "boolean"}, true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return map[string]any{"type": "integer"}, true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer", "minimum": 0}, true
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}, true
	default:
		return nil, false
	}
}

// buildComposite reflects structs, slices, arrays, and maps into JSON Schema objects or arrays.
func (b *jsonSchemaBuilder) buildComposite(t reflect.Type) map[string]any {
	// Dispatch container reflection according to encoding/json wire shapes.
	switch t.Kind() {
	case reflect.Struct:
		return b.buildStruct(t)
	case reflect.Slice, reflect.Array:
		// Byte slices encode as base64 strings in standard encoding/json.
		if t.Elem().Kind() == reflect.Uint8 {
			return map[string]any{"type": "string", "contentEncoding": "base64"}
		}
		return map[string]any{"type": "array", "items": b.build(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": b.build(t.Elem())}
	default:
		return map[string]any{}
	}
}

// buildStruct builds an object schema with properties and required field lists from a struct type.
func (b *jsonSchemaBuilder) buildStruct(t reflect.Type) map[string]any {
	// Break cycles on self-referential structs by emitting a plain object boundary.
	if b.active[t] {
		return map[string]any{"type": "object"}
	}
	b.active[t] = true
	defer delete(b.active, t)

	properties := map[string]any{}
	var required []string
	b.collectFields(t, properties, &required)

	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	// Omit empty required arrays so zero-required schemas stay compact and canonical.
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// collectFields populates properties and required lists while flattening anonymous embedded structs.
func (b *jsonSchemaBuilder) collectFields(t reflect.Type, properties map[string]any, required *[]string) {
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		name, omitEmpty, skip := parseJSONFieldTag(field)
		// Ignore unexported fields and explicit json:"-" exclusions.
		if skip {
			continue
		}
		// Flatten anonymous struct embeds when no explicit JSON field name was given.
		if field.Anonymous && name == "" && unwrapPointers(field.Type).Kind() == reflect.Struct {
			b.collectFields(unwrapPointers(field.Type), properties, required)
			continue
		}
		// Fall back to the exported Go field identifier when json tag omits a custom name.
		if name == "" {
			name = field.Name
		}
		properties[name] = applyFieldConstraints(b.build(field.Type), field.Tag)
		// Non-pointer fields without omitempty/omitzero are required inputs.
		if !omitEmpty && field.Type.Kind() != reflect.Pointer {
			*required = append(*required, name)
		}
	}
}

// parseJSONFieldTag extracts the serialized field name, omitempty flag, and skip status.
func parseJSONFieldTag(field reflect.StructField) (name string, omitEmpty bool, skip bool) {
	// Unexported non-embedded fields are invisible to encoding/json.
	if !field.IsExported() && !field.Anonymous {
		return "", false, true
	}
	tag := field.Tag.Get("json")
	// Explicit "-" suppresses JSON serialization completely.
	if tag == "-" {
		return "", false, true
	}
	parts := strings.Split(tag, ",")
	for _, opt := range parts[1:] {
		// Treat both omitempty and Go 1.24+ omitzero as optional fields in JSON Schema.
		if opt == "omitempty" || opt == "omitzero" {
			omitEmpty = true
		}
	}
	return parts[0], omitEmpty, false
}

// applyFieldConstraints attaches desc, enum, minimum, and maximum struct tag annotations.
func applyFieldConstraints(schema map[string]any, tag reflect.StructTag) map[string]any {
	// Attach human/model-readable field guidance when desc tag is present.
	if desc := tag.Get("desc"); desc != "" {
		schema["description"] = desc
	}
	// Parse comma-separated enum constraints for constrained string inputs.
	if enumRaw := tag.Get("enum"); enumRaw != "" {
		schema["enum"] = strings.Split(enumRaw, ",")
	}
	for _, key := range []string{"minimum", "maximum"} {
		// Only record numeric bounds that parse as valid IEEE-754 floats.
		if bound, err := strconv.ParseFloat(tag.Get(key), 64); err == nil {
			schema[key] = bound
		}
	}
	return schema
}

// unwrapPointers peels all pointer indirections off t to inspect the underlying value kind.
func unwrapPointers(t reflect.Type) reflect.Type {
	// Loop through arbitrarily nested pointers until reaching a value type.
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}
