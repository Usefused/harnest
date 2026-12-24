// Turns saved messages into the plain form that lifecycle steps receive.
package lifecycle

import (
	"encoding/json"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Limits keep one long message from filling a background model's context.
const (
	maxMessageRunes = 4000
	maxToolRunes    = 1000
)

// Transcript converts saved messages. Attachments are already stored as references, not contents.
func Transcript(messages []contract.Message) []Message {
	names := map[string]string{}
	var out []Message
	for _, msg := range messages {
		for _, part := range msg.Content {
			line, ok := transcriptLine(msg, part, names)
			// Parts without readable text add nothing for a reader.
			if ok {
				out = append(out, line)
			}
		}
	}
	return out
}

// transcriptLine renders one part and remembers which tool each call used.
func transcriptLine(msg contract.Message, part contract.ContentPart, names map[string]string) (Message, bool) {
	if part.Type == "tool_call" {
		id, _ := part.Data["id"].(string)
		name, _ := part.Data["name"].(string)
		names[id] = name
		args, _ := json.Marshal(part.Data["arguments"])
		return Message{Role: "assistant", Tool: name, Text: cut("called with "+string(args), maxToolRunes)}, true
	}
	if part.Text == "" {
		return Message{}, false
	}
	// Results carry only the call's ID.
	if msg.Role == "tool" {
		return Message{Role: "tool", Tool: names[msg.ToolCallID], Text: cut(part.Text, maxToolRunes)}, true
	}
	role := msg.Role
	if msg.Scheduled {
		role = RoleSchedule
	}
	return Message{Role: role, Text: cut(part.Text, maxMessageRunes)}, true
}

// cut shortens text without splitting a character.
func cut(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}

// userTurns counts how often the user spoke. Scheduled prompts are saved in the user's place but are not theirs.
func userTurns(messages []contract.Message) int {
	turns := 0
	for _, msg := range messages {
		if msg.Role == "user" && !msg.Scheduled {
			turns++
		}
	}
	return turns
}

// lastScheduled returns the position of the newest scheduled prompt, or 0 when there is none.
func lastScheduled(messages []contract.Message) int {
	for i := len(messages) - 1; i > 0; i-- {
		if messages[i].Scheduled {
			return i
		}
	}
	return 0
}

// messagesBetween returns a range of saved messages, within what is still stored.
func messagesBetween(messages []contract.Message, from, to int) []contract.Message {
	to = max(0, min(to, len(messages)))
	from = max(0, min(from, to))
	return messages[from:to]
}
