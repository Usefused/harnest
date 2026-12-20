// Script, Turn and Usage types that describe what the scripted fake model answers.

package fakellm

import "time"

// ToolCall is one function call the fake model asks the engine to execute.
type ToolCall struct {
	// ID is the tool_call id; a stable id is generated when empty.
	ID string
	// Name is the function name the engine must have advertised.
	Name string
	// Arguments is the raw JSON argument string sent to the engine.
	Arguments string
}

// Usage is the token accounting reported by a fake model turn.
type Usage struct {
	// PromptTokens is reported as usage.prompt_tokens.
	PromptTokens int
	// CompletionTokens is reported as usage.completion_tokens.
	CompletionTokens int
}

// Turn describes one scripted model answer.
type Turn struct {
	// When optionally restricts the turn to requests for which it returns true.
	When func(Request) bool
	// Repeat keeps the turn eligible after it has answered once.
	Repeat bool
	// Text is the assistant text streamed back in word-sized chunks.
	Text string
	// Chunks overrides how Text is split into stream deltas when non-empty.
	Chunks []string
	// Reasoning is optional reasoning_content streamed before the text.
	Reasoning string
	// ToolCalls are emitted after the text; several entries produce parallel calls.
	ToolCalls []ToolCall
	// Usage overrides the default usage (10 prompt, 5 completion tokens).
	Usage *Usage
	// Status injects an HTTP error status instead of a completion when non-zero.
	Status int
	// ErrorBody is the body sent with an injected Status; a JSON error envelope when empty.
	ErrorBody string
	// Malformed makes a streaming answer emit an undecodable frame and then close.
	Malformed bool
	// Truncate makes a streaming answer close after the first content chunk without [DONE].
	Truncate bool
	// Delay waits before answering and between stream chunks.
	Delay time.Duration
	// Hold blocks the answer until the channel closes or the client disconnects.
	Hold <-chan struct{}
}

// Script selects the turn that answers each request.
type Script struct {
	// Turns are consumed in order; turns with When match by predicate instead of by position.
	Turns []Turn
	// Func, when set, is consulted first and may answer any request itself.
	Func func(Request) (Turn, bool)
	// Fallback answers requests no turn matched; a plain "ok" text turn when nil.
	Fallback *Turn
}

// Text builds a script whose every request is answered with the same text.
func Text(text string) Script {
	// A repeating unconditional turn keeps answering however many requests arrive.
	return Script{Turns: []Turn{{Text: text, Repeat: true}}}
}

// Sequence builds a script that answers request N with turn N and then falls back to "ok".
func Sequence(turns ...Turn) Script {
	return Script{Turns: turns}
}

// Reply builds a text-only turn.
func Reply(text string) Turn {
	return Turn{Text: text}
}

// Call builds a turn that requests one tool call.
func Call(id, name, arguments string) Turn {
	return Turn{ToolCalls: []ToolCall{{ID: id, Name: name, Arguments: arguments}}}
}

// Fail builds a turn that answers with an HTTP error status.
func Fail(status int, body string) Turn {
	return Turn{Status: status, ErrorBody: body}
}

// WhenUser builds a repeating turn used when the last user message contains the needle.
func WhenUser(needle string, turn Turn) Turn {
	turn.Repeat = true
	turn.When = func(r Request) bool { return contains(r.LastUser(), needle) }
	return turn
}

// WhenToolResult builds a repeating turn used when the last message is a tool result containing needle.
func WhenToolResult(needle string, turn Turn) Turn {
	turn.Repeat = true
	turn.When = func(r Request) bool {
		last, ok := r.LastMessage()
		// Only a trailing tool message counts as the result of the previous call.
		return ok && last.Role == "tool" && contains(last.Content, needle)
	}
	return turn
}
