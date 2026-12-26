// Package packengine applies declarative file and YAML operations transactionally with digest-based ownership.
package packengine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

type stagedFile struct {
	existed bool
	orig    []byte
	data    []byte
	deleted bool
	dirty   bool
}

type applyState struct {
	projectDir  string
	packName    string
	packVersion string
	schemaVer   int
	options     map[string]string
	lock        *LockFile
	files       map[string]*stagedFile
	plan        *ProjectPlan
}

// ApplyOperations executes ops against projectDir under lock ownership checks and commits atomically unless dryRun.
func ApplyOperations(
	projectDir, packName, packVersion string,
	schemaVersion int,
	options map[string]string,
	ops []Operation,
	dryRun bool,
) (*ProjectPlan, error) {
	lock, err := ReadLock(projectDir)
	if err != nil {
		return nil, err
	}
	st := &applyState{
		projectDir:  projectDir,
		packName:    packName,
		packVersion: packVersion,
		schemaVer:   schemaVersion,
		options:     options,
		lock:        lock,
		files:       map[string]*stagedFile{},
		plan:        &ProjectPlan{},
	}
	for _, op := range ops {
		if err := st.applyOne(op); err != nil {
			return nil, err
		}
	}
	st.lock.Packs[packName] = PackLockEntry{
		Version:       packVersion,
		SchemaVersion: schemaVersion,
		Options:       options,
	}
	// Skip all filesystem mutations during dry-run previews.
	if dryRun {
		return st.plan, nil
	}
	if err := st.commit(); err != nil {
		return nil, err
	}
	return st.plan, nil
}

// applyOne validates path containment and dispatches one Operation kind.
func (st *applyState) applyOne(op Operation) error {
	rel, err := safeRelProjectPath(op.Path)
	if err != nil {
		return err
	}
	// Never let pack hooks mutate the ownership lockfile directly.
	if rel == LockFilename {
		return fmt.Errorf("pack operation cannot modify %s directly", LockFilename)
	}
	policy := string(op.Policy)
	if policy == "" {
		policy = "if_missing"
	}
	switch op.Kind {
	case "write_text":
		return st.applyWriteText(rel, op.Content, policy)
	case "delete":
		return st.applyDelete(rel)
	case "yaml_set":
		return st.applyYAMLSet(rel, op.Key, op.Value, policy)
	case "yaml_rename_key":
		return st.applyYAMLRename(rel, op.Key, op.Destination, policy)
	default:
		return fmt.Errorf("unsupported pack operation kind %q", op.Kind)
	}
}

// loadStaged reads rel into the in-memory staging map once so chained operations compose cleanly.
func (st *applyState) loadStaged(rel string) (*stagedFile, error) {
	if sf, ok := st.files[rel]; ok {
		return sf, nil
	}
	full := filepath.Join(st.projectDir, filepath.FromSlash(rel))
	if err := rejectSymlinkEscape(st.projectDir, full); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(full)
	if errors.Is(err, os.ErrNotExist) {
		sf := &stagedFile{}
		st.files[rel] = sf
		return sf, nil
	}
	if err != nil {
		return nil, err
	}
	sf := &stagedFile{existed: true, orig: append([]byte(nil), data...), data: data}
	st.files[rel] = sf
	return sf, nil
}

// applyWriteText handles if_missing and digest-verified managed writes.
func (st *applyState) applyWriteText(rel, content, policy string) error {
	sf, err := st.loadStaged(rel)
	if err != nil {
		return err
	}
	next := []byte(content)
	exists := sf.existed && !sf.deleted
	if !exists {
		sf.data, sf.deleted, sf.dirty = next, false, true
		st.lock.Files[rel] = Claim{Owner: st.packName, SHA256: SHA256Hex(next)}
		st.plan.Changes = append(st.plan.Changes, ProjectChange{Kind: "CREATE", Path: rel, Owner: st.packName})
		return nil
	}
	if policy != "managed" {
		st.plan.Notes = append(st.plan.Notes, fmt.Sprintf("kept existing %s (if_missing)", rel))
		return nil
	}
	return st.updateManagedFile(sf, rel, next)
}

// updateManagedFile overwrites rel only when this pack owns it and its digest still matches.
func (st *applyState) updateManagedFile(sf *stagedFile, rel string, next []byte) error {
	curHash := SHA256Hex(sf.data)
	claim, owned := st.lock.Files[rel]
	// Refuse overwriting user-modified or foreign-owned files so upgrades never clobber edits.
	if !owned || claim.Owner != st.packName || claim.SHA256 != curHash {
		st.plan.Reviews = append(st.plan.Reviews, fmt.Sprintf("skipped %s: modified or not owned by pack %s", rel, st.packName))
		return nil
	}
	if curHash == SHA256Hex(next) {
		return nil
	}
	sf.data, sf.deleted, sf.dirty = next, false, true
	st.lock.Files[rel] = Claim{Owner: st.packName, SHA256: SHA256Hex(next)}
	st.plan.Changes = append(st.plan.Changes, ProjectChange{Kind: "UPDATE", Path: rel, Owner: st.packName})
	return nil
}

// applyDelete deletes rel only when owned by this pack with an unmodified digest.
func (st *applyState) applyDelete(rel string) error {
	sf, err := st.loadStaged(rel)
	if err != nil {
		return err
	}
	if !sf.existed || sf.deleted {
		return nil
	}
	claim, owned := st.lock.Files[rel]
	// Protect user-edited or unowned files from accidental pack deletion.
	if !owned || claim.Owner != st.packName || claim.SHA256 != SHA256Hex(sf.data) {
		st.plan.Reviews = append(st.plan.Reviews, fmt.Sprintf("skipped delete %s: modified or not owned by pack %s", rel, st.packName))
		return nil
	}
	sf.deleted, sf.dirty = true, true
	delete(st.lock.Files, rel)
	st.plan.Changes = append(st.plan.Changes, ProjectChange{Kind: "DELETE", Path: rel, Owner: st.packName})
	return nil
}

// applyYAMLSet sets a nested YAML mapping key respecting if_missing and managed ownership claims.
func (st *applyState) applyYAMLSet(rel string, key []string, value any, policy string) error {
	if len(key) == 0 {
		return fmt.Errorf("yaml_set requires a non-empty key path for %s", rel)
	}
	sf, root, err := st.loadYAMLDoc(rel)
	if err != nil {
		return err
	}
	valNode, err := encodeYAMLValue(value)
	if err != nil {
		return err
	}
	existing := findYAMLKeyNode(root.Content[0], key)
	ck := yamlClaimKey(rel, key)
	if existing != nil && !st.canModifyYAMLKey(ck, existing, policy, rel, key) {
		return nil
	}
	setYAMLKeyNode(root.Content[0], key, valNode)
	return st.saveYAMLDoc(sf, rel, root, ck, valNode, !sf.existed || sf.deleted)
}

// applyYAMLRename moves a YAML key from source to destination while preserving its value and transferring ownership.
func (st *applyState) applyYAMLRename(rel string, source, dest []string, policy string) error {
	if len(source) == 0 || len(dest) == 0 {
		return fmt.Errorf("yaml_rename_key requires source and destination keys for %s", rel)
	}
	sf, root, err := st.loadYAMLDoc(rel)
	if err != nil || !sf.existed || sf.deleted {
		return err
	}
	srcNode := findYAMLKeyNode(root.Content[0], source)
	if srcNode == nil {
		return nil
	}
	if findYAMLKeyNode(root.Content[0], dest) != nil {
		st.plan.Notes = append(st.plan.Notes, fmt.Sprintf("kept existing %s#%s (rename target exists)", rel, strings.Join(dest, ".")))
		return nil
	}
	_ = policy
	deleteYAMLKeyNode(root.Content[0], source)
	setYAMLKeyNode(root.Content[0], dest, srcNode)
	delete(st.lock.YAMLKeys, yamlClaimKey(rel, source))
	return st.saveYAMLDoc(sf, rel, root, yamlClaimKey(rel, dest), srcNode, false)
}

// canModifyYAMLKey checks if_missing and managed ownership digest rules before updating an existing YAML key.
func (st *applyState) canModifyYAMLKey(ck string, existing *yaml.Node, policy, rel string, key []string) bool {
	if policy != "managed" {
		st.plan.Notes = append(st.plan.Notes, fmt.Sprintf("kept existing %s#%s (if_missing)", rel, strings.Join(key, ".")))
		return false
	}
	claim, owned := st.lock.YAMLKeys[ck]
	if !owned || claim.Owner != st.packName || claim.SHA256 != yamlValueDigest(existing) {
		st.plan.Reviews = append(st.plan.Reviews, fmt.Sprintf("skipped %s#%s: modified or not owned by pack %s", rel, strings.Join(key, "."), st.packName))
		return false
	}
	return true
}

// loadYAMLDoc parses rel into a root DocumentNode containing a MappingNode.
func (st *applyState) loadYAMLDoc(rel string) (*stagedFile, *yaml.Node, error) {
	sf, err := st.loadStaged(rel)
	if err != nil {
		return nil, nil, err
	}
	var root yaml.Node
	if sf.existed && !sf.deleted && len(strings.TrimSpace(string(sf.data))) > 0 {
		if err := yaml.Unmarshal(sf.data, &root); err != nil {
			return nil, nil, fmt.Errorf("parse YAML %s: %w", rel, err)
		}
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		root = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	if root.Content[0].Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("%s root must be a YAML mapping", rel)
	}
	return sf, &root, nil
}

// saveYAMLDoc marshals root back into sf, records the YAML claim digest, and logs a ProjectChange.
func (st *applyState) saveYAMLDoc(sf *stagedFile, rel string, root *yaml.Node, ck string, valNode *yaml.Node, isCreate bool) error {
	out, err := yaml.Marshal(root)
	if err != nil {
		return err
	}
	sf.data, sf.deleted, sf.dirty = out, false, true
	st.lock.YAMLKeys[ck] = Claim{Owner: st.packName, SHA256: yamlValueDigest(valNode)}
	kind := "UPDATE"
	if isCreate {
		kind = "CREATE"
	}
	st.plan.Changes = append(st.plan.Changes, ProjectChange{Kind: kind, Path: rel, Owner: st.packName})
	return nil
}

// encodeYAMLValue converts an arbitrary Go value decoded from JSON into a yaml.Node.
func encodeYAMLValue(value any) (*yaml.Node, error) {
	raw, err := yaml.Marshal(value)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}, nil
	}
	return doc.Content[0], nil
}

// findYAMLKeyNode navigates mapping nodes along key and returns the value node or nil if absent.
func findYAMLKeyNode(mapping *yaml.Node, key []string) *yaml.Node {
	cur := mapping
	for i, seg := range key {
		if cur == nil || cur.Kind != yaml.MappingNode {
			return nil
		}
		val := lookupMappingValue(cur, seg)
		if val == nil || i == len(key)-1 {
			return val
		}
		cur = val
	}
	return nil
}

// lookupMappingValue finds the value node associated with scalar key seg inside mapping.
func lookupMappingValue(mapping *yaml.Node, seg string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == seg {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// setYAMLKeyNode creates intermediate mappings as needed and sets the leaf key to val.
func setYAMLKeyNode(mapping *yaml.Node, key []string, val *yaml.Node) {
	cur := mapping
	for i := 0; i < len(key)-1; i++ {
		next := lookupMappingValue(cur, key[i])
		if next == nil || next.Kind != yaml.MappingNode {
			next = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			replaceOrAppendMapping(cur, key[i], next)
		}
		cur = next
	}
	replaceOrAppendMapping(cur, key[len(key)-1], val)
}

// replaceOrAppendMapping replaces an existing key's value node or appends a new pair.
func replaceOrAppendMapping(mapping *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content[i+1] = val
			return
		}
	}
	mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, val)
}

// deleteYAMLKeyNode removes the leaf key from its parent mapping when present.
func deleteYAMLKeyNode(mapping *yaml.Node, key []string) {
	cur := mapping
	for i := 0; i < len(key)-1; i++ {
		cur = lookupMappingValue(cur, key[i])
		if cur == nil || cur.Kind != yaml.MappingNode {
			return
		}
	}
	target := key[len(key)-1]
	for i := 0; i+1 < len(cur.Content); i += 2 {
		if cur.Content[i].Value == target {
			cur.Content = append(cur.Content[:i], cur.Content[i+2:]...)
			return
		}
	}
}

// commit writes all staged file changes and harnest-packs.lock, restoring backups on error.
func (st *applyState) commit() error {
	lockBytes, err := MarshalLock(st.lock)
	if err != nil {
		return err
	}
	var written []string
	backups := map[string][]byte{}
	for rel, sf := range st.files {
		if !sf.dirty {
			continue
		}
		target, err := st.commitSingleFile(rel, sf, backups)
		if err != nil {
			rollbackWritten(written, backups)
			return err
		}
		written = append(written, target)
	}
	if err := os.WriteFile(filepath.Join(st.projectDir, LockFilename), lockBytes, 0o644); err != nil {
		rollbackWritten(written, backups)
		return err
	}
	return nil
}

// commitSingleFile writes or deletes one dirty staged file and records its original bytes for rollback.
func (st *applyState) commitSingleFile(rel string, sf *stagedFile, backups map[string][]byte) (string, error) {
	target := filepath.Join(st.projectDir, filepath.FromSlash(rel))
	if sf.existed {
		backups[target] = sf.orig
	}
	if sf.deleted {
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return target, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	return target, os.WriteFile(target, sf.data, 0o644)
}

// rollbackWritten restores backups or removes newly created files after a failed commit step.
func rollbackWritten(written []string, backups map[string][]byte) {
	for _, p := range written {
		if orig, had := backups[p]; had {
			_ = os.WriteFile(p, orig, 0o644)
		} else {
			_ = os.Remove(p)
		}
	}
}

// safeRelProjectPath cleans a pack operation path and rejects absolute or parent-escaping paths.
func safeRelProjectPath(raw string) (string, error) {
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(raw))))
	if clean == "" || clean == "." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "..") || strings.Contains(clean, "/../") {
		return "", fmt.Errorf("pack operation path %q escapes project directory", raw)
	}
	return clean, nil
}

// rejectSymlinkEscape refuses writing through symlinks pointing outside projectDir.
func rejectSymlinkEscape(projectDir, full string) error {
	info, err := os.Lstat(full)
	if err != nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	absRoot, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("path %q escapes project directory via symlink", full)
	}
	return nil
}
