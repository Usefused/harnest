// Package devstudio implements read-only local developer MCP inspection endpoints
// (GET /_harnest/mcp, POST /_harnest/mcp/{name}, and POST /_harnest/studio/mcp/query)
// backed by Config.MCPConnect (defaulting to internal/goruntime/mcp.Connect).
package devstudio

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/mcp"
)

// mcpActionRequest models v0.5.1 _MCPRequest payloads for POST /_harnest/mcp/{name}.
type mcpActionRequest struct {
	Operation  string            `json:"operation"`
	Identifier string            `json:"identifier"`
	Arguments  map[string]string `json:"arguments"`
	Cursor     *string           `json:"cursor"`
}

// studioMCPQueryRequest models v0.5.1 ConnectionQuery payloads for POST /_harnest/studio/mcp/query.
type studioMCPQueryRequest struct {
	Path       string            `json:"path"`
	Operation  string            `json:"operation"`
	Identifier string            `json:"identifier"`
	Arguments  map[string]string `json:"arguments"`
	Cursor     *string           `json:"cursor"`
}

// diskMCPEntry pairs a workspace-relative MCP file path with its decoded MCPServerSpec.
type diskMCPEntry struct {
	RelPath string
	Spec    agentir.MCPServerSpec
}

// canonicalMCPOperations maps v0.5.1 _MCPRequest operations and CLI aliases to canonical operation names.
var canonicalMCPOperations = map[string]string{
	"inspect":                 "inspect",
	"list_tools":              "list_tools",
	"tools":                   "list_tools",
	"list_resources":          "list_resources",
	"resources":               "list_resources",
	"list_resource_templates": "list_resource_templates",
	"resource_templates":      "list_resource_templates",
	"list_prompts":            "list_prompts",
	"prompts":                 "list_prompts",
	"read_resource":           "read_resource",
	"read":                    "read_resource",
	"get_prompt":              "get_prompt",
	"prompt":                  "get_prompt",
}

// handleMCPList serves GET /_harnest/mcp returning sorted configured MCP server names.
func (s *Store) handleMCPList(w http.ResponseWriter, r *http.Request) {
	// Reject remote callers, DNS rebinding, and cross-origin browser requests.
	if !requireLocal(w, r) {
		return
	}
	servers := s.collectConfiguredMCPServers()
	writeJSON(w, http.StatusOK, map[string]any{
		"clients": nonNilStringSlice(sortedMapKeys(servers)),
	})
}

// handleMCPExecute serves POST /_harnest/mcp/{name} executing bounded read-only MCP capabilities.
func (s *Store) handleMCPExecute(w http.ResponseWriter, r *http.Request) {
	// Reject remote callers, DNS rebinding, and cross-origin browser requests.
	if !requireLocal(w, r) {
		return
	}
	var body mcpActionRequest
	// Reject malformed JSON or unknown fields with 422.
	if err := decodeStrictJSON(r, &body); err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "Invalid MCP request")
		return
	}
	normalizedOp, err := validateMCPAction(&body)
	// Reject unsupported operations (such as tool execution) or empty identifiers with 422.
	if err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "Invalid MCP operation")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	servers := s.collectConfiguredMCPServers()
	spec, exists := servers[name]
	// Return 404 when the requested MCP client name is not configured.
	if !exists {
		writeDetailError(w, http.StatusNotFound, "MCP client not found")
		return
	}
	result, err := s.executeMCPSessionAction(r.Context(), name, spec, normalizedOp, body)
	// Sanitize upstream transport or provider failures as 502 matching playground_mcp.py:1777-1778.
	if err != nil {
		writeDetailError(w, http.StatusBadGateway, "MCP inspection failed; check the client configuration and allowed identifiers")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleStudioMCPQuery serves POST /_harnest/studio/mcp/query for compiled Studio MCP blocks.
func (s *Store) handleStudioMCPQuery(w http.ResponseWriter, r *http.Request) {
	// Reject remote callers, DNS rebinding, and cross-origin browser requests.
	if !requireLocal(w, r) {
		return
	}
	var body studioMCPQueryRequest
	// Reject malformed JSON or unknown fields with 422.
	if err := decodeStrictJSON(r, &body); err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "Invalid Studio MCP query")
		return
	}
	action := mcpActionRequest{
		Operation:  body.Operation,
		Identifier: body.Identifier,
		Arguments:  body.Arguments,
		Cursor:     body.Cursor,
	}
	normalizedOp, err := validateMCPAction(&action)
	// Reject unsupported operations or empty resource/prompt identifiers with 422.
	if err != nil {
		writeErr(w, err, http.StatusUnprocessableEntity, "Invalid MCP operation")
		return
	}
	name, spec, err := s.resolveStudioMCPTarget(r.Context(), strings.TrimSpace(body.Path))
	// Surface 404 unknown connection or 422 inline connection errors cleanly.
	if err != nil {
		writeErr(w, err, http.StatusNotFound, "Connection not found in this build")
		return
	}
	result, err := s.executeMCPSessionAction(r.Context(), name, spec, normalizedOp, action)
	// Sanitize discovery errors as 422 matching playground_builder.py:164-165.
	if err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, "MCP discovery failed; check the connection and server logs")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// resolveStudioMCPTarget resolves a Studio block path (e.g. "mcp/docs.yaml") to its server name and MCPServerSpec.
func (s *Store) resolveStudioMCPTarget(ctx context.Context, targetPath string) (string, agentir.MCPServerSpec, error) {
	// Reject empty path selectors immediately with 404.
	if targetPath == "" {
		return "", agentir.MCPServerSpec{}, newStatusError(http.StatusNotFound, "Connection not found in this build")
	}
	servers := s.collectConfiguredMCPServers()
	matches := s.matchingStudioMCPBlocks(ctx, targetPath)
	// Return 404 when no compiled Studio MCP block matches targetPath.
	if len(matches) == 0 {
		return "", agentir.MCPServerSpec{}, newStatusError(http.StatusNotFound, "Connection not found in this build")
	}
	// Resolve mcp/<name>.<ext> paths directly by filename stem matching playground_builder.py:158-163.
	if path.Base(path.Dir(targetPath)) == "mcp" {
		stem := strings.TrimSuffix(path.Base(targetPath), path.Ext(targetPath))
		spec, ok := servers[stem]
		// Report 422 if the MCP block exists in Studio but its server configuration failed to load.
		if !ok {
			return "", agentir.MCPServerSpec{}, newStatusError(http.StatusUnprocessableEntity, "MCP discovery failed; check the connection and server logs")
		}
		return stem, spec, nil
	}
	// Allow unambiguous single inline MCP declarations when compiled into Document.MCPServers.
	if len(matches) == 1 {
		if spec, ok := servers[matches[0].Name]; ok {
			return matches[0].Name, spec, nil
		}
	}
	return "", agentir.MCPServerSpec{}, newStatusError(http.StatusUnprocessableEntity, "Inline connection discovery is unavailable; use a managed MCP factory")
}

// matchingStudioMCPBlocks returns MCP blocks in the Studio projection matching targetPath by path, ID, or name.
func (s *Store) matchingStudioMCPBlocks(ctx context.Context, targetPath string) []studioBlock {
	snap, err := s.getStudioSnapshot(ctx)
	// Return nil when no Studio snapshot is available.
	if err != nil || snap == nil {
		return nil
	}
	var matches []studioBlock
	for _, b := range snap.Blocks {
		// Match only MCP blocks whose path or block ID equals targetPath.
		if b.Kind == "mcp" && (b.Path == targetPath || b.ID == targetPath) {
			matches = append(matches, b)
		}
	}
	return matches
}

// validateMCPAction normalizes req.Operation and checks identifier/argument bounds.
func validateMCPAction(req *mcpActionRequest) (string, error) {
	op, ok := canonicalMCPOperations[strings.TrimSpace(req.Operation)]
	// Reject unrecognized or write/execution MCP methods with 422.
	if !ok {
		return "", newStatusError(http.StatusUnprocessableEntity, "Unsupported MCP inspection operation")
	}
	// Enforce v0.5.1 max_length bounds on identifier and arguments map.
	if len(req.Identifier) > 8192 || len(req.Arguments) > 100 {
		return "", newStatusError(http.StatusUnprocessableEntity, "MCP request exceeds field bounds")
	}
	// Require a non-empty URI or prompt name for targeted read_resource and get_prompt operations.
	if (op == "read_resource" || op == "get_prompt") && strings.TrimSpace(req.Identifier) == "" {
		return "", newStatusError(http.StatusUnprocessableEntity, "MCP identifier must be non-empty")
	}
	return op, nil
}

// collectConfiguredMCPServers merges Config.Document.MCPServers with declarative mcp/*.{yaml,yml,json} files on disk.
func (s *Store) collectConfiguredMCPServers() map[string]agentir.MCPServerSpec {
	servers := make(map[string]agentir.MCPServerSpec)
	// Copy compiled IR MCPServerSpec entries first.
	if s.cfg.Document != nil {
		for name, spec := range s.cfg.Document.MCPServers {
			servers[name] = spec
		}
	}
	// Merge declarative workspace mcp/*.{yaml,yml,json} files when ProjectDir exists.
	if root, err := canonicalWorkspaceDir(s.cfg.ProjectDir); err == nil {
		for name, entry := range discoverDiskMCPServers(root) {
			// Preserve compiled IR specs when both IR and disk define the same server ID.
			if _, exists := servers[name]; !exists {
				servers[name] = entry.Spec
			}
		}
	}
	return servers
}

// discoverDiskMCPServers scans root/mcp/*.{yaml,yml,json} safely without following symlinks.
func discoverDiskMCPServers(root string) map[string]diskMCPEntry {
	out := make(map[string]diskMCPEntry)
	mcpDir := filepath.Join(root, "mcp")
	// Skip absent or symlinked mcp/ directories.
	if !dirExistsNoSymlink(mcpDir) {
		return out
	}
	entries, err := os.ReadDir(mcpDir)
	// Ignore unreadable directories.
	if err != nil {
		return out
	}
	for _, entry := range entries {
		name := entry.Name()
		// Skip directories, dotfiles, and underscore-prefixed private files.
		if entry.IsDir() || !isSafePathSegment(name) {
			continue
		}
		// Register valid declarative MCP files keyed by filename stem.
		if stem, item, ok := loadSingleDiskMCPFile(mcpDir, name); ok {
			out[stem] = item
		}
	}
	return out
}

// loadSingleDiskMCPFile decodes one regular mcp/<name>.{yaml,yml,json} file into an MCPServerSpec.
func loadSingleDiskMCPFile(mcpDir, filename string) (string, diskMCPEntry, bool) {
	ext := strings.ToLower(path.Ext(filename))
	// Ignore non-declarative files (such as Python factories handled via compiled IR).
	if ext != ".yaml" && ext != ".yml" && ext != ".json" {
		return "", diskMCPEntry{}, false
	}
	absPath := filepath.Join(mcpDir, filename)
	// Refuse symlinked MCP config files.
	if !regularFileExists(absPath) {
		return "", diskMCPEntry{}, false
	}
	raw, err := os.ReadFile(absPath)
	// Skip unreadable or oversized files.
	if err != nil || len(raw) > maxSourceBytes {
		return "", diskMCPEntry{}, false
	}
	spec, err := decodeDiskMCPSpec(raw, ext)
	// Skip draft files with syntax errors during passive discovery.
	if err != nil {
		return "", diskMCPEntry{}, false
	}
	stem := strings.TrimSuffix(filename, path.Ext(filename))
	return stem, diskMCPEntry{RelPath: "mcp/" + filename, Spec: spec}, true
}

// decodeDiskMCPSpec decodes YAML or JSON bytes strictly into an agentir.MCPServerSpec.
func decodeDiskMCPSpec(raw []byte, ext string) (agentir.MCPServerSpec, error) {
	var spec agentir.MCPServerSpec
	// Use json.Decoder with DisallowUnknownFields for .json files.
	if ext == ".json" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		return spec, dec.Decode(&spec)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	return spec, dec.Decode(&spec)
}

// executeMCPSessionAction dials an MCPSession, runs normalizedOp, and guarantees Close() before returning.
func (s *Store) executeMCPSessionAction(
	ctx context.Context,
	name string,
	spec agentir.MCPServerSpec,
	normalizedOp string,
	req mcpActionRequest,
) (map[string]any, error) {
	sess, err := s.mcpConnect(ctx, name, spec)
	// Propagate connection or handshake errors to caller for status translation.
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = sess.Close()
	}()
	return dispatchMCPSessionOp(ctx, name, spec, sess, normalizedOp, req)
}

// dispatchMCPSessionOp executes one read-only operation against an open MCPSession.
func dispatchMCPSessionOp(
	ctx context.Context,
	name string,
	spec agentir.MCPServerSpec,
	sess MCPSession,
	op string,
	req mcpActionRequest,
) (map[string]any, error) {
	// Dispatch each supported v0.5.1 read-only MCP operation.
	switch op {
	case "inspect":
		// Aggregate server metadata, capabilities, tools, resources, and prompts in one call.
		return runMCPInspect(ctx, name, spec, sess), nil
	case "list_tools":
		// Return policy-filtered tool schemas formatted in MCP wire camelCase.
		return map[string]any{"tools": projectSessionTools(sess.Tools(), spec)}, nil
	case "list_resources":
		// Fetch advertised static resources from the MCP session.
		return runMCPListResources(ctx, sess)
	case "list_resource_templates":
		// Return an empty templates list matching v0.5.1 fallback behavior when unadvertised.
		return map[string]any{"resourceTemplates": []any{}}, nil
	case "list_prompts":
		// Fetch prompt template definitions and argument specs.
		return runMCPListPrompts(ctx, sess)
	case "read_resource":
		// Read the explicitly selected resource URI.
		return runMCPReadResource(ctx, sess, req.Identifier)
	case "get_prompt":
		// Render the explicitly selected prompt template with caller string arguments.
		return runMCPGetPrompt(ctx, sess, req.Identifier, req.Arguments)
	default:
		return nil, newStatusError(http.StatusUnprocessableEntity, "Unsupported MCP inspection operation")
	}
}

// runMCPInspect assembles serverInfo, protocolVersion, capabilities, tools, resources, resource_templates, and prompts.
func runMCPInspect(ctx context.Context, name string, spec agentir.MCPServerSpec, sess MCPSession) map[string]any {
	tools := projectSessionTools(sess.Tools(), spec)
	capabilities := map[string]any{"tools": map[string]any{}}
	resources, resErr := sess.ListResources(ctx)
	// Advertise resources capability when resources/list succeeds on the remote server.
	if resErr == nil {
		capabilities["resources"] = map[string]any{}
	}
	prompts, prmErr := sess.ListPrompts(ctx)
	// Advertise prompts capability when prompts/list succeeds on the remote server.
	if prmErr == nil {
		capabilities["prompts"] = map[string]any{}
	}
	return map[string]any{
		"serverInfo":         map[string]any{"name": name, "version": "1.0.0"},
		"protocolVersion":    "2024-11-05",
		"capabilities":       capabilities,
		"tools":              map[string]any{"tools": tools},
		"resources":          map[string]any{"resources": nonNilSlice(resources)},
		"resource_templates": map[string]any{"resourceTemplates": []any{}},
		"prompts":            map[string]any{"prompts": nonNilSlice(prompts)},
	}
}

// projectSessionTools converts contract.ToolSchema entries into MCP wire tool objects filtered by AllowTools/DenyTools.
func projectSessionTools(schemas []contract.ToolSchema, spec agentir.MCPServerSpec) []map[string]any {
	out := make([]map[string]any, 0, len(schemas))
	for _, ts := range schemas {
		// Enforce spec.AllowTools and spec.DenyTools even when a test fake MCPSession returns unfiltered tools.
		if !isMCPToolAllowed(ts.Name, spec.AllowTools, spec.DenyTools) {
			continue
		}
		item := map[string]any{"name": ts.Name}
		// Include optional description and camelCase inputSchema matching MCP wire JSON.
		if ts.Description != "" {
			item["description"] = ts.Description
		}
		// Omit nil input schemas so parameterless tools serialize cleanly.
		if ts.InputSchema != nil {
			item["inputSchema"] = ts.InputSchema
		}
		out = append(out, item)
	}
	return out
}

// isMCPToolAllowed checks whether toolName passes allowlist (when non-empty) and denylist filters.
func isMCPToolAllowed(toolName string, allow, deny []string) bool {
	// Denylisted tools are always hidden.
	if containsString(deny, toolName) {
		return false
	}
	// When allowTools is non-empty, only listed tools are visible.
	if len(allow) > 0 {
		return containsString(allow, toolName)
	}
	return true
}

// runMCPListResources invokes sess.ListResources and wraps the non-nil slice under "resources".
func runMCPListResources(ctx context.Context, sess MCPSession) (map[string]any, error) {
	items, err := sess.ListResources(ctx)
	// Propagate RPC errors to caller.
	if err != nil {
		return nil, err
	}
	return map[string]any{"resources": nonNilSlice(items)}, nil
}

// runMCPListPrompts invokes sess.ListPrompts and wraps the non-nil slice under "prompts".
func runMCPListPrompts(ctx context.Context, sess MCPSession) (map[string]any, error) {
	items, err := sess.ListPrompts(ctx)
	// Propagate RPC errors to caller.
	if err != nil {
		return nil, err
	}
	return map[string]any{"prompts": nonNilSlice(items)}, nil
}

// runMCPReadResource invokes sess.ReadResource for uri and wraps the contents under "contents".
func runMCPReadResource(ctx context.Context, sess MCPSession, uri string) (map[string]any, error) {
	contents, err := sess.ReadResource(ctx, uri)
	// Propagate RPC errors to caller.
	if err != nil {
		return nil, err
	}
	return map[string]any{"contents": nonNilSlice(contents)}, nil
}

// runMCPGetPrompt invokes sess.GetPrompt with string arguments converted to map[string]any.
func runMCPGetPrompt(ctx context.Context, sess MCPSession, promptName string, rawArgs map[string]string) (map[string]any, error) {
	args := make(map[string]any, len(rawArgs))
	for k, v := range rawArgs {
		args[k] = v
	}
	res, err := sess.GetPrompt(ctx, promptName, args)
	// Propagate RPC errors to caller.
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"messages": nonNilSlice([]mcp.PromptMessage(res.Messages)),
	}
	// Include optional prompt description when non-empty.
	if res.Description != "" {
		out["description"] = res.Description
	}
	return out, nil
}
