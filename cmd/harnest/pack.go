// `harnest pack`: pure-Go pack init, validate, and binary stamping commands.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"harnest.dev/harnest/internal/governance"
	"harnest.dev/harnest/internal/packbinary"
)

const packManifestFile = "pack.yaml"

type packManifestYAML struct {
	APIVersion string `yaml:"apiVersion"`
	Name       string `yaml:"name"`
	Version    string `yaml:"version"`
	Title      string `yaml:"title,omitempty"`
	Command    string `yaml:"command,omitempty"`
}

// newPackCommand registers pure-Go pack authoring, validation, and branded binary build subcommands.
func (a *application) newPackCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "pack",
		Short: "Create, validate, and stamp branded Harnest packs",
	}
	command.AddCommand(
		a.newPackInitCommand(),
		a.newPackValidateCommand(),
		a.newPackBuildCommand(),
	)
	return command
}

// newPackInitCommand scaffolds a minimal pack.yaml directory ready for validation and binary stamping.
func (a *application) newPackInitCommand() *cobra.Command {
	var output string
	command := &cobra.Command{
		Use:   "init NAME",
		Short: "Create a starter Harnest pack manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			name, err := deploymentName(arguments[0])
			if err != nil {
				return err
			}
			dest := output
			// Default destination directory to ./<name>-pack when --output is omitted.
			if strings.TrimSpace(dest) == "" {
				dest = name + "-pack"
			}
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
			manifest := fmt.Sprintf("apiVersion: harnest.dev/pack/v1\nname: %s\nversion: 0.1.0\ntitle: %s\ncommand: %s\n", name, name, name)
			path := filepath.Join(dest, packManifestFile)
			if err := createScaffoldFile(path, manifest); err != nil {
				return err
			}
			fmt.Fprintf(command.OutOrStdout(), "Created pack %q at %s\n", name, dest)
			return nil
		},
	}
	command.Flags().StringVarP(&output, "output", "o", "", "output directory for the new pack")
	return command
}

// newPackValidateCommand checks pack.yaml structure for one or more pack directories without executing Python.
func (a *application) newPackValidateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "validate PACK...",
		Short: "Validate pack.yaml manifests",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			for _, dir := range arguments {
				manifest, err := loadPackYAML(dir)
				if err != nil {
					return err
				}
				fmt.Fprintf(command.OutOrStdout(), "[ok] %s (%s %s)\n", dir, manifest.Name, manifest.Version)
			}
			return nil
		},
	}
}

// newPackBuildCommand stamps a validated pack payload onto a Harnest CLI binary.
func (a *application) newPackBuildCommand() *cobra.Command {
	var output, baseBinary string
	command := &cobra.Command{
		Use:   "build PACK",
		Short: "Stamp a pack onto a standalone branded Harnest CLI binary",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			dest := output
			// Default output directory to ./dist when --output is omitted.
			if strings.TrimSpace(dest) == "" {
				dest = "dist"
			}
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
			return a.buildPackBinary(command, arguments[0], dest, baseBinary)
		},
	}
	command.Flags().StringVarP(&output, "output", "o", "dist", "output directory for the branded binary")
	command.Flags().StringVar(&baseBinary, "base-binary", "", "base Harnest executable to stamp (defaults to this binary)")
	return command
}

// loadPackYAML parses and validates a pack's pack.yaml file including optional governance rules and hook assets.
func loadPackYAML(dir string) (packManifestYAML, error) {
	loaded, err := governance.LoadPack(dir)
	if err != nil {
		return packManifestYAML{}, err
	}
	return packManifestYAML{
		APIVersion: loaded.Manifest.APIVersion,
		Name:       loaded.Manifest.Name,
		Version:    loaded.Manifest.Version,
		Title:      loaded.Manifest.Title,
		Command:    loaded.Manifest.Command,
	}, nil
}

// stageNativePackPayload copies pack files, precompiles Go pack hooks, and writes packbinary.ManifestFile with a content SHA-256 digest.
func stageNativePackPayload(packDir, stage string, m packManifestYAML) error {
	dstPack := filepath.Join(stage, "pack")
	if err := copyTreeFiltered(packDir, dstPack, "", false); err != nil {
		return err
	}
	// Precompile any Go source hooks into _prebuilt_hooks/ so stamped binaries run without a Go toolchain.
	if loaded, err := governance.LoadPack(packDir); err == nil {
		if err := governance.PrecompileGoHooks(context.Background(), loaded, dstPack); err != nil {
			return err
		}
	}
	digest, err := computeDirDigest(dstPack)
	if err != nil {
		return err
	}
	binManifest := packbinary.Manifest{
		Format:  packbinary.Format,
		Name:    m.Name,
		Version: m.Version,
		Command: m.Command,
		Title:   m.Title,
		Digest:  digest,
	}
	raw, err := json.MarshalIndent(binManifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, packbinary.ManifestFile), append(raw, '\n'), 0o600)
}

// computeDirDigest returns a deterministic SHA-256 hex digest over all regular files inside dir.
func computeDirDigest(dir string) (string, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		// Hash only regular files so directory timestamps do not drift the digest.
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, rel := range paths {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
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
