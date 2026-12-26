// Supervises live Loop agent preview servers using HTTP /healthz + /agent readiness checks.
package studio

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

type previewInstance struct {
	Project string
	Port    int
	JobID   string
}

type previewManager struct {
	server *Server
	client *http.Client
	mu     sync.Mutex
	active map[string]*previewInstance
}

// newPreviewManager initializes an empty preview instance registry.
func newPreviewManager(server *Server) previewManager {
	return previewManager{
		server: server,
		client: &http.Client{Timeout: 5 * time.Second},
		active: map[string]*previewInstance{},
	}
}

// allocateLoopbackPort finds a free ephemeral TCP port on 127.0.0.1.
func allocateLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// handlePreviewStart launches `harnest serve --reload` for the requested project on a loopback port.
func (s *Server) handlePreviewStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string `json:"project"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	dir, err := s.resolveProjectDir(body.Project)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	port, err := allocateLoopbackPort()
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	args := []string{"serve", dir, "--port", fmt.Sprintf("%d", port), "--reload", "--playground=false"}
	job, err := s.jobs.start(body.Project, s.withPackArgs("serve", args), true)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.previews.mu.Lock()
	s.previews.active[body.Project] = &previewInstance{Project: body.Project, Port: port, JobID: job.ID}
	s.previews.mu.Unlock()
	writeJSON(w, http.StatusOK, job)
}

// handlePreviewGet reports preview readiness by polling /healthz and /agent over loopback HTTP.
func (s *Server) handlePreviewGet(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	s.previews.mu.Lock()
	inst := s.previews.active[project]
	s.previews.mu.Unlock()
	if inst == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "idle"})
		return
	}
	jobSnap, found := s.findJobSnapshot(inst.JobID)
	if !found {
		writeJSON(w, http.StatusOK, map[string]any{"status": "idle"})
		return
	}
	if jobSnap.Status != "running" {
		writeJSON(w, http.StatusOK, map[string]any{"status": jobSnap.Status, "job": jobSnap})
		return
	}
	agentInfo, ready := s.previews.probeReady(inst.Port)
	status := "starting"
	if ready {
		status = "ready"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": status, "job": jobSnap, "url": fmt.Sprintf("http://127.0.0.1:%d", inst.Port), "agent": agentInfo,
	})
}

// probeReady checks GET /healthz and GET /agent on the local preview server.
func (m *previewManager) probeReady(port int) (map[string]any, bool) {
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	health, err := m.client.Get(base + "/healthz")
	if err != nil {
		return nil, false
	}
	_ = health.Body.Close()
	if health.StatusCode != http.StatusOK {
		return nil, false
	}
	resp, err := m.client.Get(base + "/agent")
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var info map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&info)
	return info, true
}

// findJobSnapshot returns a safe copy of one job record by ID.
func (s *Server) findJobSnapshot(id string) (jobRecord, bool) {
	s.jobs.mu.Lock()
	defer s.jobs.mu.Unlock()
	j, ok := s.jobs.jobs[id]
	if !ok {
		return jobRecord{}, false
	}
	snap := *j
	snap.Output = boundedTail(j.buf.String(), maxJobOutputBytes)
	snap.cmd = nil
	return snap, true
}

// handlePreviewMessage proxies one user message to POST /responses on the running preview server.
func (s *Server) handlePreviewMessage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project      string `json:"project"`
		Conversation string `json:"conversation"`
		Input        string `json:"input"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	s.previews.mu.Lock()
	inst := s.previews.active[body.Project]
	s.previews.mu.Unlock()
	if inst == nil {
		writeDetailError(w, http.StatusConflict, "Start the preview agent before sending messages")
		return
	}
	start := time.Now()
	payload, _ := json.Marshal(map[string]any{"input": body.Input, "sessionId": body.Conversation})
	url := fmt.Sprintf("http://127.0.0.1:%d/responses", inst.Port)
	resp, err := s.previews.client.Post(url, "application/json", bytes.NewReader(payload))
	if err != nil {
		writeDetailError(w, http.StatusBadGateway, fmt.Sprintf("Preview agent unreachable: %v", err))
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxStudioBodyBytes))
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		writeDetailError(w, http.StatusBadGateway, "Preview agent returned invalid JSON")
		return
	}
	steps := s.previews.fetchSteps(inst.Port, parsed)
	writeJSON(w, http.StatusOK, map[string]any{
		"response":    parsed,
		"session_id":  body.Conversation,
		"duration_ms": time.Since(start).Milliseconds(),
		"steps":       steps,
	})
}

// fetchSteps fetches optional step trace details from GET /responses/{id}/steps.
func (m *previewManager) fetchSteps(port int, response map[string]any) []any {
	id, _ := response["id"].(string)
	if id == "" {
		return nil
	}
	resp, err := m.client.Get(fmt.Sprintf("http://127.0.0.1:%d/responses/%s/steps", port, id))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var payload struct {
		Steps []any `json:"steps"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil
	}
	return payload.Steps
}

// stopAll stops all active preview jobs on server shutdown.
func (m *previewManager) stopAll() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.active))
	for _, inst := range m.active {
		ids = append(ids, inst.JobID)
	}
	m.active = map[string]*previewInstance{}
	m.mu.Unlock()
	for _, id := range ids {
		_ = m.server.jobs.stop(id)
	}
}
