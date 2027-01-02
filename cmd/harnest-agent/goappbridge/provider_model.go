// Adapts application units to streaming models, model lifecycles and token policy callbacks.
package goappbridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"harnest.dev/harnest/internal/goruntime"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

// bindModel keeps provider selection scoped to the runtime that owns this worker.
func (p *unitProvider) bindModel(o *goruntime.BuildOptions) error {
	// Model lifecycles use model IDs, providers use case-insensitive package names.
	if p.Kind == "modelLifecycle" {
		if o.ModelLifecycles == nil {
			o.ModelLifecycles = map[string]llm.ModelLifecycle{}
		}
		if o.ModelLifecycles[p.Name] != nil {
			return fmt.Errorf("duplicate model lifecycle %q", p.Name)
		}
		o.ModelLifecycles[p.Name] = &unitModelLifecycle{p}
		return nil
	}
	if o.ModelProviders == nil {
		o.ModelProviders = map[string]llm.Client{}
	}
	key := normalizeProviderKey(p.Name)
	// Host-injected providers retain ownership of their names.
	if o.ModelProviders[key] != nil {
		return fmt.Errorf("duplicate model provider %q", p.Name)
	}
	o.ModelProviders[key] = p
	return nil
}

// Stream forwards deltas through the active call and decodes the authoritative final model response.
func (p *unitProvider) Stream(ctx context.Context, req llm.StreamRequest, emit contract.EmitFunc) (llm.StreamResult, error) {
	input := buildWireModelStreamRequest(resolveStreamModelID(req.Model), req)
	// Credentials stay with the application transport. Providers can request scoped credentials explicitly.
	delete(input["model"].(map[string]any), "headers")
	lifecycle, active := req.Model.Lifecycle.(*unitModelLifecycle)
	// Custom providers use the same lifecycle ordering as built-in HTTP models.
	if active {
		var err error
		input, err = lifecycle.BeforeRequest(ctx, nil, input, req.Model)
		if err != nil {
			return llm.StreamResult{}, err
		}
	}
	// Providers may stream unconditionally. A caller without a listener still needs the final result.
	if emit == nil {
		emit = discardModelDelta
	}
	var result *wireModelStreamResult
	err := p.invoke(ctx, "model.stream", input, &result, emit)
	// A transport failure must not turn into a successful empty response.
	if err != nil {
		// Report the failure without disclosing the underlying payload.
		if active {
			lifecycle.OnError(ctx, err, req.Model)
		}
		return llm.StreamResult{}, err
	}
	if result == nil {
		return llm.StreamResult{}, errors.New("model.stream requires a result")
	}
	// A lifecycle can adjust the final usage and answer.
	if active {
		return lifecycle.AfterResponse(ctx, result.response(), req.Model)
	}
	return result.response(), nil
}

// discardModelDelta acknowledges streaming for a non-streaming invocation.
func discardModelDelta(contract.StreamEvent) {}

// wireModelStreamResult decodes the final model response returned by a modelProvider or modelLifecycle unit.
type wireModelStreamResult struct {
	Text      string         `json:"text"`
	Reasoning string         `json:"reasoning"`
	ToolCalls []llm.ToolCall `json:"tool_calls"`
	Usage     llm.Usage      `json:"usage"`
}

// normalizeProviderKey trims and lowercases provider identifiers for case-insensitive lookup.
func normalizeProviderKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// resolveStreamModelID returns the model identifier sent to custom model providers.
func resolveStreamModelID(cfg llm.ModelConfig) string {
	// Prefer explicit model slug when configured, falling back to provider name.
	if m := strings.TrimSpace(cfg.Model); m != "" {
		return m
	}
	return strings.TrimSpace(cfg.Provider)
}

// buildWireModelStreamRequest constructs the JSON request passed to portable modelProvider units.
func buildWireModelStreamRequest(modelID string, req llm.StreamRequest) map[string]any {
	modelOverride := map[string]any{
		"provider":            strings.TrimSpace(req.Model.Provider),
		"model":               req.Model.Model,
		"base_url":            req.Model.BaseURL,
		"api_style":           req.Model.APIStyle,
		"thinking":            req.Model.Thinking,
		"thinking_enabled":    req.Model.ThinkingEnabled,
		"thinking_budget":     req.Model.ThinkingBudget,
		"reasoning_effort":    req.Model.ReasoningEffort,
		"prompt_cache":        req.Model.PromptCache,
		"headers":             req.Model.Headers,
		"temperature":         req.Model.Temperature,
		"max_output_tokens":   req.Model.MaxOutputTokens,
		"top_p":               req.Model.TopP,
		"max_attempts":        req.Model.MaxAttempts,
		"initial_backoff_ms":  req.Model.InitialBackoff,
		"allow_empty_api_key": req.Model.AllowEmptyAPIKey,
	}
	return map[string]any{
		"model_id":      modelID,
		"model":         modelOverride,
		"instructions":  req.Instructions,
		"messages":      req.Messages,
		"tools":         req.Tools,
		"output_schema": req.OutputSchema,
	}
}

// response preserves usage, reasoning and tool calls returned on the wire.
func (w wireModelStreamResult) response() llm.StreamResult {
	return llm.StreamResult{Text: w.Text, Reasoning: w.Reasoning, ToolCalls: w.ToolCalls, Usage: w.Usage}
}

type unitModelLifecycle struct{ p *unitProvider }

// CreateTransport keeps TLS and outbound network policy on the shared Go transport.
func (l *unitModelLifecycle) CreateTransport(context.Context, llm.ModelConfig) (*http.Client, error) {
	return nil, nil
}

// BeforeRequest lets the application transform the request body without access to transport credentials.
func (l *unitModelLifecycle) BeforeRequest(ctx context.Context, _ *http.Request, body map[string]any, _ llm.ModelConfig) (map[string]any, error) {
	var out map[string]any
	err := l.p.invoke(ctx, "model.before", body, &out, nil)
	// Observation-only callbacks return no replacement.
	if out == nil {
		return body, err
	}
	return out, err
}

// AfterResponse accepts an optional replacement response.
func (l *unitModelLifecycle) AfterResponse(ctx context.Context, res llm.StreamResult, _ llm.ModelConfig) (llm.StreamResult, error) {
	wire := wireModelStreamResult{Text: res.Text, Reasoning: res.Reasoning, ToolCalls: res.ToolCalls, Usage: res.Usage}
	err := l.p.invoke(ctx, "model.after", wire, &wire, nil)
	return wire.response(), err
}

// OnError reports failure without exposing raw provider error details.
func (l *unitModelLifecycle) OnError(ctx context.Context, _ error, _ llm.ModelConfig) {
	_ = l.p.invoke(ctx, "model.error", nil, nil, nil)
}

// Close flushes per-model application state while the worker is alive.
func (l *unitModelLifecycle) Close(ctx context.Context, _ llm.ModelConfig) error {
	return l.p.invoke(ctx, "model.close", nil, nil, nil)
}

// bindTokens assigns individual callbacks without losing another policy component.
func (p *unitProvider) bindTokens(o *goruntime.BuildOptions) {
	// Allocate a separate policy per agent and share it across that agent's callbacks.
	if o.TokenCallbacks == nil {
		o.TokenCallbacks = map[string]*contract.TokenPolicy{}
	}
	if o.TokenCallbacks[p.Name] == nil {
		o.TokenCallbacks[p.Name] = &contract.TokenPolicy{}
	}
	policy := o.TokenCallbacks[p.Name]
	switch p.Kind {
	// A token scope supplies a patch for this run only, retaining static provider callbacks.
	case "tokenScope":
		if o.TokenScopes == nil {
			o.TokenScopes = map[string]goruntime.TokenScope{}
		}
		o.TokenScopes[p.Name] = p.scope
	case "tokenCounter":
		policy.CountTokens = p.count
	case "tokenObserver":
		policy.Observer = p.observe
	case "toolSelector":
		policy.ToolSelector = p.selectTools
	case "requestTransform":
		policy.RequestTransform = p.transform
	}
}

// count rejects missing counts so malformed results cannot bypass the budget.
func (p *unitProvider) count(ctx context.Context, m []contract.Message, t []contract.ToolSchema) (contract.TokenCount, error) {
	out := contract.TokenCount{Tokens: -1}
	err := p.invoke(ctx, "token.count", map[string]any{"messages": m, "tools": t}, &out, nil)
	return out, err
}

// observe forwards content-free accounting reports.
func (p *unitProvider) observe(ctx context.Context, r contract.TokenReport) {
	_ = p.invoke(ctx, "token.observe", r, nil, nil)
}

// selectTools returns the application-selected schemas for this model call.
func (p *unitProvider) selectTools(ctx context.Context, m []contract.Message, t []contract.ToolSchema) ([]contract.ToolSchema, error) {
	var out []contract.ToolSchema
	err := p.invoke(ctx, "token.select", map[string]any{"messages": m, "tools": t}, &out, nil)
	return out, err
}

// transform preserves any messages or tools that the callback leaves unspecified.
func (p *unitProvider) transform(ctx context.Context, m []contract.Message, t []contract.ToolSchema) ([]contract.Message, []contract.ToolSchema, error) {
	out := struct {
		Messages []contract.Message
		Tools    []contract.ToolSchema
	}{m, t}
	err := p.invoke(ctx, "token.transform", map[string]any{"messages": m, "tools": t}, &out, nil)
	return out.Messages, out.Tools, err
}

// scope passes trusted identity fields to the provider and decodes only token policy fields.
func (p *unitProvider) scope(ctx context.Context, run, session, user string, policy *contract.TokenPolicy) error {
	return p.invoke(ctx, "token.scope", map[string]any{"run_id": run, "session_id": session, "user_id": user}, policy, nil)
}
