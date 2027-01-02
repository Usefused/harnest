// Package loop implements the event-sourced native Harnest turn loop and guardrails.
package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/skills"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// loadSkillToolName and loadSkillResourceToolName are the built-in progressive-disclosure skill tools.
const (
	loadSkillToolName         = "load_skill"
	loadSkillResourceToolName = "load_skill_resource"
)

// sessionSkillsFromCtx extracts any per-session uploaded plugin skills bound on ctx.
func sessionSkillsFromCtx(ctx context.Context) []contract.SessionSkill {
	att := contract.SessionPluginsFromContext(ctx)
	if att == nil || len(att.Skills) == 0 {
		return nil
	}
	return att.Skills
}

// mergeSessionToolBindings returns a tool map combining base agent bindings with any per-session uploaded plugin MCP tools.
func mergeSessionToolBindings(ctx context.Context, base map[string]ToolBinding) map[string]ToolBinding {
	att := contract.SessionPluginsFromContext(ctx)
	// Fast path: return base unmodified when no per-session plugin tools are active.
	if att == nil || len(att.Tools) == 0 {
		return base
	}
	merged := make(map[string]ToolBinding, len(base)+len(att.Tools))
	for name, b := range base {
		merged[name] = b
	}
	for _, st := range att.Tools {
		// Never overwrite a statically declared agent tool with an uploaded session plugin tool.
		if _, exists := merged[st.Schema.Name]; exists {
			continue
		}
		merged[st.Schema.Name] = ToolBinding{
			Schema:   st.Schema,
			Executor: st.Executor,
		}
	}
	return merged
}

// sessionSkillSummaries converts uploaded per-session plugin skills into progressive-disclosure index summaries.
func sessionSkillSummaries(ctx context.Context) []skills.Summary {
	sessSkills := sessionSkillsFromCtx(ctx)
	if len(sessSkills) == 0 {
		return nil
	}
	out := make([]skills.Summary, 0, len(sessSkills))
	for _, s := range sessSkills {
		var resNames []string
		for k := range s.Resources {
			resNames = append(resNames, k)
		}
		sort.Strings(resNames)
		out = append(out, skills.Summary{
			Name:        s.Name,
			Description: s.Description,
			Resources:   resNames,
		})
	}
	return out
}

// agentHasSkills reports whether progressive-disclosure skills (filesystem, dynamic SkillSource, or per-session plugin) are active.
func agentHasSkills(ctx context.Context, cfg Config) bool {
	if !features.Skills {
		return false
	}
	if len(sessionSkillsFromCtx(ctx)) > 0 {
		return true
	}
	return cfg.Skills != nil && (len(cfg.Agent.Skills) > 0 || cfg.Skills.HasSources())
}

// agentHasSkillResources reports whether any active static, dynamic, or per-session skill exposes auxiliary resources.
func agentHasSkillResources(ctx context.Context, cfg Config) bool {
	for _, s := range sessionSkillsFromCtx(ctx) {
		// Expose load_skill_resource when an uploaded per-session skill carries companion files.
		if len(s.Resources) > 0 {
			return true
		}
	}
	if cfg.Skills == nil {
		return false
	}
	// Dynamic SkillSources may serve supporting resources for any skill on demand.
	if cfg.Skills.HasSources() {
		return true
	}
	for _, s := range cfg.Skills.AgentSummaries(ctx, cfg.Agent.Skills) {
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
	// Append concise skill summaries whenever static, pluggable SkillSource, or per-session plugin skills are active.
	if agentHasSkills(ctx, cfg) {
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
	var cands []skills.Summary
	seen := map[string]struct{}{}
	if cfg.Skills != nil {
		for _, s := range cfg.Skills.AgentSummaries(ctx, cfg.Agent.Skills) {
			cands = append(cands, s)
			seen[s.Name] = struct{}{}
		}
	}
	// Append per-session uploaded plugin skills without clobbering identically named agent skills.
	for _, s := range sessionSkillSummaries(ctx) {
		if _, exists := seen[s.Name]; !exists {
			cands = append(cands, s)
			seen[s.Name] = struct{}{}
		}
	}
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
	// Match skills against the user's words without filenames, IDs or encoded media.
	if parts, ok := input.([]contract.ContentPart); ok {
		var words []string
		// Preserve text order across interleaved attachments.
		for _, part := range parts {
			// Media labels must not act as skill-selection instructions.
			if part.Type == "text" {
				words = append(words, part.Text)
			}
		}
		return strings.Join(words, " ")
	}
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

// modelVisibleToolSchema hides client-collected private_input form fields from the LLM while preserving tool identity.
func modelVisibleToolSchema(binding ToolBinding) contract.ToolSchema {
	schema := binding.Schema
	// Private input schemas describe the client form, not arguments the model should fabricate.
	if isPrivateInputTool(binding) {
		schema.InputSchema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return schema
}

// buildActiveTools deterministically orders tool schemas for prompt-cache prefix stability.
func buildActiveTools(cfg Config, extra []contract.ToolSchema) []contract.ToolSchema {
	return buildActiveToolsFromBindings(context.Background(), cfg, cfg.Tools, extra)
}

// buildActiveToolsFromBindings deterministically orders schemas from bindings, subagents, skills, and extra tools.
func buildActiveToolsFromBindings(ctx context.Context, cfg Config, bindings map[string]ToolBinding, extra []contract.ToolSchema) []contract.ToolSchema {
	byName := make(map[string]contract.ToolSchema)
	for name, b := range bindings {
		byName[name] = modelVisibleToolSchema(b)
	}
	// Expose each subagent as a callable delegation tool.
	for name, sub := range cfg.Subagents {
		byName[name] = subagentToolSchema(name, sub.Description)
	}
	// Inject load_skill and optional load_skill_resource tools whenever progressive-disclosure skills are available.
	if agentHasSkills(ctx, cfg) {
		byName[loadSkillToolName] = loadSkillToolSchema()
		// Expose load_skill_resource when attached skills declare resources or dynamic SkillSources are registered.
		if agentHasSkillResources(ctx, cfg) {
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

// prepareChatInput normalizes direct native requests using the same contract as HTTP chat.
func prepareChatInput(ctx context.Context, cfg Config, req *contract.RunRequest) error {
	// HTTP has already resolved attachments. Custom schema inputs belong to their author.
	if len(req.ModelInput) > 0 || len(cfg.Agent.InputSchema) > 0 {
		return nil
	}
	items, ok := req.Input.([]any)
	// Normalize typed Go slices using the same canonical names as JSON wire inputs.
	switch req.Input.(type) {
	case []contract.ContentPart, []map[string]any:
		raw, err := json.Marshal(req.Input)
		// Do not allow an unserializable part to fall through as plain text.
		if err != nil || json.Unmarshal(raw, &items) != nil {
			return fmt.Errorf("invalid message content")
		}
		ok = true
	}
	// Keep ordinary text and map-based inputs on the existing path.
	if !ok {
		return nil
	}
	parts, err := assets.ResolveParts(ctx, items, cfg.Assets, req.SessionID, req.Principal.UserID)
	// Prevent malformed input from falling through to the JSON text fallback.
	if err != nil {
		return err
	}
	req.ModelInput = parts
	req.Input = assets.HistoryParts(req.ModelInput)
	return nil
}

// initialSessionHistory separates invocation-only model content from the two checkpointable windows.
type initialSessionHistory struct {
	base          *contract.SessionRecord
	start         int
	promptHistory []contract.Message
	modelContent  map[int][]contract.ContentPart
	transcript    []contract.Message
	state         map[string]any
	serverState   map[string]any
	metadata      map[string]any
}

// loadInitialHistory builds both windows from safe messages and keeps attachments in a separate overlay.
func loadInitialHistory(ctx context.Context, cfg Config, req contract.RunRequest) (initialSessionHistory, error) {
	out := initialSessionHistory{
		state:       cloneMap(req.State),
		serverState: map[string]any{},
		metadata:    cloneMap(req.Metadata),
	}
	// Bind new scheduling sessions before inference so late tools cannot recreate deleted owners.
	rec, err := contract.LoadRunSession(ctx, cfg.Store, req, cfg.BindCronSession)
	if err != nil {
		return initialSessionHistory{}, err
	}
	// Recheck after loading to close the gap between scheduler dispatch and session hydration.
	if req.CronOwner != nil && (!req.CronOwner.Matches(rec) || rec.Checkpoint != nil) {
		return initialSessionHistory{}, fmt.Errorf("scheduled session is unavailable")
	}
	// Strip dangling unanswered assistant(tool_call) turns from abandoned suspensions before starting a fresh turn.
	if rec != nil {
		out.state = mergeMaps(rec.State, out.state)
		out.serverState = cloneMap(rec.ServerState)
		out.metadata = mergeMaps(rec.Metadata, out.metadata)
		cleanStored := sanitizeDanglingToolCalls(rec.Messages)
		// Filter stored legacy media before selecting the prompt or saving a new checkpoint.
		out.transcript = historyMessages(cleanStored)
		out.base, out.start = rec, len(out.transcript)
		out.promptHistory = selectHistory(out.transcript, cfg.Agent.History)
	}
	// Direct callers may also supply typed media outside the HTTP chat envelope.
	for _, msg := range req.Messages {
		safe := msg
		safe.Content = assets.StoredParts(msg)
		out.appendInput(safe, directMedia(msg))
	}
	// Only validated, newly supplied media can override a safe user message.
	if msg, ok := inputToMessage(req.Input); ok {
		out.appendInput(msg, req.ModelInput)
	}
	return out, nil
}

// directMedia keeps ordinary history eligible for compaction and never restores legacy JSON payloads.
func directMedia(msg contract.Message) []contract.ContentPart {
	// Only typed media supplied directly by this caller needs a private copy.
	for _, p := range msg.Content {
		// Retain its surrounding ordered parts, including text interleaved with media.
		if p.Base64 != "" || p.URL != "" {
			return msg.Content
		}
	}
	return nil
}

// appendInput keeps bytes out of the transcript and the message list used for suspension.
func (h *initialSessionHistory) appendInput(msg contract.Message, model []contract.ContentPart) {
	// Normal string prompts require no separate content.
	if len(model) > 0 {
		// Allocate a private lookup only when an invocation supplies model-specific content.
		if h.modelContent == nil {
			h.modelContent = make(map[int][]contract.ContentPart)
		}
		h.modelContent[len(h.promptHistory)] = model
	}
	h.promptHistory = append(h.promptHistory, msg)
	h.transcript = append(h.transcript, msg)
}

// historyMessages detaches media payloads without modifying a provider's request or the caller's messages.
func historyMessages(messages []contract.Message) []contract.Message {
	out := append([]contract.Message(nil), messages...)
	// Replace only the content slices. Roles and tool call associations remain intact.
	for i := range out {
		out[i].Content = assets.StoredParts(out[i])
	}
	return out
}

// modelMessages restores private inputs only for active inference, including post-tool steps.
func (a *Agent) modelMessages(ctx context.Context, st *turnState) []contract.Message {
	// A hook's full replacement owns this step and must never regain removed content.
	if st.pendingMessages != nil {
		msgs := st.pendingMessages
		st.pendingMessages = nil
		return msgs
	}
	// Keep ordinary text and resumed invocations on the original compaction path.
	if len(st.modelContent) == 0 {
		return st.withMemory(a.compactHistory(ctx, st, st.messages))
	}
	msgs := slices.Clone(st.messages)
	first := len(msgs)
	// An index is stable across appends. A hook rewriting a message invalidates its override.
	for index, content := range st.modelContent {
		msgs[index].Content = content
		first = min(first, index)
	}
	// Compact only earlier history so no summary copies private data or drops the active files.
	earlier := a.compactHistory(ctx, st, msgs[:first])
	return st.withMemory(append(slices.Clip(earlier), msgs[first:]...))
}

// sanitizeDanglingToolCalls drops incomplete exchanges, including orphan results from earlier sessions.
func sanitizeDanglingToolCalls(msgs []contract.Message) []contract.Message {
	var out []contract.Message
	// Consume each assistant call and all its adjacent results in a single pass.
	for i := 0; i < len(msgs); {
		next, valid := exchangeEnd(msgs, i)
		// Never forward only one side of a tool exchange.
		if valid {
			out = append(out, msgs[i:next]...)
		}
		i = next
	}
	return out
}

// exchangeEnd identifies an indivisible message or a complete assistant/tool result group.
func exchangeEnd(msgs []contract.Message, i int) (int, bool) {
	pending, valid := assistantToolCallIDs(msgs[i])
	// Ordinary messages stand alone. Stray results cannot begin a new exchange.
	if len(pending) == 0 {
		return i + 1, valid && msgs[i].Role != "tool"
	}
	j := i + 1
	// Consume the whole span even on failure to avoid retaining orphaned results.
	for j < len(msgs) && msgs[j].Role == "tool" {
		id := msgs[j].ToolCallID
		// Duplicate and unrelated replies cannot fulfill an outstanding call.
		if !pending[id] {
			valid = false
		}
		delete(pending, id)
		j++
	}
	return j, valid && len(pending) == 0
}

// assistantToolCallIDs requires a distinct nonempty ID for every declared call.
func assistantToolCallIDs(msg contract.Message) (map[string]bool, bool) {
	// Only assistant turns can initiate a group.
	if msg.Role != "assistant" {
		return nil, true
	}
	var ids map[string]bool
	for _, p := range msg.Content {
		// Accompanying text does not need a result.
		if p.Type != "tool_call" {
			continue
		}
		id, _ := p.Data["id"].(string)
		// No result can unambiguously satisfy a missing or repeated identifier.
		if id == "" || ids[id] {
			return ids, false
		}
		// Plain assistant replies do not allocate a call set.
		if ids == nil {
			ids = make(map[string]bool)
		}
		ids[id] = true
	}
	return ids, true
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

// alignSplitBeforeTool moves a compaction boundary to the start of any crossing exchange.
func alignSplitBeforeTool(msgs []contract.Message, split int) int {
	start := 0
	// Advance only by the same complete spans used for validation and budget trimming.
	for start < split {
		end, _ := exchangeEnd(msgs, start)
		// Keep a crossing call and all of its results in the recent tail.
		if end > split {
			break
		}
		start = end
	}
	return start
}

// inputToMessage converts an arbitrary RunRequest.Input payload into a user Message.
func inputToMessage(input any) (contract.Message, bool) {
	// Omit empty user turn when input is nil.
	if input == nil {
		return contract.Message{}, false
	}
	switch v := input.(type) {
	case []contract.ContentPart:
		// Preserve the ordered chat projection instead of serializing it into a text prompt.
		return contract.Message{Role: "user", Content: v}, len(v) > 0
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
