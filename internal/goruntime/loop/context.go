// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/skills"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// loadSkillToolName and loadSkillResourceToolName are the built-in progressive-disclosure skill tools.
const (
	loadSkillToolName         = "load_skill"
	loadSkillResourceToolName = "load_skill_resource"
)

// agentHasSkills reports whether progressive-disclosure skills (filesystem or dynamic SkillSource) are active for cfg.
func agentHasSkills(cfg Config) bool {
	return features.Skills && cfg.Skills != nil && (len(cfg.Agent.Skills) > 0 || cfg.Skills.HasSources())
}

// agentHasSkillResources reports whether any active skill declares auxiliary resources or dynamic SkillSources are registered.
func agentHasSkillResources(cfg Config) bool {
	// Dynamic SkillSources may serve supporting resources for any skill on demand.
	if cfg.Skills.HasSources() {
		return true
	}
	for _, s := range cfg.Skills.AgentSummaries(context.Background(), cfg.Agent.Skills) {
		// Expose load_skill_resource whenever at least one attached skill declares resources.
		if len(s.Resources) > 0 {
			return true
		}
	}
	return false
}

// buildBaseInstructions assembles prompt-cache-stable static instructions, selected skill index summaries, and output schema hints.
func buildBaseInstructions(ctx context.Context, cfg Config, query string) (string, error) {
	var parts []string
	// Place primary agent instructions first so prompt prefixes remain cacheable across steps.
	if strings.TrimSpace(cfg.Instruction) != "" {
		parts = append(parts, strings.TrimSpace(cfg.Instruction))
	}
	// Append concise skill summaries whenever static or pluggable SkillSource skills are active.
	if agentHasSkills(cfg) {
		idx, err := buildSkillIndexPrompt(ctx, cfg, query)
		// Propagate strict DecisionSkillSelector errors instead of silently ignoring fallback=ERROR.
		if err != nil {
			return "", err
		}
		if idx != "" {
			parts = append(parts, idx)
		}
	}
	// Append JSON schema instructions when structured output is required.
	if len(cfg.Agent.OutputSchema) > 0 {
		if raw, err := json.Marshal(cfg.Agent.OutputSchema); err == nil {
			parts = append(parts, fmt.Sprintf("Respond with ONLY valid JSON matching this schema:\n%s", string(raw)))
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// buildSkillIndexPrompt applies an optional skills.Selector before formatting the progressive-disclosure index.
func buildSkillIndexPrompt(ctx context.Context, cfg Config, query string) (string, error) {
	cands := cfg.Skills.AgentSummaries(ctx, cfg.Agent.Skills)
	// Format all active agent summaries directly when no selector is configured.
	if cfg.SkillSelector == nil {
		return skills.FormatPrompt(cands), nil
	}
	selected, err := cfg.SkillSelector.Select(ctx, query, cands, cfg.Agent.SkillSelection)
	// Propagate errors from DecisionSkillSelector when keyword fallback is disabled (fallback=ERROR).
	if err != nil {
		if isStrictDecisionSelector(cfg.SkillSelector) {
			return "", err
		}
		// Fall back to the full candidate index for non-decision or fallback-tolerant selectors.
		return skills.FormatPrompt(cands), nil
	}
	return skills.FormatPrompt(selected), nil
}

// isStrictDecisionSelector reports whether sel is a DecisionSkillSelector with keyword fallback disabled.
func isStrictDecisionSelector(sel skills.Selector) bool {
	switch s := sel.(type) {
	case skills.DecisionSkillSelector:
		return !s.FallbackToKeyword
	case *skills.DecisionSkillSelector:
		return s != nil && !s.FallbackToKeyword
	default:
		return false
	}
}

// extractQueryText extracts plain text from RunRequest.Input for dynamic skill selection.
func extractQueryText(input any) string {
	if s, ok := input.(string); ok {
		return s
	}
	if m, ok := input.(map[string]any); ok {
		if txt, ok := m["text"].(string); ok {
			return txt
		}
	}
	return ""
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
	// Inject load_skill and optional load_skill_resource tools whenever progressive-disclosure skills are available.
	if agentHasSkills(cfg) {
		byName[loadSkillToolName] = loadSkillToolSchema()
		// Expose load_skill_resource when attached skills declare resources or dynamic SkillSources are registered.
		if agentHasSkillResources(cfg) {
			byName[loadSkillResourceToolName] = loadSkillResourceToolSchema()
		}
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
				"skill_name": map[string]any{"type": "string", "description": "Name or ID of the skill to load"},
				"resource":   map[string]any{"type": "string", "description": "Optional declared resource path inside the skill"},
				"version":    map[string]any{"type": "string", "description": "Optional skill version"},
			},
			"required": []string{"skill_name"},
		},
	}
}

// loadSkillResourceToolSchema returns the canonical JSON schema for the built-in load_skill_resource tool.
func loadSkillResourceToolSchema() contract.ToolSchema {
	return contract.ToolSchema{
		Name:        loadSkillResourceToolName,
		Description: "Load a named supporting resource file belonging to an indexed skill.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"skill_name": map[string]any{"type": "string", "description": "Name or ID of the skill"},
				"path":       map[string]any{"type": "string", "description": "Relative resource path within the skill"},
				"version":    map[string]any{"type": "string", "description": "Optional skill version"},
			},
			"required": []string{"skill_name", "path"},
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

// initialSessionHistory bundles loaded prompt messages, transcript, public state, server state, and metadata.
type initialSessionHistory struct {
	promptHistory []contract.Message
	transcript    []contract.Message
	state         map[string]any
	serverState   map[string]any
	metadata      map[string]any
}

// loadInitialHistory returns the LLM prompt window, full persisted transcript, and merged public/server state.
func loadInitialHistory(ctx context.Context, cfg Config, req contract.RunRequest) (initialSessionHistory, error) {
	out := initialSessionHistory{
		state:       cloneMap(req.State),
		serverState: map[string]any{},
		metadata:    cloneMap(req.Metadata),
	}
	rec, err := loadSessionRecord(ctx, cfg.Store, req.SessionID)
	if err != nil {
		return initialSessionHistory{}, err
	}
	// Strip dangling unanswered assistant(tool_call) turns from abandoned suspensions before starting a fresh turn.
	if rec != nil {
		out.state = mergeMaps(rec.State, out.state)
		out.serverState = cloneMap(rec.ServerState)
		out.metadata = mergeMaps(rec.Metadata, out.metadata)
		cleanStored := sanitizeDanglingToolCalls(rec.Messages)
		out.transcript = append([]contract.Message(nil), cleanStored...)
		out.promptHistory = selectHistory(cleanStored, cfg.Agent.History)
	}
	// Append explicit request messages when supplied (e.g., direct multi-turn call).
	if len(req.Messages) > 0 {
		out.promptHistory = append(out.promptHistory, req.Messages...)
		out.transcript = append(out.transcript, req.Messages...)
	}
	// Append current turn user input as a canonical message when present.
	if msg, ok := inputToMessage(req.Input); ok {
		out.promptHistory = append(out.promptHistory, msg)
		out.transcript = append(out.transcript, msg)
	}
	return out, nil
}

// sanitizeDanglingToolCalls removes unanswered assistant tool_call messages so future LLM requests stay valid.
func sanitizeDanglingToolCalls(msgs []contract.Message) []contract.Message {
	// Return early when stored history is empty.
	if len(msgs) == 0 {
		return nil
	}
	out := make([]contract.Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		msg := msgs[i]
		callIDs := assistantToolCallIDs(msg)
		// Preserve non-tool-call messages verbatim.
		if len(callIDs) == 0 {
			out = append(out, msg)
			continue
		}
		endIdx := collectAnsweredToolSpan(msgs, i+1, callIDs)
		// Drop the assistant tool_call turn when its tool results were never persisted.
		if endIdx < 0 {
			continue
		}
		out = append(out, msgs[i:endIdx]...)
		i = endIdx - 1
	}
	return out
}

// assistantToolCallIDs extracts all tool call IDs declared in an assistant message.
func assistantToolCallIDs(msg contract.Message) map[string]bool {
	// Only assistant turns can initiate tool calls.
	if msg.Role != "assistant" {
		return nil
	}
	var ids map[string]bool
	for _, p := range msg.Content {
		if p.Type != "tool_call" || p.Data == nil {
			continue
		}
		id, _ := p.Data["id"].(string)
		if id == "" {
			continue
		}
		if ids == nil {
			ids = make(map[string]bool)
		}
		ids[id] = true
	}
	return ids
}

// collectAnsweredToolSpan advances past contiguous tool messages and returns the end index if all IDs matched.
func collectAnsweredToolSpan(msgs []contract.Message, start int, needed map[string]bool) int {
	matched := 0
	j := start
	for j < len(msgs) && msgs[j].Role == "tool" {
		if needed[msgs[j].ToolCallID] {
			matched++
		}
		j++
	}
	// Require every tool call ID in the assistant turn to have a matching tool response.
	if matched < len(needed) {
		return -1
	}
	return j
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
	// Both "none" and "turn" isolate the current invocation from prior stored turns.
	case "none", "turn":
		return nil
	default:
		return append([]contract.Message(nil), stored...)
	}
}

// alignSplitBeforeTool walks backward so a retained suffix never starts with a role="tool" message.
func alignSplitBeforeTool(msgs []contract.Message, split int) int {
	for split > 0 && msgs[split].Role == "tool" {
		split--
	}
	return split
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

// maybeCompactHistory preserves leading system messages and recent tool pairs while compacting older turns.
func maybeCompactHistory(cfg Config, msgs []contract.Message, maxTokens int) []contract.Message {
	comp := cfg.Agent.Loop
	// Skip compaction unless explicitly enabled on the agent loop spec.
	if comp == nil || comp.Compaction == nil || !comp.Compaction.Enabled {
		return msgs
	}
	prefixLen := leadingSystemCount(msgs)
	body := msgs[prefixLen:]
	// Preserve short conversations so recent turns never collapse unnecessarily.
	if len(body) <= 4 {
		return msgs
	}
	threshold := compactionThreshold(cfg, comp.Compaction.TriggerRatio, maxTokens)
	// Return unmodified history while total character weight remains under trigger threshold.
	if totalMessageChars(msgs) <= threshold {
		return msgs
	}
	// Walk backward so retained messages never begin with a tool result detached from its assistant tool_call.
	split := alignSplitBeforeTool(body, len(body)-4)
	if split <= 0 {
		return msgs
	}
	return assembleCompactedMessages(msgs[:prefixLen], body[:split], body[split:])
}

// leadingSystemCount counts contiguous leading system-role messages to preserve as an uncompacted prefix.
func leadingSystemCount(msgs []contract.Message) int {
	n := 0
	for n < len(msgs) && msgs[n].Role == "system" {
		n++
	}
	return n
}

// compactionThreshold computes the trigger character threshold from ratio and budget.
func compactionThreshold(cfg Config, ratio float64, maxTokens int) int {
	if ratio <= 0 {
		ratio = 0.8
	}
	return int(float64(compactionCharBudget(cfg, maxTokens)) * ratio)
}

// assembleCompactedMessages joins preserved system prefix, summarized middle turns, and recent tail.
func assembleCompactedMessages(prefix, middle, tail []contract.Message) []contract.Message {
	compacted := make([]contract.Message, 0, len(prefix)+len(tail)+1)
	compacted = append(compacted, prefix...)
	compacted = append(compacted, contract.Message{
		Role:    "user",
		Content: []contract.ContentPart{{Type: "text", Text: summarizeMessages(middle)}},
	})
	compacted = append(compacted, tail...)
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

// summarizeSingleMessage extracts a rune-truncated single-line summary including tool call names.
func summarizeSingleMessage(m contract.Message) string {
	var parts []string
	for _, p := range m.Content {
		if p.Text != "" {
			parts = append(parts, p.Text)
			continue
		}
		if p.Type == "tool_call" && p.Data != nil {
			name, _ := p.Data["name"].(string)
			args, _ := json.Marshal(p.Data["arguments"])
			parts = append(parts, fmt.Sprintf("[call %s %s]", name, string(args)))
		}
	}
	text := strings.TrimSpace(strings.Join(parts, " "))
	// Truncate by Unicode runes so multi-byte UTF-8 characters are never sliced mid-sequence.
	text = truncateRunes(text, 160)
	if text == "" {
		return ""
	}
	return fmt.Sprintf("%s: %s", m.Role, text)
}

// truncateRunes caps s to at most maxRunes Unicode code points, appending an ellipsis when truncated.
func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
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
