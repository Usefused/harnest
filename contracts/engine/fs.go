// Filesystem and network helpers for copying fixtures and reserving loopback ports.
package engine

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// fixturePath resolves contracts/fixtures/<engine>/<fixture> relative to this source file.
func fixturePath(engineName, fixtureName string) (string, error) {
	root, err := repoRoot()
	// Surface lookup failures so callers report a clear path error.
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "contracts", "fixtures", engineName, fixtureName)
	info, err := os.Stat(dir)
	// Require an existing directory for every fixture reference.
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("fixture %s/%s not found at %s", engineName, fixtureName, dir)
	}
	return dir, nil
}

// repoRoot walks two directories up from contracts/engine/fs.go to the repository root.
func repoRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	// runtime.Caller fails only under unusual stripped builds.
	if !ok {
		return "", fmt.Errorf("cannot locate contracts/engine source directory")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..")), nil
}

// copyDir recursively copies src into dst, skipping transient runtime directories.
func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, err error) error {
		// Propagate walk errors before inspecting entry metadata.
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		// Abort if relative path computation fails unexpectedly.
		if err != nil {
			return err
		}
		// Skip transient caches and databases if a fixture was ever run directly.
		if shouldSkip(entry.Name()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		// Mirror directory structure while leaving file contents for copyFile.
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(path, target)
	})
}

// shouldSkip reports whether a filename represents a transient cache or runtime artifact.
func shouldSkip(name string) bool {
	switch name {
	case "__pycache__", ".pytest_cache", ".venv", ".mypy_cache":
		return true
	}
	return strings.HasSuffix(name, ".pyc") || strings.HasSuffix(name, ".db-wal") || strings.HasSuffix(name, ".db-shm")
}

// copyFile copies a single regular file while preserving its mode bits.
func copyFile(src, dst string) error {
	info, err := os.Stat(src)
	// Fail if source metadata cannot be read.
	if err != nil {
		return err
	}
	in, err := os.Open(src)
	// Fail if source file cannot be opened.
	if err != nil {
		return err
	}
	defer in.Close()
	// Ensure parent directories exist when copying nested files.
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
	// Fail if destination file cannot be created.
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// freePort asks the OS for an unused loopback TCP port and releases it immediately.
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	// Fail if loopback sockets are unavailable.
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}
