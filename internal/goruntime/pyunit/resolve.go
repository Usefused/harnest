// Package pyunit owns the supervised Python unit worker executor for Fused tools.
package pyunit

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/pythonhost"
)

// ResolvePython selects the Python interpreter binary according to PythonRuntimeSpec.Packaging without downloading CPython.
func ResolvePython(spec agentir.PythonRuntimeSpec, baseDir string) (string, error) {
	packaging := spec.Packaging
	// Default empty packaging to host resolution so direct callers work without boilerplate.
	if packaging == "" {
		packaging = "host"
	}
	switch packaging {
	case "host":
		return resolveHostPython(baseDir)
	case "embedded":
		return resolveEmbeddedPython(baseDir)
	case "container":
		return resolveContainerPython()
	case "none":
		return "", fmt.Errorf("python runtime packaging is %q", "none")
	default:
		return "", fmt.Errorf("unsupported python runtime packaging %q", packaging)
	}
}

// resolveHostPython checks HARNEST_PYTHON, local .venv interpreters, and PATH python binaries.
func resolveHostPython(baseDir string) (string, error) {
	// Resolve before the subprocess changes into the compiled agent's directory.
	if override := os.Getenv("HARNEST_PYTHON"); override != "" {
		// Preserve the virtualenv symlink when locating an explicitly configured interpreter.
		if isExecutable(override) {
			return filepath.Abs(override)
		}
		return "", fmt.Errorf("HARNEST_PYTHON %q is not an executable file", override)
	}
	// Check local virtualenvs under baseDir and the current working directory.
	for _, candidate := range venvCandidates(baseDir) {
		// Pin the selected environment even when discovery used the caller's relative .venv path.
		if isExecutable(candidate) {
			return filepath.Abs(candidate)
		}
	}
	return pythonhost.Find()
}

// venvCandidates lists POSIX and Windows virtualenv interpreter paths for baseDir and cwd.
func venvCandidates(baseDir string) []string {
	var candidates []string
	// Search baseDir first so agent-local virtualenvs win over the caller's cwd.
	if baseDir != "" {
		candidates = append(candidates, venvPathsForRoot(baseDir)...)
	}
	return append(candidates, venvPathsForRoot(".")...)
}

// venvPathsForRoot returns POSIX and Windows virtualenv interpreter candidates under root.
func venvPathsForRoot(root string) []string {
	return []string{
		filepath.Join(root, ".venv", "bin", "python"),
		filepath.Join(root, ".venv", "bin", "python3"),
		filepath.Join(root, ".venv", "Scripts", "python.exe"),
	}
}

// resolveEmbeddedPython finds a bundled standalone CPython under <baseDir>/runtime/python/.
func resolveEmbeddedPython(baseDir string) (string, error) {
	// Look for bundled standalone CPython binaries before checking HARNEST_PYTHON.
	if baseDir != "" {
		for _, candidate := range embeddedCandidates(baseDir) {
			if isExecutable(candidate) {
				return candidate, nil
			}
		}
	}
	if override := os.Getenv("HARNEST_PYTHON"); override != "" && isExecutable(override) {
		return override, nil
	}
	return "", fmt.Errorf("embedded python interpreter not found under %q", filepath.Join(baseDir, "runtime", "python"))
}

// embeddedCandidates lists POSIX versioned/unversioned and Windows embedded CPython paths.
func embeddedCandidates(baseDir string) []string {
	binDir := filepath.Join(baseDir, "runtime", "python", "bin")
	pyDir := filepath.Join(baseDir, "runtime", "python")
	return []string{
		filepath.Join(binDir, "python3"),
		filepath.Join(binDir, "python"),
		filepath.Join(binDir, "python3.14"),
		filepath.Join(binDir, "python3.13"),
		filepath.Join(pyDir, "python.exe"),
		filepath.Join(pyDir, "Scripts", "python.exe"),
	}
}

// resolveContainerPython finds a supported Python on PATH (or via HARNEST_PYTHON) inside container images.
func resolveContainerPython() (string, error) {
	if override := os.Getenv("HARNEST_PYTHON"); override != "" {
		if isExecutable(override) {
			return override, nil
		}
		return "", fmt.Errorf("HARNEST_PYTHON %q is not an executable file", override)
	}
	return pythonhost.Find()
}

// isExecutable returns true when path points to a regular executable file.
func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	// On Windows, .exe files do not carry POSIX 0o111 permission bits.
	if runtime.GOOS == "windows" && strings.EqualFold(filepath.Ext(path), ".exe") {
		return true
	}
	return info.Mode()&0o111 != 0
}

// WorkerModule is the Python module that serves and describes Python units: `python -m harnest.sdk`.
const WorkerModule = "harnest.sdk"

// resolveSDKDir locates the sdk/python directory containing the harnest.sdk package when not installed globally.
func resolveSDKDir(baseDir, explicit string) string {
	// Prefer caller-provided SDK directory when valid.
	if explicit != "" && hasWorkerModule(explicit) {
		return explicit
	}
	// Search upward from baseDir and the working directory for sdk/python/harnest/sdk/__main__.py.
	for _, start := range []string{baseDir, "."} {
		if found := searchSDKUpward(start); found != "" {
			return found
		}
	}
	return ""
}

// searchSDKUpward walks parent directories from start looking for sdk/python/harnest/sdk/__main__.py.
func searchSDKUpward(start string) string {
	if start == "" {
		return ""
	}
	abs, err := filepath.Abs(start)
	if err != nil {
		return ""
	}
	for dir := abs; ; dir = filepath.Dir(dir) {
		candidate := filepath.Join(dir, "sdk", "python")
		if hasWorkerModule(candidate) {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
	}
}

// hasWorkerModule verifies that dir contains the harnest.sdk worker entrypoint.
func hasWorkerModule(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, "harnest", "sdk", "__main__.py"))
	return err == nil && !info.IsDir()
}
