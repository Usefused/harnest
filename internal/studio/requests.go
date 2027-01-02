// Owns the request contract of Studio's API: JSON in, a result or a {"detail": ...} error out.
package studio

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// requestError carries the HTTP status and the message the browser shows.
type requestError struct {
	status int
	detail string
}

// Error returns the message for the browser.
func (e *requestError) Error() string { return e.detail }

// invalid reports input the user can correct.
func invalid(format string, args ...any) error {
	return &requestError{http.StatusUnprocessableEntity, fmt.Sprintf(format, args...)}
}

// conflict reports that the project changed since the user looked at it.
func conflict(format string, args ...any) error {
	return &requestError{http.StatusConflict, fmt.Sprintf(format, args...)}
}

// notFound reports something that is not there any more.
func notFound(format string, args ...any) error {
	return &requestError{http.StatusNotFound, fmt.Sprintf(format, args...)}
}

// upstream reports a failure of another service, such as the agent or Fused.
func upstream(format string, args ...any) error {
	return &requestError{http.StatusBadGateway, fmt.Sprintf(format, args...)}
}

// respond writes the result, or the error with the status it asks for.
func respond(w http.ResponseWriter, payload any, err error) {
	if err == nil {
		writeJSON(w, http.StatusOK, payload)
		return
	}
	var problem *requestError
	if errors.As(err, &problem) {
		writeDetailError(w, problem.status, problem.detail)
		return
	}
	writeDetailError(w, http.StatusBadRequest, err.Error())
}

// query serves a request without a body.
func query(run func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		result, err := run(r)
		respond(w, result, err)
	}
}

// action decodes the JSON body of a request before running it.
func action[T any](run func(r *http.Request, body T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body T
		if err := decodeJSONBody(r, &body); err != nil {
			writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		result, err := run(r, body)
		respond(w, result, err)
	}
}

// change is an action that writes to a project. Two of them never overlap.
func change[T any](s *Server, run func(r *http.Request, body T) (any, error)) http.HandlerFunc {
	return action(func(r *http.Request, body T) (any, error) {
		s.changes.Lock()
		defer s.changes.Unlock()
		return run(r, body)
	})
}

// writeJSON serializes payload as UTF-8 JSON with no-store caching headers.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Return a structured 500 JSON payload if encoding fails unexpectedly.
	if err := enc.Encode(payload); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"detail":"Internal serialization error"}`)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// writeDetailError writes a {"detail": ...} JSON error matching host.js expectations.
func writeDetailError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

// decodeJSONBody reads a bounded JSON request body into dst.
func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("request body is required")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxStudioBodyBytes+1))
	if err != nil {
		return errors.New("unable to read request body")
	}
	// Reject oversized payloads before JSON decoding to bound memory usage.
	if len(raw) > maxStudioBodyBytes {
		return errors.New("request body exceeds 2 MiB limit")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON payload: %w", err)
	}
	return nil
}
