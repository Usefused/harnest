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
	"harnest.dev/harnest/internal/packengine"
)

const packManifestFile = "pack.yaml"

// reservedRootCommands lists built-in Harnest CLI names that pack.go commands must not shadow.
var reservedRootCommands = map[string]bool{
	"init": true, "upgrade": true, "sidecar": true, "sdk": true, "add": true,
	"mcp": true, "units": true, "compile": true, "test": true, "run": true,
	"serve": true, "studio": true, "doctor": true, "skills": true,
	"agent-plugins": true, "extensions": true, "pack": true, "help": true, "completion": true,
}

// newPackCommand registers pure-Go pack authoring, validation, run, and branded binary build subcommands.
func (a *application) newPackCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "pack",
		Short: "Create, validate, run, and stamp branded Harnest packs",
	}
	command.AddCommand(
		a.newPackInitCommand(),
		a.newPackValidateCommand(),
		a.newPackRunCommand(),
		a.newPackBuildCommand(),
	)
	return command
}

// newPackInitCommand scaffolds a minimal pack.yaml directory (and optional pack.go with --go).
func (a *application) newPackInitCommand() *cobra.Command {
	var output string
	var withGo bool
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
			if err := createScaffoldFile(filepath.Join(dest, packManifestFile), manifest); err != nil {
				return err
			}
			if withGo {
				if err := writeStarterPackGo(dest, name); err != nil {
					return err
				}
			}
			fmt.Fprintf(command.OutOrStdout(), "Created pack %q at %s\n", name, dest)
			return nil
		},
	}
	command.Flags().StringVarP(&output, "output", "o", "", "output directory for the new pack")
	command.Flags().BoolVar(&withGo, "go", false, "include a starter pack.go with Initialize, Migration, and Command hooks")
	return command
}

// writeStarterPackGo creates a minimal pure-Go pack.go demonstrating Initialize and Command hooks.
func writeStarterPackGo(dest, name string) error {
	tplDir := filepath.Join(dest, "templates")
	if err := os.MkdirAll(tplDir, 0o755); err != nil {
		return err
	}
	if err := createScaffoldFile(filepath.Join(tplDir, "README.md"), fmt.Sprintf("# {{.AgentName}}\n\nManaged by pack %s.\n", name)); err != nil {
		return err
	}
	src := fmt.Sprintf(`// %s company pack authored in pure Go.
package main

import (
	"fmt"
	hpack "github.com/usefused/harnest/sdk/go/pack"
)

var Pack = hpack.New(hpack.Config{
	SchemaVersion: 1,
	TemplatesDir:  "templates",
}).Initialize(func(ctx *hpack.Context) (*hpack.ChangePlan, error) {
	return hpack.Plan(
		ctx.Files().FromTemplate("PACK_README.md", "README.md", hpack.Managed),
	), nil
}).Command("info", "Print pack identity", func(ctx *hpack.CommandContext) error {
	_, err := fmt.Fprintln(ctx.Stdout, %q)
	return err
})
`, name, name)
	return createScaffoldFile(filepath.Join(dest, "pack.go"), src)
}

// newPackRunCommand runs one custom command registered inside a pack's pack.go.
func (a *application) newPackRunCommand() *cobra.Command {
	var packDir string
	cmd := &cobra.Command{
		Use:   "run COMMAND [ARGS...]",
		Short: "Run a custom command declared in pack.go",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			resolved := strings.TrimSpace(packDir)
			// Fall back to the embedded pack directory when invoked from a stamped binary.
			if resolved == "" && a.embeddedPack != nil {
				resolved = a.embeddedPack.PackDir()
			}
			if resolved == "" {
				return fmt.Errorf("--pack is required when not running from a branded pack binary")
			}
			return packengine.RunCommand(command.Context(), resolved, args[0], args[1:], command.InOrStdin(), command.OutOrStdout(), command.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&packDir, "pack", "", "pack directory containing pack.go")
	return cmd
}

// newPackValidateCommand checks pack.yaml structure and optional pack.go metadata.
func (a *application) newPackValidateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "validate PACK...",
		Short: "Validate pack.yaml manifests and optional pack.go definitions",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			for _, dir := range arguments {
				manifest, err := loadPackYAML(dir)
				if err != nil {
					return err
				}
				if err := validatePackGoIfPresent(command.Context(), dir); err != nil {
					return err
				}
				fmt.Fprintf(command.OutOrStdout(), "[ok] %s (%s %s)\n", dir, manifest.Name, manifest.Version)
			}
			return nil
		},
	}
}

// validatePackGoIfPresent compiles pack.go (when present) and ensures command names do not collide with built-ins.
func validatePackGoIfPresent(ctx context.Context, packDir string) error {
	if !packengine.HasPackGo(packDir) {
		return nil
	}
	desc, err := packengine.Describe(ctx, packDir)
	if err != nil {
		return err
	}
	return validatePackCommandNames(desc.Commands)
}

// validatePackCommandNames rejects empty or built-in-shadowing custom pack command names.
func validatePackCommandNames(commands []packengine.CommandMeta) error {
	for _, cmd := range commands {
		if !scaffoldNamePattern.MatchString(cmd.Name) {
			return fmt.Errorf("invalid pack command name %q (expected kebab-case starting with a letter)", cmd.Name)
		}
		if reservedRootCommands[cmd.Name] {
			return fmt.Errorf("pack command %q collides with reserved CLI command", cmd.Name)
		}
	}
	return nil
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

// loadPackYAML parses and validates a pack's pack.yaml file including optional governance rules, skills, and packages.
func loadPackYAML(dir string) (governance.PackManifest, error) {
	loaded, err := governance.LoadPack(dir)
	if err != nil {
		return governance.PackManifest{}, err
	}
	return loaded.Manifest, nil
}

// stageNativePackPayload copies pack files, precompiles Go hooks and pack.go, stages wheels/skills, and writes ManifestFile.
func stageNativePackPayload(packDir, stage string, m governance.PackManifest) error {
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
	desc, err := packengine.Precompile(context.Background(), packDir, dstPack)
	if err != nil {
		return err
	}
	binManifest, err := buildPackBinaryManifest(packDir, stage, dstPack, m, desc)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(binManifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, packbinary.ManifestFile), append(raw, '\n'), 0o600)
}

// buildPackBinaryManifest merges pack.yaml + pack.go metadata, stages wheels, and computes the payload SHA-256 digest.
func buildPackBinaryManifest(
	packDir, stage, dstPack string, m governance.PackManifest, desc *packengine.PackDescription,
) (packbinary.Manifest, error) {
	var extraSkills, extraPkgs []string
	if desc != nil {
		extraSkills, extraPkgs = desc.Skills, desc.Packages
	}
	skills, err := collectPackSkillEntries(packDir, mergeUniqueStrings(m.Skills, extraSkills))
	if err != nil {
		return packbinary.Manifest{}, err
	}
	wheels, reqs, protected, err := stagePackPackages(packDir, stage, mergeUniqueStrings(m.Packages, extraPkgs))
	if err != nil {
		return packbinary.Manifest{}, err
	}
	cmds, err := convertPackCommands(desc)
	if err != nil {
		return packbinary.Manifest{}, err
	}
	digest, err := computeDirDigest(dstPack)
	if err != nil {
		return packbinary.Manifest{}, err
	}
	return packbinary.Manifest{
		Format:            packbinary.Format,
		Name:              m.Name,
		Version:           m.Version,
		Title:             m.Title,
		Description:       m.Description,
		Command:           m.Command,
		HasProjectHooks:   desc != nil && (desc.HasInitialize || len(desc.Migrations) > 0),
		Commands:          cmds,
		Skills:            skills,
		Wheels:            wheels,
		Requirements:      reqs,
		ProtectedPackages: protected,
		Digest:            digest,
	}, nil
}

// convertPackCommands validates pack.go custom commands and converts them into packbinary manifest entries.
func convertPackCommands(desc *packengine.PackDescription) ([]packbinary.CommandEntry, error) {
	if desc == nil || len(desc.Commands) == 0 {
		return nil, nil
	}
	if err := validatePackCommandNames(desc.Commands); err != nil {
		return nil, err
	}
	out := make([]packbinary.CommandEntry, 0, len(desc.Commands))
	for _, c := range desc.Commands {
		out = append(out, packbinary.CommandEntry{Name: c.Name, Help: c.Help})
	}
	return out, nil
}

// collectPackSkillEntries validates each skill directory and builds archive-relative SkillEntry descriptors.
func collectPackSkillEntries(packDir string, relPaths []string) ([]packbinary.SkillEntry, error) {
	if len(relPaths) == 0 {
		return nil, nil
	}
	out := make([]packbinary.SkillEntry, 0, len(relPaths))
	for _, rel := range relPaths {
		resolved, err := governance.ResolveSafePackPath(packDir, rel)
		if err != nil {
			return nil, fmt.Errorf("skill %q: %w", rel, err)
		}
		if _, err := os.Stat(filepath.Join(resolved, "SKILL.md")); err != nil {
			return nil, fmt.Errorf("skill %q missing SKILL.md: %w", rel, err)
		}
		out = append(out, packbinary.SkillEntry{
			Name: filepath.Base(resolved),
			Root: "pack/" + filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel))),
		})
	}
	return out, nil
}

// stagePackPackages copies local .whl assets into <stage>/wheels and classifies requirements/protected packages.
func stagePackPackages(packDir, stage string, entries []string) ([]packbinary.WheelEntry, []string, []string, error) {
	if len(entries) == 0 {
		return nil, nil, nil, nil
	}
	var wheels []packbinary.WheelEntry
	var reqs []string
	var protected []string
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if strings.HasSuffix(strings.ToLower(entry), ".whl") {
			wheel, err := stageWheelAsset(packDir, stage, entry)
			if err != nil {
				return nil, nil, nil, err
			}
			wheels = append(wheels, wheel)
			protected = append(protected, wheel.Name)
			continue
		}
		reqs = append(reqs, entry)
		protected = append(protected, entry)
	}
	return wheels, reqs, protected, nil
}

// stageWheelAsset copies one validated .whl file into <stage>/wheels/ and computes its SHA-256 digest.
func stageWheelAsset(packDir, stage, rel string) (packbinary.WheelEntry, error) {
	resolved, err := governance.ResolveSafePackPath(packDir, rel)
	if err != nil {
		return packbinary.WheelEntry{}, err
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return packbinary.WheelEntry{}, err
	}
	base := filepath.Base(resolved)
	dstDir := filepath.Join(stage, "wheels")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return packbinary.WheelEntry{}, err
	}
	if err := os.WriteFile(filepath.Join(dstDir, base), data, 0o644); err != nil {
		return packbinary.WheelEntry{}, err
	}
	name := strings.SplitN(base, "-", 2)[0]
	return packbinary.WheelEntry{
		Name:     name,
		Filename: "wheels/" + base,
		SHA256:   packengine.SHA256Hex(data),
	}, nil
}

// mergeUniqueStrings concatenates a and b while deduplicating empty and repeated entries in order.
func mergeUniqueStrings(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, group := range [][]string{a, b} {
		for _, item := range group {
			cleaned := strings.TrimSpace(item)
			if cleaned != "" && !seen[cleaned] {
				seen[cleaned] = true
				out = append(out, cleaned)
			}
		}
	}
	return out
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
