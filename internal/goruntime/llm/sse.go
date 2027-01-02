// Package llm implements native streaming HTTP clients for OpenAI, Anthropic, and Gemini model APIs.
package llm

import (
	"bufio"
	"io"
	"strings"
)

// sseFrame represents a single parsed Server-Sent Events dispatch.
type sseFrame struct {
	Event string
	Data  string
}

// readSSE consumes an HTTP SSE stream and invokes handler for each completed event frame.
func readSSE(r io.Reader, handler func(sseFrame) error) error {
	scanner := bufio.NewScanner(r)
	// Allow large JSON payload lines (up to 4 MiB) for large tool-call responses.
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var eventName string
	var dataLines []string
	for scanner.Scan() {
		line := scanner.Text()
		// Blank line terminates the current SSE frame and dispatches it.
		if line == "" {
			if err := dispatchSSEFrame(&eventName, &dataLines, handler); err != nil {
				return err
			}
			continue
		}
		parseSSELine(line, &eventName, &dataLines)
	}
	// Check scanner errors before flushing any trailing frame at EOF.
	if err := scanner.Err(); err != nil {
		return err
	}
	return dispatchSSEFrame(&eventName, &dataLines, handler)
}

// parseSSELine updates the pending event name or data buffer from one SSE line.
func parseSSELine(line string, eventName *string, dataLines *[]string) {
	// Skip SSE comments used as keepalive heartbeats.
	if strings.HasPrefix(line, ":") {
		return
	}
	if strings.HasPrefix(line, "event:") {
		*eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		return
	}
	if strings.HasPrefix(line, "data:") {
		val := strings.TrimPrefix(line, "data:")
		// Strip only the single optional leading space per SSE spec.
		val = strings.TrimPrefix(val, " ")
		*dataLines = append(*dataLines, val)
	}
}

// dispatchSSEFrame emits a buffered SSE event when data lines exist and resets the buffer.
func dispatchSSEFrame(eventName *string, dataLines *[]string, handler func(sseFrame) error) error {
	// Ignore empty heartbeats that carried no data lines.
	if len(*dataLines) == 0 {
		*eventName = ""
		return nil
	}
	frame := sseFrame{
		Event: *eventName,
		Data:  strings.Join(*dataLines, "\n"),
	}
	*eventName = ""
	*dataLines = (*dataLines)[:0]
	return handler(frame)
}
