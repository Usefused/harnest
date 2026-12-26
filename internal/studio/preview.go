// Runs the open agent and passes test messages to it. Only one agent runs as a preview at a time.
package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

const (
	previewProbeTimeout   = 2 * time.Second
	previewMessageTimeout = 5 * time.Minute
	maxPreviewSessions    = 64
)

// previewManager remembers the running preview and the agent session of each test conversation.
type previewManager struct {
	mu       sync.Mutex
	jobID    string
	port     int
	sessions map[string]string
	// sending makes messages wait for each other, as a conversation has one turn at a time.
	sending sync.Mutex
}

type previewProject struct {
	Project string `json:"project"`
}

type previewMessage struct {
	Project      string `json:"project"`
	Conversation string `json:"conversation"`
	Input        string `json:"input"`
}

type previewStatus struct {
	Status    string     `json:"status"`
	Job       *jobRecord `json:"job,omitempty"`
	ActiveJob *jobRecord `json:"active_job,omitempty"`
	URL       string     `json:"url,omitempty"`
	Detail    string     `json:"detail,omitempty"`
}

// allocateLoopbackPort finds a free port on this computer.
func allocateLoopbackPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

// startPreview serves the agent and rebuilds it when its source changes. A running preview is reused.
func (s *Server) startPreview(_ *http.Request, body previewProject) (any, error) {
	dir, err := s.resolveProjectDir(body.Project)
	if err != nil {
		return nil, err
	}
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()
	if active, ok := s.jobs.find(s.previews.jobID); ok && active.Status == "running" {
		if active.Project != body.Project {
			return nil, conflict("Stop the running agent before you run another one.")
		}
		return active, nil
	}
	port, err := allocateLoopbackPort()
	if err != nil {
		return nil, err
	}
	args := []string{"serve", dir, "--port", strconv.Itoa(port), "--reload"}
	job, err := s.jobs.start(body.Project, args, true)
	if err != nil {
		return nil, err
	}
	s.previews.jobID, s.previews.port, s.previews.sessions = job.ID, port, map[string]string{}
	return job, nil
}

// previewState reports whether the agent of this project can take messages.
func (s *Server) previewState(r *http.Request) (any, error) {
	return s.checkPreview(r.Context(), r.URL.Query().Get("project")), nil
}

// checkPreview tells a building, ready, protected and stopped agent apart.
func (s *Server) checkPreview(ctx context.Context, project string) previewStatus {
	s.previews.mu.Lock()
	jobID, port := s.previews.jobID, s.previews.port
	s.previews.mu.Unlock()
	job, ok := s.jobs.find(jobID)
	if !ok {
		return previewStatus{Status: "idle"}
	}
	if job.Project != project {
		return previewStatus{Status: "idle", ActiveJob: &job}
	}
	status := previewStatus{Status: job.Status, Job: &job}
	if job.Status != "running" {
		return status
	}
	status.Status = "starting"
	if callAgent(ctx, port, http.MethodGet, "/healthz", nil, nil, previewProbeTimeout) != nil {
		return status
	}
	if err := callAgent(ctx, port, http.MethodGet, "/agent", nil, nil, previewProbeTimeout); err != nil {
		status.Status, status.Detail = "unavailable", err.Error()
		return status
	}
	status.Status, status.URL = "ready", agentURL(port, "/")
	return status
}

// agentURL addresses the preview. The browser never chooses the host or port.
func agentURL(port int, path string) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", port, path)
}

// callAgent sends one request to the preview and never repeats it, because the agent may act on it.
func callAgent(ctx context.Context, port int, method, path string, body, result any, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(ctx, method, agentURL(port, path), payload)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return upstream("The agent did not answer. Check its output before you retry, because an action may already have run.")
	}
	defer response.Body.Close()
	return readAgentReply(response, result)
}

// readAgentReply decodes a bounded reply and explains the errors a user can act on.
func readAgentReply(response *http.Response, result any) error {
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxStudioBodyBytes+1))
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return conflict("This agent requires sign-in. Open its Playground to sign in and test it.")
	case response.StatusCode >= http.StatusBadRequest:
		return &agentError{status: response.StatusCode, detail: agentErrorDetail(raw)}
	case err != nil || len(raw) > maxStudioBodyBytes:
		return upstream("The reply is too large to show here. Open the agent's Playground.")
	case result == nil:
		return nil
	}
	if json.Unmarshal(raw, result) != nil {
		return upstream("The agent returned an unreadable reply. Check its output before you retry.")
	}
	return nil
}

// agentError is a refusal by the agent itself.
type agentError struct {
	status int
	detail string
}

// Error passes on the agent's explanation.
func (e *agentError) Error() string {
	return fmt.Sprintf("The agent returned HTTP %d. %s", e.status, e.detail)
}

// agentErrorDetail reads the message from an error reply.
func agentErrorDetail(raw []byte) string {
	var reply struct {
		Detail string `json:"detail"`
		Error  any    `json:"error"`
	}
	if json.Unmarshal(raw, &reply) == nil {
		if reply.Detail != "" {
			return reply.Detail
		}
		if text, ok := reply.Error.(string); ok {
			return text
		}
	}
	return "Check its output for details."
}

// sendPreview runs one turn of a test conversation.
func (s *Server) sendPreview(r *http.Request, body previewMessage) (any, error) {
	if !s.previews.sending.TryLock() {
		return nil, conflict("Wait for the agent's current reply before you send another message.")
	}
	defer s.previews.sending.Unlock()
	status := s.checkPreview(r.Context(), body.Project)
	if status.Status != "ready" {
		if status.Detail == "" {
			status.Detail = "Run the agent and wait until it is ready."
		}
		return nil, conflict("%s", status.Detail)
	}
	s.previews.mu.Lock()
	port := s.previews.port
	s.previews.mu.Unlock()
	session, err := s.previewSession(r.Context(), port, body.Conversation)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	reply := map[string]any{}
	message := map[string]any{"input": body.Input, "sessionId": session, "stream": false}
	if err := callAgent(r.Context(), port, http.MethodPost, "/responses", message, &reply, previewMessageTimeout); err != nil {
		var refused *agentError
		if errors.As(err, &refused) && refused.status == http.StatusNotFound {
			// The agent forgot the session, for example after a rebuild.
			s.forgetPreviewSession(body.Conversation)
		}
		return nil, err
	}
	elapsed := time.Since(started).Milliseconds()
	return map[string]any{
		"response": reply, "session_id": session, "duration_ms": elapsed,
		"steps": recordedSteps(r.Context(), port, reply["id"], session),
	}, nil
}

// previewSession returns the agent session of a test conversation and creates it for the first message.
func (s *Server) previewSession(ctx context.Context, port int, conversation string) (string, error) {
	s.previews.mu.Lock()
	session, known := s.previews.sessions[conversation]
	count := len(s.previews.sessions)
	s.previews.mu.Unlock()
	if known {
		return session, nil
	}
	if conversation == "" || count >= maxPreviewSessions {
		return "", conflict("Restart the agent to begin more conversations.")
	}
	suffix, err := randomHex(16)
	if err != nil {
		return "", err
	}
	session = "studio-" + suffix
	if err := callAgent(ctx, port, http.MethodPost, "/sessions", map[string]any{"id": session}, nil, previewMessageTimeout); err != nil {
		return "", err
	}
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()
	s.previews.sessions[conversation] = session
	return session, nil
}

// forgetPreviewSession makes the next message start a new session.
func (s *Server) forgetPreviewSession(conversation string) {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()
	delete(s.previews.sessions, conversation)
}

// recordedSteps lists the finished steps of a reply. The reply itself counts even when this fails.
func recordedSteps(ctx context.Context, port int, id any, session string) []any {
	response, ok := id.(string)
	if !ok || response == "" {
		return []any{}
	}
	var page struct {
		Steps []any `json:"steps"`
	}
	path := "/responses/" + url.PathEscape(response) + "/steps?sessionId=" + url.QueryEscape(session)
	if callAgent(ctx, port, http.MethodGet, path, nil, &page, previewProbeTimeout) != nil || page.Steps == nil {
		return []any{}
	}
	return page.Steps
}
