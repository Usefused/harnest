// Package packengine reads and writes deterministic harnest-packs.lock ownership files and aliases sdk/go/pack wire types.
package packengine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	sdkpack "github.com/usefused/harnest/sdk/go/pack"
	"gopkg.in/yaml.v3"
)

const (
	// PrebuiltRunnerFilename is the executable embedded inside stamped pack binaries so no Go toolchain is needed.
	PrebuiltRunnerFilename = "_prebuilt_pack_runner"
	// LockFilename records pack schema versions and file/YAML ownership claims inside an agent project.
	LockFilename = "harnest-packs.lock"
	// LockAPIVersion identifies the versioned schema of harnest-packs.lock.
	LockAPIVersion = "harnest.dev/pack-lock/v1"
)

// Reuse sdk/go/pack wire protocol types directly so packengine never duplicates them.
type (
	OptionSpec      = sdkpack.OptionSpec
	MigrationMeta   = sdkpack.MigrationMeta
	CommandMeta     = sdkpack.CommandMeta
	PackDescription = sdkpack.Description
	PlanRequest     = sdkpack.PlanRequest
	Operation       = sdkpack.Operation
	PlanResponse    = sdkpack.PlanResponse
)

// ProjectChange summarizes one planned or applied file mutation without leaking secret contents.
type ProjectChange struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Owner  string `json:"owner"`
	Detail string `json:"detail,omitempty"`
}

// ProjectPlan holds the outcome summary of ApplyOperations.
type ProjectPlan struct {
	Changes  []ProjectChange `json:"changes,omitempty"`
	Notes    []string        `json:"notes,omitempty"`
	Reviews  []string        `json:"reviews,omitempty"`
	Blockers []string        `json:"blockers,omitempty"`
}

// Claim records ownership and last-written digest for one file or YAML key path.
type Claim struct {
	Owner  string `yaml:"owner"`
	SHA256 string `yaml:"sha256"`
}

// PackLockEntry records one pack's applied version and options inside harnest-packs.lock.
type PackLockEntry struct {
	Version       string            `yaml:"version"`
	SchemaVersion int               `yaml:"schemaVersion,omitempty"`
	Options       map[string]string `yaml:"options,omitempty"`
	// Command and Digest are set only for a pack that is itself an agent. They name the company CLI and its exact content.
	Command string `yaml:"command,omitempty"`
	Digest  string `yaml:"digest,omitempty"`
}

// LockFile stores pack schema state and content-digest claims for safe upgrades.
type LockFile struct {
	APIVersion string                   `yaml:"apiVersion"`
	Packs      map[string]PackLockEntry `yaml:"packs,omitempty"`
	Files      map[string]Claim         `yaml:"files,omitempty"`
	YAMLKeys   map[string]Claim         `yaml:"yamlKeys,omitempty"`
}

// SHA256Hex computes a lowercase SHA-256 hex digest over raw bytes.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// yamlValueDigest returns a deterministic SHA-256 digest of a YAML node's canonical encoded form.
func yamlValueDigest(node *yaml.Node) string {
	if node == nil {
		return SHA256Hex(nil)
	}
	encoded, err := yaml.Marshal(node)
	if err != nil {
		return SHA256Hex([]byte(node.Value))
	}
	return SHA256Hex(encoded)
}

// yamlClaimKey forms a stable lock key combining relative file path and dotted YAML key segments.
func yamlClaimKey(relPath string, key []string) string {
	return filepath.ToSlash(relPath) + "#" + strings.Join(key, ".")
}

// ReadLock loads harnest-packs.lock from projectDir, returning an empty initialized lock when missing.
func ReadLock(projectDir string) (*LockFile, error) {
	path := filepath.Join(projectDir, LockFilename)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return newEmptyLock(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var lock LockFile
	if err := yaml.Unmarshal(data, &lock); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	ensureLockMaps(&lock)
	return &lock, nil
}

// WriteLock persists lock deterministically as YAML inside projectDir/harnest-packs.lock.
func WriteLock(projectDir string, lock *LockFile) error {
	raw, err := MarshalLock(lock)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(projectDir, LockFilename), raw, 0o644)
}

// MarshalLock encodes lock into canonical YAML bytes for atomic staging and rollback.
func MarshalLock(lock *LockFile) ([]byte, error) {
	if lock == nil {
		lock = newEmptyLock()
	}
	ensureLockMaps(lock)
	lock.APIVersion = LockAPIVersion
	raw, err := yaml.Marshal(lock)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", LockFilename, err)
	}
	return raw, nil
}

// newEmptyLock allocates an empty LockFile with initialized maps.
func newEmptyLock() *LockFile {
	return &LockFile{
		APIVersion: LockAPIVersion,
		Packs:      map[string]PackLockEntry{},
		Files:      map[string]Claim{},
		YAMLKeys:   map[string]Claim{},
	}
}

// ensureLockMaps initializes nil maps on a decoded LockFile before callers mutate entries.
func ensureLockMaps(lock *LockFile) {
	if lock.APIVersion == "" {
		lock.APIVersion = LockAPIVersion
	}
	if lock.Packs == nil {
		lock.Packs = map[string]PackLockEntry{}
	}
	if lock.Files == nil {
		lock.Files = map[string]Claim{}
	}
	if lock.YAMLKeys == nil {
		lock.YAMLKeys = map[string]Claim{}
	}
}
