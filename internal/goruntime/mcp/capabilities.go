// Package mcp defines MCP resource, prompt, and subscription methods over JSON-RPC 2.0.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Resource describes one entry returned by MCP resources/list.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// ResourceContent represents one content block returned by MCP resources/read.
type ResourceContent struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// Prompt describes one entry returned by MCP prompts/list.
type Prompt struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

// PromptArgument describes a parameter accepted by an MCP prompt template.
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// PromptMessage represents one message returned by MCP prompts/get.
type PromptMessage struct {
	Role    string     `json:"role"`
	Content mcpContent `json:"content"`
}

// PromptResult holds the resolved description and messages from MCP prompts/get.
type PromptResult struct {
	Description string          `json:"description,omitempty"`
	Messages    []PromptMessage `json:"messages"`
}

// ListResources fetches available resources from the MCP server via resources/list.
func (c *Client) ListResources(ctx context.Context) ([]Resource, error) {
	raw, err := c.callRPC(ctx, "resources/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Resources []Resource `json:"resources"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode resources/list: %w", err)
	}
	return out.Resources, nil
}

// ReadResource fetches the contents of uri from the MCP server via resources/read.
func (c *Client) ReadResource(ctx context.Context, uri string) ([]ResourceContent, error) {
	raw, err := c.callRPC(ctx, "resources/read", map[string]any{"uri": uri})
	if err != nil {
		return nil, err
	}
	var out struct {
		Contents []ResourceContent `json:"contents"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode resources/read: %w", err)
	}
	return out.Contents, nil
}

// ListPrompts fetches available prompt templates from the MCP server via prompts/list.
func (c *Client) ListPrompts(ctx context.Context) ([]Prompt, error) {
	raw, err := c.callRPC(ctx, "prompts/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Prompts []Prompt `json:"prompts"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode prompts/list: %w", err)
	}
	return out.Prompts, nil
}

// GetPrompt resolves a named prompt template with arguments via prompts/get.
func (c *Client) GetPrompt(ctx context.Context, name string, args map[string]any) (PromptResult, error) {
	params := map[string]any{"name": name}
	// Include arguments map only when supplied by the caller.
	if len(args) > 0 {
		params["arguments"] = args
	}
	raw, err := c.callRPC(ctx, "prompts/get", params)
	if err != nil {
		return PromptResult{}, err
	}
	var out PromptResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return PromptResult{}, fmt.Errorf("decode prompts/get: %w", err)
	}
	return out, nil
}

// Subscribe registers a resource URI subscription via resources/subscribe with subscriptions/listen fallback.
func (c *Client) Subscribe(ctx context.Context, uri string) error {
	_, err := c.callRPC(ctx, "resources/subscribe", map[string]any{"uri": uri})
	if err == nil {
		return nil
	}
	// Fall back to subscriptions/listen when the upstream server does not implement resources/subscribe.
	if isUnsupportedMethodError(err) {
		_, fallbackErr := c.callRPC(ctx, "subscriptions/listen", map[string]any{"uri": uri})
		return fallbackErr
	}
	return err
}

// isUnsupportedMethodError reports whether an RPC error indicates an unimplemented or unknown MCP method.
func isUnsupportedMethodError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "method not found") || strings.Contains(lower, "-32601") || strings.Contains(lower, "unsupported")
}
