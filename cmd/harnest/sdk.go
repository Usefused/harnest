// Implements `harnest sdk install|export` for 100% offline installation of pure-source Python and Node SDKs.
package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	sdknode "harnest.dev/harnest/sdk/node"
	harnestpy "harnest.dev/harnest/sdk/python/harnest"
	unitpy "harnest.dev/harnest/sdk/python/unit"

	"harnest.dev/harnest/internal/pythonhost"
)

var pep440VersionPattern = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+){0,2}`)

// newSDKCommand registers offline SDK installation and export subcommands.
func (a *application) newSDKCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "sdk",
		Short: "Install or export embedded pure-source Python and Node SDKs offline",
	}
	command.AddCommand(a.newSDKInstallCommand(), a.newSDKExportCommand())
	return command
}

// newSDKInstallCommand registers `harnest sdk install python|node`.
func (a *application) newSDKInstallCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install the embedded SDK offline into a local virtualenv or node_modules",
	}
	cmd.AddCommand(a.newSDKInstallPythonCommand(), a.newSDKInstallNodeCommand())
	return cmd
}

// newSDKExportCommand registers `harnest sdk export python|node --output DIR`.
func (a *application) newSDKExportCommand() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "export <python|node>",
		Short: "Export the embedded pure-source SDK tree to a directory",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			// Require an explicit export target directory before writing files.
			if strings.TrimSpace(output) == "" {
				return fmt.Errorf("--output is required")
			}
			dest, err := canonicalizeOutputPath(output)
			if err != nil {
				return err
			}
			switch strings.ToLower(strings.TrimSpace(args[0])) {
			case "python":
				return exportPythonSDKTree(command, dest)
			case "node":
				return exportNodeSDKTree(command, dest)
			default:
				return fmt.Errorf("unsupported SDK language %q (expected python or node)", args[0])
			}
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "destination directory for the exported SDK")
	return cmd
}

// newSDKInstallPythonCommand writes plain-source harnest + unit packages, _sidecar_binary.py, and PEP 376 dist-info offline.
func (a *application) newSDKInstallPythonCommand() *cobra.Command {
	var pythonExe, targetDir string
	cmd := &cobra.Command{
		Use:   "python",
		Short: "Install the embedded pure-source harnest Python SDK offline",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			siteDir, err := resolvePythonSitePackages(pythonExe, targetDir)
			if err != nil {
				return err
			}
			binPath, err := a.resolveCurrentBinaryPath()
			if err != nil {
				return err
			}
			if err := installOfflinePythonSDK(siteDir, binPath, a.version); err != nil {
				return err
			}
			fmt.Fprintf(command.OutOrStdout(), "Installed harnest Python SDK offline into %s\nSidecar binary: %s\n", siteDir, binPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&pythonExe, "python", "", "target Python interpreter (defaults to active virtualenv, HARNEST_PYTHON, or python3)")
	cmd.Flags().StringVar(&targetDir, "target", "", "explicit site-packages directory (bypasses interpreter lookup)")
	return cmd
}

// newSDKInstallNodeCommand writes embedded @harnest/sdk and @harnest/unit plus _sidecar_binary.js offline into node_modules.
func (a *application) newSDKInstallNodeCommand() *cobra.Command {
	var projectDir string
	cmd := &cobra.Command{
		Use:   "node",
		Short: "Install @harnest/sdk and @harnest/unit offline into node_modules",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			root := projectDir
			// Default installation target to the current working directory when --project is omitted.
			if strings.TrimSpace(root) == "" {
				var err error
				root, err = os.Getwd()
				if err != nil {
					return err
				}
			}
			binPath, err := a.resolveCurrentBinaryPath()
			if err != nil {
				return err
			}
			if err := installOfflineNodeSDK(root, binPath); err != nil {
				return err
			}
			fmt.Fprintf(command.OutOrStdout(), "Installed @harnest/sdk and @harnest/unit offline into %s\nSidecar binary: %s\n", filepath.Join(root, "node_modules", "@harnest"), binPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&projectDir, "project", "", "target Node/TypeScript project directory (defaults to current directory)")
	return cmd
}

// resolveCurrentBinaryPath resolves the canonical path of the running harnest (or stamped pack) executable.
func (a *application) resolveCurrentBinaryPath() (string, error) {
	raw, err := a.system.executablePath()
	// Fail cleanly when executable path resolution is unavailable.
	if err != nil {
		return "", fmt.Errorf("resolve current binary path: %w", err)
	}
	return evalSymlinksOrAbs(raw), nil
}

// resolvePythonSitePackages picks --target or queries purelib from the selected Python interpreter.
func resolvePythonSitePackages(pythonExe, targetDir string) (string, error) {
	if strings.TrimSpace(targetDir) != "" {
		return canonicalizeOutputPath(targetDir)
	}
	py := selectSDKPython(pythonExe)
	if err := pythonhost.Check(py); err != nil {
		return "", err
	}
	out, err := exec.Command(py, "-c", "import sysconfig; print(sysconfig.get_path('purelib'))").Output()
	if err != nil {
		return "", fmt.Errorf("locate site-packages via %q: %w", py, err)
	}
	site := strings.TrimSpace(string(out))
	if site == "" {
		return "", fmt.Errorf("python %q returned an empty purelib path", py)
	}
	return canonicalizeOutputPath(site)
}

// selectSDKPython prefers --python, active VIRTUAL_ENV, HARNEST_PYTHON, then python3 on PATH.
func selectSDKPython(explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	if venv := strings.TrimSpace(os.Getenv("VIRTUAL_ENV")); venv != "" {
		for _, rel := range []string{filepath.Join("bin", "python"), filepath.Join("bin", "python3"), filepath.Join("Scripts", "python.exe")} {
			candidate := filepath.Join(venv, rel)
			if fileExists(candidate) {
				return candidate
			}
		}
	}
	if envPy := strings.TrimSpace(os.Getenv("HARNEST_PYTHON")); envPy != "" {
		return envPy
	}
	return "python3"
}

// installOfflinePythonSDK extracts harnest + unit, stamps _sidecar_binary.py, and writes PEP 376 dist-info.
func installOfflinePythonSDK(siteDir, binPath, cliVersion string) error {
	unitDir := filepath.Join(siteDir, "unit")
	harnestDir := filepath.Join(siteDir, "harnest")
	if err := unitpy.ExtractTo(unitDir); err != nil {
		return err
	}
	if err := harnestpy.ExtractAllTo(harnestDir); err != nil {
		return err
	}
	stampSrc := fmt.Sprintf("\"\"\"Generated offline by `harnest sdk install python`.\"\"\"\n\nDEFAULT_BINARY = %s\n", strconv.Quote(binPath))
	if err := os.WriteFile(filepath.Join(harnestDir, "_sidecar_binary.py"), []byte(stampSrc), 0o644); err != nil {
		return err
	}
	return writePythonDistInfo(siteDir, normalizePEP440Version(cliVersion), []string{"unit", "harnest"})
}

// normalizePEP440Version extracts a clean numeric PEP 440 version string from CLI build labels.
func normalizePEP440Version(raw string) string {
	clean := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if match := pep440VersionPattern.FindString(clean); match != "" {
		return match
	}
	return "0.6.0"
}

// writePythonDistInfo emits a minimal PEP 376 .dist-info folder so importlib.metadata, pip, and uv see harnest.
func writePythonDistInfo(siteDir, version string, pkgDirs []string) error {
	distDir := filepath.Join(siteDir, fmt.Sprintf("harnest-%s.dist-info", version))
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		return err
	}
	metadata := fmt.Sprintf("Metadata-Version: 2.1\nName: harnest\nVersion: %s\nSummary: Fused Harnest pure-source Python SDK and sidecar client\nRequires-Python: >=%s\n", version, pythonhost.Minimum)
	wheel := "Wheel-Version: 1.0\nGenerator: harnest-cli\nRoot-Is-Purelib: true\nTag: py3-none-any\n"
	files := map[string][]byte{
		"METADATA":  []byte(metadata),
		"WHEEL":     []byte(wheel),
		"INSTALLER": []byte("harnest-cli\n"),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(distDir, name), data, 0o644); err != nil {
			return err
		}
	}
	record, err := buildPythonRecord(siteDir, distDir, pkgDirs)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(distDir, "RECORD"), []byte(record), 0o644)
}

// buildPythonRecord computes PEP 376 sha256 entries for every installed file in pkgDirs and distDir.
func buildPythonRecord(siteDir, distDir string, pkgDirs []string) (string, error) {
	var paths []string
	for _, sub := range append(append([]string(nil), pkgDirs...), filepath.Base(distDir)) {
		err := filepath.WalkDir(filepath.Join(siteDir, sub), func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() {
				return walkErr
			}
			rel, err := filepath.Rel(siteDir, path)
			if err == nil && !strings.HasSuffix(rel, "/RECORD") {
				paths = append(paths, filepath.ToSlash(rel))
			}
			return err
		})
		if err != nil {
			return "", err
		}
	}
	sort.Strings(paths)
	var b strings.Builder
	for _, rel := range paths {
		data, err := os.ReadFile(filepath.Join(siteDir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		digest := base64.RawURLEncoding.EncodeToString(sum[:])
		fmt.Fprintf(&b, "%s,sha256=%s,%d\n", rel, digest, len(data))
	}
	fmt.Fprintf(&b, "%s/RECORD,,\n", filepath.Base(distDir))
	return b.String(), nil
}

// installOfflineNodeSDK writes @harnest/unit and @harnest/sdk with stamped _sidecar_binary.js into node_modules.
func installOfflineNodeSDK(projectDir, binPath string) error {
	unitDst := filepath.Join(projectDir, "node_modules", "@harnest", "unit")
	sdkDst := filepath.Join(projectDir, "node_modules", "@harnest", "sdk")
	stamp := fmt.Sprintf("// Generated offline by `harnest sdk install node`.\nexport const DEFAULT_BINARY = %s;\n", strconv.Quote(binPath))
	for _, entry := range []struct {
		dir     string
		pkgName string
	}{
		{unitDst, "@harnest/unit"},
		{sdkDst, "@harnest/sdk"},
	} {
		if err := sdknode.ExtractTo(entry.dir); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(entry.dir, "_sidecar_binary.js"), []byte(stamp), 0o644); err != nil {
			return err
		}
		if err := rewriteNodePackageName(filepath.Join(entry.dir, "package.json"), entry.pkgName); err != nil {
			return err
		}
	}
	return nil
}

// rewriteNodePackageName updates package.json name field when installing the same module under @harnest/sdk.
func rewriteNodePackageName(pkgPath, name string) error {
	raw, err := os.ReadFile(pkgPath)
	if err != nil {
		return err
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return err
	}
	obj["name"] = name
	updated, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(pkgPath, append(updated, '\n'), 0o644)
}

// exportPythonSDKTree exports the full embedded Python SDK package layout to dest.
func exportPythonSDKTree(cmd *cobra.Command, dest string) error {
	if err := unitpy.ExtractTo(filepath.Join(dest, "unit")); err != nil {
		return err
	}
	if err := harnestpy.ExtractAllTo(filepath.Join(dest, "harnest")); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Exported Python SDK to %s\n", dest)
	return nil
}

// exportNodeSDKTree exports the embedded Node/TypeScript SDK tree to dest.
func exportNodeSDKTree(cmd *cobra.Command, dest string) error {
	if err := sdknode.ExtractTo(dest); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Exported Node SDK to %s\n", dest)
	return nil
}
