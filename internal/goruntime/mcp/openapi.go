// File openapi.go adapts OpenAPI 3.0/3.1 specifications into MCP-compatible tool schemas and HTTP executors.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// OpenAPIClientOptions configures OpenAPI-to-MCP conversion, env headers, filtering, and outbound URL policy.
type OpenAPIClientOptions struct {
	BaseURL          string
	Headers          map[string]string
	HeadersEnv       map[string]string
	OperationIDs     []string
	DenyOperationIDs []string
	Prefix           string
	HTTPClient       *http.Client
	URLChecker       func(rawURL string) error
	Timeout          time.Duration
}

// openAPIOperation stores HTTP dispatch metadata for one generated tool.
type openAPIOperation struct {
	name       string
	method     string
	path       string
	pathParams map[string]struct{}
	queryParam map[string]struct{}
	hasBody    bool
}

// OpenAPIClient exposes filtered OpenAPI 3.0/3.1 operations as callable contract.ToolSchemas.
type OpenAPIClient struct {
	baseURL    string
	headers    map[string]string
	client     *http.Client
	urlChecker func(string) error
	timeout    time.Duration
	tools      []contract.ToolSchema
	ops        map[string]openAPIOperation
}

// openAPIDoc captures the subset of OpenAPI 3.0/3.1 fields required to generate tool definitions.
type openAPIDoc struct {
	Servers []struct {
		URL string `json:"url" yaml:"url"`
	} `json:"servers" yaml:"servers"`
	Paths map[string]map[string]openAPIOperationDoc `json:"paths" yaml:"paths"`
}

// openAPIOperationDoc captures one HTTP operation under an OpenAPI path item.
type openAPIOperationDoc struct {
	OperationID string `json:"operationId" yaml:"operationId"`
	Summary     string `json:"summary" yaml:"summary"`
	Description string `json:"description" yaml:"description"`
	Parameters  []struct {
		Name     string         `json:"name" yaml:"name"`
		In       string         `json:"in" yaml:"in"`
		Required bool           `json:"required" yaml:"required"`
		Schema   map[string]any `json:"schema" yaml:"schema"`
	} `json:"parameters" yaml:"parameters"`
	RequestBody *struct {
		Required bool `json:"required" yaml:"required"`
		Content  map[string]struct {
			Schema map[string]any `json:"schema" yaml:"schema"`
		} `json:"content" yaml:"content"`
	} `json:"requestBody" yaml:"requestBody"`
}

// FromOpenAPI parses an OpenAPI 3.0/3.1 JSON or YAML document into an executable MCP-compatible OpenAPIClient.
func FromOpenAPI(raw []byte, opts OpenAPIClientOptions) (*OpenAPIClient, error) {
	doc, err := parseOpenAPIDoc(raw)
	if err != nil {
		return nil, err
	}
	baseURL := resolveOpenAPIBaseURL(opts.BaseURL, doc)
	if baseURL == "" {
		return nil, fmt.Errorf("openapi client requires base_url or servers[0].url")
	}
	headers, err := resolveCombinedHeaders(opts.Headers, opts.HeadersEnv)
	if err != nil {
		return nil, err
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	tools, ops := compileOpenAPITools(doc, opts)
	return &OpenAPIClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		headers:    headers,
		client:     hc,
		urlChecker: opts.URLChecker,
		timeout:    opts.Timeout,
		tools:      tools,
		ops:        ops,
	}, nil
}

// Tools returns a defensive copy of the generated tool schemas.
func (o *OpenAPIClient) Tools() []contract.ToolSchema {
	out := make([]contract.ToolSchema, len(o.tools))
	copy(out, o.tools)
	return out
}

// CallTool executes the mapped HTTP request for the named OpenAPI tool.
func (o *OpenAPIClient) CallTool(ctx context.Context, name string, args map[string]any) (contract.ToolCallResult, error) {
	op, ok := o.ops[name]
	if !ok {
		return contract.ToolCallResult{}, fmt.Errorf("unknown openapi tool %q", name)
	}
	endpoint, err := buildOpenAPIEndpoint(o.baseURL, op, args)
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	// Enforce outbound URL policy before issuing HTTP requests.
	if o.urlChecker != nil {
		if err := o.urlChecker(endpoint); err != nil {
			return contract.ToolCallResult{}, fmt.Errorf("openapi url denied: %w", err)
		}
	}
	reqCtx, cancel := withOptionalTimeout(ctx, o.timeout)
	defer cancel()
	bodyReader, err := buildOpenAPIRequestBody(op, args)
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	return o.doOpenAPIRequest(reqCtx, op.method, endpoint, bodyReader)
}

// doOpenAPIRequest sends the prepared HTTP call and maps response status/body into ToolCallResult.
func (o *OpenAPIClient) doOpenAPIRequest(ctx context.Context, method, endpoint string, body io.Reader) (contract.ToolCallResult, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range o.headers {
		req.Header.Set(k, v)
	}
	resp, err := o.client.Do(req)
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return contract.ToolCallResult{}, err
	}
	text := string(raw)
	if resp.StatusCode >= 400 {
		return contract.ToolCallResult{Output: text, IsErr: true, Error: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, text)}, nil
	}
	return contract.ToolCallResult{Output: text}, nil
}

// parseOpenAPIDoc accepts either JSON or YAML OpenAPI 3.0/3.1 payloads.
func parseOpenAPIDoc(raw []byte) (openAPIDoc, error) {
	var doc openAPIDoc
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return doc, fmt.Errorf("openapi spec is empty")
	}
	if trimmed[0] == '{' {
		if err := json.Unmarshal(trimmed, &doc); err != nil {
			return doc, fmt.Errorf("decode openapi json: %w", err)
		}
		return doc, nil
	}
	if err := yaml.Unmarshal(trimmed, &doc); err != nil {
		return doc, fmt.Errorf("decode openapi yaml: %w", err)
	}
	return doc, nil
}

// resolveOpenAPIBaseURL prefers explicit opts.BaseURL and falls back to doc.Servers[0].URL.
func resolveOpenAPIBaseURL(override string, doc openAPIDoc) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override)
	}
	if len(doc.Servers) > 0 {
		return strings.TrimSpace(doc.Servers[0].URL)
	}
	return ""
}

// compileOpenAPITools converts permitted HTTP operations into ToolSchemas and dispatch metadata.
func compileOpenAPITools(doc openAPIDoc, opts OpenAPIClientOptions) ([]contract.ToolSchema, map[string]openAPIOperation) {
	allow := toNameSet(opts.OperationIDs)
	deny := toNameSet(opts.DenyOperationIDs)
	pfx := strings.TrimRight(strings.TrimSpace(opts.Prefix), "_")
	var tools []contract.ToolSchema
	ops := make(map[string]openAPIOperation)
	for path, methods := range doc.Paths {
		for method, spec := range methods {
			if !isHTTPMethod(method) {
				continue
			}
			opID := strings.TrimSpace(spec.OperationID)
			if opID == "" {
				opID = strings.ToLower(method) + "_" + sanitizeOpPath(path)
			}
			if !isToolPermitted(opID, allow, deny) {
				continue
			}
			exposed := opID
			if pfx != "" {
				exposed = pfx + "_" + opID
			}
			schema, op := buildToolFromOperation(exposed, method, path, spec)
			tools = append(tools, schema)
			ops[exposed] = op
		}
	}
	return tools, ops
}

// buildToolFromOperation builds one ToolSchema and openAPIOperation descriptor from an OpenAPI operation.
func buildToolFromOperation(exposed, method, path string, spec openAPIOperationDoc) (contract.ToolSchema, openAPIOperation) {
	props := map[string]any{}
	var required []string
	op := openAPIOperation{
		name:       exposed,
		method:     strings.ToUpper(method),
		path:       path,
		pathParams: map[string]struct{}{},
		queryParam: map[string]struct{}{},
	}
	for _, p := range spec.Parameters {
		if p.In == "path" {
			op.pathParams[p.Name] = struct{}{}
		} else if p.In == "query" {
			op.queryParam[p.Name] = struct{}{}
		}
		props[p.Name] = p.Schema
		if p.Required {
			required = append(required, p.Name)
		}
	}
	if spec.RequestBody != nil {
		op.hasBody = true
		props["body"] = map[string]any{"type": "object"}
	}
	desc := spec.Description
	if strings.TrimSpace(desc) == "" {
		desc = spec.Summary
	}
	inputSchema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		inputSchema["required"] = required
	}
	return contract.ToolSchema{Name: exposed, Description: desc, InputSchema: inputSchema}, op
}

// buildOpenAPIEndpoint interpolates path parameters and appends query parameters to baseURL.
func buildOpenAPIEndpoint(baseURL string, op openAPIOperation, args map[string]any) (string, error) {
	resolvedPath := op.path
	for p := range op.pathParams {
		val, ok := args[p]
		if !ok {
			return "", fmt.Errorf("missing required path parameter %q", p)
		}
		resolvedPath = strings.ReplaceAll(resolvedPath, "{"+p+"}", url.PathEscape(fmt.Sprint(val)))
	}
	q := url.Values{}
	for p := range op.queryParam {
		if val, ok := args[p]; ok && val != nil {
			q.Set(p, fmt.Sprint(val))
		}
	}
	endpoint := baseURL + resolvedPath
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	return endpoint, nil
}

// buildOpenAPIRequestBody serializes args["body"] as JSON when the operation accepts a request body.
func buildOpenAPIRequestBody(op openAPIOperation, args map[string]any) (io.Reader, error) {
	if !op.hasBody || args == nil {
		return nil, nil
	}
	bodyVal, ok := args["body"]
	if !ok || bodyVal == nil {
		return nil, nil
	}
	raw, err := json.Marshal(bodyVal)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(raw), nil
}

// isHTTPMethod reports whether method is a standard OpenAPI path-item HTTP verb.
func isHTTPMethod(method string) bool {
	switch strings.ToLower(method) {
	case "get", "post", "put", "patch", "delete", "head", "options":
		return true
	default:
		return false
	}
}

// sanitizeOpPath turns an OpenAPI route path into a safe fallback operation identifier suffix.
func sanitizeOpPath(path string) string {
	r := strings.NewReplacer("/", "_", "{", "", "}", "", "-", "_")
	return strings.Trim(r.Replace(path), "_")
}
