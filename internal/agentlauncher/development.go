//go:build !harnest_release

// Builds the launcher from source for contributor (non-release) builds.

package agentlauncher

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var embeddedLauncher []byte

// Load compiles the tiny launcher only for contributor builds without release assets.
func Load(ctx context.Context) ([]byte, error) {
	return buildLauncher(ctx, nil)
}

// Native builds a private, specialized launcher from the matching source checkout.
func Native(ctx context.Context, plan Plan) ([]byte, error) {
	return buildLauncher(ctx, plan)
}

// buildLauncher shares the release platform flags and isolates overlays from the checkout.
func buildLauncher(ctx context.Context, plan Plan) ([]byte, error) {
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
	args, err := buildFlags(root, temporary, plan)
	if err != nil {
		return nil, err
	}
	args = append(args, "-o", output, "./cmd/harnest-agent")
	command := exec.CommandContext(ctx, "go", args...)
	command.Dir = root
	// Build a static launcher binary without CGO so packaged executables stay portable.
	command.Env = append(os.Environ(), "CGO_ENABLED=0")
	if data, err := command.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("build source launcher: %w: %s", err, data)
	}
	return os.ReadFile(output)
}

// buildFlags selects optional imports with build tags and lets Go fold disabled feature branches.
func buildFlags(root, dir string, p Plan) ([]string, error) {
	args := []string{"build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w"}
	if p == nil {
		return append(args, "-tags=harnest_pack"), nil
	}
	source := filepath.Join(dir, "features.go")
	if err := os.WriteFile(source, p.source(), 0600); err != nil {
		return nil, err
	}
	overlay := filepath.Join(dir, "overlay.json")
	data, err := json.Marshal(map[string]map[string]string{"Replace": {filepath.Join(root, "internal", "nativefeatures", "defaults.go"): source}})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(overlay, data, 0600); err != nil {
		return nil, err
	}
	tags := []string{"harnest_slim"}
	for _, name := range p.names() {
		if p[name] {
			tags = append(tags, "harnest_"+name)
		}
	}
	return append(args, "-tags="+strings.Join(tags, ","), "-overlay="+overlay), nil
}
