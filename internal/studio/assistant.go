// Serves native Go AI builder proposals and AG-UI SSE streams backed by internal/goruntime/llm.
package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/llm"
)

type builderRequest struct {
	Project string   `json:"project"`
	Prompt  string   `json:"prompt"`
	Model   string   `json:"model"`
	Paths   []string `json:"paths"`
}

// defaultBuilderModel returns the configured builder model ID from environment variables.
func defaultBuilderModel() string {
	for _, key := range []string{"HARNEST_BUILDER_MODEL", "OPENAI_MODEL"} {
		if val := strings.TrimSpace(os.Getenv(key)); val != "" {
			return val
		}
	}
	return ""
}

// resolveBuilderModelConfig resolves model endpoint and credentials purely from environment/config.
func (s *Server) resolveBuilderModelConfig(requestedModel string) (llm.ModelConfig, error) {
	model := strings.TrimSpace(requestedModel)
	if model == "" {
		model = defaultBuilderModel()
	}
	apiKey := firstEnv("HARNEST_BUILDER_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY")
	baseURL := firstEnv("HARNEST_BUILDER_API_BASE", "OPENAI_BASE_URL")
	// Fail clearly with actionable guidance when no builder credentials are available.
	if model == "" || apiKey == "" {
		return llm.ModelConfig{}, fmt.Errorf("configure HARNEST_BUILDER_MODEL (or OPENAI_MODEL) and HARNEST_BUILDER_API_KEY (or OPENAI_API_KEY) to use Build with AI")
	}
	style, provider := detectProviderStyle(model)
	if baseURL == "" {
		baseURL = defaultBaseURLForStyle(style)
	}
	return llm.ModelConfig{
		Provider: provider, Model: model, BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey: apiKey, APIStyle: style, MaxAttempts: 2, InitialBackoff: 100,
	}, nil
}

// detectProviderStyle maps a model identifier prefix to its native LLM wire protocol.
func detectProviderStyle(model string) (string, string) {
	lower := strings.ToLower(model)
	if strings.HasPrefix(lower, "anthropic/") || strings.HasPrefix(lower, "claude-") {
		return llm.APIStyleAnthropicMessages, "anthropic"
	}
	if strings.HasPrefix(lower, "gemini/") || strings.HasPrefix(lower, "gemini-") {
		return llm.APIStyleGemini, "gemini"
	}
	return llm.APIStyleChatCompletions, "openai"
}

// defaultBaseURLForStyle returns the upstream API base URL for each native provider protocol.
func defaultBaseURLForStyle(style string) string {
	switch style {
	case llm.APIStyleAnthropicMessages:
		return "https://api.anthropic.com"
	case llm.APIStyleGemini:
		return "https://generativelanguage.googleapis.com"
	default:
		return "https://api.openai.com/v1"
	}
}

// firstEnv returns the first non-empty trimmed environment variable value.
func firstEnv(keys ...string) string {
	for _, k := range keys {
		if val := strings.TrimSpace(os.Getenv(k)); val != "" {
			return val
		}
	}
	return ""
}

// handlePropose runs one synchronous builder proposal request through internal/goruntime/llm.
func (s *Server) handlePropose(w http.ResponseWriter, r *http.Request) {
	var req builderRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	proposal, err := s.runBuilderLLM(r.Context(), req, nil)
	if err != nil {
		writeDetailError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, proposal)
}

// handleAGUI streams AG-UI SSE events matching studio/assets/agui.js expectations.
func (s *Server) handleAGUI(w http.ResponseWriter, r *http.Request) {
	var envelope struct {
		ThreadID       string `json:"threadId"`
		RunID          string `json:"runId"`
		Messages       []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		ForwardedProps builderRequest `json:"forwardedProps"`
	}
	if err := decodeJSONBody(r, &envelope); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	req := envelope.ForwardedProps
	if req.Prompt == "" && len(envelope.Messages) > 0 {
		req.Prompt = envelope.Messages[len(envelope.Messages)-1].Content
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeDetailError(w, http.StatusInternalServerError, "Streaming is not supported")
		return
	}
	s.streamAGUIProposal(w, flusher, r.Context(), envelope.ThreadID, envelope.RunID, req)
}

// streamAGUIProposal emits RUN_STARTED, studio.activity, studio.proposal, and RUN_FINISHED or RUN_ERROR frames.
func (s *Server) streamAGUIProposal(
	w http.ResponseWriter, flusher http.Flusher, ctx context.Context, threadID, runID string, req builderRequest,
) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	emitSSE(w, flusher, map[string]any{"type": "RUN_STARTED", "threadId": threadID, "runId": runID})
	emitSSE(w, flusher, map[string]any{"type": "CUSTOM", "name": "studio.activity", "value": map[string]string{"message": "Reading selected source files…"}})
	proposal, err := s.runBuilderLLM(ctx, req, func(msg string) {
		emitSSE(w, flusher, map[string]any{"type": "CUSTOM", "name": "studio.activity", "value": map[string]string{"message": msg}})
	})
	if err != nil {
		emitSSE(w, flusher, map[string]any{"type": "RUN_ERROR", "message": err.Error()})
		return
	}
	emitSSE(w, flusher, map[string]any{"type": "CUSTOM", "name": "studio.proposal", "value": proposal})
	emitSSE(w, flusher, map[string]any{"type": "RUN_FINISHED", "threadId": threadID, "runId": runID})
}

// runBuilderLLM sends selected source context to the native Go LLM client and formats the reply as a Studio proposal.
func (s *Server) runBuilderLLM(ctx context.Context, req builderRequest, progress func(string)) (map[string]any, error) {
	modelCfg, err := s.resolveBuilderModelConfig(req.Model)
	if err != nil {
		return nil, err
	}
	rootDir, err := s.resolveProjectDir(req.Project)
	if err != nil {
		return nil, err
	}
	contextText, usedPaths := gatherBuilderContext(rootDir, req.Paths)
	if progress != nil {
		progress("Calling builder model…")
	}
	client := s.cfg.LLMClient
	if client == nil {
		client = llm.NewHTTPClient(&http.Client{Timeout: 2 * time.Minute})
	}
	res, err := client.Stream(ctx, llm.StreamRequest{
		Model:        modelCfg,
		Instructions: "You are Harnest Studio's Loop builder assistant. Answer concisely and ground guidance in the supplied files.",
		Messages:     []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: contextText + "\n\nRequest:\n" + req.Prompt}}}},
	}, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"kind":          "message",
		"summary":       res.Text,
		"files":         []proposedFile{},
		"context_paths": usedPaths,
	}, nil
}

// gatherBuilderContext reads up to 8 selected project files into prompt context safely.
func gatherBuilderContext(rootDir string, paths []string) (string, []string) {
	var b strings.Builder
	var used []string
	for _, rel := range paths {
		if len(used) >= 8 {
			break
		}
		target, err := safeJoin(rootDir, rel)
		if err != nil {
			continue
		}
		raw, err := readBoundedRegularFile(target)
		if err != nil {
			continue
		}
		used = append(used, rel)
		fmt.Fprintf(&b, "\n--- %s ---\n%s\n", rel, string(raw))
	}
	return b.String(), used
}

// emitSSE encodes one AG-UI JSON event as a Server-Sent Events data frame and flushes immediately.
func emitSSE(w http.ResponseWriter, flusher http.Flusher, event map[string]any) {
	raw, err := json.Marshal(event)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
	flusher.Flush()
}
