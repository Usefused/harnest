// Resolves relocatable CPython interpreters for runtime packs offline-first, from local archives/roots, or via mirrors.

package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"harnest.dev/harnest/internal/packbinary"
)

const (
	envPythonRoot    = "HARNEST_PYTHON_ROOT"
	envPythonArchive = "HARNEST_PYTHON_ARCHIVE"
	envPythonMirror  = "HARNEST_PYTHON_MIRROR"
)

type packPythonOptions struct {
	root    string
	archive string
	mirror  string
}

// resolvePackPythonOptions combines CLI flags with HARNEST_PYTHON_* environment fallbacks.
func resolvePackPythonOptions(explicit packPythonOptions, getenv func(string) string) packPythonOptions {
	resolved := packPythonOptions{
		root:    strings.TrimSpace(explicit.root),
		archive: strings.TrimSpace(explicit.archive),
		mirror:  strings.TrimSpace(explicit.mirror),
	}
	// Only read environment fallbacks when the matching CLI flag was omitted.
	if resolved.root == "" && resolved.archive == "" {
		resolved.root = strings.TrimSpace(getenv(envPythonRoot))
		resolved.archive = strings.TrimSpace(getenv(envPythonArchive))
	}
	if resolved.mirror == "" {
		resolved.mirror = strings.TrimSpace(getenv(envPythonMirror))
	}
	return resolved
}

// validate rejects ambiguous or unsafe local Python source and mirror options before building.
func (o packPythonOptions) validate() error {
	// Require a single explicit local Python source so builds remain unambiguous.
	if strings.TrimSpace(o.root) != "" && strings.TrimSpace(o.archive) != "" {
		return fmt.Errorf("--python-root and --python-archive cannot be combined")
	}
	if strings.TrimSpace(o.mirror) != "" {
		return packbinary.ValidatePythonMirror(o.mirror)
	}
	return nil
}

// packInterpreter selects a relocatable CPython via local root/archive, offline managed cache, or mirror-aware download.
func (a *application) packInterpreter(
	command *cobra.Command,
	uv, staging, version string,
	options packPythonOptions,
) (packPayload, string, error) {
	resolved := resolvePackPythonOptions(options, a.system.getenv)
	if err := resolved.validate(); err != nil {
		return packPayload{}, "", err
	}
	// Prefer explicit local relocatable Python sources so locked-down laptops need zero network access.
	if resolved.root != "" {
		return a.packLocalPythonRoot(command, staging, resolved.root, version)
	}
	if resolved.archive != "" {
		return a.packLocalPythonArchive(command, staging, resolved.archive, version)
	}
	// Reuse any already-installed managed CPython before attempting a network download.
	if payload, python, ok := a.findCachedManagedPython(command, uv, staging, version); ok {
		return payload, python, nil
	}
	return a.downloadManagedPython(command, uv, staging, version, resolved.mirror)
}

// packLocalPythonRoot probes an already-extracted relocatable Python directory and verifies its minor version.
func (a *application) packLocalPythonRoot(command *cobra.Command, staging, root, version string) (packPayload, string, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return packPayload{}, "", err
	}
	info, err := os.Stat(absolute)
	if err != nil || !info.IsDir() {
		return packPayload{}, "", fmt.Errorf("python root must be an existing directory: %s", root)
	}
	executable, err := findRelocatablePythonExecutable(absolute)
	if err != nil {
		return packPayload{}, "", err
	}
	return a.probePackPython(command, staging, executable, version)
}

// packLocalPythonArchive extracts a local standalone CPython archive into staging without network access.
func (a *application) packLocalPythonArchive(command *cobra.Command, staging, archivePath, version string) (packPayload, string, error) {
	absolute, err := filepath.Abs(archivePath)
	if err != nil {
		return packPayload{}, "", err
	}
	info, err := os.Stat(absolute)
	if err != nil || info.IsDir() {
		return packPayload{}, "", fmt.Errorf("python archive must be an existing file: %s", archivePath)
	}
	destination := filepath.Join(staging, "python-archive")
	if err := os.MkdirAll(destination, 0755); err != nil {
		return packPayload{}, "", err
	}
	if err := a.extractPythonArchive(command, absolute, destination); err != nil {
		return packPayload{}, "", err
	}
	executable, err := findRelocatablePythonExecutable(destination)
	if err != nil {
		return packPayload{}, "", fmt.Errorf("python archive %s did not contain a recognizable Python interpreter: %w", archivePath, err)
	}
	return a.probePackPython(command, staging, executable, version)
}

// findCachedManagedPython checks uv's default managed cache and Harnest's managed Python folder without downloading.
func (a *application) findCachedManagedPython(command *cobra.Command, uv, staging, version string) (packPayload, string, bool) {
	overridesList := []map[string]string{
		{"UV_PYTHON_DOWNLOADS": "never"},
	}
	// Also inspect Harnest's own managed Python directory (~/.harnest/python) when available.
	if runtimeDir, err := a.runtimeDirectory(""); err == nil {
		harnestPythons := managedPythonDirectory(runtimeDir)
		if info, statErr := os.Stat(harnestPythons); statErr == nil && info.IsDir() {
			overridesList = append(overridesList, map[string]string{
				"UV_PYTHON_DOWNLOADS":   "never",
				"UV_PYTHON_INSTALL_DIR": harnestPythons,
			})
		}
	}
	for _, overrides := range overridesList {
		uvEnv := a.uvEnvironment(overrides)
		result, err := a.packCommandOutput(command, staging, uvEnv, uv, "python", "find", "--managed-python", "--no-python-downloads", "--no-project", version)
		if err != nil {
			continue
		}
		python := strings.TrimSpace(string(result))
		if python == "" {
			continue
		}
		payload, probed, err := a.probePackPython(command, staging, python, version)
		if err == nil {
			return payload, probed, true
		}
	}
	return packPayload{}, "", false
}

// downloadManagedPython installs a managed CPython via uv (honoring mirrors and platform certs) with actionable offline errors.
func (a *application) downloadManagedPython(command *cobra.Command, uv, staging, version, mirror string) (packPayload, string, error) {
	overrides := map[string]string{}
	if mirror != "" {
		overrides["UV_PYTHON_INSTALL_MIRROR"] = mirror
	}
	uvEnv := a.uvEnvironment(overrides)
	// Pin uv python install to staging so a deleted caller CWD cannot abort interpreter download.
	if err := a.runRuntimeCommandInDirectory(command, staging, uvEnv, uv, "python", "install", version, "--no-bin"); err != nil {
		return packPayload{}, "", fmt.Errorf(
			"download managed Python %s: %w\n"+
				"On restricted networks, use one of:\n"+
				"  - --python-mirror <url> or UV_PYTHON_INSTALL_MIRROR=<url> (internal python-build-standalone mirror)\n"+
				"  - --python-archive <file> (%s) or --python-root <dir> (%s)\n"+
				"  - build a shared runtime pack in CI and pass --runtime <pack>",
			version, err, envPythonArchive, envPythonRoot,
		)
	}
	result, err := a.packCommandOutput(command, staging, uvEnv, uv, "python", "find", "--managed-python", "--no-python-downloads", "--no-project", version)
	if err != nil {
		return packPayload{}, "", err
	}
	return a.probePackPython(command, staging, strings.TrimSpace(string(result)), version)
}

// probePackPython inspects a candidate Python binary and checks that its major.minor version matches the plan.
func (a *application) probePackPython(command *cobra.Command, staging, python, expectedVersion string) (packPayload, string, error) {
	var payload packPayload
	result, err := a.packCommandOutput(command, staging, nil, python, "-I", "-c", inspectPortablePython)
	if err != nil {
		return payload, "", err
	}
	if err := json.Unmarshal(result, &payload); err != nil {
		return payload, "", err
	}
	if !pythonVersionMatches(payload.Version, expectedVersion) {
		return payload, "", fmt.Errorf("selected Python %s (%s) does not match required Python %s", payload.Version, python, expectedVersion)
	}
	return payload, python, nil
}

// pythonVersionMatches checks that an installed version satisfies a requested major.minor or exact version.
func pythonVersionMatches(actual, expected string) bool {
	expected = strings.TrimSpace(expected)
	actual = strings.TrimSpace(actual)
	if expected == "" {
		return actual != ""
	}
	return actual == expected || strings.HasPrefix(actual, expected+".")
}

// findRelocatablePythonExecutable locates the interpreter inside an extracted standalone Python directory.
func findRelocatablePythonExecutable(root string) (string, error) {
	// Check canonical python-build-standalone layouts directly before descending one level.
	candidates := candidatePythonRelativePaths(runtime.GOOS)
	for _, rel := range candidates {
		path := filepath.Join(root, rel)
		if existingFile(path) {
			return path, nil
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		for _, rel := range candidates {
			path := filepath.Join(root, entry.Name(), rel)
			if existingFile(path) {
				return path, nil
			}
		}
	}
	return "", fmt.Errorf("no Python executable found under %s", root)
}

// candidatePythonRelativePaths returns standard relocatable interpreter paths for the active OS.
func candidatePythonRelativePaths(goos string) []string {
	if goos == "windows" {
		return []string{
			"python.exe",
			filepath.Join("python", "python.exe"),
			filepath.Join("install", "python.exe"),
		}
	}
	return []string{
		filepath.Join("bin", "python3"),
		filepath.Join("bin", "python"),
		filepath.Join("python", "bin", "python3"),
		filepath.Join("python", "bin", "python"),
		filepath.Join("install", "bin", "python3"),
	}
}

// extractPythonArchive unpacks supported local CPython archives safely into destination.
func (a *application) extractPythonArchive(command *cobra.Command, archivePath, destination string) error {
	lower := strings.ToLower(archivePath)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return extractZipArchive(archivePath, destination)
	case strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz"):
		return extractTarGzArchive(archivePath, destination)
	case strings.HasSuffix(lower, ".tar.zst") || strings.HasSuffix(lower, ".tar.xz") || strings.HasSuffix(lower, ".tar.bz2") || strings.HasSuffix(lower, ".tar"):
		// Delegate compressed tar formats not in Go's stdlib (such as python-build-standalone .tar.zst) to system tar.
		if _, err := a.packCommandOutput(command, destination, nil, "tar", "-xf", archivePath, "-C", destination); err != nil {
			return fmt.Errorf("extract python archive %s with tar: %w", archivePath, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported python archive format %s (expected .tar.gz, .tgz, .tar.zst, .tar.xz, or .zip)", archivePath)
	}
}

// extractTarGzArchive unpacks a .tar.gz archive while rejecting path traversal and unsafe links.
func extractTarGzArchive(archivePath, destination string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gzipReader.Close()
	reader := tar.NewReader(gzipReader)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := extractTarEntry(reader, header, destination); err != nil {
			return err
		}
	}
}

// extractTarEntry writes one validated tar entry under destination without allowing escapes.
func extractTarEntry(reader io.Reader, header *tar.Header, destination string) error {
	target, err := safeArchivePath(destination, header.Name)
	if err != nil {
		return err
	}
	switch header.Typeflag {
	case tar.TypeDir:
		return os.MkdirAll(target, os.FileMode(header.Mode)&0777|0700)
	case tar.TypeReg, tar.TypeRegA:
		return writeArchiveFile(target, reader, os.FileMode(header.Mode)&0777|0600)
	case tar.TypeSymlink:
		return writeArchiveSymlink(destination, target, header.Linkname)
	case tar.TypeLink:
		linkTarget, err := safeArchivePath(destination, header.Linkname)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		return os.Link(linkTarget, target)
	default:
		return nil
	}
}

// extractZipArchive unpacks a .zip archive while rejecting path traversal entries.
func extractZipArchive(archivePath, destination string) error {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer reader.Close()
	for _, entry := range reader.File {
		if err := extractZipEntry(entry, destination); err != nil {
			return err
		}
	}
	return nil
}

// extractZipEntry writes one validated zip entry under destination.
func extractZipEntry(entry *zip.File, destination string) error {
	target, err := safeArchivePath(destination, entry.Name)
	if err != nil {
		return err
	}
	if entry.FileInfo().IsDir() {
		return os.MkdirAll(target, 0755)
	}
	stream, err := entry.Open()
	if err != nil {
		return err
	}
	defer stream.Close()
	return writeArchiveFile(target, stream, entry.Mode()&0777|0600)
}

// safeArchivePath ensures an archive entry stays strictly inside destination.
func safeArchivePath(destination, name string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(name))
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("archive entry escapes destination: %q", name)
	}
	target := filepath.Join(destination, cleaned)
	if target != destination && !pathWithinDirectory(destination, target) {
		return "", fmt.Errorf("archive entry escapes destination: %q", name)
	}
	return target, nil
}

// writeArchiveFile creates parent directories and writes one extracted regular file.
func writeArchiveFile(target string, reader io.Reader, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	file, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, reader); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// writeArchiveSymlink preserves relative symlinks inside standalone Python archives while rejecting escaping targets.
func writeArchiveSymlink(destination, target, linkname string) error {
	if filepath.IsAbs(linkname) {
		return fmt.Errorf("archive symlink uses absolute target: %q", linkname)
	}
	resolved := filepath.Clean(filepath.Join(filepath.Dir(target), linkname))
	if resolved != destination && !pathWithinDirectory(destination, resolved) {
		return fmt.Errorf("archive symlink escapes destination: %q", linkname)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	return os.Symlink(linkname, target)
}
