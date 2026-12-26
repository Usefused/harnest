// `harnest compile --format executable`: packages a native Harnest agent into one self-contained executable.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/agentpack"
)

type executableOptions struct {
	format string
	packs  []string
}

// enabled reports whether the caller requested single-executable output.
func (o executableOptions) enabled() bool {
	return o.format == "executable"
}

// validate rejects unknown output formats before compiling or bundling artifacts.
func (o executableOptions) validate() error {
	// Accept omitted (directory default), directory, or executable only.
	if o.format != "" && o.format != "directory" && o.format != "executable" {
		return fmt.Errorf("--format must be directory or executable")
	}
	return nil
}

// compileExecutable builds a self-contained native Go executable for source.
func (a *application) compileExecutable(command *cobra.Command, source, output, entrypoint string, options executableOptions) error {
	// Enforce the .exe extension on Windows so the output is directly runnable.
	if runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(output), ".exe") {
		return fmt.Errorf("Windows executable output must end in .exe")
	}
	bundle, err := loadAgentBundle(source)
	if err != nil {
		return err
	}
	return a.compileNativeExecutable(command, bundle, output, entrypoint, options)
}

// validateAgentBuildOutput keeps executable payloads out of subsequent source snapshots.
func validateAgentBuildOutput(bundle engine.Bundle, output string) error {
	absolute, err := canonicalizeOutputPath(output)
	// Abort when the target executable path cannot be canonicalized.
	if err != nil {
		return err
	}
	// Paths on different Windows volumes cannot contain one another.
	if !strings.EqualFold(filepath.VolumeName(bundle.Directory), filepath.VolumeName(absolute)) {
		return nil
	}
	relative, err := filepath.Rel(bundle.Directory, absolute)
	if err != nil {
		return err
	}
	// Refuse overwriting the agent source directory itself.
	if relative == "." {
		return fmt.Errorf("build output cannot replace the agent directory")
	}
	// Require outputs inside the agent tree to live under .harnest/ so source digests stay clean.
	if pathWithinDirectory(bundle.Directory, absolute) && !strings.HasPrefix(filepath.ToSlash(relative), ".harnest/") {
		return fmt.Errorf("output inside an agent must be below .harnest/; use a deployment directory outside the agent source")
	}
	return nil
}

// prepareLauncher removes an existing Mach-O signature before appending the ZIP payload.
func prepareLauncher(command *cobra.Command, launcher []byte) ([]byte, error) {
	// Leave non-Mach-O binaries (Linux ELF, Windows PE, unsigned stubs) untouched.
	if !agentpack.HasMachOSignature(launcher) {
		return launcher, nil
	}
	file, err := os.CreateTemp("", "harnest-native-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(launcher); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err = file.Close(); err != nil {
		return nil, err
	}
	process := exec.CommandContext(command.Context(), "codesign", "--remove-signature", file.Name())
	if data, err := process.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("prepare launcher signature: %w: %s", err, data)
	}
	return os.ReadFile(file.Name())
}

// signAgentExecutable refreshes Mach-O ad-hoc signatures invalidated by appending the payload.
func signAgentExecutable(command *cobra.Command, a *application, output string) error {
	// Ad-hoc re-signing is only required on macOS.
	if runtime.GOOS != "darwin" {
		return nil
	}
	process := a.system.commandContext(command.Context(), "codesign", "--force", "--sign", "-", output)
	process.Stdout, process.Stderr = command.ErrOrStderr(), command.ErrOrStderr()
	if err := process.Run(); err != nil {
		return fmt.Errorf("sign agent executable: %w", err)
	}
	return nil
}
