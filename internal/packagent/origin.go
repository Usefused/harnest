// Records which pack an agent was made from, in the only file that ties the two together.
package packagent

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

const (
	// LockFile sits in the root of an agent that was made from a pack.
	LockFile = "harnest-pack.lock"

	lockAPIVersion = "harnest.dev/pack-lock/v1"
)

// Origin identifies the exact original agent and the company CLI that contains it.
type Origin struct {
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
	Command string `yaml:"command"`
	Digest  string `yaml:"digest"`
}

type lockDocument struct {
	APIVersion string `yaml:"apiVersion"`
	Pack       Origin `yaml:"pack"`
}

// Label names the pack in messages.
func (o Origin) Label() string {
	return o.Name + " " + o.Version
}

// ReadOrigin returns the pack that an agent was made from, or nil for an ordinary agent.
func ReadOrigin(project string) (*Origin, error) {
	path := filepath.Join(project, LockFile)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var document lockDocument
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	// Treating a damaged lock as an ordinary agent would hide where the agent came from.
	if document.APIVersion != lockAPIVersion || document.Pack.Name == "" || document.Pack.Digest == "" {
		return nil, fmt.Errorf("%s is damaged; restore it from version control", path)
	}
	return &document.Pack, nil
}

// Encode returns the content of the lock file.
func (o Origin) Encode() (string, error) {
	data, err := yaml.Marshal(lockDocument{APIVersion: lockAPIVersion, Pack: o})
	return string(data), err
}

// WriteOrigin replaces the lock file of an agent.
func WriteOrigin(project string, origin Origin) error {
	content, err := origin.Encode()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(project, LockFile), []byte(content), 0o644)
}
