// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// loadSkillToolName is the canonical built-in tool name exposed when an agent declares skills.
const loadSkillToolName = "load_skill"

// buildBaseInstructions assembles prompt-cache-stable static instructions and skill index summaries.
func buildBaseInstructions(cfg Config) string {
	var parts []string
	// Place primary agent instructions first so prompt prefixes remain cacheable across steps.
	if strings.TrimSpace(cfg.Instruction) != "" {
		parts = append(parts, strings.TrimSpace(cfg.Instruction))
	}
	// Append concise skill summaries only when skills are attached to this agent.
	if cfg.Skills != nil && len(cfg.Agent.Skills) > 0 {
		if idx := cfg.Skills.IndexPrompt(cfg.Agent.Skills); idx != "" {
			parts = append(parts, idx)
		}
	}
	return strings.Join(parts, "\n\n")
}

// buildActiveTools deterministically orders tool schemas for prompt-cache prefix stability.
func buildActiveTools(cfg Config, extra []contract.ToolSchema) []contract.ToolSchema {
	byName := make(map[string]contract.ToolSchema)
	for name, b := range cfg.Tools {
		byName[name] = b.Schema
	}
	// Expose each subagent as a callable delegation tool.
	for name, sub := range cfg.Subagents {
		byName[name] = subagentToolSchema(name, sub.Description)
	}
	// Inject load_skill tool whenever progressive-disclosure skills are available.
	if cfg.Skills != nil && len(cfg.Agent.Skills) > 0 {
		byName[loadSkillToolName] = loadSkillToolSchema()
	}
	// Layer request-provided runtime tools if not already bound statically.
	for _, t := range extra {
		if _, exists := byName[t.Name]; !exists {
			byName[t.Name] = t
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]contract.ToolSchema, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out
}

// loadSkillToolSchema returns the canonical JSON schema for the built-in load_skill tool.
func loadSkillToolSchema() contract.ToolSchema {
	return contract.ToolSchema{
		Name:        loadSkillToolName,
		Description: "Load full instructions and optional resource file for an indexed skill.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"skill_name": map[string]any{"type": "string", "description": "Name of the skill to load"},
				"resource":   map[string]any{"type": "string", "description": "Optional declared resource path inside the skill"},
			},
			"required": []string{"skill_name"},
		},
	}
}

// subagentToolSchema constructs a deterministic tool schema for delegating to a subagent.
func subagentToolSchema(name, desc string) contract.ToolSchema {
	// Fall back to a descriptive summary when the subagent has no explicit description.
	if strings.TrimSpace(desc) == "" {
		desc = fmt.Sprintf("Delegate a focused subtask to the %s subagent.", name)
	}
	return contract.ToolSchema{
		Name:        name,
		Description: desc,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"input": map[string]any{"type": "string", "description": "Task or prompt for the subagent"},
			},
			"required": []string{"input"},
		},
	}
}

// loadInitialHistory retrieves prior messages according to agent.History policy and merges request input.
func loadInitialHistory(ctx context.Context, cfg Config, req contract.RunRequest) ([]contract.Message, map[string]any, error) {
	state := cloneMap(req.State)
	var history []contract.Message
	rec, err := loadSessionRecord(ctx, cfg.Store, req.SessionID)
	if err != nil {
		return nil, nil, err
	}
	// Merge stored session state and select prior history according to history policy.
	if rec != nil {
		state = mergeMaps(rec.State, state)
		history = selectHistory(rec.Messages, cfg.Agent.History)
	}
	// Append explicit request messages when supplied (e.g., direct multi-turn call).
	if len(req.Messages) > 0 {
		history = append(history, req.Messages...)
	}
	// Append current turn user input as a canonical message when present.
	if msg, ok := inputToMessage(req.Input); ok {
		history = append(history, msg)
	}
	return history, state, nil
}

// loadSessionRecord fetches the stored session when both Store and SessionID are available.
func loadSessionRecord(ctx context.Context, store contract.SessionStore, sessionID string) (*contract.SessionRecord, error) {
	// Skip store lookup for stateless ephemeral runs.
	if store == nil || sessionID == "" {
		return nil, nil
	}
	return store.GetSession(ctx, sessionID)
}

// selectHistory filters stored messages based on the agent's history retention mode.
func selectHistory(stored []contract.Message, mode string) []contract.Message {
	switch mode {
	case "none":
		return nil
	case "last_turn":
		// Retain only the final user/assistant exchange to minimize token usage.
		if len(stored) <= 2 {
			return append([]contract.Message(nil), stored...)
		}
		return append([]contract.Message(nil), stored[len(stored)-2:]...)
	default:
		return append([]contract.Message(nil), stored...)
	}
}

// inputToMessage converts an arbitrary RunRequest.Input payload into a user Message.
func inputToMessage(input any) (contract.Message, bool) {
	// Omit empty user turn when input is nil.
	if input == nil {
		return contract.Message{}, false
	}
	switch v := input.(type) {
	case string:
		// Ignore whitespace-only inputs when caller relied solely on req.Messages.
		if strings.TrimSpace(v) == "" {
			return contract.Message{}, false
		}
		return contract.Message{
			Role:    "user",
			Content: []contract.ContentPart{{Type: "text", Text: v}},
		}, true
	case map[string]any:
		// Extract text envelope field when LoopProtocol-style {type:"text", text:"..."} is passed.
		if txt, ok := v["text"].(string); ok && strings.TrimSpace(txt) != "" {
			return contract.Message{
				Role:    "user",
				Content: []contract.ContentPart{{Type: "text", Text: txt}},
			}, true
		}
		raw, _ := json.Marshal(v)
		return contract.Message{
			Role:    "user",
			Content: []contract.ContentPart{{Type: "text", Text: string(raw)}},
		}, true
	default:
		raw, _ := json.Marshal(v)
		return contract.Message{
			Role:    "user",
			Content: []contract.ContentPart{{Type: "text", Text: string(raw)}},
		}, true
	}
}

// maybeCompactHistory summarizes older messages when compaction is enabled and threshold is exceeded.
func maybeCompactHistory(cfg Config, msgs []contract.Message, maxTokens int) []contract.Message {
	comp := cfg.Agent.Loop
	// Skip compaction unless explicitly enabled on the agent loop spec.
	if comp == nil || comp.Compaction == nil || !comp.Compaction.Enabled {
		return msgs
	}
	// Preserve short conversations so recent turns never collapse unnecessarily.
	if len(msgs) <= 4 {
		return msgs
	}
	charBudget := compactionCharBudget(cfg, maxTokens)
	threshold := int(float64(charBudget) * comp.Compaction.TriggerRatio)
	// Return unmodified history while total character weight remains under trigger threshold.
	if totalMessageChars(msgs) <= threshold {
		return msgs
	}
	split := len(msgs) - 4
	summary := summarizeMessages(msgs[:split])
	compacted := make([]contract.Message, 0, 5)
	compacted = append(compacted, contract.Message{
		Role:    "user",
		Content: []contract.ContentPart{{Type: "text", Text: summary}},
	})
	compacted = append(compacted, msgs[split:]...)
	return compacted
}

// compactionCharBudget derives the character budget from CompactionChars, maxTokens, or default window.
func compactionCharBudget(cfg Config, maxTokens int) int {
	// Honor explicit character budget override (useful for deterministic unit tests).
	if cfg.CompactionChars > 0 {
		return cfg.CompactionChars
	}
	// Approximate 4 characters per token when maxTokens budget is set.
	if maxTokens > 0 {
		return maxTokens * 4
	}
	return 100000
}

// totalMessageChars estimates total character length across all messages and tool parts.
func totalMessageChars(msgs []contract.Message) int {
	total := 0
	for _, m := range msgs {
		for _, p := range m.Content {
			total += len(p.Text)
			if p.Data != nil {
				raw, _ := json.Marshal(p.Data)
				total += len(raw)
			}
		}
	}
	return total
}

// summarizeMessages produces a compact deterministic transcript digest for older compacted turns.
func summarizeMessages(msgs []contract.Message) string {
	var b strings.Builder
	b.WriteString("[Compacted earlier conversation summary]\n")
	for _, m := range msgs {
		line := summarizeSingleMessage(m)
		if line != "" {
			b.WriteString("- ")
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return strings.TrimSpace(b.String())
}

// summarizeSingleMessage extracts a truncated single-line summary for one compacted message.
func summarizeSingleMessage(m contract.Message) string {
	var text string
	for _, p := range m.Content {
		if p.Text != "" {
			text += p.Text + " "
		}
	}
	text = strings.TrimSpace(text)
	// Cap per-message snippet length so the summary itself stays bounded.
	if len(text) > 160 {
		text = text[:160] + "..."
	}
	if text == "" {
		return ""
	}
	return fmt.Sprintf("%s: %s", m.Role, text)
}

// cloneMap returns a shallow copy of a string-keyed map, returning a non-nil map when empty.
func cloneMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// mergeMaps combines base and overlay maps without mutating either input.
func mergeMaps(base, overlay map[string]any) map[string]any {
	out := cloneMap(base)
	for k, v := range overlay {
		out[k] = v
	}
	return out
}
