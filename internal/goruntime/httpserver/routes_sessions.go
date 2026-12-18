// Package httpserver exposes the native Go HTTP, SSE, A2A, and AG-UI runtime endpoints.
package httpserver

import (
	"net/http"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// mountSessionRoutes registers CRUD and message listing routes under /sessions.
func (s *Server) mountSessionRoutes() {
	s.mux.HandleFunc("POST /sessions", s.handleCreateSession)
	s.mux.HandleFunc("GET /sessions", s.handleListSessions)
	s.mux.HandleFunc("GET /sessions/{id}", s.handleGetSession)
	s.mux.HandleFunc("GET /sessions/{id}/messages", s.handleGetSessionMessages)
	s.mux.HandleFunc("PATCH /sessions/{id}", s.handlePatchSession)
	s.mux.HandleFunc("DELETE /sessions/{id}", s.handleDeleteSession)
}

// handleCreateSession creates a new principal-owned session record.
func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	if s.store == nil {
		writeErrorJSON(w, http.StatusServiceUnavailable, "session store is unavailable")
		return
	}
	payload, ok := s.readJSONObject(w, r)
	if !ok {
		return
	}
	sessID, state, ok := parseCreateSessionInput(w, payload)
	if !ok {
		return
	}
	existing, err := s.store.GetSession(r.Context(), sessID)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	if existing != nil {
		writeErrorJSON(w, http.StatusConflict, "Session already exists")
		return
	}
	rec := &contract.SessionRecord{
		ID:       sessID,
		UserID:   principal.UserID,
		Messages: []contract.Message{},
		State:    state,
	}
	if err := s.store.PutSession(r.Context(), rec); err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, sessionPayload(rec))
}

// parseCreateSessionInput validates optional id and state fields on POST /sessions.
func parseCreateSessionInput(w http.ResponseWriter, payload map[string]any) (string, map[string]any, bool) {
	sessID := newRandomID("sess_")
	if rawID, exists := payload["id"]; exists {
		s, ok := rawID.(string)
		if !ok || strings.TrimSpace(s) == "" {
			writeErrorJSON(w, http.StatusBadRequest, "id must be non-empty")
			return "", nil, false
		}
		sessID = s
	}
	state := map[string]any{}
	if rawState, exists := payload["state"]; exists && rawState != nil {
		m, ok := rawState.(map[string]any)
		if !ok {
			writeErrorJSON(w, http.StatusBadRequest, "state must be an object")
			return "", nil, false
		}
		state = m
	}
	return sessID, state, true
}

// handleListSessions returns sessions owned by the authenticated principal.
func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	if s.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"sessions": []any{}, "nextCursor": nil})
		return
	}
	recs, err := s.store.ListSessions(r.Context(), principal.UserID)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	items := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		items = append(items, sessionPayload(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": items, "nextCursor": nil})
}

// handleGetSession fetches one session when owned by the authenticated principal.
func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSession(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, sessionPayload(rec))
}

// handleGetSessionMessages returns the stored conversation transcript for one owned session.
func (s *Server) handleGetSessionMessages(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSession(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	msgs := rec.Messages
	if msgs == nil {
		msgs = []contract.Message{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId":  rec.ID,
		"userId":     rec.UserID,
		"messages":   msgs,
		"nextCursor": nil,
	})
}

// handlePatchSession merges stateDelta into an existing owned session.
func (s *Server) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSession(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	payload, ok := s.readJSONObject(w, r)
	if !ok {
		return
	}
	delta, ok := payload["stateDelta"].(map[string]any)
	if !ok {
		writeErrorJSON(w, http.StatusBadRequest, "Expected stateDelta object")
		return
	}
	if rec.State == nil {
		rec.State = map[string]any{}
	}
	for k, v := range delta {
		rec.State[k] = v
	}
	if err := s.store.PutSession(r.Context(), rec); err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sessionPayload(rec))
}

// handleDeleteSession deletes a principal-owned session record.
func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSession(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	if err := s.store.DeleteSession(r.Context(), rec.ID); err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.cleanupSessionEntries(rec.ID)
	w.WriteHeader(http.StatusNoContent)
}

// loadOwnedSession authenticates the caller and verifies session existence and ownership.
func (s *Server) loadOwnedSession(w http.ResponseWriter, r *http.Request, sessID string) (*contract.SessionRecord, bool) {
	principal, ok := s.authenticate(w, r)
	if !ok {
		return nil, false
	}
	if s.store == nil {
		writeErrorJSON(w, http.StatusNotFound, "Session not found")
		return nil, false
	}
	rec, err := s.store.GetSession(r.Context(), sessID)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	// Enforce strict owner equality so unowned or cross-user sessions are never exposed.
	if rec == nil || rec.UserID != principal.UserID {
		writeErrorJSON(w, http.StatusNotFound, "Session not found")
		return nil, false
	}
	return rec, true
}

// sessionPayload projects a SessionRecord into the camelCase wire format matching Harnest HTTP routes.
func sessionPayload(rec *contract.SessionRecord) map[string]any {
	state := rec.State
	if state == nil {
		state = map[string]any{}
	}
	return map[string]any{
		"id":     rec.ID,
		"userId": rec.UserID,
		"state":  state,
	}
}
