// Package pyunit owns the supervised Python unit worker executor for Fused tools.
package pyunit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"harnest.dev/harnest/internal/agentir"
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
	// Honor explicit HARNEST_PYTHON override first when executable.
	if override := os.Getenv("HARNEST_PYTHON"); override != "" {
		if isExecutable(override) {
			return override, nil
		}
		return "", fmt.Errorf("HARNEST_PYTHON %q is not an executable file", override)
	}
	// Check local virtualenvs under baseDir and the current working directory.
	for _, candidate := range venvCandidates(baseDir) {
		if isExecutable(candidate) {
			return candidate, nil
		}
	}
	return lookupSystemPython()
}

// venvCandidates lists local virtualenv interpreter paths for baseDir and cwd.
func venvCandidates(baseDir string) []string {
	var candidates []string
	if baseDir != "" {
		candidates = append(candidates,
			filepath.Join(baseDir, ".venv", "bin", "python"),
			filepath.Join(baseDir, ".venv", "bin", "python3"),
		)
	}
	candidates = append(candidates,
		filepath.Join(".venv", "bin", "python"),
		filepath.Join(".venv", "bin", "python3"),
	)
	return candidates
}

// resolveEmbeddedPython finds a bundled standalone CPython under <baseDir>/runtime/python/bin/.
func resolveEmbeddedPython(baseDir string) (string, error) {
	// Look for bundled standalone CPython binaries before checking HARNEST_PYTHON.
	if baseDir != "" {
		for _, binName := range []string{"python3", "python"} {
			candidate := filepath.Join(baseDir, "runtime", "python", "bin", binName)
			if isExecutable(candidate) {
				return candidate, nil
			}
		}
	}
	if override := os.Getenv("HARNEST_PYTHON"); override != "" && isExecutable(override) {
		return override, nil
	}
	return "", fmt.Errorf("embedded python interpreter not found under %q", filepath.Join(baseDir, "runtime", "python", "bin"))
}

// resolveContainerPython finds python3 or python on PATH (or via HARNEST_PYTHON) inside container images.
func resolveContainerPython() (string, error) {
	if override := os.Getenv("HARNEST_PYTHON"); override != "" {
		if isExecutable(override) {
			return override, nil
		}
		return "", fmt.Errorf("HARNEST_PYTHON %q is not an executable file", override)
	}
	return lookupSystemPython()
}

// lookupSystemPython searches PATH for python3 then python.
func lookupSystemPython() (string, error) {
	for _, binName := range []string{"python3", "python"} {
		if path, err := exec.LookPath(binName); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("no python3 or python interpreter found on PATH")
}

// isExecutable returns true when path points to a regular executable file.
func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

// resolveSDKDir locates the sdk/python directory containing the unit package when not installed globally.
func resolveSDKDir(baseDir, explicit string) string {
	// Prefer caller-provided SDK directory when valid.
	if explicit != "" && hasUnitModule(explicit) {
		return explicit
	}
	// Search upward from baseDir and the working directory for sdk/python/unit/__main__.py.
	for _, start := range []string{baseDir, "."} {
		if found := searchSDKUpward(start); found != "" {
			return found
		}
	}
	return ""
}

// searchSDKUpward walks parent directories from start looking for sdk/python/unit/__main__.py.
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
		if hasUnitModule(candidate) {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
	}
}

// hasUnitModule verifies that dir contains the stdlib-only unit package entrypoint.
func hasUnitModule(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, "unit", "__main__.py"))
	return err == nil && !info.IsDir()
}
