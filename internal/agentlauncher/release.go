//go:build harnest_release

// Returns the prebuilt, embedded launcher in release builds.

package agentlauncher

import "context"

// Load uses the prebuilt launcher so installed CLIs never need a Go toolchain.
func Load(_ context.Context) ([]byte, error) { return Embedded() }

// Native builds from the release's pinned archives without a checkout, Go installation or network.
func Native(ctx context.Context, plan Plan) ([]byte, error) {
	inputs, err := embeddedInputs()
	if err != nil {
		return nil, err
	}
	return buildOffline(ctx, inputs, plan)
}

// NativeWithGoApp builds the specialized release launcher from embedded archives when no source checkout is used.
func NativeWithGoApp(ctx context.Context, plan Plan, _ *InProcessGoApp) ([]byte, bool, error) {
	raw, err := Native(ctx, plan)
	return raw, false, err
}
