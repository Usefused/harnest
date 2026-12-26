// Package durability provides pluggable payload codecs for persisted run, wait, and A2A task records.
package durability

import "encoding/json"

// Codec encodes and decodes arbitrary structured payloads persisted inside a DurabilityStore.
type Codec interface {
	Encode(v any) ([]byte, error)
	Decode(data []byte, out any) error
}

// JSONCodec is the default Codec implementation using encoding/json.
type JSONCodec struct{}

// Encode marshals v to JSON bytes.
func (JSONCodec) Encode(v any) ([]byte, error) {
	return json.Marshal(v)
}

// Decode unmarshals JSON bytes into out.
func (JSONCodec) Decode(data []byte, out any) error {
	return json.Unmarshal(data, out)
}

// normalizeCodec returns codec when non-nil or defaults to JSONCodec.
func normalizeCodec(codec Codec) Codec {
	// Default to JSON encoding when callers do not supply a custom codec.
	if codec == nil {
		return JSONCodec{}
	}
	return codec
}

// encodeMap serializes a string-keyed map using codec, normalizing nil maps to empty objects.
func encodeMap(codec Codec, m map[string]any) ([]byte, error) {
	// Store an empty object rather than null so reads always return a usable map.
	if m == nil {
		m = map[string]any{}
	}
	return codec.Encode(m)
}

// decodeMap deserializes raw bytes into a non-nil string-keyed map.
func decodeMap(codec Codec, raw []byte) (map[string]any, error) {
	// Return an empty map cleanly when persisted bytes are empty.
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := codec.Decode(raw, &out); err != nil {
		return nil, err
	}
	// Normalize decoded JSON null back to an empty map.
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}
