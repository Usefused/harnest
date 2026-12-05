//go:build !windows

// Provides the non-Windows platform hook for extra Python interpreter discovery.

package main

import (
	"context"
	"os/exec"
)

// discoverPlatformPythons is a no-op on Unix hosts where PATH lookup already covers standard installs.
func discoverPlatformPythons(
	_ context.Context,
	_ func(string) string,
	_ string,
	_ func(context.Context, string, ...string) *exec.Cmd,
) []string {
	return nil
}
