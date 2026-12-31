// Stores the tokens of MCP connections in private files outside the project, and passes them to its commands.
package studio

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
)

// credentialBindings maps environment variables to their secret values.
type credentialBindings map[string]string

// environment returns the bindings for a child process.
func (b credentialBindings) environment() []string {
	list := []string{}
	for _, name := range slices.Sorted(maps.Keys(b)) {
		list = append(list, name+"="+b[name])
	}
	return list
}

// secrets returns the values that must not appear in any output.
func (b credentialBindings) secrets() []string {
	return slices.DeleteFunc(slices.Collect(maps.Values(b)), func(value string) bool { return value == "" })
}

// canonicalStudioPath resolves symlinks when available so aliases like /var and /private/var hash identically.
func canonicalStudioPath(path string) string {
	cleaned := filepath.Clean(path)
	// Convert relative paths before symlink evaluation so containment checks compare comparable roots.
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	// Resolve symlinks on existing paths so Studio server and direct helpers derive identical credential filenames.
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	return cleaned
}

// credentialFile returns the private file of a project. HARNEST_BUILDER_CREDENTIALS_DIR can move the folder.
func credentialFile(root string) (string, error) {
	folder := os.Getenv("HARNEST_BUILDER_CREDENTIALS_DIR")
	// Default to the user's private Studio credentials directory outside any workspace.
	if folder == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		folder = filepath.Join(home, ".harnest", "studio-credentials")
	}
	canonRoot := canonicalStudioPath(root)
	canonFolder := canonicalStudioPath(folder)
	// A token inside the project could end up in version control.
	if rel, err := filepath.Rel(canonRoot, canonFolder); err == nil && filepath.IsLocal(rel) {
		return "", errors.New("store Studio's credentials outside the agent's folder")
	}
	return filepath.Join(folder, sha256Hex([]byte(canonRoot))+".json"), nil
}

// projectBindings returns the saved tokens of a project. Most projects have none.
func (s *Server) projectBindings(project string) (credentialBindings, error) {
	root, err := s.resolveProjectDir(project)
	// A project that `harnest init` is about to create has no folder yet.
	if err != nil {
		return credentialBindings{}, nil
	}
	return readBindings(root)
}

// readBindings refuses a file that other users of this computer could read.
func readBindings(root string) (credentialBindings, error) {
	file, err := credentialFile(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(file)
	if os.IsNotExist(err) {
		return credentialBindings{}, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		return nil, fmt.Errorf("only you may be able to read %s", file)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	bindings := credentialBindings{}
	if err := json.Unmarshal(raw, &bindings); err != nil {
		return nil, fmt.Errorf("read the saved credentials: %w", err)
	}
	return bindings, nil
}

// saveBinding adds one token to the project's private file.
func saveBinding(root, name, value string) error {
	bindings, err := readBindings(root)
	if err != nil {
		return err
	}
	bindings[name] = value
	raw, err := json.Marshal(bindings)
	if err != nil {
		return err
	}
	file, err := credentialFile(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return writeAtomicFile(file, raw, 0o600)
}
