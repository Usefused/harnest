//go:build harnest_pack

// The Python pack launcher excludes the native runtime and its dependencies.
package main

import (
	"fmt"

	"harnest.dev/harnest/internal/agentpack"
)

// launchNative rejects incompatible payloads in launchers built for Python framework packs.
func launchNative(*agentpack.Archive, agentpack.Executable, options) (int, error) {
	return 1, fmt.Errorf("expected a Python runtime pack")
}
