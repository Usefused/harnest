// Tests the preview of an agent and the messages that Studio passes to it.
package studio

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// previewAgent is a small stand-in for a served agent. It answers only in sessions it knows.
type previewAgent struct {
	server   *httptest.Server
	sessions map[string]bool
	locked   bool
}

// newPreviewAgent starts the stand-in.
func newPreviewAgent(t *testing.T) *previewAgent {
	t.Helper()
	agent := &previewAgent{sessions: map[string]bool{}}
	agent.server = httptest.NewServer(agent)
	t.Cleanup(agent.server.Close)
	return agent
}

// ServeHTTP covers the routes that a preview uses.
func (a *previewAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch r.URL.Path {
	case "/agent":
		if a.locked {
			w.WriteHeader(http.StatusUnauthorized)
		}
	case "/sessions":
		a.sessions[body["id"].(string)] = true
	case "/responses":
		if !a.sessions[body["sessionId"].(string)] {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"unknown session"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"r1","status":"completed","outputText":"hello"}`))
	case "/responses/r1/steps":
		_, _ = w.Write([]byte(`{"steps":[{"name":"step_1"}]}`))
	}
}

// attach makes Studio treat the stand-in as the preview of a project.
func (a *previewAgent) attach(t *testing.T, srv *Server, project string) {
	t.Helper()
	srv.jobs.order = append(srv.jobs.order, "preview")
	srv.jobs.jobs["preview"] = &job{record: jobRecord{ID: "preview", Project: project, Status: "running", Serving: true}, done: make(chan struct{})}
	srv.previews.jobID, srv.previews.sessions = "preview", map[string]string{}
	srv.previews.port = a.server.Listener.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { srv.jobs.jobs["preview"].record.Status = "succeeded" })
}

// TestPreviewKeepsAConversation creates one session for a conversation and a new one after the agent forgot it.
func TestPreviewKeepsAConversation(t *testing.T) {
	srv, _ := newTestStudio(t)
	agent := newPreviewAgent(t)
	message := map[string]any{"project": "alpha", "conversation": "c1", "input": "hi"}
	call(t, srv, "POST", "/api/preview/message", message, 409)
	agent.attach(t, srv, "alpha")
	first := call(t, srv, "POST", "/api/preview/message", message, 200)
	second := call(t, srv, "POST", "/api/preview/message", message, 200)
	if first["session_id"] != second["session_id"] || len(agent.sessions) != 1 || len(first["steps"].([]any)) != 1 {
		t.Fatalf("unexpected replies: %v %v", first, second)
	}
	agent.sessions = map[string]bool{}
	call(t, srv, "POST", "/api/preview/message", message, 400)
	call(t, srv, "POST", "/api/preview/message", message, 200)
}

// TestPreviewStatusTellsWhy covers a ready, a protected and another project's agent.
func TestPreviewStatusTellsWhy(t *testing.T) {
	srv, _ := newTestStudio(t)
	agent := newPreviewAgent(t)
	state := func(project string) map[string]any {
		return call(t, srv, "GET", "/api/preview?project="+project, nil, 200)
	}
	if got := state("alpha"); got["status"] != "idle" {
		t.Fatalf("nothing runs yet: %v", got)
	}
	agent.attach(t, srv, "alpha")
	if got := state("alpha"); got["status"] != "ready" || got["url"] == "" {
		t.Fatalf("the agent is ready: %v", got)
	}
	if got := state("beta"); got["status"] != "idle" || got["active_job"] == nil {
		t.Fatalf("another project must see the running agent: %v", got)
	}
	agent.locked = true
	if got := state("alpha"); got["status"] != "unavailable" || got["detail"] == nil {
		t.Fatalf("a protected agent needs an explanation: %v", got)
	}
}
