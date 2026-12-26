// Defines and validates the manifest embedded inside a company CLI.

package packbinary

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// Format identifies the versioned appended-ZIP contract for company CLIs.
	Format = "harnest.pack-binary/v1"
	// ManifestFile is the root JSON entry inside a company CLI's appended ZIP archive.
	ManifestFile = "harnest-pack-binary.json"
	// AgentDirectory holds the files of the original agent.
	AgentDirectory = "agent"
	// OriginalIRFile holds the compiled original agent.
	OriginalIRFile = "original-ir.json"
	// GoAppFile holds the original's compiled Go code, so teams do not need Go.
	GoAppFile = "agent-app"
	// StudioDirectory holds the company's Studio setup. It is also the name of the folder in the original agent.
	StudioDirectory = "studio"
)

var (
	identifierPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	sha256Pattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Manifest describes the original agent inside a company CLI.
type Manifest struct {
	Format      string `json:"format"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Command     string `json:"command"`
	// Digest covers the whole payload and names its cache folder.
	Digest string `json:"digest"`
	// AgentDigest covers only the original agent, so rebuilding a CLI with a newer Harnest needs no upgrade.
	AgentDigest string `json:"agentDigest"`
}

// LoadedPack pairs a validated manifest with its materialized cache directory.
type LoadedPack struct {
	Manifest Manifest
	Root     string
}

// Validate rejects malformed or unsafe metadata before materialization.
func (m Manifest) Validate() error {
	if m.Format != Format {
		return fmt.Errorf("unsupported pack binary format %q", m.Format)
	}
	if !identifierPattern.MatchString(m.Name) || m.Name == "harnest" {
		return fmt.Errorf("invalid embedded pack name %q", m.Name)
	}
	if !identifierPattern.MatchString(m.Command) || m.Command == "harnest" {
		return fmt.Errorf("invalid embedded pack command %q", m.Command)
	}
	if strings.TrimSpace(m.Version) == "" || !sha256Pattern.MatchString(m.Digest) || !sha256Pattern.MatchString(m.AgentDigest) {
		return fmt.Errorf("invalid embedded pack version or digest")
	}
	return nil
}

// AgentDir returns the materialized original agent.
func (l *LoadedPack) AgentDir() string {
	return filepath.Join(l.Root, AgentDirectory)
}

// StudioDir returns the materialized Studio setup. The folder is missing when the pack has none.
func (l *LoadedPack) StudioDir() string {
	return filepath.Join(l.Root, StudioDirectory)
}

// GoApp returns the original's Go code as a finished program, or an empty path when it has none.
func (l *LoadedPack) GoApp() string {
	path := filepath.Join(l.Root, GoAppFile)
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return path
}

// OriginalIR returns the compiled original, which every agent made from it is compared with.
func (l *LoadedPack) OriginalIR() ([]byte, error) {
	return os.ReadFile(filepath.Join(l.Root, OriginalIRFile))
}
