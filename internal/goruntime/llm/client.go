// Package llm implements native streaming HTTP clients for OpenAI, Anthropic, and Gemini model APIs.
package llm

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// HTTPClient streams model completions over standard net/http across supported API styles.
type HTTPClient struct {
	httpClient *http.Client
}

// NewHTTPClient creates an HTTPClient using the supplied http.Client or a sensible default.
func NewHTTPClient(hc *http.Client) *HTTPClient {
	// Fall back to a client with generous timeout for long-lived streaming completions.
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	return &HTTPClient{httpClient: hc}
}

// Stream dispatches a single streaming LLM inference call based on Model.APIStyle.
func (c *HTTPClient) Stream(ctx context.Context, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	// Reject nil receivers defensively so miswired callers fail explicitly.
	if c == nil || c.httpClient == nil {
		return StreamResult{}, fmt.Errorf("llm client is not initialized")
	}
	// Route each protocol family to its dedicated request builder and SSE parser.
	switch req.Model.APIStyle {
	case APIStyleResponses:
		return streamOpenAIResponses(ctx, c.httpClient, req, emit)
	case APIStyleChatCompletions:
		return streamOpenAIChat(ctx, c.httpClient, req, emit)
	case APIStyleAnthropicMessages:
		return streamAnthropicMessages(ctx, c.httpClient, req, emit)
	case APIStyleGemini:
		return streamGemini(ctx, c.httpClient, req, emit)
	default:
		return StreamResult{}, fmt.Errorf("unsupported apiStyle %q", req.Model.APIStyle)
	}
}
