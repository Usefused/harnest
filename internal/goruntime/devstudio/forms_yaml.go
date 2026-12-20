// Package devstudio implements comment- and order-preserving YAML form description
// and patching for config.yaml and mcp/*.yaml, delegating agent.py and mcp/*.py
// form operations to the host Python AST bridge.
package devstudio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// formWriteRequest models PUT /_harnest/authoring/form payloads.
type formWriteRequest struct {
	Path     string         `json:"path"`
	Revision string         `json:"revision"`
	Line     *int           `json:"line"`
	Fields   map[string]any `json:"fields"`
	Workflow map[string]any `json:"workflow"`
}

// configFormTarget identifies where a supported config.yaml form field lives in the YAML tree.
type configFormTarget struct {
	section string
	key     string
}

// supportedConfigFormFields maps accepted config.yaml form field names to their YAML section and key.
var supportedConfigFormFields = map[string]configFormTarget{
	"name":                             {section: "metadata", key: "name"},
	"metadata.name":                    {section: "metadata", key: "name"},
	"displayName":                      {section: "metadata", key: "displayName"},
	"metadata.displayName":             {section: "metadata", key: "displayName"},
	"model":                            {section: "environment", key: "OPENAI_MODEL"},
	"OPENAI_MODEL":                     {section: "environment", key: "OPENAI_MODEL"},
	"spec.environment.OPENAI_MODEL":    {section: "environment", key: "OPENAI_MODEL"},
	"api_base":                         {section: "environment", key: "OPENAI_BASE_URL"},
	"baseUrl":                          {section: "environment", key: "OPENAI_BASE_URL"},
	"OPENAI_BASE_URL":                  {section: "environment", key: "OPENAI_BASE_URL"},
	"spec.environment.OPENAI_BASE_URL": {section: "environment", key: "OPENAI_BASE_URL"},
}

// handleAuthoringFormGet serves GET /_harnest/authoring/form?path=<rel>&line=<n>.
func (s *Store) handleAuthoringFormGet(w http.ResponseWriter, r *http.Request) {
	// Require local loopback access before reading form metadata.
	if !requireLocal(w, r) {
		return
	}
	root, _, err := s.resolveWritableWorkspace(false)
	// Require Editable reload mode matching v0.5.1 writable(request).
	if err != nil {
		writeErr(w, err, http.StatusForbidden, errEditingDisabled)
		return
	}
	relPath, line, err := parseFormQueryParams(r)
	// Reject missing path or invalid line numbers with 422.
	if err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "Invalid form query parameters")
		return
	}
	payload, err := s.describeForm(r.Context(), root, relPath, line)
	// Surface 404 or 422 form inspection errors cleanly.
	if err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "This declaration needs source editing; reopen it if its lines changed")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// handleAuthoringFormPut serves PUT /_harnest/authoring/form with revision checking and comment-preserving YAML/AST edits.
func (s *Store) handleAuthoringFormPut(w http.ResponseWriter, r *http.Request) {
	// Require local loopback access before patching source forms.
	if !requireLocal(w, r) {
		return
	}
	root, _, err := s.resolveWritableWorkspace(false)
	// Require Editable reload mode matching v0.5.1 writable(request).
	if err != nil {
		s.auditAuthoring("configure", err)
		writeErr(w, err, http.StatusForbidden, errEditingDisabled)
		return
	}
	var body formWriteRequest
	// Reject malformed JSON or extra fields with 422.
	if err := decodeStrictJSON(r, &body); err != nil {
		s.auditAuthoring("configure", err)
		writeErr(w, err, http.StatusUnprocessableEntity, "Invalid configuration or workflow")
		return
	}
	saved, err := s.applyFormPatch(r.Context(), root, body)
	s.auditAuthoring("configure", err)
	// Surface 404, 409, or 422 errors cleanly.
	if err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "Invalid configuration or workflow")
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

// parseFormQueryParams extracts path and 1-based line (defaulting line to 1 for YAML files when omitted).
func parseFormQueryParams(r *http.Request) (string, int, error) {
	q := r.URL.Query()
	// Require path query parameter explicitly.
	if !q.Has("path") {
		return "", 0, newStatusError(http.StatusUnprocessableEntity, "Query parameter 'path' is required")
	}
	relPath := q.Get("path")
	rawLine := strings.TrimSpace(q.Get("line"))
	// Default omitted line to 1 on YAML files while requiring explicit line >= 1 for Python files.
	if rawLine == "" {
		if isYAMLPath(relPath) {
			return relPath, 1, nil
		}
		return "", 0, newStatusError(http.StatusUnprocessableEntity, "Query parameter 'line' is required")
	}
	line, err := strconv.Atoi(rawLine)
	// Enforce line >= 1 matching v0.5.1 Field(ge=1).
	if err != nil || line < 1 {
		return "", 0, newStatusError(http.StatusUnprocessableEntity, "Line must be an integer >= 1")
	}
	return relPath, line, nil
}

// isYAMLPath reports whether relPath has a .yaml or .yml file extension.
func isYAMLPath(relPath string) bool {
	ext := strings.ToLower(path.Ext(relPath))
	return ext == ".yaml" || ext == ".yml"
}

// describeForm reads relPath and returns its revision plus safe form kind, fields, and optional workflow.
func (s *Store) describeForm(ctx context.Context, root, relPath string, line int) (map[string]any, error) {
	doc, err := s.readAuthoringDocument(ctx, root, relPath, false)
	// Propagate 404 or 413 document read errors.
	if err != nil {
		return nil, err
	}
	// Reject non-existent files for form editing since a declaration must exist to be configured.
	if doc.Revision == "" {
		return nil, newStatusError(http.StatusNotFound, "Source file not available")
	}
	ext := strings.ToLower(path.Ext(relPath))
	var desc map[string]any
	// Dispatch Python files to the AST bridge and YAML files to the yaml.Node inspector.
	switch ext {
	case ".py":
		desc, err = s.pythonFormDescribe(ctx, doc.Text, line)
	case ".yaml", ".yml":
		desc, err = describeYAMLForm(relPath, doc.Text)
	default:
		return nil, newStatusError(http.StatusUnprocessableEntity, "Form editing is supported only for YAML and Python declarations")
	}
	// Propagate form parsing failures.
	if err != nil {
		return nil, err
	}
	return mergeDocumentAndForm(doc, desc), nil
}

// mergeDocumentAndForm merges authoringDoc metadata (path, text, revision) with form description fields.
func mergeDocumentAndForm(doc authoringDoc, desc map[string]any) map[string]any {
	out := map[string]any{
		"path":     doc.Path,
		"text":     doc.Text,
		"revision": doc.Revision,
	}
	for k, v := range desc {
		out[k] = v
	}
	return out
}

// applyFormPatch checks revision, patches the target YAML or Python declaration, and saves atomically.
func (s *Store) applyFormPatch(ctx context.Context, root string, body formWriteRequest) (authoringDoc, error) {
	line, err := resolveFormWriteLine(body.Path, body.Line)
	// Reject invalid line values (< 1) or missing line on Python files.
	if err != nil {
		return authoringDoc{}, err
	}
	// Enforce the v0.5.1 max_length=20 bound on form field maps.
	if len(body.Fields) > 20 {
		return authoringDoc{}, newStatusError(http.StatusUnprocessableEntity, "Too many form fields in one update")
	}
	doc, err := s.readAuthoringDocument(ctx, root, body.Path, false)
	// Propagate 404 or 413 document read errors.
	if err != nil {
		return authoringDoc{}, err
	}
	// Verify revision matches before running form transformation matching playground_builder.py:121-122.
	if doc.Revision != body.Revision {
		return authoringDoc{}, newStatusError(http.StatusConflict, "Source changed; reopen the editor before saving")
	}
	patched, err := s.patchFormSource(ctx, body.Path, doc.Text, line, body.Fields, body.Workflow)
	// Propagate 422 invalid field/workflow errors.
	if err != nil {
		return authoringDoc{}, err
	}
	return s.saveAuthoringDocument(ctx, root, body.Path, patched, body.Revision, false)
}

// resolveFormWriteLine validates body.Line, defaulting to 1 for YAML files when omitted.
func resolveFormWriteLine(relPath string, linePtr *int) (int, error) {
	// Default omitted line to 1 for YAML declarations.
	if linePtr == nil {
		if isYAMLPath(relPath) {
			return 1, nil
		}
		return 0, newStatusError(http.StatusUnprocessableEntity, "Field 'line' is required")
	}
	// Enforce line >= 1 matching v0.5.1 FormWrite.
	if *linePtr < 1 {
		return 0, newStatusError(http.StatusUnprocessableEntity, "Field 'line' must be >= 1")
	}
	return *linePtr, nil
}

// patchFormSource dispatches source-preserving form patching by file extension.
func (s *Store) patchFormSource(ctx context.Context, relPath, text string, line int, fields map[string]any, workflow map[string]any) (string, error) {
	// Ensure nil fields maps behave identically to empty maps.
	if fields == nil {
		fields = map[string]any{}
	}
	ext := strings.ToLower(path.Ext(relPath))
	// Route Python declarations to the AST bridge and YAML declarations to yaml.Node patching.
	switch ext {
	case ".py":
		return s.pythonFormPatch(ctx, text, line, fields, workflow)
	case ".yaml", ".yml":
		return patchYAMLForm(relPath, text, fields, workflow)
	default:
		return "", newStatusError(http.StatusUnprocessableEntity, "Form editing is supported only for YAML and Python declarations")
	}
}

// isSupportedFormYAMLPath reports whether relPath is root config.yaml or mcp/*.yaml.
func isSupportedFormYAMLPath(relPath string) (string, bool) {
	base := path.Base(relPath)
	dir := path.Dir(relPath)
	// Recognize MCP YAML server files in root or subagent mcp/ directories.
	if path.Base(dir) == "mcp" {
		return "mcp", true
	}
	// Recognize root config.yaml / config.yml agent configuration files.
	if (dir == "." || dir == "") && (base == "config.yaml" || base == "config.yml") {
		return "config", true
	}
	return "", false
}

// parseYAMLDocumentMapping decodes text into its root DocumentNode and top-level MappingNode.
func parseYAMLDocumentMapping(text string) (*yaml.Node, *yaml.Node, error) {
	// Validate syntax and unique keys first so malformed YAML fails cleanly with 422.
	if err := validateYAMLText(text); err != nil {
		return nil, nil, newStatusError(http.StatusUnprocessableEntity, fmt.Sprintf("Invalid YAML: %v", err))
	}
	var root yaml.Node
	// Decode into yaml.Node to retain HeadComment, LineComment, FootComment, Style, and key ordering.
	if err := yaml.Unmarshal([]byte(text), &root); err != nil || len(root.Content) == 0 {
		return nil, nil, newStatusError(http.StatusUnprocessableEntity, "YAML document must contain a mapping")
	}
	top := root.Content[0]
	// Require a top-level mapping node rather than a bare scalar or sequence.
	if top.Kind != yaml.MappingNode {
		return nil, nil, newStatusError(http.StatusUnprocessableEntity, "YAML document must contain a mapping")
	}
	return &root, top, nil
}

// encodeYAMLNode renders docNode back to UTF-8 YAML preserving comments, styles, key ordering, and indentation width.
func encodeYAMLNode(docNode *yaml.Node, originalText string) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(detectYAMLIndent(originalText))
	// Encode the modified yaml.Node AST directly.
	if err := enc.Encode(docNode); err != nil {
		return "", newStatusError(http.StatusUnprocessableEntity, fmt.Sprintf("Encode YAML: %v", err))
	}
	_ = enc.Close()
	return buf.String(), nil
}

// detectYAMLIndent inspects originalText for 4-space top-level child indentation, defaulting to 2 spaces.
func detectYAMLIndent(text string) int {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimLeft(line, " ")
		// Skip blank lines and pure comment lines when inferring indentation width.
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		spaces := len(line) - len(trimmed)
		// Respect 4-space YAML files when the first indented line uses 4 spaces.
		if spaces == 4 {
			return 4
		}
		// Stop once the first indented content line has been observed.
		if spaces > 0 {
			return 2
		}
	}
	return 2
}

// describeYAMLForm inspects config.yaml or mcp/<name>.yaml and returns its kind and literal fields.
func describeYAMLForm(relPath, text string) (map[string]any, error) {
	role, ok := isSupportedFormYAMLPath(relPath)
	// Reject YAML files without a form schema (such as data models or extension manifests).
	if !ok {
		return nil, newStatusError(http.StatusUnprocessableEntity, "This declaration needs source editing")
	}
	_, top, err := parseYAMLDocumentMapping(text)
	// Propagate YAML mapping errors.
	if err != nil {
		return nil, err
	}
	// Describe MCPClient YAML declarations when editing mcp/<name>.yaml.
	if role == "mcp" {
		return describeMCPYAML(top), nil
	}
	return describeConfigYAML(top), nil
}

// patchYAMLForm patches config.yaml or mcp/<name>.yaml while preserving comments, key ordering, and untouched lines.
func patchYAMLForm(relPath, text string, fields map[string]any, workflow map[string]any) (string, error) {
	role, ok := isSupportedFormYAMLPath(relPath)
	// Reject unsupported YAML files with 422.
	if !ok {
		return "", newStatusError(http.StatusUnprocessableEntity, "This declaration needs source editing")
	}
	docNode, top, err := parseYAMLDocumentMapping(text)
	// Propagate YAML mapping errors.
	if err != nil {
		return "", err
	}
	// Dispatch MCP YAML form edits.
	if role == "mcp" {
		if err := applyMCPYAMLPatch(top, fields, workflow); err != nil {
			return "", err
		}
		return encodeYAMLNode(docNode, text)
	}
	// Apply config.yaml metadata and model environment form updates.
	if err := applyConfigYAMLPatch(top, fields, workflow); err != nil {
		return "", err
	}
	return encodeYAMLNode(docNode, text)
}

// describeConfigYAML extracts public metadata and OPENAI_* environment defaults from config.yaml.
func describeConfigYAML(top *yaml.Node) map[string]any {
	fields := map[string]any{}
	meta := findChildMapping(top, "metadata")
	// Expose metadata.name when authored as a scalar string.
	if name, ok := lookupScalarString(meta, "name"); ok {
		fields["name"] = name
		fields["metadata.name"] = name
	}
	// Expose metadata.displayName under both dotted and short keys when present.
	if display, ok := lookupScalarString(meta, "displayName"); ok {
		fields["displayName"] = display
		fields["metadata.displayName"] = display
	}
	env := findChildMapping(findChildMapping(top, "spec"), "environment")
	// Expose spec.environment.OPENAI_MODEL when configured in config.yaml.
	if model, ok := lookupScalarString(env, "OPENAI_MODEL"); ok {
		fields["model"] = model
		fields["OPENAI_MODEL"] = model
		fields["spec.environment.OPENAI_MODEL"] = model
	}
	// Expose spec.environment.OPENAI_BASE_URL when configured in config.yaml.
	if baseURL, ok := lookupScalarString(env, "OPENAI_BASE_URL"); ok {
		fields["api_base"] = baseURL
		fields["OPENAI_BASE_URL"] = baseURL
		fields["spec.environment.OPENAI_BASE_URL"] = baseURL
	}
	return map[string]any{"kind": "Agent", "fields": fields}
}

// configPatchOp records one validated scalar mutation on config.yaml.
type configPatchOp struct {
	target configFormTarget
	value  string
}

// applyConfigYAMLPatch validates fields and updates metadata or spec.environment keys in config.yaml.
func applyConfigYAMLPatch(top *yaml.Node, fields map[string]any, workflow map[string]any) error {
	// Reject Graph workflow updates on config.yaml.
	if workflow != nil {
		return newStatusError(http.StatusUnprocessableEntity, "Dynamic workflow must be edited in source")
	}
	ops, err := validateConfigFormFields(fields)
	// Abort without mutating YAML nodes if any field key or value fails validation.
	if err != nil {
		return err
	}
	for _, op := range ops {
		applySingleConfigPatchOp(top, op)
	}
	return nil
}

// validateConfigFormFields type-checks incoming config.yaml form fields in deterministic key order.
func validateConfigFormFields(fields map[string]any) ([]configPatchOp, error) {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sortStringsSimple(keys)
	ops := make([]configPatchOp, 0, len(keys))
	for _, key := range keys {
		target, ok := supportedConfigFormFields[key]
		// Reject unsupported or secret config.yaml fields with 422.
		if !ok {
			return nil, newStatusError(http.StatusUnprocessableEntity, "Dynamic or unsupported fields must be edited in source")
		}
		strVal, isStr := fields[key].(string)
		// Require all config.yaml form fields to carry string values.
		if !isStr {
			return nil, newStatusError(http.StatusUnprocessableEntity, fmt.Sprintf("Field %q must be a string", key))
		}
		// Reject empty metadata.name values because config.schema.json requires a DNS label.
		if target.key == "name" && strings.TrimSpace(strVal) == "" {
			return nil, newStatusError(http.StatusUnprocessableEntity, "Field metadata.name must be non-empty")
		}
		ops = append(ops, configPatchOp{target: target, value: strVal})
	}
	return ops, nil
}

// sortStringsSimple orders a short slice of field keys lexicographically.
func sortStringsSimple(items []string) {
	for i := 0; i < len(items); i++ {
		for j := i + 1; j < len(items); j++ {
			// Swap out-of-order elements to maintain deterministic YAML insertion order.
			if items[j] < items[i] {
				items[i], items[j] = items[j], items[i]
			}
		}
	}
}

// applySingleConfigPatchOp applies one validated metadata or spec.environment mutation to config.yaml.
func applySingleConfigPatchOp(top *yaml.Node, op configPatchOp) {
	// Route metadata.name and metadata.displayName updates to top.metadata.
	if op.target.section == "metadata" {
		meta := ensureChildMapping(top, "metadata")
		// Remove optional displayName when cleared to "" so minLength: 1 schema invariant holds.
		if op.target.key == "displayName" && strings.TrimSpace(op.value) == "" {
			removeMappingKey(meta, "displayName")
			return
		}
		upsertScalarField(meta, op.target.key, op.value, "!!str")
		return
	}
	spec := ensureChildMapping(top, "spec")
	env := ensureChildMapping(spec, "environment")
	// Remove cleared optional environment keys when empty, or upsert non-empty values.
	if strings.TrimSpace(op.value) == "" {
		removeMappingKey(env, op.target.key)
		return
	}
	upsertScalarField(env, op.target.key, op.value, "!!str")
}

// describeMCPYAML extracts safe literal fields from an mcp/<name>.yaml mapping matching MCPClient form schema.
func describeMCPYAML(top *yaml.Node) map[string]any {
	fields := map[string]any{"tools": nil}
	// Expose allowTools under the v0.5.1 "tools" field key when present as a string sequence.
	if seq, ok := lookupSequenceStrings(top, "allowTools"); ok {
		fields["tools"] = seq
	}
	// Expose transport, prefix, and timeoutSeconds when present as literal scalars.
	if s, ok := lookupScalarString(top, "transport"); ok {
		fields["transport"] = s
	}
	// Expose optional tool-name prefix when present as a scalar string.
	if s, ok := lookupScalarString(top, "prefix"); ok {
		fields["prefix"] = s
	}
	// Expose optional integer request timeout when present.
	if n, ok := lookupScalarInt(top, "timeoutSeconds"); ok {
		fields["timeout_seconds"] = n
	}
	return map[string]any{"kind": "MCPClient", "fields": fields}
}

// applyMCPYAMLPatch updates allowTools, denyTools, transport, prefix, or timeoutSeconds on an MCP YAML mapping.
func applyMCPYAMLPatch(top *yaml.Node, fields map[string]any, workflow map[string]any) error {
	// MCPClient declarations never own graph workflows.
	if workflow != nil {
		return newStatusError(http.StatusUnprocessableEntity, "Dynamic workflow must be edited in source")
	}
	for key, rawVal := range fields {
		// Validate and apply each supported MCP field in place.
		if err := patchSingleMCPYAMLField(top, key, rawVal); err != nil {
			return err
		}
	}
	return nil
}

// patchSingleMCPYAMLField applies one field update onto an mcp/<name>.yaml MappingNode.
func patchSingleMCPYAMLField(top *yaml.Node, key string, rawVal any) error {
	// Map v0.5.1 "tools" and native "allowTools"/"denyTools" list fields.
	switch key {
	case "tools", "allowTools":
		return patchOptionalStringListField(top, "allowTools", rawVal)
	case "denyTools":
		return patchOptionalStringListField(top, "denyTools", rawVal)
	case "transport", "prefix":
		strVal, ok := rawVal.(string)
		// Reject non-string transport or prefix values.
		if !ok {
			return newStatusError(http.StatusUnprocessableEntity, fmt.Sprintf("Field %q must be a string", key))
		}
		upsertScalarField(top, key, strVal, "!!str")
		return nil
	case "timeout_seconds", "timeoutSeconds":
		intVal, ok := asIntValue(rawVal)
		// Reject non-integer or non-positive timeout values.
		if !ok || intVal <= 0 {
			return newStatusError(http.StatusUnprocessableEntity, "Field timeoutSeconds must be a positive integer")
		}
		upsertScalarField(top, "timeoutSeconds", strconv.Itoa(intVal), "!!int")
		return nil
	default:
		return newStatusError(http.StatusUnprocessableEntity, "Dynamic or unsupported fields must be edited in source")
	}
}

// patchOptionalStringListField updates or removes an optional string sequence (e.g. tools=null clears allowTools).
func patchOptionalStringListField(mapping *yaml.Node, yamlKey string, rawVal any) error {
	// Removing allowTools when nil restores unrestricted tool discovery.
	if rawVal == nil {
		removeMappingKey(mapping, yamlKey)
		return nil
	}
	items, ok := toStringSlice(rawVal)
	// Reject non-string array elements.
	if !ok {
		return newStatusError(http.StatusUnprocessableEntity, fmt.Sprintf("Field %q must be a list of strings", yamlKey))
	}
	upsertSequenceField(mapping, yamlKey, items)
	return nil
}

// findChildMapping returns mapping[key] when present and structured as a yaml.MappingNode.
func findChildMapping(mapping *yaml.Node, key string) *yaml.Node {
	node := findMappingValue(mapping, key)
	// Return nil whenever the key is absent or holds a scalar/sequence.
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	return node
}

// findMappingIndex returns the Content index of key in a yaml.MappingNode, or -1 when absent.
func findMappingIndex(mapping *yaml.Node, key string) int {
	// Return -1 safely on nil or non-mapping nodes.
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return -1
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		// Match exact scalar key text.
		if mapping.Content[i].Value == key {
			return i
		}
	}
	return -1
}

// findMappingValue returns the value *yaml.Node for key in mapping, or nil when absent.
func findMappingValue(mapping *yaml.Node, key string) *yaml.Node {
	idx := findMappingIndex(mapping, key)
	// Return nil when key does not exist in mapping.
	if idx < 0 {
		return nil
	}
	return mapping.Content[idx+1]
}

// lookupScalarString reads key from mapping when its value is a non-null YAML scalar.
func lookupScalarString(mapping *yaml.Node, key string) (string, bool) {
	val := findMappingValue(mapping, key)
	// Ignore missing, non-scalar, or explicit null nodes.
	if val == nil || val.Kind != yaml.ScalarNode || val.Tag == "!!null" {
		return "", false
	}
	return val.Value, true
}

// lookupScalarInt reads an integer scalar field from mapping.
func lookupScalarInt(mapping *yaml.Node, key string) (int, bool) {
	raw, ok := lookupScalarString(mapping, key)
	// Abort if key is absent or non-scalar.
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	return n, err == nil
}

// lookupSequenceStrings reads a YAML sequence of scalar strings from mapping[key].
func lookupSequenceStrings(mapping *yaml.Node, key string) ([]string, bool) {
	val := findMappingValue(mapping, key)
	// Accept only SequenceNode values so mappings are never misread as string lists.
	if val == nil || val.Kind != yaml.SequenceNode {
		return nil, false
	}
	out := make([]string, 0, len(val.Content))
	for _, item := range val.Content {
		// Require every sequence element to be a scalar string.
		if item.Kind != yaml.ScalarNode || item.Tag == "!!null" {
			return nil, false
		}
		out = append(out, item.Value)
	}
	return out, true
}

// upsertScalarField updates mapping[key] in place (preserving comments and quote styles) or appends it.
func upsertScalarField(mapping *yaml.Node, key, value, tag string) {
	idx := findMappingIndex(mapping, key)
	// Update existing value node in place so key ordering and surrounding comments remain untouched.
	if idx >= 0 {
		oldVal := mapping.Content[idx+1]
		newVal := &yaml.Node{
			Kind:        yaml.ScalarNode,
			Tag:         tag,
			Value:       value,
			HeadComment: oldVal.HeadComment,
			LineComment: oldVal.LineComment,
			FootComment: oldVal.FootComment,
		}
		// Preserve authored quote/literal style when replacing a scalar with another scalar.
		if oldVal.Kind == yaml.ScalarNode && !strings.Contains(value, "\n") {
			newVal.Style = oldVal.Style
		}
		mapping.Content[idx+1] = newVal
		return
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	valNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value}
	mapping.Content = append(mapping.Content, keyNode, valNode)
}

// upsertSequenceField updates mapping[key] with a string sequence (preserving comments and flow/block style) or appends it.
func upsertSequenceField(mapping *yaml.Node, key string, items []string) {
	elems := make([]*yaml.Node, 0, len(items))
	for _, item := range items {
		elems = append(elems, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: item})
	}
	idx := findMappingIndex(mapping, key)
	// Replace existing sequence content in place while retaining comments and flow style (e.g. [a, b]).
	if idx >= 0 {
		oldVal := mapping.Content[idx+1]
		seqNode := &yaml.Node{
			Kind:        yaml.SequenceNode,
			Tag:         "!!seq",
			Content:     elems,
			HeadComment: oldVal.HeadComment,
			LineComment: oldVal.LineComment,
			FootComment: oldVal.FootComment,
		}
		// Keep flow-style [a, b] formatting when the original node used FlowStyle or when rendering an empty slice [].
		if (oldVal.Kind == yaml.SequenceNode && oldVal.Style == yaml.FlowStyle) || len(elems) == 0 {
			seqNode.Style = yaml.FlowStyle
		}
		mapping.Content[idx+1] = seqNode
		return
	}
	seqStyle := yaml.Style(0)
	// Format newly inserted empty slices compactly as [].
	if len(elems) == 0 {
		seqStyle = yaml.FlowStyle
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	seqNode := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: seqStyle, Content: elems}
	mapping.Content = append(mapping.Content, keyNode, seqNode)
}

// ensureChildMapping returns an existing MappingNode at mapping[key] or appends a new empty MappingNode.
func ensureChildMapping(mapping *yaml.Node, key string) *yaml.Node {
	existing := findMappingValue(mapping, key)
	// Reuse existing child mapping when already present.
	if existing != nil && existing.Kind == yaml.MappingNode {
		return existing
	}
	child := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	idx := findMappingIndex(mapping, key)
	// Replace non-mapping placeholder in place if key existed with null/scalar value.
	if idx >= 0 {
		mapping.Content[idx+1] = child
		return child
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	mapping.Content = append(mapping.Content, keyNode, child)
	return child
}

// removeMappingKey deletes key and its value node from mapping when present.
func removeMappingKey(mapping *yaml.Node, key string) {
	idx := findMappingIndex(mapping, key)
	// Nothing to remove when key is absent.
	if idx < 0 {
		return
	}
	mapping.Content = append(mapping.Content[:idx], mapping.Content[idx+2:]...)
}

// toStringSlice converts a []string or JSON-decoded []any of strings into a []string.
func toStringSlice(raw any) ([]string, bool) {
	// Handle native []string values directly.
	if typed, ok := raw.([]string); ok {
		return append([]string{}, typed...), true
	}
	arr, ok := raw.([]any)
	// Reject non-array JSON values.
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, elem := range arr {
		s, isStr := elem.(string)
		// Reject mixed-type arrays containing numbers, booleans, or objects.
		if !isStr {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// asIntValue extracts an integer from JSON float64, json.Number, or int without accepting fractional floats.
func asIntValue(raw any) (int, bool) {
	// Dispatch numeric representations produced by encoding/json or Go callers.
	switch v := raw.(type) {
	case int:
		return v, true
	case float64:
		n := int(v)
		return n, float64(n) == v
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	default:
		return 0, false
	}
}
