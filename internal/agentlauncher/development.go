//go:build !harnest_release

// Builds the launcher from source for contributor (non-release) builds.

package agentlauncher

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

var embeddedLauncher []byte

// Load compiles the tiny launcher only for contributor builds without release assets.
func Load(ctx context.Context) ([]byte, error) {
	_, source, _, ok := runtime.Caller(0)
	// Fail with actionable guidance when built outside a repository checkout without embedded assets.
	if !ok {
		return nil, fmt.Errorf("cannot locate source checkout to build harnest-agent launcher; rebuild with -tags harnest_release")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(source)))
	// Verify go.mod exists at the inferred checkout root before invoking go build.
	if info, err := os.Stat(filepath.Join(root, "go.mod")); err != nil || info.IsDir() {
		return nil, fmt.Errorf("source checkout %q is missing go.mod; run from a Fused source checkout or rebuild with -tags harnest_release", root)
	}
	temporary, err := os.MkdirTemp("", "harnest-launcher-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temporary)
	output := filepath.Join(temporary, "launcher")
	command := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags=-s -w", "-o", output, "./cmd/harnest-agent")
	command.Dir = root
	// Build a static launcher binary without CGO so packaged executables stay portable.
	command.Env = append(os.Environ(), "CGO_ENABLED=0")
	if data, err := command.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("build source launcher: %w: %s", err, data)
	}
	return os.ReadFile(output)
}
