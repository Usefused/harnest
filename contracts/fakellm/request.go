// Recorded chat-completions request model with convenience accessors for assertions.

package fakellm

import (
	"encoding/json"
	"strings"
)

// Message is one chat message the engine sent to the fake model.
type Message struct {
	// Role is system, user, assistant or tool.
	Role string
	// Content is the flattened text of the message (content parts are joined).
	Content string
	// ToolCallID is set on tool-role messages.
	ToolCallID string
	// ToolCalls lists the function names of an assistant message that requested tools.
	ToolCalls []string
}

// Request is one recorded POST /v1/chat/completions call.
type Request struct {
	// Index is the zero-based arrival order of the request.
	Index int
	// Path is the URL path the engine called.
	Path string
	// Header holds selected request headers (Authorization).
	Header map[string]string
	// Model is the model name the engine requested.
	Model string
	// Stream reports whether the engine asked for a streamed answer.
	Stream bool
	// Messages is the full conversation sent to the model.
	Messages []Message
	// Tools lists the function names advertised to the model.
	Tools []string
	// Raw is the exact request body.
	Raw []byte
}

// wireMessage mirrors the OpenAI chat message JSON shape.
type wireMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// wireRequest mirrors the subset of the OpenAI chat request the harness inspects.
type wireRequest struct {
	Model    string        `json:"model"`
	Stream   bool          `json:"stream"`
	Messages []wireMessage `json:"messages"`
	Tools    []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

// parseRequest decodes a recorded body into a Request, tolerating unknown fields.
func parseRequest(index int, path string, header map[string]string, raw []byte) Request {
	req := Request{Index: index, Path: path, Header: header, Raw: raw}
	var wire wireRequest
	// A body that is not JSON still gets recorded, just without decoded fields.
	if err := json.Unmarshal(raw, &wire); err != nil {
		return req
	}
	req.Model = wire.Model
	req.Stream = wire.Stream
	for _, tool := range wire.Tools {
		req.Tools = append(req.Tools, tool.Function.Name)
	}
	for _, m := range wire.Messages {
		msg := Message{Role: m.Role, Content: flattenContent(m.Content), ToolCallID: m.ToolCallID}
		for _, call := range m.ToolCalls {
			msg.ToolCalls = append(msg.ToolCalls, call.Function.Name)
		}
		req.Messages = append(req.Messages, msg)
	}
	return req
}

// flattenContent turns string or content-part-array message content into plain text.
func flattenContent(raw json.RawMessage) string {
	// Null or absent content (assistant tool-call turns) has no text.
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	// The common case is a plain string.
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	// Content-part arrays (LiteLLM, ADK) are joined in order.
	if json.Unmarshal(raw, &parts) == nil {
		var out []string
		for _, part := range parts {
			out = append(out, part.Text)
		}
		return strings.Join(out, "")
	}
	return string(raw)
}

// LastMessage returns the final message of the conversation.
func (r Request) LastMessage() (Message, bool) {
	// An empty conversation has no last message.
	if len(r.Messages) == 0 {
		return Message{}, false
	}
	return r.Messages[len(r.Messages)-1], true
}

// LastUser returns the text of the most recent user message.
func (r Request) LastUser() string {
	for i := len(r.Messages) - 1; i >= 0; i-- {
		// Walk backwards so the newest user message wins.
		if r.Messages[i].Role == "user" {
			return r.Messages[i].Content
		}
	}
	return ""
}

// System returns every system message joined with newlines.
func (r Request) System() string {
	var out []string
	for _, m := range r.Messages {
		// Both system and developer roles carry engine directives.
		if m.Role == "system" || m.Role == "developer" {
			out = append(out, m.Content)
		}
	}
	return strings.Join(out, "\n")
}

// HasTool reports whether the engine advertised the named function.
func (r Request) HasTool(name string) bool {
	for _, tool := range r.Tools {
		// Exact match: tool names are part of the contract.
		if tool == name {
			return true
		}
	}
	return false
}

// ToolResults returns the content of every tool-role message in order.
func (r Request) ToolResults() []string {
	var out []string
	for _, m := range r.Messages {
		// Tool-role messages carry the engine-reported tool outputs.
		if m.Role == "tool" {
			out = append(out, m.Content)
		}
	}
	return out
}

// Roles returns the role sequence of the conversation.
func (r Request) Roles() []string {
	out := make([]string, 0, len(r.Messages))
	for _, m := range r.Messages {
		out = append(out, m.Role)
	}
	return out
}

// Contains reports whether any message in the conversation contains the needle.
func (r Request) Contains(needle string) bool {
	for _, m := range r.Messages {
		// Any role counts: callers use this to find a directive anywhere in the prompt.
		if contains(m.Content, needle) {
			return true
		}
	}
	return false
}

// contains is a nil-safe substring test shared by the script helpers.
func contains(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}
