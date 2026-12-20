// Package fakellm is a scripted, deterministic OpenAI-compatible chat-completions server for contract tests.
package fakellm

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// Server is a running fake model endpoint.
type Server struct {
	http     *httptest.Server
	mu       sync.Mutex
	script   Script
	consumed map[int]bool
	requests []Request
}

// Start launches a fake model that answers according to script.
func Start(script Script) *Server {
	s := &Server{script: script, consumed: map[int]bool{}}
	s.http = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// URL returns the base URL ending in /v1, suitable for OPENAI_BASE_URL.
func (s *Server) URL() string {
	return s.http.URL + "/v1"
}

// Close stops the server and releases held requests.
func (s *Server) Close() {
	s.http.CloseClientConnections()
	s.http.Close()
}

// SetScript replaces the script and forgets which turns were consumed.
func (s *Server) SetScript(script Script) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = script
	s.consumed = map[int]bool{}
}

// Requests returns a copy of every recorded chat-completions request in arrival order.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Reset forgets recorded requests and consumed turns while keeping the script.
func (s *Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
	s.consumed = map[int]bool{}
}

// WaitForRequests blocks until at least n requests arrived or the timeout elapses.
func (s *Server) WaitForRequests(n int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		// Poll the recorder; the engine calls the model asynchronously.
		if len(s.Requests()) >= n {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return len(s.Requests()) >= n
}

// serve handles one HTTP request from the engine.
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	// Only chat completions are modelled; model listings answer with an empty list.
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		return
	}
	// Anything other than a chat completion POST is a contract violation by the engine.
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		writeJSON(w, http.StatusNotFound, errorEnvelope("fakellm: unsupported route "+r.URL.Path))
		return
	}
	raw, _ := io.ReadAll(r.Body)
	req, turn := s.record(r, raw)
	s.answer(w, r, req, turn)
}

// record stores the request and picks the scripted turn under one lock.
func (s *Server) record(r *http.Request, raw []byte) (Request, Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	header := map[string]string{"Authorization": r.Header.Get("Authorization")}
	req := parseRequest(len(s.requests), r.URL.Path, header, raw)
	s.requests = append(s.requests, req)
	return req, s.pick(req)
}

// pick chooses the turn for a request; callers must hold the lock.
func (s *Server) pick(req Request) Turn {
	// A custom function gets the first chance to answer.
	if s.script.Func != nil {
		if turn, ok := s.script.Func(req); ok {
			return turn
		}
	}
	// Predicate turns claim matching requests before positional turns do.
	if turn, ok := s.pickMatching(req, true); ok {
		return turn
	}
	// Positional turns answer the remaining requests in order.
	if turn, ok := s.pickMatching(req, false); ok {
		return turn
	}
	// Nothing matched: use the explicit fallback or a neutral text answer.
	if s.script.Fallback != nil {
		return *s.script.Fallback
	}
	return Turn{Text: "ok"}
}

// pickMatching finds the first unconsumed predicate or positional turn; callers hold the lock.
func (s *Server) pickMatching(req Request, predicate bool) (Turn, bool) {
	for i, turn := range s.script.Turns {
		// Skip turns already consumed or belonging to the other matching phase.
		if s.consumed[i] || (turn.When != nil) != predicate {
			continue
		}
		// Predicate turns must match the current request before claiming it.
		if predicate && !turn.When(req) {
			continue
		}
		s.consume(i, turn)
		return turn, true
	}
	return Turn{}, false
}

// consume marks a turn as used unless it repeats.
func (s *Server) consume(index int, turn Turn) {
	// Repeating turns stay eligible for later requests.
	if !turn.Repeat {
		s.consumed[index] = true
	}
}

// answer writes the scripted turn to the engine.
func (s *Server) answer(w http.ResponseWriter, r *http.Request, req Request, turn Turn) {
	// Optional hold lets tests keep a model call in flight (cancellation, concurrency).
	if turn.Hold != nil {
		select {
		case <-turn.Hold:
		case <-r.Context().Done():
			return
		}
	}
	// Optional delay simulates a slow model.
	if turn.Delay > 0 {
		time.Sleep(turn.Delay)
	}
	// Injected HTTP failures replace the whole completion.
	if turn.Status != 0 {
		writeInjectedError(w, turn)
		return
	}
	// The stream flag decides between SSE and a single JSON document.
	if req.Stream {
		writeStream(w, req, turn)
		return
	}
	writeJSON(w, http.StatusOK, completionBody(req, turn))
}
