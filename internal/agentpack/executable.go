// Writes an agent executable: the native launcher with the runtime and agent appended as a zip payload.

package agentpack

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// CompilerDir holds the pack's SDK sources outside the runtime object inventory.
const CompilerDir = "compiler"

// BuildReportFile is also exposed at the pack root for inspection before materialization.
const BuildReportFile = "harnest-build-report.json"

const executableFormat = "harnest.executable/v1"
const executableManifest = "executable.json"

// Executable binds a small native launcher to either one dependency pack or a native Go IR payload.
type Executable struct {
	Format      string            `json:"format"`
	NativeGo    bool              `json:"native_go,omitempty"`
	Runtime     Reference         `json:"runtime"`
	Embedded    bool              `json:"embedded"`
	Environment map[string]string `json:"environment,omitempty"`
}

// Reference keeps attached executables small regardless of dependency inventory size.
type Reference struct {
	Digest string `json:"digest"`
	OS     string `json:"os"`
	Arch   string `json:"arch"`
}

// CheckHost rejects incompatible payloads before extraction.
func (r Reference) CheckHost() error { return (Manifest{OS: r.OS, Arch: r.Arch}).CheckHost() }

// RuntimePayload selects the sealed files to embed without modifying a shared pack.
type RuntimePayload struct {
	Manifest
	Pack     string
	Embedded bool
	// Generated objects (such as a revised inventory) live outside the source pack.
	Generated map[string]string
}

// WriteExecutable appends only agent files unless embedding is explicitly requested.
func (r RuntimePayload) WriteExecutable(output string, launcher []byte, artifact string, environment map[string]string) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(output), ".agent-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err = file.Write(launcher); err != nil {
		return err
	}
	if err = r.appendPayload(file, artifact, environment); err != nil {
		return err
	}
	if err = ExtendMachO(file); err != nil {
		return err
	}
	if err = file.Chmod(0755); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), output)
}

// WriteNativeExecutable packages a compiled agent-ir artifact and optional embedded Python runtime behind the native launcher.
func WriteNativeExecutable(output string, launcher []byte, artifact, runtimeDir, digestHex string, environment map[string]string) error {
	return NativePayload{}.WriteExecutable(output, launcher, artifact, runtimeDir, digestHex, environment)
}

// NativePayload applies the compiler's runtime file selection to the agent tree only.
type NativePayload struct {
	Include func(relative string) bool
}

// WriteExecutable keeps the signed launcher and optional interpreter independent of agent file selection.
func (p NativePayload) WriteExecutable(output string, launcher []byte, artifact, runtimeDir, digestHex string, environment map[string]string) error {
	normalized, err := normalizeNativeDigest(artifact, digestHex)
	// Reject invalid digests or missing IR payloads before writing executable bytes.
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(output), ".agent-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	// Copy the static launcher binary prefix before appending the ZIP payload.
	if _, err = file.Write(launcher); err != nil {
		return err
	}
	if err = p.appendNativePayload(file, artifact, runtimeDir, normalized, environment); err != nil {
		return err
	}
	if err = ExtendMachO(file); err != nil {
		return err
	}
	if err = file.Chmod(0755); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), output)
}

// normalizeNativeDigest produces a 64-character lowercase SHA-256 hex string for Executable.Runtime.Digest.
func normalizeNativeDigest(artifact, digestHex string) (string, error) {
	trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(digestHex)), "sha256:")
	// Derive a deterministic digest from agent-ir.json when the caller omitted one.
	if trimmed == "" {
		raw, err := os.ReadFile(filepath.Join(artifact, "agent-ir.json"))
		if err != nil {
			return "", fmt.Errorf("read agent-ir.json for digest: %w", err)
		}
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:]), nil
	}
	// Validate digest formatting to preserve ReadExecutable's objectMode check.
	if _, err := objectMode(trimmed + "-444"); err != nil {
		return "", fmt.Errorf("invalid native IR digest: %w", err)
	}
	return trimmed, nil
}

// appendNativePayload writes executable.json, the agent/ tree, and an optional embedded runtime/ tree.
func (p NativePayload) appendNativePayload(file *os.File, artifact, runtimeDir, digestHex string, environment map[string]string) error {
	archive := zip.NewWriter(file)
	meta := Executable{
		Format:      executableFormat,
		NativeGo:    true,
		Runtime:     Reference{Digest: digestHex, OS: runtime.GOOS, Arch: runtime.GOARCH},
		Embedded:    strings.TrimSpace(runtimeDir) != "",
		Environment: environment,
	}
	metadata, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err = writeZipBytes(archive, executableManifest, metadata); err != nil {
		return err
	}
	if err = writeZipTree(archive, artifact, "agent", p.Include); err != nil {
		return err
	}
	// Include optional embedded Python files only when requested for hybrid self-contained binaries.
	if strings.TrimSpace(runtimeDir) != "" {
		if err = writeZipTree(archive, runtimeDir, "runtime", nil); err != nil {
			return err
		}
	}
	return archive.Close()
}

// appendPayload uses one archive layout for attached and embedded executables.
func (r RuntimePayload) appendPayload(file *os.File, artifact string, environment map[string]string) error {
	var err error
	archive := zip.NewWriter(file)
	metadata, _ := json.Marshal(Executable{Format: executableFormat, Runtime: Reference{r.Digest, r.OS, r.Arch}, Embedded: r.Embedded, Environment: environment})
	if err = writeZipBytes(archive, executableManifest, metadata); err != nil {
		return err
	}
	if err = writeZipTree(archive, artifact, "agent", nil); err != nil {
		return err
	}
	if r.Embedded {
		if err = r.writeRuntime(archive); err != nil {
			return err
		}
	}
	if err = archive.Close(); err != nil {
		return err
	}
	return nil
}

// writeZipBytes keeps generated metadata deterministic and bounded.
func writeZipBytes(archive *zip.Writer, name string, data []byte) error {
	writer, err := archive.Create(name)
	if err != nil {
		return err
	}
	_, err = writer.Write(data)
	return err
}

// writeRuntime copies each referenced object once. Walking the source pack would
// also embed excluded objects, even if the executable's manifest omitted them.
func (r RuntimePayload) writeRuntime(archive *zip.Writer) error {
	data, err := json.Marshal(r.Manifest)
	if err != nil {
		return err
	}
	if err = writeZipBytes(archive, "runtime/"+ManifestFile, data); err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, file := range r.Files {
		if file.Object == "" {
			continue
		}
		source := r.Generated[file.Object]
		if source == "" {
			source = filepath.Join(r.Pack, "objects", file.Object)
		}
		if file.Path == BuildReportFile {
			if err = writeZipFile(archive, source, "runtime/"+BuildReportFile); err != nil {
				return err
			}
		}
		if seen[file.Object] {
			continue
		}
		seen[file.Object] = true
		if err = writeZipFile(archive, source, "runtime/objects/"+file.Object); err != nil {
			return err
		}
	}
	return nil
}

// writeZipTree preserves executable tools without allowing symlinks in agent archives.
func writeZipTree(archive *zip.Writer, root, prefix string, include func(string) bool) error {
	return filepath.WalkDir(root, func(filename string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(root, filename)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if include != nil && !include(relative) {
			return nil
		}
		return writeZipFile(archive, filename, prefix+"/"+relative)
	})
}

// writeZipFile preserves object permissions for verification after extraction.
func writeZipFile(archive *zip.Writer, filename, name string) error {
	info, err := os.Lstat(filename)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("executable payload must contain regular files: %s", filename)
	}
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	header.SetMode(info.Mode().Perm())
	writer, err := archive.CreateHeader(header)
	if err != nil {
		return err
	}
	input, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer input.Close()
	_, err = io.Copy(writer, input)
	return err
}

// Archive owns the native file while exposing its appended ZIP payload.
type Archive struct {
	*zip.Reader
	file *os.File
}

// Close releases the executable file after extraction.
func (a *Archive) Close() error { return a.file.Close() }

// openArchive reads ZIP bytes before any native code signature trailer.
func openArchive(filename string) (*Archive, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	end, err := ExecutablePayloadEnd(file)
	if err != nil {
		file.Close()
		return nil, err
	}
	reader, err := zip.NewReader(file, end)
	if err != nil {
		file.Close()
		return nil, err
	}
	return &Archive{reader, file}, nil
}

// ReadExecutable reads the appended ZIP without executing or loading authored code.
func ReadExecutable(filename string) (*Archive, Executable, error) {
	var metadata Executable
	archive, err := openArchive(filename)
	if err != nil {
		return nil, metadata, fmt.Errorf("open agent payload: %w", err)
	}
	file, err := archive.Open(executableManifest)
	if err != nil {
		archive.Close()
		return nil, metadata, err
	}
	defer file.Close()
	err = json.NewDecoder(io.LimitReader(file, 64<<20)).Decode(&metadata)
	if err == nil && metadata.Format != executableFormat {
		err = fmt.Errorf("unsupported executable format")
	}
	if err == nil {
		_, err = objectMode(metadata.Runtime.Digest + "-444")
	}
	if err != nil {
		archive.Close()
		return nil, metadata, err
	}
	return archive, metadata, nil
}

// ExtractPrefix expands into a fresh private directory with no traversal or overwrites.
func ExtractPrefix(archive *Archive, prefix, destination string) error {
	for _, file := range archive.File {
		if !strings.HasPrefix(file.Name, prefix+"/") {
			continue
		}
		relative := strings.TrimPrefix(file.Name, prefix+"/")
		if !SafePath(relative) || !file.Mode().IsRegular() {
			return fmt.Errorf("unsafe executable payload path %q", file.Name)
		}
		if err := extractFile(file, filepath.Join(destination, filepath.FromSlash(relative))); err != nil {
			return err
		}
	}
	return nil
}

// extractFile uses exclusive creation so duplicate entries cannot replace prior bytes.
func extractFile(file *zip.File, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}
	input, err := file.Open()
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	modeErr := output.Chmod(file.Mode().Perm() & 0777)
	closeErr := output.Close()
	for _, err := range []error{copyErr, modeErr, closeErr} {
		if err != nil {
			return err
		}
	}
	return nil
}
