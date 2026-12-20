// Package devstudio bridges Python-authored (agent.py) workspaces to v0.5.1
// harnest.playground_forms, harnest.playground_inspector, and
// harnest.playground_authoring.mcp_source via a bounded host Python subprocess.
package devstudio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"harnest.dev/harnest/internal/agentir"
)

const pythonBridgeTimeout = 15 * time.Second

// pythonBridgeScript runs AST-only v0.5.1 playground helpers without ever importing or executing authored agent.py modules.
const pythonBridgeScript = `
import ast, json, pathlib, sys

# Emit a structured JSON envelope on stdout without leaking tracebacks.
def respond(ok, result=None, status=422, detail=""):
    sys.stdout.write(json.dumps({"ok": ok, "result": result, "status": status, "detail": detail}))
    sys.exit(0)

try:
    payload = json.loads(sys.stdin.read())
    action = payload["action"]
    # Dispatch syntax-only Python AST parsing without importing user code.
    if action == "ast_parse":
        ast.parse(payload["text"])
        respond(True, {})
    # Dispatch v0.5.1 form field extraction at the requested 1-based line.
    elif action == "form_describe":
        from harnest.playground_forms import form_description
        respond(True, form_description(payload["text"], int(payload["line"])))
    # Dispatch v0.5.1 span-preserving AST keyword patching.
    elif action == "form_patch":
        from harnest.playground_forms import patch_form
        patched = patch_form(payload["text"], int(payload["line"]), payload.get("fields") or {}, payload.get("workflow"))
        respond(True, {"text": patched})
    # Dispatch non-executing Studio workspace architecture projection.
    elif action == "inspect":
        from harnest.playground_studio import PlaygroundStudioService
        svc = PlaygroundStudioService(pathlib.Path(payload["path"]), mode=payload.get("mode") or None)
        respond(True, svc.projection)
    # Dispatch secret-free Python MCP factory source generation.
    elif action == "mcp_source":
        from harnest.playground_authoring import mcp_source
        src = mcp_source(
            payload["name"],
            payload["transport"],
            payload["endpoint"],
            payload.get("arguments") or [],
            payload.get("tools"),
            payload.get("token_env") or "",
        )
        respond(True, {"text": src})
    # Reject unknown bridge actions cleanly with HTTP 422.
    else:
        respond(False, status=422, detail="Unsupported bridge action")
except Exception as exc:
    status = getattr(exc, "status_code", 422)
    detail = getattr(exc, "detail", str(exc))
    respond(False, status=int(status), detail=str(detail))
`

// pythonBridgeEnvelope decodes JSON responses emitted by pythonBridgeScript.
type pythonBridgeEnvelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Status int             `json:"status"`
	Detail string          `json:"detail"`
}

// requireConfiguredPython returns s.cfg.Python or a 422 StatusError when host Python is unavailable.
func (s *Store) requireConfiguredPython() (string, error) {
	py := strings.TrimSpace(s.cfg.Python)
	// Return a clean 422 unavailable response when agent.py operations are requested without Config.Python.
	if py == "" {
		return "", newStatusError(http.StatusUnprocessableEntity, "Python authoring is unavailable without a configured host Python interpreter")
	}
	return py, nil
}

// runPythonBridge executes pythonBridgeScript with reqJSON on stdin and decodes result into dst.
func (s *Store) runPythonBridge(ctx context.Context, payload map[string]any, dst any) error {
	pyExe, err := s.requireConfiguredPython()
	// Abort cleanly with 422 if host Python is unavailable.
	if err != nil {
		return err
	}
	// Derive a bounded timeout context so hung subprocesses never block HTTP handlers indefinitely.
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, pythonBridgeTimeout)
	defer cancel()
	stdinBytes, err := json.Marshal(payload)
	// Guard against unexpected request serialization failures.
	if err != nil {
		return newStatusError(http.StatusUnprocessableEntity, "Unable to encode Python bridge payload")
	}
	stdout, err := invokePythonSubprocess(runCtx, pyExe, s.cfg.ProjectDir, stdinBytes)
	// Surface subprocess spawn or timeout failures cleanly.
	if err != nil {
		return err
	}
	return decodePythonBridgeOutput(stdout, dst)
}

// invokePythonSubprocess spawns pyExe -c pythonBridgeScript with checkout src/ prepended to PYTHONPATH when present.
func invokePythonSubprocess(ctx context.Context, pyExe, projectDir string, stdinBytes []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, pyExe, "-c", pythonBridgeScript)
	cmd.Env = buildPythonBridgeEnv(projectDir)
	cmd.Stdin = bytes.NewReader(stdinBytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// Report 422 if the host Python interpreter failed to launch or crashed.
	if err := cmd.Run(); err != nil {
		return nil, newStatusError(http.StatusUnprocessableEntity, "Python authoring helper failed to execute")
	}
	return stdout.Bytes(), nil
}

// decodePythonBridgeOutput unmarshals pythonBridgeEnvelope and translates Python HTTPException statuses.
func decodePythonBridgeOutput(stdout []byte, dst any) error {
	var env pythonBridgeEnvelope
	// Fail closed if stdout is not valid bridge JSON.
	if err := json.Unmarshal(stdout, &env); err != nil {
		return newStatusError(http.StatusUnprocessableEntity, "Invalid Python bridge response")
	}
	// Surface structured status codes and detail strings raised by v0.5.1 playground helpers.
	if !env.OK {
		status := env.Status
		// Clamp non-HTTP error codes to 422 Unprocessable Entity.
		if status < 400 || status > 599 {
			status = http.StatusUnprocessableEntity
		}
		return newStatusError(status, firstNonEmpty(env.Detail, "Invalid Python source declaration"))
	}
	// Decode the inner result JSON when the caller requested a typed output value.
	if dst != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, dst); err != nil {
			return newStatusError(http.StatusUnprocessableEntity, "Unable to decode Python bridge result")
		}
	}
	return nil
}

// buildPythonBridgeEnv prepends a discovered checkout src/ directory to PYTHONPATH while preserving process env.
func buildPythonBridgeEnv(projectDir string) []string {
	baseEnv := os.Environ()
	srcDir := locateCheckoutSrcDir(projectDir)
	// Keep existing environment untouched when no local checkout src/ directory is found.
	if srcDir == "" {
		return baseEnv
	}
	existing := os.Getenv("PYTHONPATH")
	combined := srcDir
	// Append any caller-configured PYTHONPATH entries after checkout src/.
	if existing != "" {
		combined = srcDir + string(os.PathListSeparator) + existing
	}
	return upsertEnvVar(baseEnv, "PYTHONPATH", combined)
}

// locateCheckoutSrcDir walks up from projectDir and the current working directory looking for src/harnest/__init__.py.
func locateCheckoutSrcDir(projectDir string) string {
	var seeds []string
	// Probe upward from projectDir first when configured.
	if strings.TrimSpace(projectDir) != "" {
		if abs, err := filepath.Abs(projectDir); err == nil {
			seeds = append(seeds, abs)
		}
	}
	// Also probe upward from the process working directory (e.g. during go test inside internal/goruntime/devstudio).
	if cwd, err := os.Getwd(); err == nil {
		seeds = append(seeds, cwd)
	}
	for _, start := range seeds {
		// Return the first ancestor src/ folder containing the harnest Python package.
		if found := walkUpForHarnestSrc(start, 8); found != "" {
			return found
		}
	}
	return ""
}

// walkUpForHarnestSrc checks up to maxLevels ancestor directories for src/harnest/__init__.py.
func walkUpForHarnestSrc(start string, maxLevels int) string {
	cur := start
	for i := 0; i < maxLevels; i++ {
		candidate := filepath.Join(cur, "src")
		// Confirm candidate contains the harnest Python package marker.
		if regularFileExists(filepath.Join(candidate, "harnest", "__init__.py")) {
			return candidate
		}
		parent := filepath.Dir(cur)
		// Stop walking once the filesystem root is reached.
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

// upsertEnvVar replaces key=... in env or appends it when absent.
func upsertEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		// Replace existing key assignment in place.
		if strings.HasPrefix(entry, prefix) {
			out = append(out, prefix+value)
			replaced = true
			continue
		}
		out = append(out, entry)
	}
	// Append key=value when not previously present in env.
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

// validatePythonSyntax parses text with Python's ast.parse without executing it.
func (s *Store) validatePythonSyntax(ctx context.Context, text string) error {
	return s.runPythonBridge(ctx, map[string]any{
		"action": "ast_parse",
		"text":   text,
	}, nil)
}

// pythonFormDescribe invokes harnest.playground_forms.form_description(text, line).
func (s *Store) pythonFormDescribe(ctx context.Context, text string, line int) (map[string]any, error) {
	var out map[string]any
	err := s.runPythonBridge(ctx, map[string]any{
		"action": "form_describe",
		"text":   text,
		"line":   line,
	}, &out)
	return out, err
}

// pythonFormPatch invokes harnest.playground_forms.patch_form(text, line, fields, workflow).
func (s *Store) pythonFormPatch(ctx context.Context, text string, line int, fields, workflow map[string]any) (string, error) {
	var out struct {
		Text string `json:"text"`
	}
	err := s.runPythonBridge(ctx, map[string]any{
		"action":   "form_patch",
		"text":     text,
		"line":     line,
		"fields":   fields,
		"workflow": workflow,
	}, &out)
	return out.Text, err
}

// pythonInspectWorkspace invokes harnest.playground_studio.PlaygroundStudioService(root, mode=mode).projection.
func (s *Store) pythonInspectWorkspace(root, mode string) (*studioSnapshot, error) {
	var raw struct {
		SourceDigest string             `json:"source_digest"`
		Files        []studioFile       `json:"files"`
		Blocks       []studioBlock      `json:"blocks"`
		Connections  []studioConnection `json:"connections"`
		Diagnostics  []studioDiagnostic `json:"diagnostics"`
	}
	err := s.runPythonBridge(context.Background(), map[string]any{
		"action": "inspect",
		"path":   root,
		"mode":   mode,
	}, &raw)
	// Return error so caller can fall back or surface 422 as appropriate.
	if err != nil {
		return nil, err
	}
	scopes, _ := deriveScopesFromBlocks(root, raw.Blocks)
	return &studioSnapshot{
		Framework:    detectDocumentFramework(s.cfg.Document, root),
		Mode:         mode,
		SourceDigest: raw.SourceDigest,
		Scopes:       scopes,
		Files:        raw.Files,
		Blocks:       raw.Blocks,
		Connections:  raw.Connections,
		Diagnostics:  raw.Diagnostics,
	}, nil
}

// generatePythonMCPSource invokes harnest.playground_authoring.mcp_source for agent.py projects.
func (s *Store) generatePythonMCPSource(ctx context.Context, name string, spec agentir.MCPServerSpec, tokenEnv string) (string, error) {
	endpoint, args, err := extractPythonMCPEndpointAndArgs(spec)
	// Propagate transport endpoint extraction errors.
	if err != nil {
		return "", err
	}
	resolvedTokenEnv := resolveTokenEnvForPython(tokenEnv, spec.HeadersEnv)
	var toolsArg any
	// Forward explicit tool allowlists (including empty slice []) while leaving nil when unset.
	if spec.AllowTools != nil {
		toolsArg = spec.AllowTools
	}
	var out struct {
		Text string `json:"text"`
	}
	err = s.runPythonBridge(ctx, map[string]any{
		"action":    "mcp_source",
		"name":      name,
		"transport": spec.Transport,
		"endpoint":  endpoint,
		"arguments": args,
		"tools":     toolsArg,
		"token_env": resolvedTokenEnv,
	}, &out)
	return out.Text, err
}

// extractPythonMCPEndpointAndArgs extracts (command[0], command[1:]) for stdio or (*URL, nil) for HTTP.
func extractPythonMCPEndpointAndArgs(spec agentir.MCPServerSpec) (string, []string, error) {
	// Split stdio command slice into executable and extra arguments.
	if spec.Transport == mcpTransportStdio {
		if len(spec.Command) == 0 {
			return "", nil, newStatusError(http.StatusUnprocessableEntity, "MCP stdio transport requires a command")
		}
		return spec.Command[0], spec.Command[1:], nil
	}
	// Require streamable_http for v0.5.1 Python mcp_source factory generation.
	if spec.URL == nil || strings.TrimSpace(*spec.URL) == "" {
		return "", nil, newStatusError(http.StatusUnprocessableEntity, "Enter an HTTP(S) URL without embedded credentials")
	}
	return fmt.Sprint(*spec.URL), []string{}, nil
}

// resolveTokenEnvForPython extracts an environment variable identifier from tokenEnv or Authorization headersEnv.
func resolveTokenEnvForPython(tokenEnv string, headersEnv map[string]string) string {
	// Prefer explicit token_env when supplied on ConnectionWrite.
	if tokenEnv != "" {
		return tokenEnv
	}
	authSpec := strings.TrimSpace(headersEnv["Authorization"])
	// Extract VAR from "Bearer ${VAR}" or bare "VAR" when AddMCP was called programmatically.
	if m := envTemplatePattern.FindStringSubmatch(authSpec); len(m) == 2 {
		return m[1]
	}
	// Accept bare environment variable identifiers directly.
	if envVarNamePattern.MatchString(authSpec) {
		return authSpec
	}
	return ""
}
