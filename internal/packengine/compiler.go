// Package packengine compiles `pack.go` offline using embedded sdk/go and invokes pack runner subcommands.
package packengine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	sdkgo "github.com/usefused/harnest/sdk/go"
)

var (
	goMainPattern    = regexp.MustCompile(`(?m)^func\s+main\s*\(`)
	goPackagePattern = regexp.MustCompile(`(?m)^package\s+([A-Za-z_][A-Za-z0-9_]*)`)
)

// HasPackGo reports whether packDir has a precompiled pack runner or root public Go source files.
func HasPackGo(packDir string) bool {
	if isRegularFile(filepath.Join(packDir, PrebuiltRunnerFilename)) {
		return true
	}
	files, err := listRootGoFiles(packDir)
	return err == nil && len(files) > 0
}

// ResolveRunner returns an executable runner binary path for packDir, compiling pack.go offline into cache when needed.
func ResolveRunner(ctx context.Context, packDir string) (string, bool, error) {
	prebuilt := filepath.Join(packDir, PrebuiltRunnerFilename)
	// Use stamped precompiled runner directly so branded binaries need zero Go toolchain at runtime.
	if isRegularFile(prebuilt) {
		return prebuilt, true, nil
	}
	goFiles, err := listRootGoFiles(packDir)
	if err != nil || len(goFiles) == 0 {
		return "", false, err
	}
	binPath, err := compilePackRunnerCached(ctx, packDir, goFiles)
	return binPath, err == nil, err
}

// Precompile compiles pack.go (when present) into dstPackDir/_prebuilt_pack_runner and returns its Description.
func Precompile(ctx context.Context, packDir, dstPackDir string) (*PackDescription, error) {
	runner, ok, err := ResolveRunner(ctx, packDir)
	if err != nil || !ok {
		return nil, err
	}
	target := filepath.Join(dstPackDir, PrebuiltRunnerFilename)
	// Copy compiled runner into the staged pack directory when not already targeting it.
	if runner != target {
		data, err := os.ReadFile(runner)
		if err != nil {
			return nil, fmt.Errorf("read compiled pack runner: %w", err)
		}
		if err := os.WriteFile(target, data, 0o755); err != nil {
			return nil, fmt.Errorf("stage compiled pack runner: %w", err)
		}
	}
	var desc PackDescription
	if err := execRunnerJSON(ctx, target, packDir, []string{"--describe"}, nil, &desc); err != nil {
		return nil, err
	}
	return &desc, nil
}

// Describe executes `--describe` against packDir's Go pack runner.
func Describe(ctx context.Context, packDir string) (*PackDescription, error) {
	var desc PackDescription
	if err := runJSONSubcommand(ctx, packDir, []string{"--describe"}, nil, &desc); err != nil {
		return nil, err
	}
	return &desc, nil
}

// PlanInit runs `--plan-init` on packDir's Go pack runner and returns its operations.
func PlanInit(ctx context.Context, packDir string, req PlanRequest) (*PlanResponse, error) {
	req.PackDir = packDir
	var resp PlanResponse
	if err := runJSONSubcommand(ctx, packDir, []string{"--plan-init"}, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PlanMigrate runs `--plan-migrate --from N --to M` on packDir's Go pack runner.
func PlanMigrate(ctx context.Context, packDir string, fromVer, toVer int, req PlanRequest) (*PlanResponse, error) {
	req.PackDir = packDir
	args := []string{"--plan-migrate", "--from", strconv.Itoa(fromVer), "--to", strconv.Itoa(toVer)}
	var resp PlanResponse
	if err := runJSONSubcommand(ctx, packDir, args, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RunCommand executes a registered custom company command on packDir's Go pack runner.
func RunCommand(
	ctx context.Context, packDir, cmdName string, args []string, stdin io.Reader, stdout, stderr io.Writer,
) error {
	runner, ok, err := ResolveRunner(ctx, packDir)
	if err != nil || !ok {
		if err != nil {
			return err
		}
		return fmt.Errorf("pack %s has no pack.go", packDir)
	}
	absPack, err := filepath.Abs(packDir)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, runner, append([]string{"--run-command", cmdName, "--"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.Env = append(os.Environ(), "HARNEST_PACK_DIR="+absPack)
	return cmd.Run()
}

// runJSONSubcommand resolves packDir's runner and delegates JSON RPC execution to execRunnerJSON.
func runJSONSubcommand(ctx context.Context, packDir string, args []string, req, out any) error {
	runner, ok, err := ResolveRunner(ctx, packDir)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("pack %s has no pack.go", packDir)
	}
	return execRunnerJSON(ctx, runner, packDir, args, req, out)
}

// execRunnerJSON invokes runner with optional JSON stdin req and decodes stdout JSON into out.
func execRunnerJSON(ctx context.Context, runner, packDir string, args []string, req, out any) error {
	absPack, err := filepath.Abs(packDir)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, runner, args...)
	cmd.Env = append(os.Environ(), "HARNEST_PACK_DIR="+absPack)
	// Attach JSON stdin only when the subcommand expects a request body.
	if req != nil {
		body, err := json.Marshal(req)
		if err != nil {
			return err
		}
		cmd.Stdin = bytes.NewReader(body)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pack runner %v failed: %w: %s", args, err, strings.TrimSpace(stderr.String()))
	}
	return json.Unmarshal(stdout.Bytes(), out)
}

// compilePackRunnerCached builds packDir's Go sources against embedded sdk/go in a content-addressed cache.
func compilePackRunnerCached(ctx context.Context, packDir string, goFiles []string) (string, error) {
	digest, err := hashPackGoInputs(packDir, goFiles)
	if err != nil {
		return "", err
	}
	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		cacheRoot = os.TempDir()
	}
	cachedBin := filepath.Join(cacheRoot, "harnest", "pack-runners", digest[:16], "runner")
	// Reuse already-built runner binary when source files are unchanged.
	if isRegularFile(cachedBin) {
		return cachedBin, nil
	}
	stage, err := os.MkdirTemp("", "harnest-pack-go-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	if err := stagePackGoModule(packDir, stage, goFiles); err != nil {
		return "", err
	}
	return buildAndPublishRunner(ctx, stage, cachedBin)
}

// buildAndPublishRunner compiles stage into a sibling temp binary and atomically moves it into cachedBin.
func buildAndPublishRunner(ctx context.Context, stage, cachedBin string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(cachedBin), 0o755); err != nil {
		return "", err
	}
	tmpBin := cachedBin + ".tmp"
	cmd := exec.CommandContext(ctx, "go", "build", "-o", tmpBin, ".")
	cmd.Dir = stage
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmpBin)
		return "", fmt.Errorf("compile pack.go: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if err := os.Rename(tmpBin, cachedBin); err != nil && !isRegularFile(cachedBin) {
		return "", err
	}
	return cachedBin, nil
}

// stagePackGoModule copies pack Go sources, extracts embedded sdk/go, writes go.mod, and synthesizes main() when absent.
func stagePackGoModule(packDir, stage string, goFiles []string) error {
	sdkDir := filepath.Join(stage, "_harnest_sdk_go")
	if err := sdkgo.ExtractTo(sdkDir); err != nil {
		return fmt.Errorf("extract embedded Go SDK: %w", err)
	}
	hasMain, pkgName := false, "main"
	for _, rel := range goFiles {
		data, err := os.ReadFile(filepath.Join(packDir, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		if goMainPattern.Match(data) {
			hasMain = true
		}
		if m := goPackagePattern.FindSubmatch(data); len(m) == 2 {
			pkgName = string(m[1])
		}
		if err := os.WriteFile(filepath.Join(stage, rel), data, 0o644); err != nil {
			return err
		}
	}
	modContent := fmt.Sprintf(
		"module harnest.local/packrunner\n\ngo 1.22\n\nrequire github.com/usefused/harnest/sdk/go v0.0.0\n\nreplace github.com/usefused/harnest/sdk/go => %s\n",
		filepath.ToSlash(sdkDir),
	)
	if err := os.WriteFile(filepath.Join(stage, "go.mod"), []byte(modContent), 0o644); err != nil {
		return err
	}
	// Synthesize main() only when pack.go omits its own entrypoint function.
	if !hasMain {
		return writeSyntheticPackMain(stage, pkgName)
	}
	return nil
}

// writeSyntheticPackMain generates a main() invoking pack.Run(Pack) when pack.go declares package main without main().
func writeSyntheticPackMain(stage, pkgName string) error {
	if pkgName != "main" {
		return fmt.Errorf("pack.go must declare package main (got %q)", pkgName)
	}
	src := "package main\n\nimport hpack \"github.com/usefused/harnest/sdk/go/pack\"\n\nfunc main() { hpack.Run(Pack) }\n"
	// Avoid a leading underscore because `go build` ignores files prefixed with "_" or ".".
	return os.WriteFile(filepath.Join(stage, "harnest_pack_main_gen.go"), []byte(src), 0o644)
}

// listRootGoFiles returns sorted public non-test .go filenames directly inside packDir.
func listRootGoFiles(packDir string) ([]string, error) {
	entries, err := os.ReadDir(packDir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		// Ignore directories, dotfiles, underscore helpers, and test files during pack.go discovery.
		if entry.IsDir() || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			files = append(files, name)
		}
	}
	sort.Strings(files)
	return files, nil
}

// hashPackGoInputs computes a stable SHA-256 hex digest over root pack Go sources.
func hashPackGoInputs(packDir string, goFiles []string) (string, error) {
	h := sha256.New()
	for _, rel := range goFiles {
		data, err := os.ReadFile(filepath.Join(packDir, rel))
		if err != nil {
			return "", err
		}
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// isRegularFile reports whether path exists and refers to a regular file.
func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
