// Loads the original agent inside a company CLI, brands the commands, and writes new company CLIs.
package main

import (
	"context"
	"debug/macho"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/agentpack"
	"harnest.dev/harnest/internal/packbinary"
)

const (
	packCacheOverrideEnv = "HARNEST_PACK_CACHE"
	cliNameEnv           = "HARNEST_CLI_NAME"
)

// sanitizeCLIName accepts only a valid kebab-case CLI token to block control-character injection from env vars.
func sanitizeCLIName(value string) string {
	trimmed := strings.TrimSpace(value)
	// Reject empty values or non-command tokens so untrusted environment overrides never corrupt stderr prefixes.
	if trimmed == "" || !scaffoldNamePattern.MatchString(trimmed) {
		return ""
	}
	return trimmed
}

// cliName returns the name of the running company CLI, falling back to "harnest".
func (a *application) cliName() string {
	// A company CLI keeps its own name regardless of caller environment variables.
	if a.embeddedPack != nil && strings.TrimSpace(a.embeddedPack.Manifest.Command) != "" {
		return strings.TrimSpace(a.embeddedPack.Manifest.Command)
	}
	// Forwarded subprocesses inherit the company CLI name through HARNEST_CLI_NAME.
	if a.system.getenv != nil {
		if override := sanitizeCLIName(a.system.getenv(cliNameEnv)); override != "" {
			return override
		}
	}
	return "harnest"
}

// withCLINameEnv sets or replaces HARNEST_CLI_NAME in an environment slice without duplicating keys.
func withCLINameEnv(base []string, name string) []string {
	// Skip mutating the environment when running as plain harnest.
	if name == "" || name == "harnest" {
		return base
	}
	source := base
	// Inherit the current process environment when the caller passed nil so subprocesses keep PATH and credentials.
	if source == nil {
		source = os.Environ()
	}
	prefix := cliNameEnv + "="
	result := make([]string, 0, len(source)+1)
	for _, entry := range source {
		// Drop any inherited HARNEST_CLI_NAME so the active binary's branding wins deterministically.
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		result = append(result, entry)
	}
	return append(result, prefix+name)
}

// loadEmbeddedPack checks the running executable for an appended pack payload and materializes it.
func loadEmbeddedPack(sys system) (*packbinary.LoadedPack, error) {
	if sys.embeddedPack != nil {
		return sys.embeddedPack, nil
	}
	executable, err := sys.executablePath()
	if err != nil {
		return nil, nil
	}
	cacheRoot, err := packBinaryCacheRoot(sys)
	if err != nil {
		return nil, err
	}
	return packbinary.Materialize(executable, cacheRoot)
}

// packBinaryCacheRoot selects a writable user cache directory for extracted pack payloads.
func packBinaryCacheRoot(sys system) (string, error) {
	if override := strings.TrimSpace(sys.getenv(packCacheOverrideEnv)); override != "" {
		return filepath.Abs(override)
	}
	return sys.userCacheDir()
}

// brandCompanyCLI names the CLI after the company command and describes how teams use it.
func (a *application) brandCompanyCLI(root *cobra.Command) {
	if a.embeddedPack == nil {
		return
	}
	manifest := a.embeddedPack.Manifest
	root.Use = manifest.Command
	root.Short = manifest.Title
	// The standard description explains how to write an agent from scratch.
	root.Long = fmt.Sprintf("%s\n\nCreate an agent with `%s init my-agent`, then add your own tools, skills and subagents.", manifest.Title, manifest.Command)
	root.Version = fmt.Sprintf("%s (harnest %s)", manifest.Version, a.version)
}

// loadPackBaseBinary reads the requested base executable (or self) and removes any Mach-O signature.
func (a *application) loadPackBaseBinary(ctx context.Context, baseBinaryPath string) ([]byte, error) {
	source := strings.TrimSpace(baseBinaryPath)
	if source == "" {
		var err error
		source, err = a.system.executablePath()
		if err != nil {
			return nil, fmt.Errorf("resolve Harnest executable: %w", err)
		}
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return nil, fmt.Errorf("read base binary %s: %w", source, err)
	}
	return stripMachOSignatureBytes(ctx, data)
}

// stripMachOSignatureBytes strips an existing Mach-O code signature before appending a payload.
func stripMachOSignatureBytes(ctx context.Context, data []byte) ([]byte, error) {
	if !agentpack.HasMachOSignature(data) {
		return data, nil
	}
	file, err := os.CreateTemp("", "harnest-pack-base-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	process := exec.CommandContext(ctx, "codesign", "--remove-signature", file.Name())
	if output, err := process.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("prepare base binary signature: %w: %s", err, output)
	}
	return os.ReadFile(file.Name())
}

// stampPackBinary writes the standalone executable and refreshes macOS ad-hoc signing when needed.
func (a *application) stampPackBinary(
	command *cobra.Command, outputDir string, baseBytes []byte, stage string,
) (string, packbinary.Manifest, error) {
	manifestData, err := os.ReadFile(filepath.Join(stage, packbinary.ManifestFile))
	if err != nil {
		return "", packbinary.Manifest{}, err
	}
	var peek packbinary.Manifest
	if err := json.Unmarshal(manifestData, &peek); err != nil {
		return "", packbinary.Manifest{}, err
	}
	if err := peek.Validate(); err != nil {
		return "", packbinary.Manifest{}, err
	}
	filename := peek.Command
	if packbinary.IsWindowsPE(baseBytes) {
		filename += ".exe"
	}
	target := filepath.Join(outputDir, filename)
	manifest, err := packbinary.WriteBinary(target, baseBytes, stage)
	if err != nil {
		return "", packbinary.Manifest{}, err
	}
	if err := a.signCompanyCLI(command, target); err != nil {
		return "", packbinary.Manifest{}, err
	}
	return target, manifest, nil
}

// signCompanyCLI re-signs Mach-O executables on macOS after extending __LINKEDIT.
func (a *application) signCompanyCLI(command *cobra.Command, target string) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	file, err := macho.Open(target)
	if err != nil {
		return nil
	}
	_ = file.Close()
	return signAgentExecutable(command, a, target)
}
