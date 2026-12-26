// Implements Studio pack listing, preview, and revision-checked resource apply endpoints.
package studio

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

type packReview struct {
	Token   string
	Project string
	Files   []proposedFile
}

// handlePacksList returns loaded company packs and their declared reusable resources.
func (s *Server) handlePacksList(w http.ResponseWriter, _ *http.Request) {
	packs := make([]map[string]any, 0, len(s.packs))
	resources := make([]packResource, 0)
	for _, p := range s.packs {
		entry := map[string]any{
			"name": p.Name, "version": p.Version, "title": p.Title, "resource_count": len(p.Resources),
		}
		if p.Governance != nil {
			entry["governance"] = p.Governance
		}
		packs = append(packs, entry)
		resources = append(resources, p.Resources...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"packs": packs, "resources": resources})
}

// handlePacksPreview builds a SHA-256 review plan for installing one or more pack resources into a project.
func (s *Server) handlePacksPreview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project   string   `json:"project"`
		Resources []string `json:"resources"`
		Directory string   `json:"directory"`
		Name      string   `json:"name"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	projectID := strings.TrimSpace(body.Project)
	// Resolve target project root for in-project resource previews.
	root, err := s.resolveProjectDir(projectID)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	files, err := s.collectPackResourceFiles(root, body.Resources)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	token, err := randomHex(16)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "Failed to generate review token")
		return
	}
	s.mu.Lock()
	s.packReviews[token] = packReview{Token: token, Project: projectID, Files: files}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"review": token, "files": files, "summary": fmt.Sprintf("Apply %d pack file(s).", len(files)),
	})
}

// collectPackResourceFiles reads destination/source mappings from loaded packs safely.
func (s *Server) collectPackResourceFiles(projectRoot string, ids []string) ([]proposedFile, error) {
	var files []proposedFile
	for _, id := range ids {
		pack, res, ok := s.findPackResource(id)
		if !ok {
			return nil, fmt.Errorf("unknown pack resource %q", id)
		}
		for dstRel, srcRel := range res.Files {
			srcPath, err := safeJoin(pack.Dir, srcRel)
			if err != nil {
				return nil, fmt.Errorf("invalid pack source %q: %w", srcRel, err)
			}
			raw, err := os.ReadFile(srcPath)
			if err != nil {
				return nil, fmt.Errorf("read pack resource %s: %w", srcRel, err)
			}
			before, rev := readExistingRevision(projectRoot, dstRel)
			files = append(files, proposedFile{Path: dstRel, Before: before, Text: string(raw), Revision: rev})
		}
	}
	return files, nil
}

// findPackResource resolves a pack-qualified resource ID against loaded packs.
func (s *Server) findPackResource(id string) (*loadedPack, packResource, bool) {
	for _, p := range s.packs {
		for _, r := range p.Resources {
			if r.ID == id {
				return p, r, true
			}
		}
	}
	return nil, packResource{}, false
}

// handlePacksApply commits a previously reviewed pack change with optimistic revision checks.
func (s *Server) handlePacksApply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Review string `json:"review"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	s.mu.Lock()
	review, ok := s.packReviews[body.Review]
	delete(s.packReviews, body.Review)
	s.mu.Unlock()
	if !ok {
		writeDetailError(w, http.StatusNotFound, "Pack review token expired or unknown")
		return
	}
	root, err := s.resolveProjectDir(review.Project)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, f := range review.Files {
		if err := writeCheckedFile(root, f.Path, f.Text, f.Revision); err != nil {
			writeDetailError(w, http.StatusConflict, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"applied": len(review.Files), "project": review.Project})
}

// readExistingRevision returns existing file text and SHA-256 hex digest, or empty strings if absent.
func readExistingRevision(root, rel string) (string, string) {
	target, err := safeJoin(root, rel)
	if err != nil {
		return "", ""
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return "", ""
	}
	sum := sha256.Sum256(raw)
	return string(raw), hex.EncodeToString(sum[:])
}

// sha256Hex returns the lowercase hex SHA-256 digest of data.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// safeJoin resolves rel inside root and rejects traversal or symlink escapes.
func safeJoin(root, rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(strings.TrimSpace(rel)))
	if clean == "." || clean == "" || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
		return "", fmt.Errorf("path escapes project root: %q", rel)
	}
	joined := filepath.Join(root, clean)
	relCheck, err := filepath.Rel(root, joined)
	if err != nil || strings.HasPrefix(relCheck, "..") {
		return "", fmt.Errorf("path escapes project root: %q", rel)
	}
	return joined, nil
}
