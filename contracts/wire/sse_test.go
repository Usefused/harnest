// SSE stream parser and client helper for /responses, /events, and /agui contract tests.
package wire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"harnest.dev/harnest/contracts/engine"
)

// sseEvent holds one parsed Server-Sent Event frame.
type sseEvent struct {
	Event string
	Data  string
	ID    string
}

// jsonData decodes the event payload as a JSON object when possible.
func (e sseEvent) jsonData() (map[string]any, bool) {
	var out map[string]any
	// Treat non-JSON data (e.g. [DONE]) as non-object frames.
	if json.Unmarshal([]byte(e.Data), &out) != nil {
		return nil, false
	}
	return out, true
}

// postSSE sends a streaming POST request and parses all SSE frames until EOF.
func postSSE(t *testing.T, eng *engine.Engine, path string, payload any) (*http.Response, []sseEvent) {
	t.Helper()
	raw, err := json.Marshal(payload)
	// Fail immediately if the caller provided an unmarshalable payload.
	if err != nil {
		t.Fatalf("marshal SSE body for %s: %v", path, err)
	}
	req, err := http.NewRequest(http.MethodPost, eng.URL(path), bytes.NewReader(raw))
	// Fail on malformed URL construction.
	if err != nil {
		t.Fatalf("new SSE request %s: %v", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := eng.Client.Do(req)
	// Include server logs on transport failures.
	if err != nil {
		t.Fatalf("POST %s SSE failed: %v\nlogs:\n%s", path, err, eng.Logs())
	}
	defer resp.Body.Close()
	events := parseSSE(t, resp.Body)
	return resp, events
}

// parseSSE reads RFC SSE frames delimited by blank lines from r.
func parseSSE(t *testing.T, r io.Reader) []sseEvent {
	t.Helper()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var events []sseEvent
	var cur sseEvent
	var dataLines []string
	flush := func() {
		// Ignore blank separator lines when no event fields were accumulated.
		if cur.Event == "" && cur.ID == "" && len(dataLines) == 0 {
			return
		}
		cur.Data = strings.Join(dataLines, "\n")
		events = append(events, cur)
		cur = sseEvent{}
		dataLines = nil
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		// Blank lines terminate the current SSE frame.
		if line == "" {
			flush()
			continue
		}
		applySSELine(line, &cur, &dataLines)
	}
	flush()
	// Report read errors other than clean EOF.
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan SSE stream: %v", err)
	}
	return events
}

// applySSELine parses a single SSE field line into cur or dataLines.
func applySSELine(line string, cur *sseEvent, dataLines *[]string) {
	// Skip SSE comment lines beginning with a colon.
	if strings.HasPrefix(line, ":") {
		return
	}
	field, value, found := strings.Cut(line, ":")
	// Ignore malformed lines lacking a field separator.
	if !found {
		return
	}
	value = strings.TrimPrefix(value, " ")
	switch field {
	case "event":
		cur.Event = value
	case "id":
		cur.ID = value
	case "data":
		*dataLines = append(*dataLines, value)
	}
}

// sseEventNames returns the ordered list of event names or embedded JSON types.
func sseEventNames(events []sseEvent) []string {
	out := make([]string, 0, len(events))
	for _, ev := range events {
		// Prefer explicit SSE event field when present.
		if ev.Event != "" {
			out = append(out, ev.Event)
			continue
		}
		if m, ok := ev.jsonData(); ok {
			if typ, ok := m["type"].(string); ok {
				out = append(out, typ)
			}
		}
	}
	return out
}

// hasSSEEvent reports whether any parsed SSE frame matches name.
func hasSSEEvent(events []sseEvent, name string) bool {
	for _, got := range sseEventNames(events) {
		// Exact event-name matching avoids false positives across similar suffixes.
		if got == name {
			return true
		}
	}
	return false
}
