// Puts the original's compiled Go code into a company CLI, so teams need Go only for Go code of their own.
package main

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"harnest.dev/harnest/cmd/harnest-agent/goappbridge"
	"harnest.dev/harnest/engine"
	"harnest.dev/harnest/internal/packagent"
	"harnest.dev/harnest/internal/packbinary"
)

// goTarget is a platform that Go code is built for.
type goTarget struct{ os, arch string }

type goTargetKey struct{}

// goTargetEnv returns the settings of a build for another platform. Other builds are for this computer.
func goTargetEnv(ctx context.Context) []string {
	target, ok := ctx.Value(goTargetKey{}).(goTarget)
	if !ok {
		return nil
	}
	return []string{"GOOS=" + target.os, "GOARCH=" + target.arch}
}

// prebuiltGoApp returns a finished Go program for an agent made from a pack, or an empty path when it must be built.
func (a *application) prebuiltGoApp(bundle engine.Bundle) (string, error) {
	if isCompiledBundleDir(bundle.ProjectDir) {
		return compiledTeamGoApp(bundle.ProjectDir)
	}
	pack := a.embeddedPack
	if pack == nil {
		return "", nil
	}
	// ADK and LangGraph apps use the original itself; canonicalize paths so symlinked temp/cache roots match on macOS.
	if evalSymlinksOrAbs(bundle.Directory) == evalSymlinksOrAbs(pack.AgentDir()) {
		return pack.GoApp(), nil
	}
	// Only an agent made from a pack is loaded from a combined copy.
	if bundle.ProjectDir == bundle.Directory {
		return "", nil
	}
	ownCode, err := packagent.HasGoCode(bundle.ProjectDir)
	// The team's Go code and the original's must be one program.
	if err != nil || ownCode {
		return "", err
	}
	return pack.GoApp(), nil
}

// compiledTeamGoApp reuses the program in a compiled folder, so a server without Go can run a team's agent.
func compiledTeamGoApp(directory string) (string, error) {
	origin, err := packagent.ReadOrigin(directory)
	if err != nil {
		return "", err
	}
	path := filepath.Join(directory, filepath.FromSlash(goappbridge.DefaultBinaryRelPath()))
	if origin == nil || !fileExists(path) {
		return "", nil
	}
	data, err := os.ReadFile(path)
	// A folder compiled on another platform is built again here.
	if err != nil || executableTarget(data) != (goTarget{runtime.GOOS, runtime.GOARCH}) {
		return "", err
	}
	return path, nil
}

// stageOriginalGoApp builds the original's Go code for the platform of the CLI that will contain it.
func stageOriginalGoApp(ctx context.Context, bundle engine.Bundle, base []byte, stage string) error {
	// An agent written in other languages has nothing to build here.
	if !hasNativeGoBundle(bundle) {
		return nil
	}
	hasExplicit := strings.TrimSpace(bundle.Config.Spec.Entrypoint) != ""
	rootSpec, err := resolveGoAppRootSpec(bundle.Directory, resolveEntrypointValue(bundle, ""), hasExplicit)
	if err != nil {
		return err
	}
	units, err := discoverScopedGoFolderUnits(bundle.Directory, bundle.Config.Spec.Units)
	if err != nil {
		return err
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, goTargetKey{}, executableTarget(base))
	return buildStagedGoAppBinary(ctx, goBin, bundle.Directory, filepath.Join(stage, packbinary.GoAppFile), "", rootSpec, units)
}

// executableTarget reads the platform from an executable's header, and assumes this computer's for an unknown format.
func executableTarget(data []byte) goTarget {
	reader := bytes.NewReader(data)
	if file, err := elf.NewFile(reader); err == nil {
		return goTarget{"linux", archName(file.Machine == elf.EM_AARCH64)}
	}
	if file, err := macho.NewFile(reader); err == nil {
		return goTarget{"darwin", archName(file.Cpu == macho.CpuArm64)}
	}
	if file, err := pe.NewFile(reader); err == nil {
		return goTarget{"windows", archName(file.Machine == pe.IMAGE_FILE_MACHINE_ARM64)}
	}
	return goTarget{runtime.GOOS, runtime.GOARCH}
}

// archName maps to the two architectures that Harnest is released for.
func archName(arm bool) string {
	if arm {
		return "arm64"
	}
	return "amd64"
}
