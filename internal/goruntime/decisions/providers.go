// File providers.go implements FixtureDecisionProvider, HTTPDecisionProvider, and the JEV wire-format adapter.
package decisions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

const defaultMaxDecisionBytes = 1024 * 1024

// FixtureDecisionProvider serves deterministic DecisionResults for unit tests and local evaluation.
type FixtureDecisionProvider struct {
	mu      sync.RWMutex
	byName  map[string]contract.DecisionResult
	byKind  map[contract.DecisionKind]contract.DecisionResult
	handler func(ctx context.Context, req contract.DecisionRequest) (contract.DecisionResult, error)
}

// NewFixtureDecisionProvider creates a FixtureDecisionProvider supporting predicate, choice, and score decisions.
func NewFixtureDecisionProvider() *FixtureDecisionProvider {
	return &FixtureDecisionProvider{
		byName: make(map[string]contract.DecisionResult),
		byKind: make(map[contract.DecisionKind]contract.DecisionResult),
	}
}

// RegisterName binds a canned DecisionResult to a specific request Name.
func (f *FixtureDecisionProvider) RegisterName(name string, res contract.DecisionResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byName[strings.TrimSpace(name)] = res
}

// RegisterKind binds a fallback DecisionResult to a DecisionKind.
func (f *FixtureDecisionProvider) RegisterKind(kind contract.DecisionKind, res contract.DecisionResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byKind[kind] = res
}

// SetHandler registers a dynamic callback overriding static fixture lookups.
func (f *FixtureDecisionProvider) SetHandler(fn func(ctx context.Context, req contract.DecisionRequest) (contract.DecisionResult, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handler = fn
}

// Capabilities reports full support for all canonical DecisionKinds.
func (f *FixtureDecisionProvider) Capabilities() contract.DecisionCapabilities {
	return contract.DecisionCapabilities{
		Kinds:          []contract.DecisionKind{contract.DecisionKindPredicate, contract.DecisionKindChoice, contract.DecisionKindScore},
		SupportsScores: true,
	}
}

// Decide resolves a fixture response by custom handler, exact Name, or DecisionKind fallback.
func (f *FixtureDecisionProvider) Decide(ctx context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
	f.mu.RLock()
	handler := f.handler
	byName, hasName := f.byName[strings.TrimSpace(req.Name)]
	byKind, hasKind := f.byKind[req.Kind]
	f.mu.RUnlock()
	if handler != nil {
		return handler(ctx, req)
	}
	if hasName {
		return byName, nil
	}
	if hasKind {
		return byKind, nil
	}
	return contract.DecisionResult{}, fmt.Errorf("no fixture decision for name=%q kind=%q", req.Name, req.Kind)
}

// HTTPDecisionProvider evaluates typed decisions by posting JSON DecisionRequests to an HTTP/LLM backend.
type HTTPDecisionProvider struct {
	endpoint   string
	client     *http.Client
	headers    map[string]string
	urlChecker func(string) error
	maxBytes   int64
}

// HTTPProviderOption configures optional HTTPDecisionProvider settings.
type HTTPProviderOption func(*HTTPDecisionProvider)

// WithHTTPClient overrides the default HTTP client.
func WithHTTPClient(hc *http.Client) HTTPProviderOption {
	return func(p *HTTPDecisionProvider) {
		if hc != nil {
			p.client = hc
		}
	}
}

// WithHeaders attaches request headers (such as Authorization) to outbound decision calls.
func WithHeaders(headers map[string]string) HTTPProviderOption {
	return func(p *HTTPDecisionProvider) {
		if len(headers) == 0 {
			return
		}
		cp := make(map[string]string, len(headers))
		for k, v := range headers {
			cp[k] = v
		}
		p.headers = cp
	}
}

// WithURLChecker enforces an outbound URL policy check before every HTTP decision request.
func WithURLChecker(fn func(string) error) HTTPProviderOption {
	return func(p *HTTPDecisionProvider) {
		p.urlChecker = fn
	}
}

// NewHTTPDecisionProvider constructs an HTTP-backed contract.DecisionProvider targeting endpoint.
func NewHTTPDecisionProvider(endpoint string, opts ...HTTPProviderOption) (*HTTPDecisionProvider, error) {
	trimmed := strings.TrimSpace(endpoint)
	if trimmed == "" {
		return nil, errors.New("decision HTTP endpoint must be non-empty")
	}
	p := &HTTPDecisionProvider{
		endpoint: trimmed,
		client:   &http.Client{Timeout: 15 * time.Second},
		maxBytes: defaultMaxDecisionBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p, nil
}

// Capabilities reports support for predicate, choice, and score decisions.
func (p *HTTPDecisionProvider) Capabilities() contract.DecisionCapabilities {
	return contract.DecisionCapabilities{
		Kinds:          []contract.DecisionKind{contract.DecisionKindPredicate, contract.DecisionKindChoice, contract.DecisionKindScore},
		SupportsScores: true,
	}
}

// Decide posts req as JSON to the configured endpoint and decodes a contract.DecisionResult.
func (p *HTTPDecisionProvider) Decide(ctx context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
	var out contract.DecisionResult
	if err := postJSON(ctx, p.client, p.endpoint, p.headers, p.urlChecker, p.maxBytes, req, &out); err != nil {
		return contract.DecisionResult{}, err
	}
	if out.Kind == "" {
		out.Kind = req.Kind
	}
	return out, nil
}

// JEVRequest models the JSON Evaluation Vocabulary (JEV) wire request envelope.
type JEVRequest struct {
	JEVVersion   string   `json:"jev_version"`
	QuestionID   string   `json:"question_id,omitempty"`
	QuestionType string   `json:"question_type"`
	Instructions string   `json:"instructions"`
	Input        any      `json:"input,omitempty"`
	Options      []string `json:"options,omitempty"`
	MinScore     *float64 `json:"min_score,omitempty"`
	MaxScore     *float64 `json:"max_score,omitempty"`
	SystemOne    bool     `json:"system_one,omitempty"`
}

// JEVBatchRequest wraps one or more typed decision items for JEV system_one batch endpoints.
type JEVBatchRequest struct {
	JEVVersion string       `json:"jev_version"`
	SystemOne  bool         `json:"system_one"`
	Items      []JEVRequest `json:"items"`
}

// JEVResponse models the JSON Evaluation Vocabulary (JEV) wire response envelope.
type JEVResponse struct {
	JEVVersion    string             `json:"jev_version"`
	QuestionType  string             `json:"question_type"`
	Verdict       any                `json:"verdict"`
	Confidence    *float64           `json:"confidence,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Rationale     string             `json:"rationale,omitempty"`
}

// JEVProvider adapts a JEV-compatible HTTP endpoint into a contract.DecisionProvider.
type JEVProvider struct {
	endpoint   string
	client     *http.Client
	headers    map[string]string
	urlChecker func(string) error
	maxBytes   int64
}

// NewJEVProvider constructs a JEV adapter targeting endpoint.
func NewJEVProvider(endpoint string, opts ...HTTPProviderOption) (*JEVProvider, error) {
	httpProv, err := NewHTTPDecisionProvider(endpoint, opts...)
	if err != nil {
		return nil, err
	}
	return &JEVProvider{
		endpoint:   httpProv.endpoint,
		client:     httpProv.client,
		headers:    httpProv.headers,
		urlChecker: httpProv.urlChecker,
		maxBytes:   httpProv.maxBytes,
	}, nil
}

// Capabilities reports support for predicate, choice, and score decisions over JEV.
func (j *JEVProvider) Capabilities() contract.DecisionCapabilities {
	return contract.DecisionCapabilities{
		Kinds:          []contract.DecisionKind{contract.DecisionKindPredicate, contract.DecisionKindChoice, contract.DecisionKindScore},
		SupportsScores: true,
	}
}

// Decide encodes req as a JEVRequest, invokes the endpoint, and translates JEVResponse into DecisionResult.
func (j *JEVProvider) Decide(ctx context.Context, req contract.DecisionRequest) (contract.DecisionResult, error) {
	jevReq := JEVRequest{
		JEVVersion:   "1.0",
		QuestionID:   req.Name,
		QuestionType: string(req.Kind),
		Instructions: req.Prompt,
		Input:        req.Input,
		Options:      append([]string(nil), req.Choices...),
		MinScore:     req.MinScore,
		MaxScore:     req.MaxScore,
	}
	var jevResp JEVResponse
	if err := postJSON(ctx, j.client, j.endpoint, j.headers, j.urlChecker, j.maxBytes, jevReq, &jevResp); err != nil {
		return contract.DecisionResult{}, err
	}
	return decodeJEVResponse(req.Kind, jevResp)
}

// decodeJEVResponse converts a typed JEV verdict payload into a canonical contract.DecisionResult.
func decodeJEVResponse(kind contract.DecisionKind, resp JEVResponse) (contract.DecisionResult, error) {
	out := contract.DecisionResult{
		Kind:       kind,
		Confidence: resp.Confidence,
		Rationale:  resp.Rationale,
	}
	if len(resp.Probabilities) > 0 {
		out.Metadata = map[string]any{"probabilities": resp.Probabilities}
	}
	switch kind {
	case contract.DecisionKindPredicate:
		val, ok := resp.Verdict.(bool)
		if !ok {
			return contract.DecisionResult{}, fmt.Errorf("jev predicate verdict must be boolean, got %T", resp.Verdict)
		}
		out.Predicate = &val
	case contract.DecisionKindChoice:
		val, ok := resp.Verdict.(string)
		if !ok || strings.TrimSpace(val) == "" {
			return contract.DecisionResult{}, fmt.Errorf("jev choice verdict must be non-empty string, got %T", resp.Verdict)
		}
		out.Choice = strings.TrimSpace(val)
	case contract.DecisionKindScore:
		val, ok := resp.Verdict.(float64)
		if !ok {
			return contract.DecisionResult{}, fmt.Errorf("jev score verdict must be number, got %T", resp.Verdict)
		}
		out.Score = &val
	default:
		return contract.DecisionResult{}, fmt.Errorf("unsupported decision kind %q", kind)
	}
	return out, nil
}

// postJSON performs a policy-checked bounded JSON POST request and decodes the response body into target.
func postJSON(ctx context.Context, client *http.Client, endpoint string, headers map[string]string, urlChecker func(string) error, maxBytes int64, payload, target any) error {
	if err := checkDecisionURL(urlChecker, endpoint); err != nil {
		return err
	}
	req, err := newDecisionJSONRequest(ctx, endpoint, headers, payload)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeDecisionResponse(resp, maxBytes, target)
}

// checkDecisionURL enforces an optional outbound URL policy check.
func checkDecisionURL(urlChecker func(string) error, endpoint string) error {
	if urlChecker == nil {
		return nil
	}
	if err := urlChecker(endpoint); err != nil {
		return fmt.Errorf("decision url denied: %w", err)
	}
	return nil
}

// newDecisionJSONRequest builds a JSON POST HTTP request with configured headers.
func newDecisionJSONRequest(ctx context.Context, endpoint string, headers map[string]string, payload any) (*http.Request, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req, nil
}

// decodeDecisionResponse reads a size-bounded 2xx HTTP body and decodes JSON into target.
func decodeDecisionResponse(resp *http.Response, maxBytes int64, target any) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxBytes {
		return fmt.Errorf("decision response exceeds %d bytes", maxBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("decision endpoint returned HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(raw, target)
}
