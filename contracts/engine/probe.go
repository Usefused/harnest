// Readiness polling, capability discovery, and thread-safe process log capture.
package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// syncBuffer is a goroutine-safe, bounded bytes buffer for subprocess logs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

// Write appends p up to the configured cap so runaway logs cannot exhaust memory.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Retain the latest output once the buffer reaches its cap by dropping older bytes.
	if b.max > 0 && b.buf.Len()+len(p) > b.max {
		overflow := b.buf.Len() + len(p) - b.max
		if overflow >= b.buf.Len() {
			b.buf.Reset()
		} else {
			b.buf.Next(overflow)
		}
	}
	return b.buf.Write(p)
}

// String returns a snapshot of the captured log text.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitForHealthz polls GET /healthz until HTTP 200, early process exit, or timeout.
func waitForHealthz(client *http.Client, baseURL string, done <-chan error, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	probeClient := &http.Client{Timeout: 2 * time.Second, Transport: client.Transport}
	var lastErr error
	for time.Now().Before(deadline) {
		// Detect early server crash instead of waiting for the full startup timeout.
		if done != nil {
			select {
			case err := <-done:
				return fmt.Errorf("process exited before becoming healthy: %v", err)
			default:
			}
		}
		resp, err := probeClient.Get(baseURL + "/healthz")
		// Treat HTTP 200 as ready; retry on transport errors or non-200 warmup responses.
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("healthz status %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out after %s: %v", timeout, lastErr)
}

// probeCapabilities fetches GET /agent and extracts advertised endpoint capabilities.
func probeCapabilities(client *http.Client, baseURL string) Capabilities {
	caps := Capabilities{Endpoints: map[string]string{}}
	resp, err := client.Get(baseURL + "/agent")
	// Return empty capabilities when /agent is unreachable so individual tests report the failure.
	if err != nil {
		return caps
	}
	defer resp.Body.Close()
	// Ignore non-200 /agent responses here; dedicated wire tests assert its exact contract.
	if resp.StatusCode != http.StatusOK {
		return caps
	}
	var payload map[string]any
	// Silently return empty capabilities if /agent returned malformed JSON.
	if json.NewDecoder(resp.Body).Decode(&payload) != nil {
		return caps
	}
	caps.Framework, _ = payload["framework"].(string)
	caps.Mode, _ = payload["mode"].(string)
	populateEndpoints(&caps, payload)
	return caps
}

// populateEndpoints copies the /agent endpoints map into typed boolean capability flags.
func populateEndpoints(caps *Capabilities, payload map[string]any) {
	rawEndpoints, ok := payload["endpoints"].(map[string]any)
	// Skip when /agent omits the endpoints object.
	if !ok {
		return
	}
	for k, v := range rawEndpoints {
		if path, isStr := v.(string); isStr {
			caps.Endpoints[k] = path
		}
	}
	_, caps.A2A = caps.Endpoints["agentCard"]
	_, caps.AGUI = caps.Endpoints["agui"]
	_, caps.Live = caps.Endpoints["live"]
	_, caps.OpenAPI = caps.Endpoints["openapi"]
	_, caps.Assets = caps.Endpoints["assets"]
	_, caps.Feedback = caps.Endpoints["feedback"]
	_, caps.OnlineEval = caps.Endpoints["onlineEvaluations"]
}
