// Package httpserver wire helpers keep error bodies, strict JSON body parsing, FastAPI-style
// validation errors, identifiers, and timestamps identical to the Harnest v0.5.1 HTTP contract.
package httpserver

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// defaultApprovalTTL mirrors v0.5.1 ApprovalPolicy.timeout_seconds (900 seconds).
	defaultApprovalTTL = 900 * time.Second
	// defaultClientToolTTL mirrors v0.5.1 client_tool(timeout_seconds=300).
	defaultClientToolTTL = 300 * time.Second
)

// writeErrorJSON emits the FastAPI HTTPException body {"detail": ...} used by every v0.5.1 route.
func writeErrorJSON(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]any{"detail": detail})
}

// writeValidationError mirrors FastAPI's 422 RequestValidationError body for one invalid field.
func writeValidationError(w http.ResponseWriter, loc []any, errType, msg string, input any) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"detail": []map[string]any{{"type": errType, "loc": loc, "msg": msg, "input": input}},
	})
}

// requiredSessionQuery reads the required ?sessionId parameter: 422 when absent, 400 when blank.
func requiredSessionQuery(w http.ResponseWriter, r *http.Request) (string, bool) {
	q := r.URL.Query()
	// FastAPI rejects a missing required query parameter before the handler runs.
	if !q.Has("sessionId") {
		writeValidationError(w, []any{"query", "sessionId"}, "missing", "Field required", nil)
		return "", false
	}
	value := q.Get("sessionId")
	// The handler itself rejects whitespace-only session identifiers.
	if strings.TrimSpace(value) == "" {
		writeErrorJSON(w, http.StatusBadRequest, "sessionId must be non-empty")
		return "", false
	}
	return value, true
}

// formatByteSize renders a byte count with the largest exact binary unit, like v0.5.1 format_byte_size.
func formatByteSize(value int64) string {
	units := []struct {
		suffix string
		size   int64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}}
	for _, unit := range units {
		// Use the first unit that divides the value exactly so the message stays lossless.
		if value%unit.size == 0 {
			return fmt.Sprintf("%d%s", value/unit.size, unit.suffix)
		}
	}
	return fmt.Sprintf("%dB", value)
}

// readBoundedBody reads at most limit bytes and reports 413 with the v0.5.1 message when exceeded.
func readBoundedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	// Map http.MaxBytesReader rejections to 413 Payload Too Large instead of generic 400.
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		writeErrorJSON(w, http.StatusRequestEntityTooLarge, "Request body too large")
		return nil, false
	}
	// Treat other transport read failures as malformed input rather than server faults.
	if err != nil {
		writeErrorJSON(w, http.StatusBadRequest, "Invalid request body")
		return nil, false
	}
	// Stop before accepting a body larger than the configured request ceiling.
	if int64(len(data)) > limit {
		writeErrorJSON(w, http.StatusRequestEntityTooLarge, "Request body exceeds "+formatByteSize(limit))
		return nil, false
	}
	return data, true
}

// readJSONObject enforces application/json, the body size limit, UTF-8 JSON, and a top-level object.
func (s *Server) readJSONObject(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	// Accept standard JSON and A2A v1.0 media types while rejecting form posts for CSRF safety.
	mediaType := normalizeMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" && mediaType != "application/a2a+json" {
		writeErrorJSON(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return nil, false
	}
	data, ok := readBoundedBody(w, r, s.maxBodyBytes)
	// readBoundedBody already wrote the 400 or 413 response.
	if !ok {
		return nil, false
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	// Reject undecodable bodies and trailing garbage with the v0.5.1 message.
	if err := decoder.Decode(&value); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeErrorJSON(w, http.StatusBadRequest, "Invalid UTF-8 JSON")
		return nil, false
	}
	payload, isObject := normalizeJSONNumbers(value).(map[string]any)
	// Only JSON objects are valid request envelopes.
	if !isObject {
		writeErrorJSON(w, http.StatusBadRequest, "Expected a JSON object")
		return nil, false
	}
	return payload, true
}

// normalizeJSONNumbers converts json.Number values to float64 so downstream code sees encoding/json defaults.
func normalizeJSONNumbers(value any) any {
	// Recurse through containers and convert leaf numbers; other scalars pass through unchanged.
	switch typed := value.(type) {
	case json.Number:
		f, _ := typed.Float64()
		return f
	case map[string]any:
		for key, item := range typed {
			typed[key] = normalizeJSONNumbers(item)
		}
		return typed
	case []any:
		for idx, item := range typed {
			typed[idx] = normalizeJSONNumbers(item)
		}
		return typed
	default:
		return value
	}
}

// hasOnlyKeys reports whether every key of payload belongs to the allowed set (pydantic extra="forbid").
func hasOnlyKeys(payload map[string]any, allowed ...string) bool {
	permitted := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		permitted[key] = true
	}
	for key := range payload {
		// Any unknown key invalidates the whole envelope.
		if !permitted[key] {
			return false
		}
	}
	return true
}

// hasExactlyKeys reports whether payload contains exactly the expected key set.
func hasExactlyKeys(payload map[string]any, expected ...string) bool {
	return len(payload) == len(expected) && hasOnlyKeys(payload, expected...)
}

// newUUIDHex returns 32 random hex characters, matching Python uuid.uuid4().hex identifiers.
func newUUIDHex() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

// newResponseID mints a v0.5.1 style response identifier ("resp_" + uuid hex).
func newResponseID() string {
	return "resp_" + newUUIDHex()
}

// isoUTC formats t like Python datetime.fromtimestamp(ts, tz=timezone.utc).isoformat().
func isoUTC(t time.Time) string {
	t = t.UTC()
	// Python omits the fractional part entirely when microseconds are zero.
	if t.Nanosecond()/1000 == 0 {
		return t.Format("2006-01-02T15:04:05-07:00")
	}
	return t.Format("2006-01-02T15:04:05.000000-07:00")
}

// errInvalidRequest marks a request envelope that failed strict v0.5.1 validation.
var errInvalidRequest = errors.New("invalid request")
