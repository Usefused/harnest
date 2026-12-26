// Package llm implements a native Azure OpenAI Chat Completions and Responses API client supporting api-key and Entra ID bearer auth.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// defaultAzureAPIVersion pins the default Azure OpenAI REST API version when unspecified.
const defaultAzureAPIVersion = "2024-10-21"

func init() {
	factory := func(cfg ModelConfig, hc *http.Client) (Client, error) {
		return NewAzureClient(cfg, hc), nil
	}
	RegisterModelProvider("azure", factory)
	RegisterModelProvider("azure_openai", factory)
}

// AzureClient invokes Azure OpenAI deployment Chat Completions endpoints with streaming and non-streaming support.
type AzureClient struct {
	cfg        ModelConfig
	httpClient *http.Client
}

// NewAzureClient constructs an AzureClient backed by hc or a default streaming HTTP client.
func NewAzureClient(cfg ModelConfig, hc *http.Client) *AzureClient {
	// Default to a generous client timeout for long-running streaming completions.
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	return &AzureClient{cfg: cfg, httpClient: hc}
}

// Stream invokes the Azure OpenAI deployment endpoint and aggregates SSE or JSON chat completions.
func (c *AzureClient) Stream(ctx context.Context, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	cfg := mergeAzureConfig(c.cfg, req.Model)
	endpoint, err := buildAzureEndpoint(cfg)
	// Fail fast when neither BaseURL nor AZURE_OPENAI_ENDPOINT was configured.
	if err != nil {
		return StreamResult{}, err
	}
	req.Model = cfg
	resp, err := doJSONWithRetry(ctx, c.httpClient, cfg, func() (*http.Request, error) {
		return newAzureRequest(ctx, endpoint, req)
	})
	// Propagate terminal HTTP or retry failures.
	if err != nil {
		return StreamResult{}, err
	}
	defer resp.Body.Close()
	return decodeAzureResponse(resp, cfg.APIStyle, emit)
}

// Complete invokes Azure OpenAI chat completions or responses expecting a non-streaming JSON response.
func (c *AzureClient) Complete(ctx context.Context, req StreamRequest) (StreamResult, error) {
	cfg := mergeAzureConfig(c.cfg, req.Model)
	endpoint, err := buildAzureEndpoint(cfg)
	if err != nil {
		return StreamResult{}, err
	}
	req.Model = cfg
	resp, err := doJSONWithRetry(ctx, c.httpClient, cfg, func() (*http.Request, error) {
		payload := buildAzurePayloadMap(req, false)
		httpReq, reqErr := buildAzureHTTPRequest(endpoint, cfg)
		if reqErr != nil {
			return nil, reqErr
		}
		return finalizeRequestWithLifecycle(ctx, cfg, httpReq, payload)
	})
	if err != nil {
		return StreamResult{}, err
	}
	defer resp.Body.Close()
	return decodeAzureJSONByStyle(resp, cfg.APIStyle)
}

// newAzureRequest builds a streaming Azure OpenAI Chat Completions or Responses POST request.
func newAzureRequest(ctx context.Context, endpoint string, req StreamRequest) (*http.Request, error) {
	httpReq, err := buildAzureHTTPRequest(endpoint, req.Model)
	if err != nil {
		return nil, err
	}
	return finalizeRequestWithLifecycle(ctx, req.Model, httpReq, buildAzurePayloadMap(req, true))
}

// buildAzurePayloadMap constructs either a Responses or Chat Completions JSON body and attaches prompt_cache_key.
func buildAzurePayloadMap(req StreamRequest, stream bool) map[string]any {
	var payload map[string]any
	// Select OpenAI Responses wire format when APIStyle is explicitly "responses".
	if req.Model.APIStyle == APIStyleResponses {
		payload = buildResponsesPayloadMap(req)
		if !stream {
			payload["stream"] = false
		}
	} else {
		payload = buildChatPayloadMap(req)
		if !stream {
			payload["stream"] = false
			delete(payload, "stream_options")
		}
	}
	// Attach a deterministic prompt_cache_key when prompt caching is enabled on Azure OpenAI.
	if req.Model.PromptCache {
		payload["prompt_cache_key"] = firstNonEmpty(req.Model.AzureDeployment, firstNonEmpty(req.Model.Model, "harnest-default"))
	}
	return payload
}

// buildAzureHTTPRequest creates an HTTP POST request with either Entra ID Bearer token or api-key header.
func buildAzureHTTPRequest(endpoint string, cfg ModelConfig) (*http.Request, error) {
	httpReq, err := http.NewRequest(http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")
	bearer := firstNonEmpty(cfg.AzureBearerToken, strings.TrimSpace(os.Getenv("AZURE_OPENAI_AD_TOKEN")))
	// Prefer Entra ID Bearer auth when configured; otherwise use Azure api-key header.
	if bearer != "" {
		httpReq.Header.Set("Authorization", "Bearer "+bearer)
	} else if key := firstNonEmpty(cfg.APIKey, strings.TrimSpace(os.Getenv("AZURE_OPENAI_API_KEY"))); key != "" {
		httpReq.Header.Set("api-key", key)
	}
	applyCustomHeaders(httpReq, cfg.Headers)
	return httpReq, nil
}

// mergeAzureConfig overlays per-request model settings onto the client's Azure defaults.
func mergeAzureConfig(base, reqCfg ModelConfig) ModelConfig {
	out := reqCfg
	out.BaseURL = firstNonEmpty(reqCfg.BaseURL, base.BaseURL)
	out.Model = firstNonEmpty(reqCfg.Model, base.Model)
	out.APIKey = firstNonEmpty(reqCfg.APIKey, base.APIKey)
	out.APIStyle = firstNonEmpty(reqCfg.APIStyle, base.APIStyle)
	out.PromptCache = reqCfg.PromptCache || base.PromptCache
	out.AzureDeployment = firstNonEmpty(reqCfg.AzureDeployment, base.AzureDeployment)
	out.AzureAPIVersion = firstNonEmpty(reqCfg.AzureAPIVersion, base.AzureAPIVersion)
	out.AzureBearerToken = firstNonEmpty(reqCfg.AzureBearerToken, base.AzureBearerToken)
	return out
}

// buildAzureEndpoint constructs the Azure OpenAI Chat Completions or Responses API endpoint URL.
func buildAzureEndpoint(cfg ModelConfig) (string, error) {
	base := strings.TrimRight(firstNonEmpty(cfg.BaseURL, strings.TrimSpace(os.Getenv("AZURE_OPENAI_ENDPOINT"))), "/")
	// Require a base resource URL since Azure endpoints are resource-specific.
	if base == "" {
		return "", fmt.Errorf("azure openai requires BaseURL or AZURE_OPENAI_ENDPOINT")
	}
	// Preserve caller URL verbatim if it already targets a full deployment or v1 responses route.
	if strings.Contains(base, "/openai/deployments/") || strings.Contains(base, "/openai/v1/responses") {
		return base, nil
	}
	// Route Responses API calls through deployment path when both deployment and version are explicit, else /openai/v1/responses.
	if cfg.APIStyle == APIStyleResponses {
		return buildAzureResponsesEndpoint(base, cfg), nil
	}
	deployment := firstNonEmpty(cfg.AzureDeployment, firstNonEmpty(strings.TrimSpace(os.Getenv("AZURE_OPENAI_DEPLOYMENT")), cfg.Model))
	if deployment == "" {
		return "", fmt.Errorf("azure openai requires AzureDeployment or Model")
	}
	version := firstNonEmpty(cfg.AzureAPIVersion, firstNonEmpty(strings.TrimSpace(os.Getenv("AZURE_OPENAI_API_VERSION")), defaultAzureAPIVersion))
	return fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s", base, url.PathEscape(deployment), url.QueryEscape(version)), nil
}

// buildAzureResponsesEndpoint picks deployment-scoped or /openai/v1/responses URL for Azure Responses API.
func buildAzureResponsesEndpoint(base string, cfg ModelConfig) string {
	deployment := firstNonEmpty(cfg.AzureDeployment, strings.TrimSpace(os.Getenv("AZURE_OPENAI_DEPLOYMENT")))
	version := firstNonEmpty(cfg.AzureAPIVersion, strings.TrimSpace(os.Getenv("AZURE_OPENAI_API_VERSION")))
	if deployment != "" && version != "" {
		return fmt.Sprintf("%s/openai/deployments/%s/responses?api-version=%s", base, url.PathEscape(deployment), url.QueryEscape(version))
	}
	return base + "/openai/v1/responses"
}

// decodeAzureResponse dispatches between Responses/Chat streaming SSE and non-streaming JSON responses.
func decodeAzureResponse(resp *http.Response, apiStyle string, emit contract.EmitFunc) (StreamResult, error) {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		return decodeAzureJSONByStyle(resp, apiStyle)
	}
	// Reuse the OpenAI Responses SSE accumulator when streaming via the Responses API.
	if apiStyle == APIStyleResponses {
		acc := &responsesAccumulator{emit: emit, calls: make(map[string]*ToolCall)}
		if err := readSSE(resp.Body, acc.handleFrame); err != nil {
			return StreamResult{}, err
		}
		return acc.result(), nil
	}
	acc := &chatAccumulator{emit: emit, calls: make(map[int]*ToolCall), maxIndex: -1}
	if err := readSSE(resp.Body, acc.handleFrame); err != nil {
		return StreamResult{}, err
	}
	return acc.result(), nil
}

// decodeAzureJSONByStyle decodes a non-streaming Azure JSON response matching the active API style.
func decodeAzureJSONByStyle(resp *http.Response, apiStyle string) (StreamResult, error) {
	if apiStyle == APIStyleResponses {
		return decodeAzureResponsesJSON(resp)
	}
	return decodeAzureJSON(resp)
}

// azureResponsesJSON models a non-streaming Azure OpenAI Responses API JSON body.
type azureResponsesJSON struct {
	Output []struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Content   []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Summary []struct {
			Text string `json:"text"`
		} `json:"summary"`
	} `json:"output"`
	Usage *responsesUsage `json:"usage"`
}

// decodeAzureResponsesJSON parses a non-streaming Azure OpenAI Responses JSON body into a StreamResult.
func decodeAzureResponsesJSON(resp *http.Response) (StreamResult, error) {
	var parsed azureResponsesJSON
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return StreamResult{}, fmt.Errorf("decode azure responses JSON response: %w", err)
	}
	var res StreamResult
	if parsed.Usage != nil {
		res.Usage = Usage{
			InputTokens:  parsed.Usage.InputTokens,
			OutputTokens: parsed.Usage.OutputTokens,
			CachedTokens: parsed.Usage.InputTokensDetails.CachedTokens,
		}
	}
	for _, item := range parsed.Output {
		applyAzureResponsesOutputItem(&res, item)
	}
	return res, nil
}

// applyAzureResponsesOutputItem extracts text, reasoning summary, or tool calls from one Responses output item.
func applyAzureResponsesOutputItem(res *StreamResult, item struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
}) {
	switch item.Type {
	case "message":
		for _, c := range item.Content {
			if c.Text != "" {
				res.Text += c.Text
			}
		}
	case "reasoning":
		for _, s := range item.Summary {
			if s.Text != "" {
				res.Reasoning += s.Text
			}
		}
	case "function_call":
		res.ToolCalls = append(res.ToolCalls, ToolCall{
			ID:        firstNonEmpty(item.CallID, item.ID),
			Name:      item.Name,
			Arguments: decodeToolArgs(item.Arguments),
			RawArgs:   item.Arguments,
		})
	}
}

// azureChatResponse models a non-streaming Azure OpenAI Chat Completions JSON response.
type azureChatResponse struct {
	Choices []struct {
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
}

// decodeAzureJSON parses a non-streaming Azure OpenAI JSON response into a StreamResult.
func decodeAzureJSON(resp *http.Response) (StreamResult, error) {
	var parsed azureChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return StreamResult{}, fmt.Errorf("decode azure chat JSON response: %w", err)
	}
	var res StreamResult
	if parsed.Usage != nil {
		res.Usage = Usage{
			InputTokens:  parsed.Usage.PromptTokens,
			OutputTokens: parsed.Usage.CompletionTokens,
			CachedTokens: parsed.Usage.PromptTokensDetails.CachedTokens,
		}
	}
	if len(parsed.Choices) > 0 {
		msg := parsed.Choices[0].Message
		res.Text = msg.Content
		res.Reasoning = msg.ReasoningContent
		for _, tc := range msg.ToolCalls {
			res.ToolCalls = append(res.ToolCalls, ToolCall{
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: decodeToolArgs(tc.Function.Arguments),
				RawArgs:   tc.Function.Arguments,
			})
		}
	}
	return res, nil
}
