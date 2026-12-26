// Package httpserver exposes the native Go HTTP, SSE, A2A, AG-UI, and live runtime endpoints.
package httpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// sessionMetaEntry tracks v0.5.1 wire timestamps and metadata not stored on contract.SessionRecord.
type sessionMetaEntry struct {
	createdAt       string
	updatedAt       string
	metadata        map[string]any
	applicationData map[string]any
}

// sessionMetaStore maintains thread-safe RFC3339 timestamps and metadata maps per session ID.
type sessionMetaStore struct {
	mu   sync.Mutex
	byID map[string]*sessionMetaEntry
}

// newSessionMetaStore constructs an empty thread-safe session metadata tracker.
func newSessionMetaStore() *sessionMetaStore {
	return &sessionMetaStore{
		byID: map[string]*sessionMetaEntry{},
	}
}

// ensure returns a snapshot of session metadata for sessID, initializing timestamps on first sight.
func (sm *sessionMetaStore) ensure(sessID string, initMeta map[string]any) sessionMetaEntry {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	entry, ok := sm.byID[sessID]
	// Initialize deterministic creation and update timestamps the first time sessID is observed.
	if !ok {
		now := time.Now().UTC().Format(time.RFC3339)
		meta := shallowCopyMap(initMeta)
		// Default metadata to an empty map so JSON encodes {} rather than null.
		if meta == nil {
			meta = map[string]any{}
		}
		entry = &sessionMetaEntry{
			createdAt:       now,
			updatedAt:       now,
			metadata:        meta,
			applicationData: map[string]any{},
		}
		sm.byID[sessID] = entry
	}
	return sessionMetaEntry{
		createdAt:       entry.createdAt,
		updatedAt:       entry.updatedAt,
		metadata:        nonNilMapCopy(entry.metadata),
		applicationData: nonNilMapCopy(entry.applicationData),
	}
}

// touch advances updatedAt for sessID after state mutations or persisted turn messages.
func (sm *sessionMetaStore) touch(sessID string) {
	// Skip blank session IDs.
	if sessID == "" {
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	sm.mu.Lock()
	entry, ok := sm.byID[sessID]
	// Create an entry if the session existed in an external SessionStore prior to server boot.
	if !ok {
		sm.byID[sessID] = &sessionMetaEntry{
			createdAt:       now,
			updatedAt:       now,
			metadata:        map[string]any{},
			applicationData: map[string]any{},
		}
	} else {
		entry.updatedAt = now
	}
	sm.mu.Unlock()
}

// delete removes tracked metadata when a session is deleted.
func (sm *sessionMetaStore) delete(sessID string) {
	sm.mu.Lock()
	delete(sm.byID, sessID)
	sm.mu.Unlock()
}

// nonNilMapCopy returns a shallow copy of src or an empty non-nil map when src is empty/nil.
func nonNilMapCopy(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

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
	// Abort if authentication fails.
	if !ok {
		return
	}
	// Report 503 when no SessionStore backend was configured.
	if s.store == nil {
		writeErrorJSON(w, http.StatusServiceUnavailable, "session store is unavailable")
		return
	}
	payload, ok := s.readJSONObject(w, r)
	// Reject malformed JSON request payloads.
	if !ok {
		return
	}
	sessID, state, meta, plugins, ok := parseCreateSessionInput(w, payload)
	// Stop when input validation wrote a 400 error.
	if !ok {
		return
	}
	// Reject client-supplied _harnest* or configured protected state prefixes and check ID collisions.
	if !s.checkCreateSessionPreconditions(w, r, sessID, state) {
		return
	}
	initHidden, initTTL := extractClientSessionFlags(payload)
	rec := &contract.SessionRecord{
		ID:         sessID,
		UserID:     principal.UserID,
		Messages:   []contract.Message{},
		State:      s.stripClientState(state),
		Metadata:   nonNilMapCopy(meta),
		Hidden:     initHidden,
		TTLSeconds: initTTL,
	}
	// Run before_create_session, persist the session record, and fire session_created.
	if status, detail := s.createSessionWithHooks(r.Context(), r, principal, rec); status != 0 {
		writeErrorJSON(w, status, detail)
		return
	}
	// Persist validated plugin archives only after session creation succeeds.
	if len(plugins) > 0 {
		s.sessionPlugins.put(sessID, plugins)
	}
	saved, _ := s.store.GetSession(r.Context(), sessID)
	// Fall back to rec if a custom SessionStore omitted immediate read-after-write state.
	if saved == nil {
		saved = rec
	}
	writeJSON(w, http.StatusCreated, s.buildSessionPayload(saved))
}

// checkCreateSessionPreconditions rejects protected client state keys (400) and duplicate session IDs (409).
func (s *Server) checkCreateSessionPreconditions(w http.ResponseWriter, r *http.Request, sessID string, state map[string]any) bool {
	// Reject client-supplied _harnest* or configured protected state prefixes with HTTP 400.
	if badKey := s.findForbiddenClientStateKey(state); badKey != "" {
		writeErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("Protected state key %q is not permitted", badKey))
		return false
	}
	existing, err := s.store.GetSession(r.Context(), sessID)
	// Surface storage lookup failures as HTTP 500.
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return false
	}
	// Prevent callers from overwriting an existing session record via POST /sessions.
	if existing != nil {
		writeErrorJSON(w, http.StatusConflict, "Session already exists")
		return false
	}
	return true
}

// extractClientSessionFlags reads validated optional hidden and ttlSeconds values from a POST /sessions body.
func extractClientSessionFlags(payload map[string]any) (bool, *float64) {
	hidden, _ := payload["hidden"].(bool)
	var ttlPtr *float64
	// Preserve positive numeric ttlSeconds pointers when supplied by the client.
	if ttl, ok := payload["ttlSeconds"].(float64); ok && ttl > 0 {
		v := ttl
		ttlPtr = &v
	}
	return hidden, ttlPtr
}

// parseCreateSessionInput validates optional id, state, plugins, ttlSeconds, hidden, and metadata fields on POST /sessions.
func parseCreateSessionInput(w http.ResponseWriter, payload map[string]any) (string, map[string]any, map[string]any, []sessionPluginEntry, bool) {
	// Reject unknown top-level keys strictly matching v0.5.1 POST /sessions.
	if !hasOnlyKeys(payload, "id", "state", "plugins", "ttlSeconds", "hidden", "metadata") {
		writeErrorJSON(w, http.StatusBadRequest, "Invalid session request")
		return "", nil, nil, nil, false
	}
	sessID, ok := parseOptionalSessionID(w, payload)
	// Abort if caller supplied an empty or non-string id field.
	if !ok {
		return "", nil, nil, nil, false
	}
	state, ok := parseOptionalObjectField(w, payload, "state", "state must be an object")
	// Abort if state is non-null and not a JSON object.
	if !ok {
		return "", nil, nil, nil, false
	}
	meta, ok := parseOptionalObjectField(w, payload, "metadata", "metadata must be an object")
	// Abort if metadata is non-null and not a JSON object.
	if !ok {
		return "", nil, nil, nil, false
	}
	// Validate optional ttlSeconds and hidden flags before creating the session.
	if !validateSessionLifecycleFlags(w, payload) {
		return "", nil, nil, nil, false
	}
	plugins, ok := parseSessionPlugins(w, payload["plugins"])
	// Validate optional plugins[] ZIP archives before creating the session record.
	if !ok {
		return "", nil, nil, nil, false
	}
	return sessID, state, meta, plugins, true
}

// parseSessionPlugins validates optional POST /sessions plugins[] entries and base64 ZIP archives.
func parseSessionPlugins(w http.ResponseWriter, raw any) ([]sessionPluginEntry, bool) {
	// Permit omitted or null plugins.
	if raw == nil {
		return nil, true
	}
	items, ok := raw.([]any)
	// Reject non-array plugins values with HTTP 400.
	if !ok {
		writeErrorJSON(w, http.StatusBadRequest, "plugins must be an array")
		return nil, false
	}
	entries := make([]sessionPluginEntry, 0, len(items))
	for _, item := range items {
		entry, err := decodeSessionPluginItem(item)
		// Reject invalid plugin entries or unsafe ZIP archives before persisting the session.
		if err != nil {
			writeErrorJSON(w, http.StatusBadRequest, err.Error())
			return nil, false
		}
		entries = append(entries, entry)
	}
	return entries, true
}

// decodeSessionPluginItem decodes a plugin name string or object containing a base64-encoded ZIP archive.
func decodeSessionPluginItem(raw any) (sessionPluginEntry, error) {
	// Allow plain plugin reference strings without an inline archive.
	if name, isStr := raw.(string); isStr {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return sessionPluginEntry{}, fmt.Errorf("plugin name must be non-empty")
		}
		return sessionPluginEntry{Name: trimmed}, nil
	}
	obj, isMap := raw.(map[string]any)
	if !isMap {
		return sessionPluginEntry{}, fmt.Errorf("each plugin must be a string or object")
	}
	name := firstString(obj, "name", "id")
	encoded := firstString(obj, "zip", "archive", "data", "contentBase64")
	// Require a base64 ZIP payload when an object carries archive fields.
	if encoded == "" {
		if name == "" {
			return sessionPluginEntry{}, fmt.Errorf("plugin object requires name or zip archive")
		}
		return sessionPluginEntry{Name: name}, nil
	}
	return validatePluginZipArchive(name, encoded)
}

// validatePluginZipArchive base64-decodes and checks ZIP entries against path traversal.
func validatePluginZipArchive(name, encoded string) (sessionPluginEntry, error) {
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return sessionPluginEntry{}, fmt.Errorf("invalid plugin zip base64")
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return sessionPluginEntry{}, fmt.Errorf("invalid plugin zip archive")
	}
	files := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		// Reject absolute paths and parent traversal segments inside uploaded plugin ZIPs.
		clean := filepath.Clean(f.Name)
		if filepath.IsAbs(f.Name) || strings.HasPrefix(clean, "..") || strings.Contains(clean, string(filepath.Separator)+"..") {
			return sessionPluginEntry{}, fmt.Errorf("plugin zip contains unsafe path %q", f.Name)
		}
		files = append(files, f.Name)
	}
	return sessionPluginEntry{Name: name, Files: files, Archive: data}, nil
}

// validateSessionLifecycleFlags validates optional ttlSeconds and hidden fields on POST /sessions.
func validateSessionLifecycleFlags(w http.ResponseWriter, payload map[string]any) bool {
	// Validate optional ttlSeconds positive number when supplied and non-null.
	if rawTTL, exists := payload["ttlSeconds"]; exists && rawTTL != nil {
		ttl, isNum := rawTTL.(float64)
		if !isNum || ttl <= 0 {
			writeErrorJSON(w, http.StatusBadRequest, "ttlSeconds must be a positive number")
			return false
		}
	}
	// Validate optional hidden boolean flag when supplied.
	if rawHidden, exists := payload["hidden"]; exists {
		if _, isBool := rawHidden.(bool); !isBool {
			writeErrorJSON(w, http.StatusBadRequest, "hidden must be a boolean")
			return false
		}
	}
	return true
}

// parseOptionalSessionID extracts a validated non-empty id string or generates a random sess_ identifier.
func parseOptionalSessionID(w http.ResponseWriter, payload map[string]any) (string, bool) {
	rawID, exists := payload["id"]
	// Mint a fresh random session ID when omitted by the client.
	if !exists {
		return newRandomID("sess_"), true
	}
	s, ok := rawID.(string)
	// Reject blank or non-string session IDs with HTTP 400.
	if !ok || strings.TrimSpace(s) == "" {
		writeErrorJSON(w, http.StatusBadRequest, "id must be non-empty")
		return "", false
	}
	return s, true
}

// parseOptionalObjectField extracts an optional JSON object map under key, defaulting to an empty map.
func parseOptionalObjectField(w http.ResponseWriter, payload map[string]any, key, errMsg string) (map[string]any, bool) {
	rawVal, exists := payload[key]
	// Return an empty map when the field is absent or explicitly null.
	if !exists || rawVal == nil {
		return map[string]any{}, true
	}
	m, ok := rawVal.(map[string]any)
	// Reject non-object JSON values with HTTP 400.
	if !ok {
		writeErrorJSON(w, http.StatusBadRequest, errMsg)
		return nil, false
	}
	return m, true
}

// handleListSessions returns sessions owned by the authenticated principal.
func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return
	}
	includeHidden, status, detail := s.resolveListSessionsIncludeHidden(r.Context(), r, principal)
	// Abort listing when PhaseBeforeListSessions rejects the request.
	if status != 0 {
		writeErrorJSON(w, status, detail)
		return
	}
	// Return an empty session page when no SessionStore is configured.
	if s.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"sessions": []any{}, "nextCursor": nil})
		return
	}
	recs, err := s.store.ListSessions(r.Context(), principal.UserID)
	// Surface storage query errors as HTTP 500.
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	items := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		// Omit hidden sessions unless before_list_sessions explicitly set IncludeHidden=true.
		if rec.Hidden && !includeHidden {
			continue
		}
		items = append(items, s.buildSessionPayload(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": items, "nextCursor": nil})
}

// handleGetSession fetches one session when owned by the authenticated principal.
func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSession(w, r, r.PathValue("id"))
	// Abort when session lookup failed or returned 404.
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.buildSessionPayload(rec))
}

// handleGetSessionMessages returns the stored conversation transcript in v0.5.1 wire format.
func (s *Server) handleGetSessionMessages(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSession(w, r, r.PathValue("id"))
	// Abort when session lookup failed or returned 404.
	if !ok {
		return
	}
	meta := s.sessionsMeta.ensure(rec.ID, nil)
	items := make([]map[string]any, 0, len(rec.Messages))
	for idx, msg := range rec.Messages {
		items = append(items, sessionMessageWirePayload(msg, idx, meta.updatedAt))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId":  rec.ID,
		"userId":     rec.UserID,
		"messages":   items,
		"nextCursor": nil,
	})
}

// sessionMessageWirePayload projects one contract.Message with deterministic id, role, content, createdAt, and metadata.
func sessionMessageWirePayload(msg contract.Message, idx int, createdAt string) map[string]any {
	// Avoid exposing inline bytes saved by older agents when restoring a session in the Playground.
	parts := assets.StoredParts(msg)
	// Ensure content always serializes as a JSON array rather than null.
	if parts == nil {
		parts = []contract.ContentPart{}
	}
	meta := map[string]any{}
	// Retain optional author/tool attribution inside metadata without adding non-v0.5.1 top-level keys.
	if msg.Name != "" {
		meta["name"] = msg.Name
	}
	return map[string]any{
		"id":        fmt.Sprintf("msg_%d", idx+1),
		"role":      msg.Role,
		"content":   parts,
		"createdAt": createdAt,
		"metadata":  meta,
	}
}

// handlePatchSession merges stateDelta into an existing owned session.
func (s *Server) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSession(w, r, r.PathValue("id"))
	// Abort when session lookup failed or returned 404.
	if !ok {
		return
	}
	payload, ok := s.readJSONObject(w, r)
	// Reject malformed JSON bodies.
	if !ok {
		return
	}
	delta, ok := payload["stateDelta"].(map[string]any)
	// Require an exact {"stateDelta": {...}} envelope matching v0.5.1 PATCH /sessions/{id}.
	if !hasExactlyKeys(payload, "stateDelta") || !ok {
		writeErrorJSON(w, http.StatusBadRequest, "Expected stateDelta object")
		return
	}
	// Reject client-supplied _harnest* or configured protected state prefixes with HTTP 400.
	if badKey := s.findForbiddenClientStateKey(delta); badKey != "" {
		writeErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("Protected state key %q is not permitted", badKey))
		return
	}
	saved, err := s.mergeSessionDelta(r.Context(), rec.ID, rec.UserID, rec, s.stripClientState(delta))
	// Surface persistence failure before reporting the updated session.
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Session deletion during request parsing must take precedence.
	if saved == nil {
		writeErrorJSON(w, http.StatusNotFound, "Session not found")
		return
	}
	writeJSON(w, http.StatusOK, s.buildSessionPayload(saved))
}

// handleDeleteSession deletes a principal-owned session record.
func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSession(w, r, r.PathValue("id"))
	// Abort when session lookup failed or returned 404.
	if !ok {
		return
	}
	// Keep the session available until every owned upload has been reclaimed.
	if err := s.deleteSession(r.Context(), rec); err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "Session cleanup failed")
		return
	}
	s.cleanupSessionEntries(r.Context(), rec.ID, rec.UserID)
	w.WriteHeader(http.StatusNoContent)
}

// deleteSession serializes upload and private schedule cleanup with session deletion.
func (s *Server) deleteSession(ctx context.Context, rec *contract.SessionRecord) error {
	defer contract.LockSession(rec.ID)()
	current, err := s.store.GetSession(ctx, rec.ID)
	// A second delete may have completed or the ID may have been reused.
	if err != nil || !contract.SameSession(rec, current, rec.UserID) {
		return err
	}
	// Remove private prompts and inputs even from jobs that will never fire again.
	if cleaner, ok := s.work.(interface {
		DeleteSessionCrons(*contract.SessionRecord) error
	}); ok {
		// Keep the session available when a durable removal needs to be retried.
		if err := cleaner.DeleteSessionCrons(current); err != nil {
			return err
		}
	}
	// A cleanup failure must preserve the session and journal for retry.
	if err := s.cleanupSessionAssets(ctx, rec.ID, rec.UserID); err != nil {
		return err
	}
	return s.store.DeleteSession(ctx, rec.ID)
}

// loadOwnedSession authenticates the caller and verifies session existence and ownership.
func (s *Server) loadOwnedSession(w http.ResponseWriter, r *http.Request, sessID string) (*contract.SessionRecord, bool) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return nil, false
	}
	// Return 404 when no SessionStore backend is wired.
	if s.store == nil {
		writeErrorJSON(w, http.StatusNotFound, "Session not found")
		return nil, false
	}
	rec, err := s.store.GetSession(r.Context(), sessID)
	// Surface storage read errors as HTTP 500.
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

// findForbiddenClientStateKey returns the first key matching "_harnest*" or any configured ProtectedStatePrefixes.
func (s *Server) findForbiddenClientStateKey(state map[string]any) string {
	for k := range state {
		trimmed := strings.TrimSpace(k)
		// Always reject reserved runtime "_harnest*" keys supplied over HTTP.
		if strings.HasPrefix(k, "_harnest") || strings.HasPrefix(trimmed, "_harnest") {
			return k
		}
		if matched := matchesAnyPrefix(k, trimmed, s.protectedStatePrefixes); matched {
			return k
		}
	}
	return ""
}

// matchesAnyPrefix reports whether raw or trimmed begins with any non-empty prefix in prefixes.
func matchesAnyPrefix(raw, trimmed string, prefixes []string) bool {
	for _, prefix := range prefixes {
		p := strings.TrimSpace(prefix)
		// Ignore blank prefix entries defensively.
		if p == "" {
			continue
		}
		if strings.HasPrefix(raw, p) || strings.HasPrefix(trimmed, p) {
			return true
		}
	}
	return false
}

// buildSessionPayload projects a SessionRecord into the v0.5.1 camelCase wire format without exposing ServerState.
func (s *Server) buildSessionPayload(rec *contract.SessionRecord) map[string]any {
	meta := s.sessionsMeta.ensure(rec.ID, rec.Metadata)
	// Prefer persisted SessionRecord timestamps when available across restarts.
	if !rec.CreatedAt.IsZero() {
		meta.createdAt = rec.CreatedAt.UTC().Format(time.RFC3339)
	}
	if !rec.UpdatedAt.IsZero() {
		meta.updatedAt = rec.UpdatedAt.UTC().Format(time.RFC3339)
	}
	if len(rec.Metadata) > 0 && len(meta.metadata) == 0 {
		meta.metadata = nonNilMapCopy(rec.Metadata)
	}
	// Echo stored session plugin metadata without exposing raw ZIP archive bytes.
	if plugins := projectSessionPlugins(s.sessionPlugins.get(rec.ID)); len(plugins) > 0 {
		meta.metadata["plugins"] = plugins
	}
	return formatSessionWirePayload(rec, meta)
}

// projectSessionPlugins converts stored plugin entries into public metadata summaries without archive bytes.
func projectSessionPlugins(entries []sessionPluginEntry) []map[string]any {
	if len(entries) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		item := map[string]any{"name": entry.Name}
		// Include validated archive filenames when the plugin was uploaded as a ZIP.
		if len(entry.Files) > 0 {
			files := make([]string, len(entry.Files))
			copy(files, entry.Files)
			item["files"] = files
		}
		out = append(out, item)
	}
	return out
}

// formatSessionWirePayload renders id, userId, state, applicationData, createdAt, updatedAt, and metadata.
func formatSessionWirePayload(rec *contract.SessionRecord, meta sessionMetaEntry) map[string]any {
	state := rec.State
	// Normalize nil state maps to {} on the wire.
	if state == nil {
		state = map[string]any{}
	}
	appData := meta.applicationData
	// Normalize nil applicationData maps to {} on the wire.
	if appData == nil {
		appData = map[string]any{}
	}
	metadata := meta.metadata
	// Normalize nil metadata maps to {} on the wire.
	if metadata == nil {
		metadata = map[string]any{}
	}
	return map[string]any{
		"id":              rec.ID,
		"userId":          rec.UserID,
		"state":           state,
		"applicationData": appData,
		"createdAt":       meta.createdAt,
		"updatedAt":       meta.updatedAt,
		"metadata":        metadata,
	}
}
