// Keeps deleted capabilities in the project's .harnest folder, so they can be restored after a restart.
package studio

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var identityPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// deletedCapability is the record next to the files it describes.
type deletedCapability struct {
	Identity  string   `json:"identity"`
	Path      string   `json:"path"`
	DeletedAt string   `json:"deleted_at"`
	Files     []string `json:"files"`
}

// deletedFolder returns the recovery folder of a project. A linked one could lead outside the project.
func deletedFolder(root string) (string, error) {
	return safeJoin(root, ".harnest/studio-deleted")
}

// archiveCapability writes the record first, so an interrupted deletion never loses files.
func archiveCapability(root string, plan deletionPlan) (deletedCapability, error) {
	folder, err := deletedFolder(root)
	if err != nil {
		return deletedCapability{}, err
	}
	source, err := projectPath(root, plan.Path)
	if err != nil {
		return deletedCapability{}, err
	}
	identity, err := randomHex(16)
	if err != nil {
		return deletedCapability{}, err
	}
	item := deletedCapability{Identity: identity, Path: plan.Path, DeletedAt: time.Now().UTC().Format(time.RFC3339), Files: plan.Files}
	entry := filepath.Join(folder, identity)
	raw, err := json.Marshal(item)
	if err != nil {
		return deletedCapability{}, err
	}
	if err := os.MkdirAll(entry, 0o700); err != nil {
		return deletedCapability{}, err
	}
	err = errorsFirst(writeAtomicFile(filepath.Join(entry, "metadata.json"), raw, 0o600))
	if err == nil {
		err = os.Rename(source, filepath.Join(entry, "source"))
	}
	if err != nil {
		_ = os.RemoveAll(entry)
		return deletedCapability{}, err
	}
	return item, nil
}

// listDeleted returns what can still be restored, newest first.
func (s *Server) listDeleted(r *http.Request) (any, error) {
	root, err := s.resolveProjectDir(r.URL.Query().Get("project"))
	if err != nil {
		return nil, err
	}
	folder, err := deletedFolder(root)
	if err != nil {
		return nil, err
	}
	items := []deletedCapability{}
	entries, _ := os.ReadDir(folder)
	for _, entry := range entries {
		// An entry without files was restored, or its deletion never finished.
		if item, err := readDeleted(folder, entry.Name()); err == nil {
			items = append(items, item)
		}
	}
	slices.SortFunc(items, func(a, b deletedCapability) int { return strings.Compare(b.DeletedAt, a.DeletedAt) })
	return map[string]any{"items": items}, nil
}

// readDeleted loads one record and makes sure its files are still there.
func readDeleted(folder, identity string) (deletedCapability, error) {
	missing := notFound("This capability can no longer be restored.")
	if !identityPattern.MatchString(identity) {
		return deletedCapability{}, missing
	}
	raw, err := os.ReadFile(filepath.Join(folder, identity, "metadata.json"))
	if err != nil {
		return deletedCapability{}, missing
	}
	if _, err := os.Lstat(filepath.Join(folder, identity, "source")); err != nil {
		return deletedCapability{}, missing
	}
	var item deletedCapability
	if json.Unmarshal(raw, &item) != nil || item.Path == "" {
		return deletedCapability{}, missing
	}
	item.Identity = identity
	return item, nil
}

type restoreRequest struct {
	Project  string `json:"project"`
	Identity string `json:"identity"`
}

// restoreCapability puts the files back where they were, unless something new is there.
func (s *Server) restoreCapability(_ *http.Request, body restoreRequest) (any, error) {
	root, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return nil, err
	}
	if err := s.jobs.ensureStopped(body.Project); err != nil {
		return nil, err
	}
	folder, err := deletedFolder(root)
	if err != nil {
		return nil, err
	}
	item, err := readDeleted(folder, body.Identity)
	if err != nil {
		return nil, err
	}
	target, err := projectPath(root, item.Path)
	if err != nil {
		return nil, err
	}
	if err := renameExclusive(filepath.Join(folder, item.Identity, "source"), target); err != nil {
		return nil, err
	}
	_ = os.RemoveAll(filepath.Join(folder, item.Identity))
	return item, nil
}
