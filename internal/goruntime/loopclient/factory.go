// Package loopclient constructs initialized stdio LoopProtocol v1.1 external loops from agent-ir specs.
package loopclient

import (
	"context"
	"fmt"
	"io"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// ExternalLoop combines contract.Runnable with lifecycle control and capability inspection.
type ExternalLoop interface {
	contract.Runnable
	io.Closer
	Info() *InitializedInfo
	Health(ctx context.Context) error
	Cancel(ctx context.Context, runID string) error
}

// NewExternalLoop spawns and initializes a stdio LoopProtocol v1.1 client from an IR ExternalLoopSpec.
func NewExternalLoop(
	ctx context.Context,
	spec agentir.ExternalLoopSpec,
	callbacks contract.HarnessCallbacks,
) (ExternalLoop, error) {
	// Reject non-stdio transports explicitly in v1.
	if spec.Transport.Kind != "stdio" {
		return nil, fmt.Errorf("external loop %q has unsupported transport kind %q (only stdio is supported)", spec.Name, spec.Transport.Kind)
	}
	cwd := ""
	if spec.Transport.Cwd != nil {
		cwd = *spec.Transport.Cwd
	}
	client, err := NewStdioClient(ctx, spec.Transport.Command, spec.Transport.Env, cwd, callbacks)
	if err != nil {
		return nil, err
	}
	// Terminate the child process immediately if the initialize handshake fails.
	if _, err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}
