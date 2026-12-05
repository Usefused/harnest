//go:build windows

// Discovers installed Windows Python interpreters from PATH, persisted Registry PATH, py.exe, PEP 514 registry keys, and standard install roots.

package main

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows/registry"
)

const pyLauncherDiscoveryTimeout = 5 * time.Second

// discoverPlatformPythons locates Windows Python interpreters even when absent from Explorer's PATH or shadowed by Store stubs.
func discoverPlatformPythons(
	ctx context.Context,
	getenv func(string) string,
	homeDir string,
	commandContext func(context.Context, string, ...string) *exec.Cmd,
) []string {
	var primary, deferred []string
	seen := make(map[string]struct{})
	add := func(paths []string) {
		for _, candidate := range paths {
			key := canonicalExecutableKey(candidate, "windows")
			// Skip blank or already-recorded executables using Windows case-insensitive path matching.
			if key == "" || executableAlreadyChecked(seen, key) {
				continue
			}
			// Keep WindowsApps Store aliases behind direct installations in case a real install exists elsewhere.
			if isWindowsAppsAlias(candidate) {
				deferred = append(deferred, candidate)
				continue
			}
			primary = append(primary, candidate)
		}
	}

	names := bootstrapCandidatesForOS("windows")
	effectivePath := combinedWindowsPath(getenv)
	add(findAllPathCandidates(effectivePath, names, ';', true))
	add(discoverPyLauncherPythons(ctx, effectivePath, getenv, commandContext))
	add(discoverWindowsRegistryPythons())
	add(standardWindowsPythonCandidates(getenv, homeDir))
	return append(primary, deferred...)
}

// combinedWindowsPath merges process PATH with persisted Registry PATH so MSI installs see newly installed Pythons.
func combinedWindowsPath(getenv func(string) string) string {
	parts := []string{
		strings.TrimSpace(getenv("PATH")),
		readWindowsRegistryPath(registry.CURRENT_USER, `Environment`),
		readWindowsRegistryPath(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`),
	}
	nonEmpty := make([]string, 0, len(parts))
	for _, part := range parts {
		// Ignore unreadable or empty Registry PATH values.
		if part != "" {
			nonEmpty = append(nonEmpty, part)
		}
	}
	return strings.Join(nonEmpty, ";")
}

// readWindowsRegistryPath reads and expands the persisted Path value from one Windows Registry hive.
func readWindowsRegistryPath(root registry.Key, subkey string) string {
	key, err := registry.OpenKey(root, subkey, registry.QUERY_VALUE)
	// Return empty when the hive or environment key is absent or restricted.
	if err != nil {
		return ""
	}
	defer key.Close()
	raw, _, err := key.GetStringValue("Path")
	// Skip missing or non-string Path registry entries.
	if err != nil || strings.TrimSpace(raw) == "" {
		return ""
	}
	// Expand %LOCALAPPDATA% and similar placeholders stored in REG_EXPAND_SZ Path values.
	if expanded, expErr := registry.ExpandString(raw); expErr == nil {
		return strings.TrimSpace(expanded)
	}
	return strings.TrimSpace(raw)
}

// discoverPyLauncherPythons queries the Windows Python Launcher (`py.exe -0p`) when available.
func discoverPyLauncherPythons(
	ctx context.Context,
	effectivePath string,
	getenv func(string) string,
	commandContext func(context.Context, string, ...string) *exec.Cmd,
) []string {
	launcher := findWindowsPyLauncher(effectivePath, getenv)
	// Skip launcher discovery when py.exe is not installed on the machine.
	if launcher == "" {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, pyLauncherDiscoveryTimeout)
	defer cancel()
	process := commandContext(probeCtx, launcher, "-0p")
	var stdout bytes.Buffer
	process.Stdout = &stdout
	process.Stderr = io.Discard
	// Ignore launcher errors so a broken py.exe never blocks Registry or filesystem discovery.
	if err := process.Run(); err != nil {
		return nil
	}
	return parsePyLauncherList(stdout.String())
}

// findWindowsPyLauncher locates py.exe from PATH or its standard Windows installation folders.
func findWindowsPyLauncher(effectivePath string, getenv func(string) string) string {
	for _, candidate := range findAllPathCandidates(effectivePath, []string{"py"}, ';', true) {
		return candidate
	}
	fallbacks := make([]string, 0, 3)
	if systemRoot := strings.TrimSpace(getenv("SystemRoot")); systemRoot != "" {
		fallbacks = append(fallbacks, filepath.Join(systemRoot, "py.exe"))
	}
	if localAppData := strings.TrimSpace(getenv("LOCALAPPDATA")); localAppData != "" {
		fallbacks = append(fallbacks,
			filepath.Join(localAppData, "Programs", "Python", "Launcher", "py.exe"),
			filepath.Join(localAppData, "Python", "bin", "py.exe"),
		)
	}
	for _, candidate := range fallbacks {
		// Return the first standard py.exe binary present on disk.
		if existingFile(candidate) {
			return candidate
		}
	}
	return ""
}

// discoverWindowsRegistryPythons enumerates PEP 514 Python installations in HKCU and HKLM.
func discoverWindowsRegistryPythons() []string {
	type registryRoot struct {
		hive   registry.Key
		subkey string
	}
	roots := []registryRoot{
		{hive: registry.CURRENT_USER, subkey: `Software\Python`},
		{hive: registry.LOCAL_MACHINE, subkey: `Software\Python`},
		{hive: registry.LOCAL_MACHINE, subkey: `Software\WOW6432Node\Python`},
	}
	var candidates []versionedPythonCandidate
	for _, root := range roots {
		candidates = append(candidates, readPEP514Root(root.hive, root.subkey)...)
	}
	return sortVersionedPythonCandidates(candidates, "windows")
}

// readPEP514Root enumerates every vendor and version tag under one Software\Python registry root.
func readPEP514Root(hive registry.Key, subkey string) []versionedPythonCandidate {
	rootKey, err := registry.OpenKey(hive, subkey, registry.ENUMERATE_SUB_KEYS)
	// Missing Software\Python keys are normal on hosts without per-user or per-machine installs.
	if err != nil {
		return nil
	}
	defer rootKey.Close()
	companies, err := rootKey.ReadSubKeyNames(-1)
	// Skip unreadable registry roots instead of failing discovery.
	if err != nil {
		return nil
	}
	var candidates []versionedPythonCandidate
	for _, company := range orderPEP514Companies(companies) {
		candidates = append(candidates, readPEP514Company(hive, subkey+`\`+company)...)
	}
	return candidates
}

// orderPEP514Companies puts PythonCore first so official CPython installs take priority over third-party distributions.
func orderPEP514Companies(companies []string) []string {
	var primary, others []string
	for _, company := range companies {
		// Prioritize PythonCore (used by python.org installers and Python Install Manager).
		if strings.EqualFold(company, "PythonCore") {
			primary = append(primary, company)
			continue
		}
		others = append(others, company)
	}
	return append(primary, others...)
}

// readPEP514Company reads all version tags registered by one PEP 514 vendor key.
func readPEP514Company(hive registry.Key, companyPath string) []versionedPythonCandidate {
	companyKey, err := registry.OpenKey(hive, companyPath, registry.ENUMERATE_SUB_KEYS)
	// Ignore vendor subkeys that cannot be enumerated.
	if err != nil {
		return nil
	}
	defer companyKey.Close()
	tags, err := companyKey.ReadSubKeyNames(-1)
	if err != nil {
		return nil
	}
	var candidates []versionedPythonCandidate
	for _, tag := range tags {
		// Skip PyLauncher metadata keys which do not describe a Python interpreter.
		if strings.EqualFold(tag, "PyLauncher") {
			continue
		}
		if executable := readPEP514Executable(hive, companyPath+`\`+tag+`\InstallPath`); executable != "" {
			candidates = append(candidates, newVersionedPythonCandidate(executable, tag))
		}
	}
	return candidates
}

// readPEP514Executable resolves ExecutablePath or <InstallPath>\python.exe from a PEP 514 InstallPath key.
func readPEP514Executable(hive registry.Key, installPathKey string) string {
	key, err := registry.OpenKey(hive, installPathKey, registry.QUERY_VALUE)
	// Skip incomplete registrations lacking an InstallPath subkey.
	if err != nil {
		return ""
	}
	defer key.Close()
	if executable, _, err := key.GetStringValue("ExecutablePath"); err == nil {
		cleaned := strings.Trim(strings.TrimSpace(executable), `"`)
		// Return ExecutablePath directly when it points to an existing interpreter binary.
		if cleaned != "" && existingFile(cleaned) {
			return cleaned
		}
	}
	if directory, _, err := key.GetStringValue(""); err == nil {
		cleanedDir := strings.Trim(strings.TrimSpace(directory), `"`)
		candidate := filepath.Join(cleanedDir, "python.exe")
		// Fall back to python.exe inside the default InstallPath directory when ExecutablePath is omitted.
		if cleanedDir != "" && existingFile(candidate) {
			return candidate
		}
	}
	return ""
}
