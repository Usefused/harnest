// Serves Build with AI: a plain request, and the same request as an AG-UI event stream.
package studio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const (
	maxBuilderPrompt  = 16000
	maxBuilderHistory = 6
	maxBuilderFiles   = 24
)

type conversationTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// builderRequest is what the user sends, with the source and limits the user allows.
type builderRequest struct {
	Project             string             `json:"project"`
	Prompt              string             `json:"prompt"`
	Model               string             `json:"model"`
	Paths               []string           `json:"paths"`
	History             []conversationTurn `json:"history"`
	Timeout             int                `json:"timeout"`
	MaxTokens           int                `json:"max_tokens"`
	AllowRelatedSource  bool               `json:"allow_related_source"`
	AllowFusedDiscovery bool               `json:"allow_fused_discovery"`
}

// check bounds the request before any source is read.
func (b builderRequest) check() error {
	switch {
	case strings.TrimSpace(b.Prompt) == "":
		return invalid("Describe what the agent should do.")
	case len(b.Prompt) > maxBuilderPrompt:
		return invalid("Shorten the request to %d characters.", maxBuilderPrompt)
	case len(b.Paths) > maxBuilderFiles:
		return invalid("Select at most %d files.", maxBuilderFiles)
	case len(b.History) > maxBuilderHistory:
		return invalid("Send at most %d earlier messages.", maxBuilderHistory)
	default:
		return nil
	}
}

// proposeChanges answers with the finished proposal.
func (s *Server) proposeChanges(r *http.Request, body builderRequest) (any, error) {
	return s.runBuilder(r.Context(), body, func(string) {})
}

// aguiRequest is the AG-UI envelope. Studio's own options travel in forwardedProps.
type aguiRequest struct {
	ThreadID string `json:"threadId"`
	RunID    string `json:"runId"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	ForwardedProps builderRequest `json:"forwardedProps"`
}

// streamChanges reports progress while the builder works and ends with the proposal or an error.
func (s *Server) streamChanges(w http.ResponseWriter, r *http.Request) {
	var envelope aguiRequest
	if err := decodeJSONBody(r, &envelope); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	request := envelope.ForwardedProps
	if request.Prompt == "" && len(envelope.Messages) > 0 {
		request.Prompt = envelope.Messages[len(envelope.Messages)-1].Content
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	run := map[string]any{"threadId": envelope.ThreadID, "runId": envelope.RunID}
	emitEvent(w, "RUN_STARTED", run)
	proposal, err := s.runBuilder(r.Context(), request, func(message string) {
		emitEvent(w, "CUSTOM", map[string]any{"name": "studio.activity", "value": map[string]string{"message": message}})
	})
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			emitEvent(w, "RUN_ERROR", map[string]any{"message": err.Error()})
		}
		return
	}
	emitEvent(w, "CUSTOM", map[string]any{"name": "studio.proposal", "value": proposal})
	emitEvent(w, "RUN_FINISHED", run)
}

// emitEvent writes one AG-UI event and sends it at once.
func emitEvent(w http.ResponseWriter, kind string, fields map[string]any) {
	event := map[string]any{"type": kind}
	for name, value := range fields {
		event[name] = value
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
	_ = http.NewResponseController(w).Flush()
}
