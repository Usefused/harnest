// Records in harnest-studio.lock what Studio installed from company packs, and protects local edits of those files.
package studio

import (
	"slices"

	"gopkg.in/yaml.v3"
)

const (
	installLockFile    = "harnest-studio.lock"
	installLockVersion = "harnest.dev/studio-lock/v1"
)

// installLock is only a record. The agent builds and runs without the packs it names.
type installLock struct {
	APIVersion string                       `yaml:"apiVersion"`
	Resources  map[string]installedResource `yaml:"resources"`
}

// installedResource is the pack version of a resource and the digest of each file it brought.
type installedResource struct {
	Version string            `yaml:"version"`
	Files   map[string]string `yaml:"files,omitempty"`
}

// readInstallLock returns an empty record for an agent without installed resources.
func readInstallLock(root string) (installLock, error) {
	lock := installLock{APIVersion: installLockVersion, Resources: map[string]installedResource{}}
	document, err := readSource(root, installLockFile)
	if err != nil || document.Text == "" {
		return lock, err
	}
	// Starting again would forget which files were installed and overwrite local edits.
	if yaml.Unmarshal([]byte(document.Text), &lock) != nil || lock.APIVersion != installLockVersion || lock.Resources == nil {
		return lock, conflict("%s is damaged. Restore it from version control, or delete it.", installLockFile)
	}
	return lock, nil
}

// recordInstallation adds the lock to the reviewed files. It uses the final text, because a profile can change a file
// that another resource brings.
func (s *Server) recordInstallation(root string, selected []packResource, files []proposedFile) ([]proposedFile, error) {
	lock, err := readInstallLock(root)
	if err != nil {
		return nil, err
	}
	for _, resource := range selected {
		if resource.Kind == "builder-skill" {
			continue
		}
		pack, _, _ := s.findPackResource(resource.ID)
		entry := installedResource{Version: pack.Version, Files: map[string]string{}}
		for destination := range resource.Files {
			index := slices.IndexFunc(files, func(file proposedFile) bool { return file.Path == destination })
			// The settings are merged into the agent's own config.yaml, which its team goes on to edit.
			if index < 0 || destination == agentConfigFile {
				continue
			}
			if err := checkLocalEdits(files[index], lock.Resources[resource.ID].Files[destination]); err != nil {
				return nil, err
			}
			entry.Files[destination] = sha256Hex([]byte(files[index].Text))
		}
		lock.Resources[resource.ID] = entry
	}
	raw, err := yaml.Marshal(lock)
	if err != nil {
		return nil, err
	}
	return stageChange(root, files, installLockFile, string(raw))
}

// checkLocalEdits refuses to replace a file that someone changed since its installation.
func checkLocalEdits(file proposedFile, installed string) error {
	if installed == "" || file.Revision == "" || file.Revision == installed || file.Before == file.Text {
		return nil
	}
	return conflict("You changed %s after you installed it. Copy the parts you need from the new version yourself, or delete the file and install it again.", file.Path)
}
