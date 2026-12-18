// Content-addressed object store for runtime and agent files.

package agentpack

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// objectMode includes executable permissions in identity to keep hardlinks immutable.
func objectMode(id string) (os.FileMode, error) {
	if len(id) != 68 {
		return 0, fmt.Errorf("invalid runtime object %q", id)
	}
	if _, err := hex.DecodeString(id[:64]); err != nil {
		return 0, fmt.Errorf("invalid runtime object hash")
	}
	switch id[64:] {
	case "-444":
		return 0444, nil
	case "-555":
		return 0555, nil
	default:
		return 0, fmt.Errorf("invalid runtime object mode")
	}
}

// VerifyObject hashes bytes rather than assuming a digest-shaped filename is trustworthy.
func VerifyObject(filename string, f File) error {
	mode, err := objectMode(f.Object)
	if err != nil {
		return err
	}
	info, err := os.Lstat(filename)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != f.Size || info.Mode().Perm() != storedPermissions(mode) {
		return fmt.Errorf("runtime object size, type or permissions mismatch: %s", f.Path)
	}
	input, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer input.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, input); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != f.Object[:64] {
		return fmt.Errorf("runtime object checksum mismatch: %s", f.Path)
	}
	return nil
}

// StoreFile streams each dependency once and atomically publishes its content identity.
func StoreFile(source, store string) (File, error) {
	input, err := os.Open(source)
	if err != nil {
		return File{}, err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return File{}, err
	}
	if !info.Mode().IsRegular() {
		return File{}, fmt.Errorf("cannot package non-regular file %s", source)
	}
	if err = os.MkdirAll(store, 0700); err != nil {
		return File{}, err
	}
	tmp, err := os.CreateTemp(store, ".object-*")
	if err != nil {
		return File{}, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	f, err := writeObject(tmp, input, sourcePermissions(source, info.Mode()))
	if err != nil {
		return File{}, err
	}
	if err = publishObject(tmp.Name(), filepath.Join(store, f.Object), f); err != nil {
		return File{}, err
	}
	return f, nil
}

// writeObject computes identity and final permissions before bytes become shared.
func writeObject(tmp *os.File, input io.Reader, permissions os.FileMode) (File, error) {
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, hash), input)
	if err != nil {
		return File{}, err
	}
	mode := os.FileMode(0444)
	if permissions&0111 != 0 {
		mode = 0555
	}
	id := fmt.Sprintf("%s-%03o", hex.EncodeToString(hash.Sum(nil)), mode)
	f := File{Object: id, Size: size}
	if err = tmp.Chmod(storedPermissions(mode)); err != nil {
		return File{}, err
	}
	if err = tmp.Close(); err != nil {
		return File{}, err
	}
	return f, nil
}

// publishObject never overwrites a shared inode used by another live runtime.
func publishObject(source, destination string, f File) error {
	if err := os.Link(source, destination); err == nil {
		return nil
	}
	if _, err := os.Lstat(destination); err == nil {
		return VerifyObject(destination, f)
	}
	return copyExclusive(source, destination, f)
}

// copyExclusive preserves correctness on filesystems without hardlink support.
func copyExclusive(source, destination string, f File) error {
	mode, err := objectMode(f.Object)
	if err != nil {
		return err
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.CreateTemp(filepath.Dir(destination), ".copy-*")
	if err != nil {
		return err
	}
	defer os.Remove(output.Name())
	defer output.Close()
	_, copyErr := io.Copy(output, input)
	modeErr := output.Chmod(storedPermissions(mode))
	closeErr := output.Close()
	for _, err := range []error{copyErr, modeErr, closeErr} {
		if err != nil {
			return err
		}
	}
	if err := VerifyObject(output.Name(), f); err != nil {
		return err
	}
	return publishCopiedObject(output.Name(), destination, f)
}

// publishCopiedObject uses a same-volume link for atomic no-replace publication after a cross-volume copy.
func publishCopiedObject(source, destination string, f File) error {
	if err := os.Link(source, destination); err == nil {
		return nil
	}
	if _, err := os.Lstat(destination); err == nil {
		return VerifyObject(destination, f)
	}
	// Filesystems without links still see complete verified bytes at the final name.
	return os.Rename(source, destination)
}

// LinkObject reuses existing bytes and rejects corruption before sharing them.
func LinkObject(source, destination string, f File) error {
	if err := VerifyObject(source, f); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	return publishObject(source, destination, f)
}

// PruneProfile controls which non-runtime files are excluded when scanning a runtime tree.
type PruneProfile string

const (
	// PruneNone keeps the full runtime and dependency tree except bytecode caches.
	PruneNone PruneProfile = "none"
	// PruneHeadless removes GUI, test, static-library, and web-asset bloat while preserving runtime code and dist-info metadata.
	PruneHeadless PruneProfile = "headless"
)

// ScanOptions configures tree scanning during runtime pack publication.
type ScanOptions struct {
	Prune PruneProfile
}

// ParsePruneProfile validates a CLI or config pruning profile name.
func ParsePruneProfile(value string) (PruneProfile, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", string(PruneNone):
		return PruneNone, nil
	case string(PruneHeadless):
		return PruneHeadless, nil
	default:
		return "", fmt.Errorf("unsupported prune profile %q (expected none or headless)", value)
	}
}

var (
	headlessPythonTopDirs    = map[string]bool{"include": true, "Include": true, "libs": true, "tcl": true}
	headlessStdlibDirs       = map[string]bool{"test": true, "idlelib": true, "tkinter": true, "turtledemo": true, "ensurepip": true}
	headlessPackageExactDirs = map[string]bool{
		"google/adk/cli/browser":          true,
		"litellm/proxy/_experimental/out": true,
		"litellm/proxy/swagger":           true,
	}
	headlessPackageBloatDirs = map[string]bool{
		"tests":         true,
		"test":          true,
		".pytest_cache": true,
		".mypy_cache":   true,
		".ruff_cache":   true,
	}
)

// ScanTree preserves resources and relative links while excluding nonportable bytecode.
func ScanTree(root, prefix, store string) ([]File, error) {
	return ScanTreeWithOptions(root, prefix, store, ScanOptions{Prune: PruneNone})
}

// ScanTreeWithOptions scans a runtime or package tree and applies the configured prune profile.
func ScanTreeWithOptions(root, prefix, store string, opts ScanOptions) ([]File, error) {
	profile, err := ParsePruneProfile(string(opts.Prune))
	if err != nil {
		return nil, err
	}
	var files []File
	err = filepath.WalkDir(root, func(filename string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, filename)
		if err != nil {
			return err
		}
		// Never skip the tree root itself; evaluate pruning only on child entries.
		if relative != "." && shouldSkipScanEntry(prefix, relative, entry.IsDir(), profile) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		f, err := scanFile(root, filename, store, entry)
		if err != nil {
			return err
		}
		f.Path = filepath.ToSlash(filepath.Join(prefix, relative))
		files = append(files, f)
		return nil
	})
	return files, err
}

// shouldSkipScanEntry combines baseline bytecode filtering with optional headless pruning.
func shouldSkipScanEntry(prefix, relative string, directory bool, profile PruneProfile) bool {
	if skipRuntimePath(relative, directory) {
		return true
	}
	// Packages are installed into their own target directory rather than CPython's site-packages.
	if prefix == "python" && directory && filepath.Base(relative) == "site-packages" {
		return true
	}
	if profile != PruneHeadless {
		return false
	}
	return skipHeadlessPath(prefix, filepath.ToSlash(relative), directory)
}

// skipRuntimePath avoids machine-specific caches and executable installer metadata.
func skipRuntimePath(relative string, directory bool) bool {
	name := filepath.Base(relative)
	if directory {
		return name == "__pycache__"
	}
	return strings.HasSuffix(name, ".pyc") || strings.HasSuffix(name, ".pyo")
}

// skipHeadlessPath routes headless pruning rules by python/ vs packages/ subtree.
func skipHeadlessPath(prefix, relSlash string, directory bool) bool {
	full := relSlash
	if prefix != "" {
		full = prefix + "/" + relSlash
	}
	// Apply CPython desktop/dev pruning only beneath the interpreter tree.
	if sub, ok := strings.CutPrefix(full, "python/"); ok {
		return skipHeadlessPython(sub, directory)
	}
	// Apply third-party headless pruning only beneath installed packages.
	if sub, ok := strings.CutPrefix(full, "packages/"); ok {
		return skipHeadlessPackages(sub, directory)
	}
	return false
}

// skipHeadlessPython drops desktop GUI, test, header, doc, and static-library bloat from CPython.
func skipHeadlessPython(sub string, directory bool) bool {
	parts := strings.Split(sub, "/")
	base := parts[len(parts)-1]
	// Drop dev/GUI directories, docs, and static link archives unused in headless runtimes.
	if directory && skipHeadlessPythonDir(parts, base) {
		return true
	}
	if !directory && strings.HasSuffix(base, ".a") {
		return true
	}
	return skipHeadlessPythonSubtree(parts, directory)
}

// skipHeadlessPythonDir checks top-level dev/Tk folders, pkgconfig, and share/man or share/doc.
func skipHeadlessPythonDir(parts []string, base string) bool {
	if base == "pkgconfig" {
		return true
	}
	if len(parts) == 1 {
		return headlessPythonTopDirs[base]
	}
	return len(parts) == 2 && parts[0] == "share" && (parts[1] == "man" || parts[1] == "doc")
}

// skipHeadlessPythonSubtree handles platform-specific lib/, Lib/, and DLLs/ desktop exclusions.
func skipHeadlessPythonSubtree(parts []string, directory bool) bool {
	switch parts[0] {
	case "lib":
		return skipHeadlessPythonLib(parts, directory)
	case "Lib":
		// Windows CPython stores stdlib modules directly under Lib/.
		return len(parts) == 2 && skipHeadlessStdlibEntry(parts[1], directory)
	case "DLLs":
		return !directory && len(parts) == 2 && skipHeadlessWindowsDLL(parts[1])
	default:
		return false
	}
}

// skipHeadlessPythonLib filters POSIX CPython lib/ Tcl/Tk libraries and desktop stdlib packages.
func skipHeadlessPythonLib(parts []string, directory bool) bool {
	// Skip Tcl/Tk shared libraries and script trees directly under lib/.
	if len(parts) == 2 {
		return isTclTkName(parts[1])
	}
	// Only inspect versioned stdlib trees (lib/python3.x/...).
	if len(parts) < 3 || !strings.HasPrefix(parts[1], "python") {
		return false
	}
	if len(parts) == 3 {
		return skipHeadlessStdlibEntry(parts[2], directory)
	}
	// Drop compiled _tkinter extension modules from lib-dynload.
	return len(parts) == 4 && parts[2] == "lib-dynload" && !directory && strings.HasPrefix(parts[3], "_tkinter")
}

// isTclTkName reports whether a top-level lib/ entry belongs to Tcl or Tk.
func isTclTkName(name string) bool {
	for _, prefix := range []string{"libtcl", "libtk", "tcl", "tk"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// skipHeadlessStdlibEntry identifies stdlib directories and scripts unused in headless runtimes.
func skipHeadlessStdlibEntry(name string, directory bool) bool {
	if directory {
		return headlessStdlibDirs[name]
	}
	return name == "turtle.py"
}

// skipHeadlessWindowsDLL removes Windows Tkinter and Tcl/Tk DLLs in headless packs.
func skipHeadlessWindowsDLL(name string) bool {
	if name == "_tkinter.pyd" {
		return true
	}
	return strings.HasSuffix(name, ".dll") && (strings.HasPrefix(name, "tcl") || strings.HasPrefix(name, "tk"))
}

// skipHeadlessPackages removes web UI, swagger, botocore service-model, and test/cache bloat from packages/.
func skipHeadlessPackages(sub string, directory bool) bool {
	parts := strings.Split(sub, "/")
	// Always retain *.dist-info metadata so importlib.metadata and runtime probes remain intact.
	if strings.HasSuffix(parts[0], ".dist-info") {
		return false
	}
	if !directory {
		return sub == "litellm/proxy/_lazy_openapi_snapshot.json"
	}
	if headlessPackageExactDirs[sub] || headlessPackageBloatDirs[parts[len(parts)-1]] {
		return true
	}
	// Prune service-definition subdirectories under botocore/data/ while keeping top-level data files.
	return len(parts) == 3 && parts[0] == "botocore" && parts[1] == "data"
}

// scanFile translates absolute in-tree Python aliases to relocatable relative links.
func scanFile(root, filename, store string, entry os.DirEntry) (File, error) {
	if entry.Type()&os.ModeSymlink == 0 {
		return StoreFile(filename, store)
	}
	resolved, err := filepath.EvalSymlinks(filename)
	if err != nil {
		return File{}, err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || !SafePath(filepath.ToSlash(relative)) {
		return File{}, fmt.Errorf("runtime link escapes payload: %s", filename)
	}
	if runtime.GOOS == "windows" {
		// Flatten file aliases into shared objects; deployments need no symlink privilege.
		return StoreFile(resolved, store)
	}
	target, err := filepath.Rel(filepath.Dir(filename), resolved)
	return File{Link: filepath.ToSlash(target)}, err
}
