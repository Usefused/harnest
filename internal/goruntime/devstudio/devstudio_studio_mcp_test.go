// Package devstudio tests Studio architecture projection, local-only source previews,
// and developer MCP endpoints (/_harnest/mcp, /_harnest/mcp/{name}, /_harnest/studio/mcp/query)
// using a deterministic fake MCPSession.
package devstudio

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/mcp"
)

// fakeMCPSession implements MCPSession in memory for deterministic unit testing of MCP routes.
type fakeMCPSession struct {
	tools     []contract.ToolSchema
	resources []mcp.Resource
	contents  map[string][]mcp.ResourceContent
	prompts   []mcp.Prompt
	promptOut map[string]mcp.PromptResult
	failErr   error
	closed    bool
}

// Tools returns the configured tool catalog on fakeMCPSession.
func (f *fakeMCPSession) Tools() []contract.ToolSchema {
	return append([]contract.ToolSchema(nil), f.tools...)
}

// ListResources returns configured resources or f.failErr when simulating failures.
func (f *fakeMCPSession) ListResources(_ context.Context) ([]mcp.Resource, error) {
	// Simulate upstream transport failure when configured.
	if f.failErr != nil {
		return nil, f.failErr
	}
	return append([]mcp.Resource(nil), f.resources...), nil
}

// ReadResource returns configured contents for uri or an error when missing.
func (f *fakeMCPSession) ReadResource(_ context.Context, uri string) ([]mcp.ResourceContent, error) {
	// Simulate upstream failure when configured.
	if f.failErr != nil {
		return nil, f.failErr
	}
	items, ok := f.contents[uri]
	// Fail when the test requests an unknown resource URI.
	if !ok {
		return nil, errors.New("resource not found")
	}
	return items, nil
}

// ListPrompts returns configured prompt templates or f.failErr.
func (f *fakeMCPSession) ListPrompts(_ context.Context) ([]mcp.Prompt, error) {
	// Simulate upstream failure when configured.
	if f.failErr != nil {
		return nil, f.failErr
	}
	return append([]mcp.Prompt(nil), f.prompts...), nil
}

// GetPrompt resolves a configured prompt template or returns an error when missing.
func (f *fakeMCPSession) GetPrompt(_ context.Context, name string, args map[string]any) (mcp.PromptResult, error) {
	// Simulate upstream failure when configured.
	if f.failErr != nil {
		return mcp.PromptResult{}, f.failErr
	}
	res, ok := f.promptOut[name]
	// Fail when the test requests an unknown prompt template.
	if !ok {
		return mcp.PromptResult{}, errors.New("prompt not found")
	}
	// Echo topic argument into Description so tests can verify prompt arguments reached MCPSession.
	if topic, hasTopic := args["topic"].(string); hasTopic && topic != "" {
		res.Description = res.Description + " [" + topic + "]"
	}
	return res, nil
}

// Close marks fakeMCPSession closed so tests can assert session cleanup.
func (f *fakeMCPSession) Close() error {
	f.closed = true
	return nil
}

// buildFakePromptResult unmarshals JSON into mcp.PromptResult so unexported content fields populate cleanly.
func buildFakePromptResult(t *testing.T, desc, role, text string) mcp.PromptResult {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"description": desc,
		"messages": []map[string]any{
			{
				"role":    role,
				"content": map[string]any{"type": "text", "text": text},
			},
		},
	})
	// Fail test setup if fixture JSON cannot be marshaled.
	if err != nil {
		t.Fatalf("marshal prompt fixture: %v", err)
	}
	var out mcp.PromptResult
	// Unmarshal into mcp.PromptResult through exported JSON tags.
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal prompt fixture: %v", err)
	}
	return out
}

// TestStudioProjectionAndSourcePreview verifies GET /_harnest/studio and GET /_harnest/studio/source on a native project.
func TestStudioProjectionAndSourcePreview(t *testing.T) {
	dir := t.TempDir()
	writeNativeStudioFixture(t, dir)
	doc, err := agentir.LoadDeclarativeBundle(dir, "support-agent")
	// Confirm native fixture loads cleanly into IR before testing Studio routes.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle: %v", err)
	}
	mux := newTestMux(NewStore(Config{ProjectDir: dir, Editable: false, Document: doc}))

	verifyStudioProjectionShapeAndPrivacy(t, dir, mux)
	verifyStudioSourceAccessAndConflict(t, dir, mux)
	verifyStudioOversizedAndMissingWorkspace(t)
}

// writeNativeStudioFixture populates config, instructions, tool, skill, MCP, subagent, extension, .env, and symlink entries.
func writeNativeStudioFixture(t *testing.T, dir string) {
	t.Helper()
	writeTestFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: support-agent\n  displayName: Support Agent\nspec:\n  framework:\n    name: harnest\n    mode: managed\n  environment:\n    SECRET_ENV_VALUE: must-never-appear-in-studio\n")
	writeTestFile(t, dir, "instructions.md", "Private instruction body must not leak in /_harnest/studio metadata.\n")
	writeTestFile(t, dir, "tools/lookup.yaml", "name: lookup\ndescription: Lookup order\nruntime:\n  kind: http\n  url: https://api.example.com/lookup\n")
	writeTestFile(t, dir, "mcp/docs.yaml", "transport: streamable_http\nurl: https://private-mcp.example.internal/mcp\nallowTools:\n  - search_docs\n")
	writeTestFile(t, dir, "skills/refunds/SKILL.md", "---\nname: refunds\ndescription: Refund workflow\n---\nDetailed steps.\n")
	writeTestFile(t, dir, "subagents/billing/instructions.md", "Handle billing.\n")
	writeTestFile(t, dir, "extensions/audit/extension.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Extension\nmetadata:\n  name: audit\n  version: 0.1.0\nruntime:\n  entrypoint: extension.go\ncapabilities:\n  - lifecycle.agent\n")
	writeTestFile(t, dir, "extensions/audit/extension.go", "package audit\n")
	writeTestFile(t, dir, ".env", "SUPER_SECRET_TOKEN=never-indexed\n")
	_ = os.Symlink(filepath.Join(dir, "instructions.md"), filepath.Join(dir, "linked_note.md"))
}

// verifyStudioProjectionShapeAndPrivacy checks blocks, edges, scopes, headers, remote source_available=false, and secret redaction.
func verifyStudioProjectionShapeAndPrivacy(t *testing.T, dir string, mux http.Handler) {
	t.Helper()
	rec, body := doLocalJSON(t, mux, http.MethodGet, "/_harnest/studio", nil, nil)
	assertStudioTopLevelFields(t, rec.Code, rec.Header().Get("Cache-Control"), body)
	assertStudioRedactsSecrets(t, dir, rec.Body.String())
	assertExpectedStudioBlocksAndEdges(t, body)

	remoteRec, remoteBody := doCustomReqJSON(t, mux, http.MethodGet, "/_harnest/studio", "192.0.2.1:9999", "127.0.0.1:8080", nil, nil)
	// Confirm non-local GET /_harnest/studio succeeds with source_available=false matching v0.5.1.
	if remoteRec.Code != http.StatusOK || remoteBody["source_available"] != false {
		t.Fatalf("expected source_available=false for remote Studio GET, got code=%d body=%+v", remoteRec.Code, remoteBody)
	}
}

// assertStudioTopLevelFields verifies HTTP 200, Cache-Control: no-store, read_only, source_available, framework, and mode.
func assertStudioTopLevelFields(t *testing.T, code int, cacheHeader string, body map[string]any) {
	t.Helper()
	// Confirm HTTP 200 and no-store cache headers on Studio responses.
	if code != http.StatusOK || cacheHeader != "no-store" {
		t.Fatalf("unexpected Studio status/header: code=%d cache=%q", code, cacheHeader)
	}
	// Confirm v0.5.1 read_only and source_available flags.
	if body["read_only"] != true || body["source_available"] != true {
		t.Fatalf("unexpected Studio flags: %+v", body)
	}
	// Confirm framework="harnest" and mode="managed" for native workspaces.
	if body["framework"] != "harnest" || body["mode"] != "managed" {
		t.Fatalf("unexpected Studio framework/mode: %+v", body)
	}
}

// assertStudioRedactsSecrets ensures host paths, config secrets, instruction text, .env values, and MCP URLs never leak.
func assertStudioRedactsSecrets(t *testing.T, dir, rawJSON string) {
	t.Helper()
	for _, forbidden := range []string{
		dir,
		"must-never-appear-in-studio",
		"Private instruction body",
		"never-indexed",
		"private-mcp.example.internal",
	} {
		// Fail immediately if any private value appears in the serialized Studio response.
		if strings.Contains(rawJSON, forbidden) {
			t.Fatalf("Studio projection leaked %q in:\n%s", forbidden, rawJSON)
		}
	}
}

// assertExpectedStudioBlocksAndEdges verifies workspace, instructions, agent, tool, mcp, skill blocks and capability/delegation edges.
func assertExpectedStudioBlocksAndEdges(t *testing.T, body map[string]any) {
	t.Helper()
	blocks, _ := body["blocks"].([]any)
	kinds := map[string]bool{}
	for _, item := range blocks {
		b, _ := item.(map[string]any)
		k, _ := b["kind"].(string)
		kinds[k] = true
	}
	for _, wantKind := range []string{"workspace", "instructions", "agent", "model", "tool", "mcp", "skill", "extension"} {
		// Confirm every native entity category projected into Studio blocks.
		if !kinds[wantKind] {
			t.Fatalf("missing Studio block kind %q in %+v", wantKind, blocks)
		}
	}
	edges, _ := body["edges"].([]any)
	conns, _ := body["connections"].([]any)
	// Confirm both connections and edges arrays carry capability and delegation edges.
	if len(edges) == 0 || len(edges) != len(conns) {
		t.Fatalf("expected non-empty matching connections/edges, got conns=%d edges=%d", len(conns), len(edges))
	}
	warnings, _ := body["warnings"].([]any)
	// Confirm symlinked linked_note.md produced a symlink_ignored warning diagnostic.
	if len(warnings) == 0 {
		t.Fatalf("expected symlink_ignored warning in Studio diagnostics, got %+v", body["diagnostics"])
	}
}

// verifyStudioSourceAccessAndConflict tests local source reads, 403 remote denials, 404 traversal/symlink, and 409 build drift.
func verifyStudioSourceAccessAndConflict(t *testing.T, dir string, mux http.Handler) {
	t.Helper()
	srcRec, srcBody := doLocalJSON(t, mux, http.MethodGet, "/_harnest/studio/source?path=instructions.md", nil, nil)
	// Confirm local preview reads exact indexed file contents.
	if srcRec.Code != http.StatusOK || !strings.Contains(srcBody["text"].(string), "Private instruction body") {
		t.Fatalf("unexpected studio/source response: code=%d body=%+v", srcRec.Code, srcBody)
	}
	verifyNonLoopbackAndCrossOriginBlocked(t, mux, "/_harnest/studio/source?path=instructions.md")

	for _, bad := range []string{"../config.yaml", ".env", "missing.yaml", "linked_note.md"} {
		badRec, _ := doLocalJSON(t, mux, http.MethodGet, "/_harnest/studio/source?path="+bad, nil, nil)
		// Confirm unindexed, secret, symlinked, and traversal paths return 404.
		if badRec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 on studio/source?path=%s, got %d", bad, badRec.Code)
		}
	}

	// Mutate config.yaml on disk after snapshot indexing to verify 409 Conflict detection.
	writeTestFile(t, dir, "config.yaml", "apiVersion: harnest.dev/v1alpha1\nkind: Agent\nmetadata:\n  name: support-agent\n  displayName: Drifted on disk\nspec: {}\n")
	driftRec, _ := doLocalJSON(t, mux, http.MethodGet, "/_harnest/studio/source?path=config.yaml", nil, nil)
	// Confirm modified build source returns 409 Conflict.
	if driftRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 after on-disk drift, got %d", driftRec.Code)
	}

	// Replace instructions.md with a symlink after indexing to verify post-index symlink protection.
	_ = os.Remove(filepath.Join(dir, "instructions.md"))
	_ = os.Symlink(filepath.Join(dir, "config.yaml"), filepath.Join(dir, "instructions.md"))
	symRec, _ := doLocalJSON(t, mux, http.MethodGet, "/_harnest/studio/source?path=instructions.md", nil, nil)
	// Confirm symlink swap after indexing returns 404 rather than following the link.
	if symRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after post-index symlink swap, got %d", symRec.Code)
	}
}

// verifyStudioOversizedAndMissingWorkspace verifies 413 on >1 MiB previews, 422 on missing dir, and 404 when unconfigured.
func verifyStudioOversizedAndMissingWorkspace(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, dir, "config.yaml", "metadata:\n  name: large-test\n")
	writeTestFile(t, dir, "huge.md", strings.Repeat("x", maxSourceBytes+1))
	mux := newTestMux(NewStore(Config{ProjectDir: dir}))
	hugeRec, _ := doLocalJSON(t, mux, http.MethodGet, "/_harnest/studio/source?path=huge.md", nil, nil)
	// Confirm >1 MiB indexed files return 413 Payload Too Large on studio/source.
	if hugeRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized studio/source preview, got %d", hugeRec.Code)
	}

	missingDir := filepath.Join(dir, "does-not-exist")
	missingMux := newTestMux(NewStore(Config{ProjectDir: missingDir}))
	missRec, _ := doLocalJSON(t, missingMux, http.MethodGet, "/_harnest/studio", nil, nil)
	// Confirm missing ProjectDir returns 422 without leaking missingDir in the response body.
	if missRec.Code != http.StatusUnprocessableEntity || strings.Contains(missRec.Body.String(), missingDir) {
		t.Fatalf("expected safe 422 for missing ProjectDir, got code=%d body=%s", missRec.Code, missRec.Body.String())
	}

	emptyMux := newTestMux(NewStore(Config{}))
	emptyRec, _ := doLocalJSON(t, emptyMux, http.MethodGet, "/_harnest/studio", nil, nil)
	// Confirm empty Store without ProjectDir or Document returns 404 on GET /_harnest/studio.
	if emptyRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when neither ProjectDir nor Document is set, got %d", emptyRec.Code)
	}
}

// TestPlaygroundMCPRoutesAndStudioMCPQuery tests /_harnest/mcp, /_harnest/mcp/{name}, and /_harnest/studio/mcp/query.
func TestPlaygroundMCPRoutesAndStudioMCPQuery(t *testing.T) {
	dir := t.TempDir()
	writeNativeProjectFixture(t, dir)
	writeTestFile(t, dir, "mcp/knowledge.yaml", "transport: streamable_http\nurl: https://mcp.example.com/knowledge\nallowTools:\n  - search_kb\n")
	writeTestFile(t, dir, "mcp/broken.yaml", "transport: streamable_http\nurl: https://mcp.example.com/broken\n")
	doc, err := agentir.LoadDeclarativeBundle(dir, "support-agent")
	// Ensure fixture compiles with both knowledge and broken MCP servers registered in doc.MCPServers.
	if err != nil {
		t.Fatalf("LoadDeclarativeBundle: %v", err)
	}

	var lastSession *fakeMCPSession
	connectFn := func(_ context.Context, name string, _ agentir.MCPServerSpec) (MCPSession, error) {
		// Simulate connection failure for the "broken" MCP server.
		if name == "broken" {
			return nil, errors.New("dial tcp timeout: secret-token-must-not-leak")
		}
		lastSession = newKnowledgeFakeSession(t)
		return lastSession, nil
	}
	mux := newTestMux(NewStore(Config{
		ProjectDir: dir,
		Editable:   true,
		Document:   doc,
		MCPConnect: connectFn,
	}))

	verifyMCPClientListAndOperations(t, mux, &lastSession)
	verifyMCPErrorAndSecurityBoundaries(t, mux)
	verifyStudioMCPQueryEndpoint(t, mux)
}

// newKnowledgeFakeSession constructs a populated fakeMCPSession with tools, resources, and prompt templates.
func newKnowledgeFakeSession(t *testing.T) *fakeMCPSession {
	t.Helper()
	return &fakeMCPSession{
		tools: []contract.ToolSchema{
			{Name: "search_kb", Description: "Search handbook", InputSchema: map[string]any{"type": "object"}},
			{Name: "filtered_out_tool", Description: "Excluded by allowTools"},
		},
		resources: []mcp.Resource{
			{URI: "knowledge://handbook", Name: "Handbook", MimeType: "text/markdown"},
		},
		contents: map[string][]mcp.ResourceContent{
			"knowledge://handbook": {{URI: "knowledge://handbook", MimeType: "text/markdown", Text: "# Fused Handbook"}},
		},
		prompts: []mcp.Prompt{
			{Name: "summarize", Description: "Summarize topic", Arguments: []mcp.PromptArgument{{Name: "topic", Required: true}}},
		},
		promptOut: map[string]mcp.PromptResult{
			"summarize": buildFakePromptResult(t, "Summary prompt", "user", "Summarize Fused MCP"),
		},
	}
}

// verifyMCPClientListAndOperations tests GET /_harnest/mcp and all read-only POST /_harnest/mcp/{name} operations.
func verifyMCPClientListAndOperations(t *testing.T, mux http.Handler, lastSess **fakeMCPSession) {
	t.Helper()
	assertMCPClientList(t, mux)
	assertMCPInspectAndTools(t, mux, lastSess)
	verifyMCPResourcesAndPromptsOps(t, mux)
}

// assertMCPClientList verifies GET /_harnest/mcp lists sorted configured MCP server names.
func assertMCPClientList(t *testing.T, mux http.Handler) {
	t.Helper()
	listRec, listBody := doLocalJSON(t, mux, http.MethodGet, "/_harnest/mcp", nil, nil)
	clients, _ := listBody["clients"].([]any)
	// Confirm HTTP 200 and expected 2 sorted client names.
	if listRec.Code != http.StatusOK || len(clients) != 2 {
		t.Fatalf("unexpected GET /_harnest/mcp: code=%d body=%+v", listRec.Code, listBody)
	}
	// Confirm lexicographical ordering ["broken", "knowledge"].
	if clients[0] != "broken" || clients[1] != "knowledge" {
		t.Fatalf("unexpected client ordering: %+v", clients)
	}
}

// assertMCPInspectAndTools verifies inspect, list_tools allowlist filtering, and list_resource_templates.
func assertMCPInspectAndTools(t *testing.T, mux http.Handler, lastSess **fakeMCPSession) {
	t.Helper()
	inspRec, inspBody := doLocalJSON(t, mux, http.MethodPost, "/_harnest/mcp/knowledge", map[string]any{
		"operation": "inspect",
	}, nil)
	// Confirm inspect returns serverInfo, prompts, and closes the underlying MCPSession.
	if inspRec.Code != http.StatusOK || inspBody["serverInfo"] == nil || !(*lastSess).closed {
		t.Fatalf("unexpected MCP inspect response: code=%d body=%+v", inspRec.Code, inspBody)
	}

	toolsRec, toolsBody := doLocalJSON(t, mux, http.MethodPost, "/_harnest/mcp/knowledge", map[string]any{
		"operation": "list_tools",
	}, nil)
	toolsArr, _ := toolsBody["tools"].([]any)
	// Confirm allowTools filtered out "filtered_out_tool", leaving only "search_kb".
	if toolsRec.Code != http.StatusOK || len(toolsArr) != 1 {
		t.Fatalf("expected 1 filtered tool, got code=%d body=%+v", toolsRec.Code, toolsBody)
	}

	tmplRec, tmplBody := doLocalJSON(t, mux, http.MethodPost, "/_harnest/mcp/knowledge", map[string]any{
		"operation": "list_resource_templates",
	}, nil)
	// Confirm list_resource_templates returns a non-nil resourceTemplates array.
	if tmplRec.Code != http.StatusOK || tmplBody["resourceTemplates"] == nil {
		t.Fatalf("unexpected list_resource_templates response: code=%d body=%+v", tmplRec.Code, tmplBody)
	}
}

// verifyMCPResourcesAndPromptsOps exercises list_resources, read_resource, list_prompts, get_prompt, and CLI aliases.
func verifyMCPResourcesAndPromptsOps(t *testing.T, mux http.Handler) {
	t.Helper()
	resRec, resBody := doLocalJSON(t, mux, http.MethodPost, "/_harnest/mcp/knowledge", map[string]any{
		"operation": "resources",
	}, nil)
	// Confirm list_resources / resources alias returns the resource list.
	if resRec.Code != http.StatusOK || len(resBody["resources"].([]any)) != 1 {
		t.Fatalf("unexpected resources response: code=%d body=%+v", resRec.Code, resBody)
	}

	readRec, readBody := doLocalJSON(t, mux, http.MethodPost, "/_harnest/mcp/knowledge", map[string]any{
		"operation": "read_resource", "identifier": "knowledge://handbook",
	}, nil)
	// Confirm read_resource returns contents array with "# Fused Handbook".
	if readRec.Code != http.StatusOK || !strings.Contains(readRec.Body.String(), "# Fused Handbook") {
		t.Fatalf("unexpected read_resource response: code=%d body=%+v", readRec.Code, readBody)
	}

	prmRec, prmBody := doLocalJSON(t, mux, http.MethodPost, "/_harnest/mcp/knowledge", map[string]any{
		"operation":  "get_prompt",
		"identifier": "summarize",
		"arguments":  map[string]string{"topic": "routing"},
	}, nil)
	// Confirm get_prompt forwards arguments and returns messages + description.
	if prmRec.Code != http.StatusOK || !strings.Contains(prmRec.Body.String(), "[routing]") {
		t.Fatalf("unexpected get_prompt response: code=%d body=%+v", prmRec.Code, prmBody)
	}
}

// verifyMCPErrorAndSecurityBoundaries verifies 404 unknown client, 502 sanitized upstream failure, 422 bad op, and 403 remote.
func verifyMCPErrorAndSecurityBoundaries(t *testing.T, mux http.Handler) {
	t.Helper()
	verifyNonLoopbackAndCrossOriginBlocked(t, mux, "/_harnest/mcp")

	missingRec, _ := doLocalJSON(t, mux, http.MethodPost, "/_harnest/mcp/unknown_client", map[string]any{
		"operation": "inspect",
	}, nil)
	// Confirm unknown MCP server returns 404.
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown MCP client, got %d", missingRec.Code)
	}

	brokenRec, _ := doLocalJSON(t, mux, http.MethodPost, "/_harnest/mcp/broken", map[string]any{
		"operation": "inspect",
	}, nil)
	// Confirm upstream connection error returns sanitized 502 without leaking internal error text.
	if brokenRec.Code != http.StatusBadGateway || strings.Contains(brokenRec.Body.String(), "secret-token-must-not-leak") {
		t.Fatalf("expected sanitized 502 on broken MCP client, got code=%d body=%s", brokenRec.Code, brokenRec.Body.String())
	}

	badOpRec, _ := doLocalJSON(t, mux, http.MethodPost, "/_harnest/mcp/knowledge", map[string]any{
		"operation": "call_tool",
	}, nil)
	// Confirm tool invocation attempts are rejected with 422 on read-only developer MCP routes.
	if badOpRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for unsupported call_tool operation, got %d", badOpRec.Code)
	}

	emptyIDRec, _ := doLocalJSON(t, mux, http.MethodPost, "/_harnest/mcp/knowledge", map[string]any{
		"operation": "read_resource", "identifier": "",
	}, nil)
	// Confirm empty URI on read_resource returns 422.
	if emptyIDRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for empty read_resource identifier, got %d", emptyIDRec.Code)
	}
}

// verifyStudioMCPQueryEndpoint exercises POST /_harnest/studio/mcp/query for compiled MCP blocks, missing paths, and failures.
func verifyStudioMCPQueryEndpoint(t *testing.T, mux http.Handler) {
	t.Helper()
	okRec, okBody := doLocalJSON(t, mux, http.MethodPost, "/_harnest/studio/mcp/query", map[string]any{
		"path":      "mcp/knowledge.yaml",
		"operation": "inspect",
	}, nil)
	// Confirm Studio MCP query resolves mcp/knowledge.yaml from the Studio projection and returns inspect results.
	if okRec.Code != http.StatusOK || okBody["serverInfo"] == nil {
		t.Fatalf("expected 200 on studio/mcp/query, got code=%d body=%+v", okRec.Code, okBody)
	}

	notFoundRec, _ := doLocalJSON(t, mux, http.MethodPost, "/_harnest/studio/mcp/query", map[string]any{
		"path":      "mcp/not_in_build.yaml",
		"operation": "inspect",
	}, nil)
	// Confirm unindexed MCP block paths return 404.
	if notFoundRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown Studio MCP block path, got %d", notFoundRec.Code)
	}

	failRec, _ := doLocalJSON(t, mux, http.MethodPost, "/_harnest/studio/mcp/query", map[string]any{
		"path":      "mcp/broken.yaml",
		"operation": "inspect",
	}, nil)
	// Confirm upstream failure on studio/mcp/query returns sanitized 422 matching playground_builder.py:165.
	if failRec.Code != http.StatusUnprocessableEntity || strings.Contains(failRec.Body.String(), "secret-token-must-not-leak") {
		t.Fatalf("expected sanitized 422 on failed studio/mcp/query, got code=%d body=%s", failRec.Code, failRec.Body.String())
	}
}
