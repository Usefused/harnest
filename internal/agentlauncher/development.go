// Package agentlauncher builds specialized native harnest-agent executables on demand using the local Go toolchain.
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

// Load compiles the base native harnest-agent launcher from the local Go source checkout.
func Load(ctx context.Context) ([]byte, error) {
	return buildLauncher(ctx, nil, nil)
}

// Native builds a private, specialized launcher from the matching source checkout.
func Native(ctx context.Context, plan Plan) ([]byte, error) {
	return buildLauncher(ctx, plan, nil)
}

// NativeWithGoApp links an authored Go bundle directly into cmd/harnest-agent as a single in-process binary when possible.
func NativeWithGoApp(ctx context.Context, plan Plan, goApp *InProcessGoApp) ([]byte, bool, error) {
	// Fall back to standard launcher compilation when the bundle has no in-process Go module.
	if goApp == nil || strings.TrimSpace(goApp.ModuleDir) == "" || strings.TrimSpace(goApp.MainOverlaySource) == "" {
		raw, err := buildLauncher(ctx, plan, nil)
		return raw, false, err
	}
	raw, err := buildLauncher(ctx, plan, goApp)
	return raw, err == nil, err
}

// buildLauncher builds a feature-selected harnest-agent launcher using the local Go toolchain and source checkout.
func buildLauncher(ctx context.Context, plan Plan, goApp *InProcessGoApp) ([]byte, error) {
	root, err := resolveSourceCheckoutRoot()
	if err != nil {
		return nil, err
	}
	temporary, err := os.MkdirTemp("", "harnest-launcher-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temporary)
	output := filepath.Join(temporary, "launcher")
	args, env, err := prepareLauncherBuild(root, temporary, plan, goApp)
	if err != nil {
		return nil, err
	}
	args = append(args, "-o", output, "./cmd/harnest-agent")
	command := exec.CommandContext(ctx, "go", args...)
	command.Dir = root
	command.Env = env
	if data, err := command.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("build source launcher: %w: %s", err, data)
	}
	return os.ReadFile(output)
}

// resolveSourceCheckoutRoot finds the Harnest Go module root via HARNEST_SOURCE_ROOT or compiled source path.
func resolveSourceCheckoutRoot() (string, error) {
	// Honor an explicit checkout override first so -trimpath binaries can still compile standalone executables.
	if envRoot := strings.TrimSpace(os.Getenv("HARNEST_SOURCE_ROOT")); envRoot != "" {
		if info, err := os.Stat(filepath.Join(envRoot, "go.mod")); err == nil && !info.IsDir() {
			return envRoot, nil
		}
		return "", fmt.Errorf("HARNEST_SOURCE_ROOT %q does not contain go.mod", envRoot)
	}
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("cannot locate Fused source checkout to build harnest-agent (set HARNEST_SOURCE_ROOT)")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(source)))
	if info, err := os.Stat(filepath.Join(root, "go.mod")); err != nil || info.IsDir() {
		return "", fmt.Errorf("source checkout %q is missing go.mod (set HARNEST_SOURCE_ROOT to build standalone executables)", root)
	}
	return root, nil
}

// prepareLauncherBuild constructs go build flags, feature/in-process overlays, and optional go.work environment.
func prepareLauncherBuild(root, dir string, p Plan, goApp *InProcessGoApp) ([]string, []string, error) {
	args, replaceMap, err := buildFlagsAndReplacements(root, dir, p)
	if err != nil {
		return nil, nil, err
	}
	env := append(os.Environ(), "CGO_ENABLED=0")
	// Attach the user's staged Go module via a temporary go.work and overlaid init file when linking single-process.
	if goApp != nil {
		genFile := filepath.Join(dir, "inproc_user_app_gen.go")
		if err := os.WriteFile(genFile, []byte(goApp.MainOverlaySource), 0600); err != nil {
			return nil, nil, err
		}
		replaceMap[filepath.Join(root, "cmd", "harnest-agent", "inproc_user_app_gen.go")] = genFile
		workFile, err := writeTempGoWork(dir, root, goApp.ModuleDir)
		if err != nil {
			return nil, nil, err
		}
		env = append(env, "GOWORK="+workFile)
	} else {
		env = append(env, "GOWORK=off")
	}
	// Emit overlay.json whenever feature constants or in-process Go bindings are replaced.
	if len(replaceMap) > 0 {
		overlay := filepath.Join(dir, "overlay.json")
		data, err := json.Marshal(map[string]map[string]string{"Replace": replaceMap})
		if err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(overlay, data, 0600); err != nil {
			return nil, nil, err
		}
		args = append(args, "-overlay="+overlay)
	}
	return args, env, nil
}

// writeTempGoWork writes an isolated go.work uniting the Harnest checkout, embedded Go SDK, and staged user module.
func writeTempGoWork(dir, root, userModDir string) (string, error) {
	workPath := filepath.Join(dir, "go.work")
	goVer := readRootGoVersion(filepath.Join(root, "go.mod"))
	content := fmt.Sprintf("go %s\n\nuse (\n\t%q\n\t%q\n\t%q\n)\n",
		goVer,
		root,
		filepath.Join(root, "sdk", "go"),
		userModDir,
	)
	return workPath, os.WriteFile(workPath, []byte(content), 0600)
}

// readRootGoVersion extracts the exact `go X.Y.Z` version directive from goModPath so go.work never under-specifies it.
func readRootGoVersion(goModPath string) string {
	raw, err := os.ReadFile(goModPath)
	// Default cautiously if go.mod cannot be read.
	if err != nil {
		return strings.TrimPrefix(runtime.Version(), "go")
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		// Match the root module's exact `go <version>` directive.
		if strings.HasPrefix(trimmed, "go ") {
			if ver := strings.TrimSpace(strings.TrimPrefix(trimmed, "go ")); ver != "" {
				return ver
			}
		}
	}
	return strings.TrimPrefix(runtime.Version(), "go")
}

// buildFlagsAndReplacements selects optional imports with build tags and prepares the feature overlay map.
func buildFlagsAndReplacements(root, dir string, p Plan) ([]string, map[string]string, error) {
	args := []string{"build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w"}
	replaceMap := make(map[string]string)
	if p == nil {
		return args, replaceMap, nil
	}
	source := filepath.Join(dir, "features.go")
	if err := os.WriteFile(source, p.source(), 0600); err != nil {
		return nil, nil, err
	}
	replaceMap[filepath.Join(root, "internal", "nativefeatures", "defaults.go")] = source
	tags := []string{"harnest_slim"}
	for _, name := range p.names() {
		if p[name] {
			tags = append(tags, "harnest_"+name)
		}
	}
	return append(args, "-tags="+strings.Join(tags, ",")), replaceMap, nil
}
