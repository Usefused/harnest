// Package devstudio validates authored YAML, JSON, TOML, Python, and MCP specifications
// before atomic workspace writes so invalid syntax or literal secrets are never persisted.
package devstudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/agentir"
)

var (
	// envVarNamePattern matches valid POSIX environment variable names referenced in headersEnv or env maps.
	envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// envTemplatePattern matches safe "${VAR}" or "<Scheme> ${VAR}" header templates without embedded literal secrets.
	envTemplatePattern = regexp.MustCompile(`^(?:[A-Za-z]+[ ]+)?\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)
)

// validateDocument checks syntax and schema invariants for relPath before writing text to disk.
func (s *Store) validateDocument(ctx context.Context, relPath, text string) error {
	baseName := path.Base(relPath)
	ext := strings.ToLower(path.Ext(baseName))
	var err error
	// Dispatch format-specific static validation without executing authored code.
	switch ext {
	case ".yaml", ".yml":
		// Parse YAML AST and reject duplicate mapping keys.
		err = validateYAMLText(text)
	case ".json":
		// Parse JSON rejecting duplicate keys and enforce eval suite/config schemas.
		err = validateJSONDocument(baseName, text)
	case ".toml":
		// Verify TOML syntax for pyproject.toml or manifest edits.
		err = validateTOMLText(text)
	case ".py":
		// Parse Python AST in an isolated subprocess without importing user modules.
		err = s.validatePythonSyntax(ctx, text)
	default:
		return nil
	}
	// Wrap validation failures into v0.5.1 HTTP 422 responses naming the target file.
	if err != nil {
		return newStatusError(http.StatusUnprocessableEntity, fmt.Sprintf("Invalid %s: %v", baseName, err))
	}
	return nil
}

// validateYAMLText parses YAML into a Node tree, rejecting syntax errors, multiple documents, and duplicate mapping keys.
func validateYAMLText(text string) error {
	// Allow empty YAML files identically to yaml.safe_load("").
	if strings.TrimSpace(text) == "" {
		return nil
	}
	dec := yaml.NewDecoder(strings.NewReader(text))
	var root yaml.Node
	// Fail on malformed YAML tokens or indentation errors.
	if err := dec.Decode(&root); err != nil {
		return err
	}
	var trailing yaml.Node
	// Reject multi-document YAML streams so each resource file defines one entity.
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("multiple YAML documents are not allowed")
	}
	return checkUniqueYAMLKeys(&root)
}

// checkUniqueYAMLKeys recursively verifies that no YAML MappingNode repeats a scalar key.
func checkUniqueYAMLKeys(node *yaml.Node) error {
	// Nil nodes require no structural validation.
	if node == nil {
		return nil
	}
	// Check duplicate keys at this mapping level before descending into child values.
	if node.Kind == yaml.MappingNode {
		if err := verifyMappingKeys(node); err != nil {
			return err
		}
	}
	for _, child := range node.Content {
		// Propagate duplicate key errors from nested mappings or sequences.
		if err := checkUniqueYAMLKeys(child); err != nil {
			return err
		}
	}
	return nil
}

// verifyMappingKeys ensures all key nodes in a yaml.MappingNode are unique.
func verifyMappingKeys(mapping *yaml.Node) error {
	seen := make(map[string]bool, len(mapping.Content)/2)
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i].Value
		// Reject repeated keys rather than silently shadowing earlier authored fields.
		if seen[key] {
			return fmt.Errorf("duplicate YAML key %q", key)
		}
		seen[key] = true
	}
	return nil
}

// validateTOMLText verifies that text is syntactically valid TOML.
func validateTOMLText(text string) error {
	var parsed map[string]any
	return toml.Unmarshal([]byte(text), &parsed)
}

// validateJSONDocument parses JSON with duplicate-key rejection and runs eval suite/config checks when applicable.
func validateJSONDocument(baseName, text string) error {
	val, err := parseUniqueJSON(text)
	// Reject malformed JSON or duplicate object keys immediately.
	if err != nil {
		return err
	}
	// Apply ADK-compatible eval suite invariants to *.evalset.json files.
	if strings.HasSuffix(baseName, ".evalset.json") {
		expectedID := strings.TrimSuffix(baseName, ".evalset.json")
		return validateEvalSetPayload(val, expectedID)
	}
	// Apply eval criteria object checks to test_config.json and *.test_config.json sidecars.
	if baseName == "test_config.json" || strings.HasSuffix(baseName, ".test_config.json") {
		return validateEvalConfigPayload(val)
	}
	return nil
}

// parseUniqueJSON decodes a single JSON value while rejecting duplicate object keys at every nesting depth.
func parseUniqueJSON(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	val, err := readUniqueJSONValue(dec)
	// Surface syntax or duplicate-key errors from the root value.
	if err != nil {
		return nil, err
	}
	// Ensure no extra trailing tokens follow the root JSON value.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("unexpected trailing JSON data")
	}
	return val, nil
}

// readUniqueJSONValue reads the next JSON value from dec, enforcing unique keys on JSON objects.
func readUniqueJSONValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	// Propagate EOF or lexical errors directly.
	if err != nil {
		return nil, err
	}
	delim, isDelim := tok.(json.Delim)
	// Return scalar strings, numbers, booleans, and nulls directly.
	if !isDelim {
		return tok, nil
	}
	// Dispatch JSON object and JSON array container parsing.
	if delim == '{' {
		return readUniqueJSONObject(dec)
	}
	return readUniqueJSONArray(dec)
}

// readUniqueJSONObject reads a JSON object after '{' and rejects duplicate member names.
func readUniqueJSONObject(dec *json.Decoder) (map[string]any, error) {
	obj := make(map[string]any)
	for dec.More() {
		keyTok, err := dec.Token()
		// Fail if an object member key token cannot be decoded.
		if err != nil {
			return nil, err
		}
		key, _ := keyTok.(string)
		// Reject duplicate object keys matching v0.5.1 _reject_duplicate_json_keys.
		if _, exists := obj[key]; exists {
			return nil, fmt.Errorf("duplicate JSON key %q", key)
		}
		val, err := readUniqueJSONValue(dec)
		// Fail if the member value is malformed.
		if err != nil {
			return nil, err
		}
		obj[key] = val
	}
	// Consume the closing '}' delimiter.
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return obj, nil
}

// readUniqueJSONArray reads a JSON array after '[' while validating nested objects for duplicate keys.
func readUniqueJSONArray(dec *json.Decoder) ([]any, error) {
	items := []any{}
	for dec.More() {
		item, err := readUniqueJSONValue(dec)
		// Propagate syntax or duplicate-key errors from array elements.
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	// Consume the closing ']' delimiter.
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return items, nil
}

// validateEvalSetPayload verifies eval_set_id matches expectedID and every eval case carries a unique evalId.
func validateEvalSetPayload(raw any, expectedID string) error {
	obj, ok := raw.(map[string]any)
	// Require a top-level JSON object for eval suite files.
	if !ok {
		return fmt.Errorf("eval suite must be a JSON object")
	}
	suiteID := firstStringField(obj, "eval_set_id", "evalSetId")
	// Require eval_set_id to match the filename stem so suite discovery stays unambiguous.
	if suiteID != expectedID {
		return fmt.Errorf("eval_set_id must match the filename")
	}
	casesRaw, hasCases := lookupAnyField(obj, "eval_cases", "evalCases")
	cases, ok := casesRaw.([]any)
	// Require an explicit eval_cases array on every suite document.
	if !hasCases || !ok {
		return fmt.Errorf("eval_cases must be a JSON array")
	}
	return validateUniqueEvalCaseIDs(cases)
}

// validateUniqueEvalCaseIDs confirms every element of cases is an object with a unique non-empty eval_id/evalId.
func validateUniqueEvalCaseIDs(cases []any) error {
	seen := make(map[string]bool, len(cases))
	for _, item := range cases {
		caseObj, ok := item.(map[string]any)
		// Reject non-object items inside eval_cases.
		if !ok {
			return fmt.Errorf("each eval case must be a JSON object")
		}
		id := strings.TrimSpace(firstStringField(caseObj, "eval_id", "evalId"))
		// Require a non-empty case identifier.
		if id == "" {
			return fmt.Errorf("each eval case requires eval_id or evalId")
		}
		// Reject duplicate case IDs within the same suite matching v0.5.1 validation.
		if seen[id] {
			return fmt.Errorf("Case IDs must be unique within the suite")
		}
		seen[id] = true
	}
	return nil
}

// validateEvalConfigPayload verifies test_config.json contains a JSON object with an optional criteria object.
func validateEvalConfigPayload(raw any) error {
	obj, ok := raw.(map[string]any)
	// Require a JSON object root for test_config.json.
	if !ok {
		return fmt.Errorf("eval config must be a JSON object")
	}
	// When criteria is present, ensure it is a JSON object mapping metric names to thresholds/configs.
	if crit, exists := obj["criteria"]; exists {
		if _, isObj := crit.(map[string]any); !isObj {
			return fmt.Errorf("criteria must be a JSON object")
		}
	}
	return nil
}

// firstStringField returns the first non-empty string value found under keys in obj.
func firstStringField(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		// Return the first matching string field value.
		if s, ok := obj[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// lookupAnyField returns the value and presence flag for the first existing key in obj.
func lookupAnyField(obj map[string]any, keys ...string) (any, bool) {
	for _, k := range keys {
		// Check each candidate key alias in priority order.
		if v, exists := obj[k]; exists {
			return v, true
		}
	}
	return nil, false
}

// validateMCPSpec enforces transport requirements, credential-free HTTP(S) URLs, and secret-free headersEnv bindings.
func validateMCPSpec(name string, spec agentir.MCPServerSpec) (agentir.MCPServerSpec, error) {
	// Validate the server identifier before checking transport parameters.
	if _, err := requireName(name); err != nil {
		return agentir.MCPServerSpec{}, err
	}
	// Default omitted transport to streamable_http matching ConnectionWrite in v0.5.1.
	if strings.TrimSpace(spec.Transport) == "" {
		spec.Transport = mcpTransportStreamableHTTP
	}
	// Validate transport-specific endpoint or command arguments.
	if err := validateMCPTransportFields(spec); err != nil {
		return agentir.MCPServerSpec{}, err
	}
	// Reject literal secret tokens in headersEnv so mcp/<name>.yaml stays secret-free.
	if err := validateSafeHeadersEnv(spec.HeadersEnv); err != nil {
		return agentir.MCPServerSpec{}, err
	}
	return spec, nil
}

const (
	mcpTransportStreamableHTTP = "streamable_http"
	mcpTransportSSE            = "sse"
	mcpTransportStdio          = "stdio"
)

// validateMCPTransportFields verifies HTTP(S) URLs or stdio command slices on spec.
func validateMCPTransportFields(spec agentir.MCPServerSpec) error {
	// Dispatch transport validation by canonical IR transport name.
	switch spec.Transport {
	case mcpTransportStreamableHTTP, mcpTransportSSE:
		rawURL := ""
		// Dereference URL pointer when provided.
		if spec.URL != nil {
			rawURL = strings.TrimSpace(*spec.URL)
		}
		return validateSafeHTTPURL(rawURL)
	case mcpTransportStdio:
		// Require at least an executable name in spec.Command for stdio servers.
		if len(spec.Command) == 0 || strings.TrimSpace(spec.Command[0]) == "" {
			return newStatusError(http.StatusUnprocessableEntity, "MCP stdio transport requires a command")
		}
		return nil
	default:
		return newStatusError(http.StatusUnprocessableEntity, fmt.Sprintf("Unsupported MCP transport %q", spec.Transport))
	}
}

// validateSafeHTTPURL checks that rawURL is an http/https URL with a hostname and no embedded userinfo credentials.
func validateSafeHTTPURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	// Reject unparseable URLs or non-HTTP(S) schemes matching v0.5.1 mcp_source.
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return newStatusError(http.StatusUnprocessableEntity, "Enter an HTTP(S) URL without embedded credentials")
	}
	// Reject missing hostnames or embedded username:password@host credentials.
	if parsed.Hostname() == "" || parsed.User != nil {
		return newStatusError(http.StatusUnprocessableEntity, "Enter an HTTP(S) URL without embedded credentials")
	}
	return nil
}

// validateSafeHeadersEnv verifies every headersEnv entry references an environment variable rather than a literal secret.
func validateSafeHeadersEnv(headersEnv map[string]string) error {
	for header, val := range headersEnv {
		trimmedHeader := strings.TrimSpace(header)
		trimmedVal := strings.TrimSpace(val)
		// Reject blank header names or blank env bindings.
		if trimmedHeader == "" || trimmedVal == "" {
			return newStatusError(http.StatusUnprocessableEntity, "MCP header environment bindings must be non-empty")
		}
		// Require either a bare env var name (FOO_TOKEN) or a clean env template ("Bearer ${FOO_TOKEN}").
		if !envVarNamePattern.MatchString(trimmedVal) && !envTemplatePattern.MatchString(trimmedVal) {
			return newStatusError(http.StatusUnprocessableEntity, "MCP headersEnv must reference environment variables, never literal secrets")
		}
	}
	return nil
}

// renderNativeMCPYAML encodes spec into deterministic declarative YAML verifiable by agentir strict YAML decoding.
func renderNativeMCPYAML(spec agentir.MCPServerSpec) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	// Marshal spec using canonical MCPServerSpec YAML tags.
	if err := enc.Encode(spec); err != nil {
		return "", newStatusError(http.StatusUnprocessableEntity, fmt.Sprintf("Encode MCP YAML: %v", err))
	}
	_ = enc.Close()
	// Verify round-trip strict decoding against agentir.MCPServerSpec before writing to disk.
	var verify agentir.MCPServerSpec
	dec := yaml.NewDecoder(bytes.NewReader(buf.Bytes()))
	dec.KnownFields(true)
	// Fail closed if generated YAML fails strict schema verification.
	if err := dec.Decode(&verify); err != nil {
		return "", newStatusError(http.StatusUnprocessableEntity, fmt.Sprintf("Invalid MCP YAML: %v", err))
	}
	return buf.String(), nil
}
