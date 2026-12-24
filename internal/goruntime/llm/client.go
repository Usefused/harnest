// Package llm implements native streaming HTTP clients for OpenAI, Anthropic, and Gemini model APIs.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	features "harnest.dev/harnest/internal/nativefeatures"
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

// Stream dispatches one provider request and removes attachment echoes before reporting errors.
func (c *HTTPClient) Stream(ctx context.Context, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	// Reject nil receivers defensively so miswired callers fail explicitly.
	if c == nil || c.httpClient == nil {
		return StreamResult{}, fmt.Errorf("llm client is not initialized")
	}
	hc, err := c.resolveHTTPClient(ctx, req.Model)
	// Notify lifecycle error observer and abort when custom transport initialization fails.
	if err != nil {
		notifyLifecycleError(ctx, req.Model, err)
		return StreamResult{}, err
	}
	res, err := streamProtocol(ctx, hc, req, emit)
	// Report upstream or SSE streaming failures to the model lifecycle observer.
	if err != nil {
		// A provider may quote request data in an error seen by traces and lifecycle hooks.
		err = MediaSafeError(req.Messages, err)
		notifyLifecycleError(ctx, req.Model, err)
		return StreamResult{}, err
	}
	return applyAfterResponse(ctx, req, res)
}

// resolveHTTPClient returns a custom per-model http.Client from ModelLifecycle when provided, falling back to c.httpClient.
func (c *HTTPClient) resolveHTTPClient(ctx context.Context, model ModelConfig) (*http.Client, error) {
	// Use the shared client directly when no custom lifecycle transport hook is attached.
	if model.Lifecycle == nil {
		return CertifiedClient(c.httpClient, model)
	}
	customHC, err := model.Lifecycle.CreateTransport(ctx, model)
	// Propagate transport setup errors such as invalid mTLS certificates.
	if err != nil {
		return nil, err
	}
	// Honor non-nil custom transports while allowing nil to keep the default client.
	if customHC != nil {
		return customHC, nil
	}
	return CertifiedClient(c.httpClient, model)
}

// CertifiedClient applies the model's certificate files to a shared client.
func CertifiedClient(shared *http.Client, model ModelConfig) (*http.Client, error) {
	// Most models use public certificates.
	if model.TLS == nil {
		return shared, nil
	}
	return tlsClient(shared, *model.TLS)
}

// applyAfterResponse protects private model inputs when reporting response transformation failures.
func applyAfterResponse(ctx context.Context, req StreamRequest, res StreamResult) (StreamResult, error) {
	model := req.Model
	// Return the stream result unchanged when no lifecycle hook is configured.
	if model.Lifecycle == nil {
		return res, nil
	}
	transformed, err := model.Lifecycle.AfterResponse(ctx, res, model)
	// Notify OnError when post-response validation or transformation rejects the result.
	if err != nil {
		err = MediaSafeError(req.Messages, err)
		notifyLifecycleError(ctx, model, err)
		return StreamResult{}, err
	}
	return transformed, nil
}

// notifyLifecycleError forwards stream or transport errors to ModelLifecycle.OnError when configured.
func notifyLifecycleError(ctx context.Context, model ModelConfig, err error) {
	// Guard against nil lifecycles or nil errors.
	if model.Lifecycle == nil || err == nil {
		return
	}
	model.Lifecycle.OnError(ctx, err, model)
}

// finalizeRequestWithLifecycle runs ModelLifecycle.BeforeRequest on httpReq and bodyMap before marshaling the JSON body.
func finalizeRequestWithLifecycle(
	ctx context.Context,
	model ModelConfig,
	httpReq *http.Request,
	bodyMap map[string]any,
) (*http.Request, error) {
	// Allow per-model lifecycle hooks to mutate headers and replace or edit the wire JSON payload map.
	if model.Lifecycle != nil {
		updated, err := model.Lifecycle.BeforeRequest(ctx, httpReq, bodyMap, model)
		// Abort request dispatch immediately when BeforeRequest rejects or fails to sign the request.
		if err != nil {
			return nil, err
		}
		// Adopt replacement body maps while preserving in-place mutations when nil is returned.
		if updated != nil {
			bodyMap = updated
		}
	}
	raw, err := json.Marshal(bodyMap)
	// Surface JSON serialization errors before dialing upstream.
	if err != nil {
		return nil, err
	}
	attachRequestBytes(httpReq, raw)
	return httpReq, nil
}

// attachRequestBytes binds a serialized JSON byte slice onto an existing http.Request with replayable GetBody.
func attachRequestBytes(httpReq *http.Request, raw []byte) {
	httpReq.Body = io.NopCloser(bytes.NewReader(raw))
	httpReq.ContentLength = int64(len(raw))
	httpReq.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
}

// streamProtocol makes unselected wire protocols unreachable to the linker and checks registered providers.
func streamProtocol(ctx context.Context, hc *http.Client, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	// Reject mutually exclusive thinking configuration before dispatching to any provider.
	if err := validateThinkingConfig(req.Model); err != nil {
		return StreamResult{}, err
	}
	// Dispatch explicitly requested providerPackage first and fail closed when unregistered.
	if pkg := strings.TrimSpace(req.Model.ProviderPackage); pkg != "" {
		return invokeProviderPackage(ctx, pkg, hc, req, emit)
	}
	// Dispatch registered cloud or custom Go providers by name before APIStyle fallback.
	if factory, ok := ResolveModelProvider(req.Model.Provider); ok {
		return invokeProviderFactory(ctx, factory, hc, req, emit)
	}
	return streamByAPIStyle(ctx, hc, req, emit)
}

// invokeProviderPackage validates and dispatches a registered ModelConfig.ProviderPackage factory.
func invokeProviderPackage(ctx context.Context, pkg string, hc *http.Client, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	factory, ok := ResolveModelProvider(pkg)
	// Reject unknown provider packages explicitly rather than silently falling back to an unrelated wire protocol.
	if !ok {
		return StreamResult{}, fmt.Errorf("providerPackage %q is not registered", pkg)
	}
	return invokeProviderFactory(ctx, factory, hc, req, emit)
}

// invokeProviderFactory instantiates a registered provider Client and streams the request.
func invokeProviderFactory(ctx context.Context, factory ProviderFactory, hc *http.Client, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	providerClient, err := factory(req.Model, hc)
	// Propagate factory initialization errors immediately.
	if err != nil {
		return StreamResult{}, err
	}
	return providerClient.Stream(ctx, req, emit)
}

// streamByAPIStyle routes directly to the linked built-in wire protocol matching Model.APIStyle.
func streamByAPIStyle(ctx context.Context, hc *http.Client, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	switch {
	case features.Responses && req.Model.APIStyle == APIStyleResponses:
		return streamOpenAIResponses(ctx, hc, req, emit)
	case features.ChatCompletions && req.Model.APIStyle == APIStyleChatCompletions:
		return streamOpenAIChat(ctx, hc, req, emit)
	case features.Anthropic && req.Model.APIStyle == APIStyleAnthropicMessages:
		return streamAnthropicMessages(ctx, hc, req, emit)
	case features.Gemini && req.Model.APIStyle == APIStyleGemini:
		return streamGemini(ctx, hc, req, emit)
	default:
		return StreamResult{}, fmt.Errorf("unsupported apiStyle %q", req.Model.APIStyle)
	}
}
