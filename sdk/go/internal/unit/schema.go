// JSON Schema generation from Go input types.
package unit

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"time"
)

var (
	timeType       = reflect.TypeOf(time.Time{})
	rawMessageType = reflect.TypeOf(json.RawMessage(nil))
)

// schemaFor describes t as JSON Schema, following encoding/json's field
// rules so the schema matches what decoding accepts.
func schemaFor(t reflect.Type) map[string]any {
	return (&schemaBuilder{active: map[reflect.Type]bool{}}).build(t)
}

type schemaBuilder struct {
	// active guards recursive types, which would otherwise never terminate.
	active map[reflect.Type]bool
}

// build dispatches on the Go kind after unwrapping pointers.
func (b *schemaBuilder) build(t reflect.Type) map[string]any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == timeType {
		return map[string]any{"type": "string", "format": "date-time"}
	}
	if t == rawMessageType {
		return map[string]any{}
	}
	if schema, ok := scalarSchema(t.Kind()); ok {
		return schema
	}
	return b.composite(t)
}

// scalarSchema maps JSON scalar kinds.
func scalarSchema(kind reflect.Kind) (map[string]any, bool) {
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
	}
	return nil, false
}

// composite handles structs, collections, and anything else as unconstrained.
func (b *schemaBuilder) composite(t reflect.Type) map[string]any {
	switch t.Kind() {
	case reflect.Struct:
		return b.object(t)
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			// encoding/json sends byte slices as base64 text.
			return map[string]any{"type": "string", "contentEncoding": "base64"}
		}
		return map[string]any{"type": "array", "items": b.build(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": b.build(t.Elem())}
	}
	return map[string]any{}
}

// object lists exported fields; fields without omitempty and not pointers
// are required, matching what a Go author can rely on after decoding.
func (b *schemaBuilder) object(t reflect.Type) map[string]any {
	if b.active[t] {
		return map[string]any{"type": "object"}
	}
	b.active[t] = true
	defer delete(b.active, t)
	properties := map[string]any{}
	required := []string{}
	b.addFields(t, properties, &required)
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// addFields adds a struct's fields, flattening embedded structs like
// encoding/json does.
func (b *schemaBuilder) addFields(t reflect.Type, properties map[string]any, required *[]string) {
	for index := 0; index < t.NumField(); index++ {
		field := t.Field(index)
		name, omitEmpty, skip := jsonName(field)
		if skip {
			continue
		}
		if field.Anonymous && name == "" && indirect(field.Type).Kind() == reflect.Struct {
			b.addFields(indirect(field.Type), properties, required)
			continue
		}
		if name == "" {
			name = field.Name
		}
		properties[name] = annotate(b.build(field.Type), field.Tag)
		if !omitEmpty && field.Type.Kind() != reflect.Pointer {
			*required = append(*required, name)
		}
	}
}

// jsonName reads the json tag; skip is true for unexported or "-" fields.
func jsonName(field reflect.StructField) (name string, omitEmpty, skip bool) {
	if !field.IsExported() && !field.Anonymous {
		return "", false, true
	}
	tag := field.Tag.Get("json")
	if tag == "-" {
		return "", false, true
	}
	parts := strings.Split(tag, ",")
	for _, option := range parts[1:] {
		omitEmpty = omitEmpty || option == "omitempty" || option == "omitzero"
	}
	return parts[0], omitEmpty, false
}

// annotate applies the desc, enum, minimum, and maximum struct tags.
func annotate(schema map[string]any, tag reflect.StructTag) map[string]any {
	if text := tag.Get("desc"); text != "" {
		schema["description"] = text
	}
	if values := tag.Get("enum"); values != "" {
		schema["enum"] = strings.Split(values, ",")
	}
	for _, key := range []string{"minimum", "maximum"} {
		if value, err := strconv.ParseFloat(tag.Get(key), 64); err == nil {
			schema[key] = value
		}
	}
	return schema
}

func indirect(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}
