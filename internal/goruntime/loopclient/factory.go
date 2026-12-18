// Package loopclient implements LoopProtocol v1 client transports for stdio, Unix socket, and HTTP SSE external loops.
package loopclient

import (
	"context"
	"fmt"
	"io"
	"os"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// ExternalLoop combines contract.Runnable with lifecycle control operations for an external loop client.
type ExternalLoop interface {
	contract.Runnable
	io.Closer
	Health(ctx context.Context) error
	Cancel(ctx context.Context, runID string) error
}

// NewExternalLoop constructs and initializes a LoopProtocol v1 client from an IR ExternalLoopSpec.
func NewExternalLoop(
	ctx context.Context,
	spec agentir.ExternalLoopSpec,
	callbacks contract.HarnessCallbacks,
) (contract.Runnable, error) {
	// Dispatch by configured transport kind to create and verify the backing client.
	switch spec.Transport.Kind {
	case "stdio":
		return newStdioExternalLoop(ctx, spec.Transport, callbacks)
	case "unix":
		return newUnixExternalLoop(ctx, spec.Transport, callbacks)
	case "http_sse":
		return newHTTPExternalLoop(ctx, spec.Transport, callbacks)
	default:
		return nil, fmt.Errorf("external loop %q has unsupported transport kind %q", spec.Name, spec.Transport.Kind)
	}
}

// newStdioExternalLoop spawns a stdio sidecar process and runs the initialize handshake.
func newStdioExternalLoop(
	ctx context.Context,
	transport agentir.ExternalLoopTransportSpec,
	callbacks contract.HarnessCallbacks,
) (ExternalLoop, error) {
	client, err := NewStdioClient(ctx, transport.Command, transport.Env, callbacks)
	// Return spawn errors before attempting protocol initialization.
	if err != nil {
		return nil, err
	}
	// Close the child process cleanly if the initial handshake fails.
	if _, err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// newUnixExternalLoop connects to a Unix domain socket sidecar and runs the initialize handshake.
func newUnixExternalLoop(
	ctx context.Context,
	transport agentir.ExternalLoopTransportSpec,
	callbacks contract.HarnessCallbacks,
) (ExternalLoop, error) {
	socketPath := ""
	// Dereference optional socket path pointer safely before dialing.
	if transport.SocketPath != nil {
		socketPath = *transport.SocketPath
	}
	client, err := NewUnixClient(ctx, socketPath, callbacks)
	// Return dial errors before attempting protocol initialization.
	if err != nil {
		return nil, err
	}
	// Close the socket if initialize fails so callers do not leak file descriptors.
	if _, err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// newHTTPExternalLoop builds an HTTP+SSE client and verifies reachability via Describe.
func newHTTPExternalLoop(
	ctx context.Context,
	transport agentir.ExternalLoopTransportSpec,
	callbacks contract.HarnessCallbacks,
) (ExternalLoop, error) {
	baseURL := ""
	// Dereference optional URL pointer safely before validating.
	if transport.URL != nil {
		baseURL = *transport.URL
	}
	// Reject empty remote loop URLs before issuing network calls.
	if baseURL == "" {
		return nil, fmt.Errorf("http_sse transport requires a non-empty url")
	}
	headers, err := resolveHeadersEnv(transport.HeadersEnv)
	// Fail fast instead of silently issuing unauthenticated requests when an env var is missing.
	if err != nil {
		return nil, err
	}
	client := NewHTTPClient(baseURL, headers, callbacks)
	// Verify remote loop metadata endpoint during construction for parity with stdio initialize.
	if _, err := client.Describe(ctx); err != nil {
		return nil, err
	}
	return client, nil
}

// resolveHeadersEnv resolves header-name -> env-var-name mappings and fails fast if any env var is unset or empty.
func resolveHeadersEnv(headersEnv map[string]string) (map[string]string, error) {
	// Skip allocation when no header environment mappings are configured.
	if len(headersEnv) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(headersEnv))
	for header, envVar := range headersEnv {
		val, ok := os.LookupEnv(envVar)
		// Refuse to silently drop auth/routing headers when the referenced variable is missing or empty.
		if !ok || val == "" {
			return nil, fmt.Errorf("http_sse header %q references unset or empty environment variable %q", header, envVar)
		}
		out[header] = val
	}
	return out, nil
}
