// File transcript.go rebuilds one finished run from the messages of its session.
package improvement

import (
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// RunFromMessages returns the run with the given id, or nil when the session has no record of it.
func RunFromMessages(messages []contract.Message, runID string) *FinishedRun {
	end := lastMessageOf(messages, runID)
	if end < 0 {
		return nil
	}
	run := &FinishedRun{RunID: runID, Status: string(contract.StatusDone), ToolCalls: []ToolCall{}}
	byID := map[string]int{}
	step := 0
	for _, msg := range messages[firstMessageOf(messages, runID, end) : end+1] {
		switch msg.Role {
		case "user":
			// Harnest can add a correction mid-run; only the opening message is the request.
			if run.Request == "" {
				run.Request = textOf(msg)
			}
		case "assistant":
			step++
			run.addCalls(msg, step, byID)
			run.Answer = textOf(msg)
		case "tool":
			run.addResult(msg, byID)
		}
	}
	return run
}

// lastMessageOf returns the index of the run's final message, or -1.
func lastMessageOf(messages []contract.Message, runID string) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].RunID == runID {
			return i
		}
	}
	return -1
}

// firstMessageOf returns where the run starts. A resumed run can carry a new id, so it reaches back to the request.
func firstMessageOf(messages []contract.Message, runID string, end int) int {
	start := end
	for i := end; i >= 0 && messages[i].RunID == runID; i-- {
		start = i
	}
	for start > 0 && messages[start].Role != "user" {
		start--
	}
	return start
}

// addCalls records the tools one model step asked for. They count as failed until a result arrives.
func (r *FinishedRun) addCalls(msg contract.Message, step int, byID map[string]int) {
	for _, part := range msg.Content {
		if part.Type != "tool_call" {
			continue
		}
		id, _ := part.Data["id"].(string)
		name, _ := part.Data["name"].(string)
		args, _ := part.Data["arguments"].(map[string]any)
		byID[id] = len(r.ToolCalls)
		r.ToolCalls = append(r.ToolCalls, ToolCall{Step: step, Name: name, Arguments: args})
	}
}

// addResult completes the call the message answers.
func (r *FinishedRun) addResult(msg contract.Message, byID map[string]int) {
	index, ok := byID[msg.ToolCallID]
	// A result without its call has nothing to complete.
	if !ok {
		return
	}
	r.ToolCalls[index].OK = !msg.Failed
	r.ToolCalls[index].Output = textOf(msg)
}

// textOf joins the text parts of a message.
func textOf(msg contract.Message) string {
	var parts []string
	for _, part := range msg.Content {
		if part.Type == "text" && part.Text != "" {
			parts = append(parts, part.Text)
		}
	}
	return strings.Join(parts, "\n")
}
