// HTTP bridge endpoints for CustomStore, SessionStore, AssetStore, MemoryStore, and DurabilityStore in --serve-app.
package harnest

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// registerStoreBridgeRoutes mounts all /store/* endpoints onto mux.
func (s *AppServer) registerStoreBridgeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /store/custom", s.handleCustomStoreCall)

	mux.HandleFunc("POST /store/session/get", s.handleSessionGet)
	mux.HandleFunc("POST /store/session/put", s.handleSessionPut)
	mux.HandleFunc("POST /store/session/delete", s.handleSessionDelete)
	mux.HandleFunc("POST /store/session/list", s.handleSessionList)
	mux.HandleFunc("POST /store/session/get_journal", s.handleSessionGetJournal)
	mux.HandleFunc("POST /store/session/put_journal", s.handleSessionPutJournal)

	mux.HandleFunc("POST /store/asset/put", s.handleAssetPut)
	mux.HandleFunc("POST /store/asset/get", s.handleAssetGet)
	mux.HandleFunc("POST /store/asset/delete", s.handleAssetDelete)

	mux.HandleFunc("POST /store/memory/put", s.handleMemoryPut)
	mux.HandleFunc("POST /store/memory/get", s.handleMemoryGet)
	mux.HandleFunc("POST /store/memory/search", s.handleMemorySearch)
	mux.HandleFunc("POST /store/memory/delete", s.handleMemoryDelete)

	s.registerDurabilityBridgeRoutes(mux)
}

// registerDurabilityBridgeRoutes mounts all /store/durability/* endpoints onto mux.
func (s *AppServer) registerDurabilityBridgeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /store/durability/save_run_status", s.handleDurabilitySaveRunStatus)
	mux.HandleFunc("POST /store/durability/get_run_status", s.handleDurabilityGetRunStatus)
	mux.HandleFunc("POST /store/durability/list_run_statuses", s.handleDurabilityListRunStatuses)
	mux.HandleFunc("POST /store/durability/save_wait", s.handleDurabilitySaveWait)
	mux.HandleFunc("POST /store/durability/get_wait", s.handleDurabilityGetWait)
	mux.HandleFunc("POST /store/durability/list_waits", s.handleDurabilityListWaits)
	mux.HandleFunc("POST /store/durability/delete_wait", s.handleDurabilityDeleteWait)
	mux.HandleFunc("POST /store/durability/acquire_lease", s.handleDurabilityAcquireLease)
	mux.HandleFunc("POST /store/durability/release_lease", s.handleDurabilityReleaseLease)
	mux.HandleFunc("POST /store/durability/save_a2a_task", s.handleDurabilitySaveA2ATask)
	mux.HandleFunc("POST /store/durability/get_a2a_task", s.handleDurabilityGetA2ATask)
	mux.HandleFunc("POST /store/durability/list_a2a_tasks", s.handleDurabilityListA2ATasks)
	mux.HandleFunc("POST /store/durability/encode", s.handleDurabilityEncode)
	mux.HandleFunc("POST /store/durability/decode", s.handleDurabilityDecode)
}

// dispatchStoreJSON resolves a registered store, decodes a typed JSON request, invokes run, and writes JSON or HTTP 500.
func dispatchStoreJSON[S any, Req any](w http.ResponseWriter, r *http.Request, lookup func(http.ResponseWriter) (S, bool), run func(S, Req) (any, error)) {
	store, ok := lookup(w)
	// Stop immediately when lookup already wrote an HTTP 404 unregistered-store response.
	if !ok {
		return
	}
	var req Req
	// Stop immediately when request body failed JSON validation (HTTP 400 written).
	if !decodeBridgeJSON(w, r, &req) {
		return
	}
	res, err := run(store, req)
	// Surface backing store failures as HTTP 500 error payloads.
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeBridgeJSON(w, http.StatusOK, res)
}

// handleCustomStoreCall dispatches POST /store/custom to a named CustomStore.
func (s *AppServer) handleCustomStoreCall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Store  string         `json:"store"`
		Name   string         `json:"name"`
		Method string         `json:"method"`
		Args   map[string]any `json:"args"`
	}
	// Reject malformed JSON requests before looking up the custom store.
	if !decodeBridgeJSON(w, r, &req) {
		return
	}
	storeName := strings.TrimSpace(firstString(req.Store, req.Name))
	s.reg.mu.RLock()
	store := s.reg.customStores[storeName]
	s.reg.mu.RUnlock()
	// Report HTTP 404 when named custom store is not registered.
	if store == nil {
		writeBridgeError(w, http.StatusNotFound, fmt.Sprintf("custom store %q is not registered", storeName))
		return
	}
	// Ensure non-nil arguments map before invoking user implementation.
	if req.Args == nil {
		req.Args = map[string]any{}
	}
	res, err := store.Call(r.Context(), req.Method, req.Args)
	// Surface custom store call errors as HTTP 500 responses.
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeBridgeJSON(w, http.StatusOK, map[string]any{"result": res})
}

// requireSessionStore fetches the registered SessionStore or writes an HTTP 404 error.
func (s *AppServer) requireSessionStore(w http.ResponseWriter) (SessionStore, bool) {
	s.reg.mu.RLock()
	store := s.reg.sessionStore
	s.reg.mu.RUnlock()
	// Fail with 404 when no custom SessionStore was registered.
	if store == nil {
		writeBridgeError(w, http.StatusNotFound, "session store is not registered")
		return nil, false
	}
	return store, true
}

// handleSessionGet retrieves a session record via POST /store/session/get.
func (s *AppServer) handleSessionGet(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		SessionID string `json:"session_id"`
	}
	dispatchStoreJSON(w, r, s.requireSessionStore, func(store SessionStore, req reqType) (any, error) {
		rec, err := store.GetSession(r.Context(), req.SessionID)
		return map[string]any{"session": rec}, err
	})
}

// handleSessionPut persists a session record via POST /store/session/put.
func (s *AppServer) handleSessionPut(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		Session *SessionRecord `json:"session"`
		SessionRecord
	}
	dispatchStoreJSON(w, r, s.requireSessionStore, func(store SessionStore, req reqType) (any, error) {
		rec := req.Session
		// Accept direct SessionRecord JSON when caller omitted outer {"session": ...} envelope.
		if rec == nil {
			rec = &req.SessionRecord
		}
		return map[string]any{"ok": true}, store.PutSession(r.Context(), rec)
	})
}

// handleSessionDelete deletes a session record via POST /store/session/delete.
func (s *AppServer) handleSessionDelete(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		SessionID string `json:"session_id"`
	}
	dispatchStoreJSON(w, r, s.requireSessionStore, func(store SessionStore, req reqType) (any, error) {
		return map[string]any{"ok": true}, store.DeleteSession(r.Context(), req.SessionID)
	})
}

// handleSessionList lists sessions for a user via POST /store/session/list.
func (s *AppServer) handleSessionList(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		UserID string `json:"user_id"`
	}
	dispatchStoreJSON(w, r, s.requireSessionStore, func(store SessionStore, req reqType) (any, error) {
		sessions, err := store.ListSessions(r.Context(), req.UserID)
		// Normalize nil slices to empty JSON arrays for consistent wire decoding.
		if sessions == nil {
			sessions = []*SessionRecord{}
		}
		return map[string]any{"sessions": sessions}, err
	})
}

// handleSessionGetJournal reads a durable journal entry via POST /store/session/get_journal.
func (s *AppServer) handleSessionGetJournal(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		SessionID string `json:"session_id"`
		Key       string `json:"key"`
	}
	dispatchStoreJSON(w, r, s.requireSessionStore, func(store SessionStore, req reqType) (any, error) {
		val, found, err := store.GetJournal(r.Context(), req.SessionID, req.Key)
		return map[string]any{"value": val, "found": found}, err
	})
}

// handleSessionPutJournal writes a durable journal entry via POST /store/session/put_journal.
func (s *AppServer) handleSessionPutJournal(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		SessionID string `json:"session_id"`
		Key       string `json:"key"`
		Value     any    `json:"value"`
	}
	dispatchStoreJSON(w, r, s.requireSessionStore, func(store SessionStore, req reqType) (any, error) {
		return map[string]any{"ok": true}, store.PutJournal(r.Context(), req.SessionID, req.Key, req.Value)
	})
}

// requireAssetStore fetches the registered AssetStore or writes an HTTP 404 error.
func (s *AppServer) requireAssetStore(w http.ResponseWriter) (AssetStore, bool) {
	s.reg.mu.RLock()
	store := s.reg.assetStore
	s.reg.mu.RUnlock()
	// Fail with 404 when no custom AssetStore was registered.
	if store == nil {
		writeBridgeError(w, http.StatusNotFound, "asset store is not registered")
		return nil, false
	}
	return store, true
}

// handleAssetPut stores an asset via POST /store/asset/put.
func (s *AppServer) handleAssetPut(w http.ResponseWriter, r *http.Request) {
	dispatchStoreJSON(w, r, s.requireAssetStore, func(store AssetStore, req AssetPutRequest) (any, error) {
		rec, err := store.Put(r.Context(), req)
		return map[string]any{"asset": rec}, err
	})
}

// handleAssetGet retrieves an asset via POST /store/asset/get.
func (s *AppServer) handleAssetGet(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		AssetID string `json:"asset_id"`
		ID      string `json:"id"`
	}
	dispatchStoreJSON(w, r, s.requireAssetStore, func(store AssetStore, req reqType) (any, error) {
		rec, err := store.Get(r.Context(), firstString(req.AssetID, req.ID))
		return map[string]any{"asset": rec}, err
	})
}

// handleAssetDelete removes an asset via POST /store/asset/delete.
func (s *AppServer) handleAssetDelete(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		AssetID string `json:"asset_id"`
		ID      string `json:"id"`
	}
	dispatchStoreJSON(w, r, s.requireAssetStore, func(store AssetStore, req reqType) (any, error) {
		return map[string]any{"ok": true}, store.Delete(r.Context(), firstString(req.AssetID, req.ID))
	})
}

// requireMemoryStore fetches the registered MemoryStore or writes an HTTP 404 error.
func (s *AppServer) requireMemoryStore(w http.ResponseWriter) (MemoryStore, bool) {
	s.reg.mu.RLock()
	store := s.reg.memoryStore
	s.reg.mu.RUnlock()
	// Fail with 404 when no custom MemoryStore was registered.
	if store == nil {
		writeBridgeError(w, http.StatusNotFound, "memory store is not registered")
		return nil, false
	}
	return store, true
}

// handleMemoryPut writes a scoped key-value entry via POST /store/memory/put.
func (s *AppServer) handleMemoryPut(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		Scope string `json:"scope"`
		Key   string `json:"key"`
		Value any    `json:"value"`
	}
	dispatchStoreJSON(w, r, s.requireMemoryStore, func(store MemoryStore, req reqType) (any, error) {
		return map[string]any{"ok": true}, store.Put(r.Context(), req.Scope, req.Key, req.Value)
	})
}

// handleMemoryGet reads a scoped key-value entry via POST /store/memory/get.
func (s *AppServer) handleMemoryGet(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		Scope string `json:"scope"`
		Key   string `json:"key"`
	}
	dispatchStoreJSON(w, r, s.requireMemoryStore, func(store MemoryStore, req reqType) (any, error) {
		val, found, err := store.Get(r.Context(), req.Scope, req.Key)
		return map[string]any{"value": val, "found": found}, err
	})
}

// handleMemorySearch searches scoped memory entries by prefix via POST /store/memory/search.
func (s *AppServer) handleMemorySearch(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		Scope  string `json:"scope"`
		Prefix string `json:"prefix"`
		Limit  int    `json:"limit"`
	}
	dispatchStoreJSON(w, r, s.requireMemoryStore, func(store MemoryStore, req reqType) (any, error) {
		items, err := store.Search(r.Context(), req.Scope, req.Prefix, req.Limit)
		// Normalize nil result maps to empty JSON objects.
		if items == nil {
			items = map[string]any{}
		}
		return map[string]any{"items": items}, err
	})
}

// handleMemoryDelete deletes a scoped memory entry via POST /store/memory/delete.
func (s *AppServer) handleMemoryDelete(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		Scope string `json:"scope"`
		Key   string `json:"key"`
	}
	dispatchStoreJSON(w, r, s.requireMemoryStore, func(store MemoryStore, req reqType) (any, error) {
		return map[string]any{"ok": true}, store.Delete(r.Context(), req.Scope, req.Key)
	})
}

// requireDurabilityStore fetches the registered DurabilityStore or writes an HTTP 404 error.
func (s *AppServer) requireDurabilityStore(w http.ResponseWriter) (DurabilityStore, bool) {
	s.reg.mu.RLock()
	store := s.reg.durabilityStore
	s.reg.mu.RUnlock()
	// Fail with 404 when no custom DurabilityStore was registered.
	if store == nil {
		writeBridgeError(w, http.StatusNotFound, "durability store is not registered")
		return nil, false
	}
	return store, true
}

// handleDurabilitySaveRunStatus saves a RunStatusRecord via POST /store/durability/save_run_status.
func (s *AppServer) handleDurabilitySaveRunStatus(w http.ResponseWriter, r *http.Request) {
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, rec RunStatusRecord) (any, error) {
		return map[string]any{"ok": true}, store.SaveRunStatus(r.Context(), rec)
	})
}

// handleDurabilityGetRunStatus fetches a RunStatusRecord via POST /store/durability/get_run_status.
func (s *AppServer) handleDurabilityGetRunStatus(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		RunID string `json:"run_id"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, req reqType) (any, error) {
		rec, err := store.GetRunStatus(r.Context(), req.RunID)
		return map[string]any{"record": rec}, err
	})
}

// handleDurabilityListRunStatuses lists RunStatusRecords via POST /store/durability/list_run_statuses.
func (s *AppServer) handleDurabilityListRunStatuses(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		UserID string `json:"user_id"`
		Limit  int    `json:"limit"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, req reqType) (any, error) {
		recs, err := store.ListRunStatuses(r.Context(), req.UserID, req.Limit)
		// Normalize nil slices to empty JSON arrays.
		if recs == nil {
			recs = []RunStatusRecord{}
		}
		return map[string]any{"records": recs}, err
	})
}

// handleDurabilitySaveWait saves a WaitRecord via POST /store/durability/save_wait.
func (s *AppServer) handleDurabilitySaveWait(w http.ResponseWriter, r *http.Request) {
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, rec WaitRecord) (any, error) {
		return map[string]any{"ok": true}, store.SaveWait(r.Context(), rec)
	})
}

// handleDurabilityGetWait retrieves a WaitRecord via POST /store/durability/get_wait.
func (s *AppServer) handleDurabilityGetWait(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		ContinuationID string `json:"continuation_id"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, req reqType) (any, error) {
		rec, err := store.GetWait(r.Context(), req.ContinuationID)
		return map[string]any{"record": rec}, err
	})
}

// handleDurabilityListWaits lists WaitRecords via POST /store/durability/list_waits.
func (s *AppServer) handleDurabilityListWaits(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		UserID string `json:"user_id"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, req reqType) (any, error) {
		recs, err := store.ListWaits(r.Context(), req.UserID)
		// Normalize nil slices to empty JSON arrays.
		if recs == nil {
			recs = []WaitRecord{}
		}
		return map[string]any{"records": recs}, err
	})
}

// handleDurabilityDeleteWait deletes a WaitRecord via POST /store/durability/delete_wait.
func (s *AppServer) handleDurabilityDeleteWait(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		ContinuationID string `json:"continuation_id"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, req reqType) (any, error) {
		return map[string]any{"ok": true}, store.DeleteWait(r.Context(), req.ContinuationID)
	})
}

// handleDurabilityAcquireLease acquires a distributed run lease via POST /store/durability/acquire_lease.
func (s *AppServer) handleDurabilityAcquireLease(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		RunID string `json:"run_id"`
		Owner string `json:"owner"`
		TTLMs int64  `json:"ttl_ms"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, req reqType) (any, error) {
		ttl := time.Duration(req.TTLMs) * time.Millisecond
		// Default non-positive lease TTLs to 30s.
		if ttl <= 0 {
			ttl = 30 * time.Second
		}
		acquired, err := store.AcquireLease(r.Context(), req.RunID, req.Owner, ttl)
		return map[string]any{"acquired": acquired}, err
	})
}

// handleDurabilityReleaseLease releases a distributed run lease via POST /store/durability/release_lease.
func (s *AppServer) handleDurabilityReleaseLease(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		RunID string `json:"run_id"`
		Owner string `json:"owner"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, req reqType) (any, error) {
		return map[string]any{"ok": true}, store.ReleaseLease(r.Context(), req.RunID, req.Owner)
	})
}

// handleDurabilitySaveA2ATask saves an A2ATaskRecord via POST /store/durability/save_a2a_task.
func (s *AppServer) handleDurabilitySaveA2ATask(w http.ResponseWriter, r *http.Request) {
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, rec A2ATaskRecord) (any, error) {
		return map[string]any{"ok": true}, store.SaveA2ATask(r.Context(), rec)
	})
}

// handleDurabilityGetA2ATask retrieves an A2ATaskRecord via POST /store/durability/get_a2a_task.
func (s *AppServer) handleDurabilityGetA2ATask(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		TaskID string `json:"task_id"`
		ID     string `json:"id"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, req reqType) (any, error) {
		rec, err := store.GetA2ATask(r.Context(), firstString(req.TaskID, req.ID))
		return map[string]any{"record": rec}, err
	})
}

// handleDurabilityListA2ATasks lists A2ATaskRecords via POST /store/durability/list_a2a_tasks.
func (s *AppServer) handleDurabilityListA2ATasks(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		UserID string `json:"user_id"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityStore, func(store DurabilityStore, req reqType) (any, error) {
		recs, err := store.ListA2ATasks(r.Context(), req.UserID, req.Limit, req.Offset)
		// Normalize nil slices to empty JSON arrays.
		if recs == nil {
			recs = []A2ATaskRecord{}
		}
		return map[string]any{"records": recs}, err
	})
}

// requireDurabilityCodec fetches the registered DurabilityCodec or writes an HTTP 404 error.
func (s *AppServer) requireDurabilityCodec(w http.ResponseWriter) (DurabilityCodec, bool) {
	s.reg.mu.RLock()
	codec := s.reg.durabilityCodec
	s.reg.mu.RUnlock()
	// Fail with 404 when no custom DurabilityCodec was registered.
	if codec == nil {
		writeBridgeError(w, http.StatusNotFound, "durability codec is not registered")
		return nil, false
	}
	return codec, true
}

// handleDurabilityEncode serializes a value through DurabilityCodec via POST /store/durability/encode.
func (s *AppServer) handleDurabilityEncode(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		Value any `json:"value"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityCodec, func(codec DurabilityCodec, req reqType) (any, error) {
		encoded, err := codec.Encode(req.Value)
		return map[string]any{"data": encoded}, err
	})
}

// handleDurabilityDecode deserializes bytes through DurabilityCodec via POST /store/durability/decode.
func (s *AppServer) handleDurabilityDecode(w http.ResponseWriter, r *http.Request) {
	type reqType struct {
		Data []byte `json:"data"`
	}
	dispatchStoreJSON(w, r, s.requireDurabilityCodec, func(codec DurabilityCodec, req reqType) (any, error) {
		var value any
		err := codec.Decode(req.Data, &value)
		return map[string]any{"value": value}, err
	})
}
