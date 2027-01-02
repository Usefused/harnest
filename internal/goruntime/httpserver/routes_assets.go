// Package httpserver asset routes implement the v0.5.1 session-scoped asset API:
// POST /sessions/{sessionId}/assets plus HEAD, GET (single byte range), and DELETE on
// /sessions/{sessionId}/assets/{assetId}.
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"harnest.dev/harnest/internal/goruntime/assets"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// mountAssetRoutes registers the v0.5.1 session-scoped asset routes.
func (s *Server) mountAssetRoutes() {
	s.mux.HandleFunc("POST /sessions/{sessionId}/assets", s.handleUploadSessionAsset)
	s.mux.HandleFunc("HEAD /sessions/{sessionId}/assets/{assetId}", s.handleHeadSessionAsset)
	s.mux.HandleFunc("GET /sessions/{sessionId}/assets/{assetId}", s.handleGetSessionAsset)
	s.mux.HandleFunc("DELETE /sessions/{sessionId}/assets/{assetId}", s.handleDeleteSessionAsset)
}

// handleUploadSessionAsset stores one raw request body as an asset of the declared Content-Type.
func (s *Server) handleUploadSessionAsset(w http.ResponseWriter, r *http.Request) {
	principal, sessionID, ok := s.assetScope(w, r)
	// assetScope already wrote 401 or the session-hiding 404.
	if !ok {
		return
	}
	mediaType := normalizeMediaType(r.Header.Get("Content-Type"))
	// Uploads must declare their media type; the body is stored verbatim.
	if mediaType == "" {
		writeErrorJSON(w, http.StatusUnsupportedMediaType, "Asset Content-Type is required")
		return
	}
	data, ok := readBoundedBody(w, r, assets.DefaultMaxAssetBytes)
	// readBoundedBody already wrote 400 or 413.
	if !ok {
		return
	}
	// Empty content cannot be inspected and is rejected like v0.5.1 asset inspection.
	if len(data) == 0 {
		writeErrorJSON(w, http.StatusUnsupportedMediaType, "asset content is invalid")
		return
	}
	meta, resolvedType, ok := inspectUploadedAsset(w, data, mediaType)
	// inspectUploadedAsset already wrote HTTP 415 on spoofing or policy cap violations.
	if !ok {
		return
	}
	rec, err := s.storeUpload(r.Context(), contract.AssetPutRequest{
		SessionID: sessionID,
		UserID:    principal.UserID,
		Filename:  uploadFilename(r.Header),
		MimeType:  resolvedType,
		Data:      data,
	})
	// Surface storage persistence errors as HTTP 500.
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	payload := map[string]any{
		"assetId":   rec.ID,
		"mediaType": firstNonEmptyStr(rec.MimeType, resolvedType),
		"sizeBytes": assetSize(rec),
	}
	// Preserve the established unnamed response shape for callers without a filename.
	if rec.Filename != "" {
		payload["filename"] = rec.Filename
	}
	if metaMap := projectAssetMetadata(meta); len(metaMap) > 0 {
		payload["metadata"] = metaMap
	}
	writeJSON(w, http.StatusCreated, payload)
}

// storeUpload serializes the final ownership check and write with session deletion.
func (s *Server) storeUpload(ctx context.Context, req contract.AssetPutRequest) (*contract.AssetRecord, error) {
	defer contract.LockSession(req.SessionID)()
	// Session deletion may have finished while the body was being read.
	if s.store != nil {
		session, err := s.store.GetSession(ctx, req.SessionID)
		// Never store bytes after the owner has lost the session.
		if err != nil || session == nil || session.UserID != req.UserID {
			return nil, fmt.Errorf("session unavailable")
		}
	}
	rec, err := s.assets.Put(ctx, req)
	// Only legacy stores without owner enumeration need a durable list of uploaded IDs.
	_, native := s.assets.(contract.SessionAssetCleaner)
	if err != nil || native || s.store == nil {
		return rec, err
	}
	ids, err := s.uploadIDs(ctx, req.SessionID)
	// Record a new ID only if all earlier uploads can still be accounted for.
	if err == nil {
		err = s.store.PutJournal(ctx, req.SessionID, uploadJournalKey, append(ids, rec.ID))
	}
	// Roll back untracked uploads when journal persistence fails.
	if err != nil {
		_ = s.assets.Delete(context.WithoutCancel(ctx), rec.ID)
		return nil, fmt.Errorf("could not record session upload")
	}
	return rec, nil
}

const uploadJournalKey = "_harnest.uploads"

// uploadIDs decodes the legacy-store fallback across memory and JSON journal backends.
func (s *Server) uploadIDs(ctx context.Context, sessionID string) ([]string, error) {
	value, found, err := s.store.GetJournal(ctx, sessionID, uploadJournalKey)
	// The first upload has no previous journal entry.
	if err != nil || !found {
		return nil, err
	}
	raw, err := json.Marshal(value)
	// Invalid entries must never silently discard earlier asset IDs.
	if err != nil {
		return nil, err
	}
	var ids []string
	err = json.Unmarshal(raw, &ids)
	return ids, err
}

// cleanupSessionAssets deletes by owner, retaining the session for retry on failure.
func (s *Server) cleanupSessionAssets(ctx context.Context, sessionID, userID string) error {
	// No asset store means no uploads to reclaim.
	if s.assets == nil {
		return nil
	}
	// Native stores own membership and include uploads from previous processes.
	if cleaner, ok := s.assets.(contract.SessionAssetCleaner); ok {
		return cleaner.DeleteSessionAssets(ctx, sessionID, userID)
	}
	ids, err := s.uploadIDs(ctx, sessionID)
	// Do not acknowledge deletion without reading the complete membership list.
	if err != nil {
		return err
	}
	for _, id := range ids {
		rec, err := s.assets.Get(ctx, id)
		// Keep the journal available if the backend is temporarily unavailable.
		if err != nil {
			return err
		}
		// Ignore individually deleted or reassigned IDs.
		if rec.OwnedBy(sessionID, userID) {
			// Retrying is safe because already deleted IDs are absent.
			if err := s.assets.Delete(ctx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// uploadFilename accepts the existing raw header and RFC 5987 filenames from browser uploads.
func uploadFilename(headers http.Header) string {
	// Prefer the explicit Harnest header when both conventions are supplied.
	if name := headers.Get("X-Asset-Filename"); name != "" {
		return assets.Filename(name)
	}
	_, params, _ := mime.ParseMediaType(headers.Get("Content-Disposition"))
	return assets.Filename(params["filename"])
}

// inspectUploadedAsset runs magic-byte sniffing, MIME spoof checks, pixel/duration caps, and PDF page counting.
func inspectUploadedAsset(w http.ResponseWriter, data []byte, declaredType string) (assets.MediaMetadata, string, bool) {
	meta, resolved, err := assets.InspectAsset(data, declaredType)
	// Reject MIME spoofing, oversized images, overlong media, or invalid headers with HTTP 415.
	if err != nil {
		writeErrorJSON(w, http.StatusUnsupportedMediaType, err.Error())
		return assets.MediaMetadata{}, "", false
	}
	return meta, resolved, true
}

// projectAssetMetadata converts non-zero MediaMetadata fields into a JSON map for upload responses.
func projectAssetMetadata(meta assets.MediaMetadata) map[string]any {
	out := map[string]any{}
	if meta.Width > 0 {
		out["width"] = meta.Width
	}
	if meta.Height > 0 {
		out["height"] = meta.Height
	}
	if meta.DurationSeconds > 0 {
		out["durationSeconds"] = meta.DurationSeconds
	}
	if meta.PageCount > 0 {
		out["pageCount"] = meta.PageCount
	}
	return out
}

// assetScope authenticates the caller and requires an owned session, hiding failures as "Asset not found".
func (s *Server) assetScope(w http.ResponseWriter, r *http.Request) (contract.Principal, string, bool) {
	principal, ok := s.authenticate(w, r)
	// Abort if authentication fails.
	if !ok {
		return contract.Principal{}, "", false
	}
	sessionID := r.PathValue("sessionId")
	// Without a session store every session ID is scoped to the authenticated caller.
	if s.store == nil {
		return principal, sessionID, true
	}
	rec, err := s.store.GetSession(r.Context(), sessionID)
	// Missing and cross-user sessions share the same 404 to prevent probing.
	if err != nil || rec == nil || rec.UserID != principal.UserID {
		writeErrorJSON(w, http.StatusNotFound, "Asset not found")
		return contract.Principal{}, "", false
	}
	return principal, sessionID, true
}

// handleHeadSessionAsset returns trusted asset headers without streaming binary content.
func (s *Server) handleHeadSessionAsset(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSessionAsset(w, r)
	// Abort when asset lookup or session scoping returned 404.
	if !ok {
		return
	}
	setAssetDownloadHeaders(w, rec, assetSize(rec))
	w.WriteHeader(http.StatusOK)
}

// handleGetSessionAsset downloads or range-streams a session-scoped asset owned by the caller.
func (s *Server) handleGetSessionAsset(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSessionAsset(w, r)
	// Abort when asset lookup or session scoping returned 404.
	if !ok {
		return
	}
	serveAssetRecord(w, r, rec)
}

// handleDeleteSessionAsset deletes a session-scoped asset owned by the caller and replies 204.
func (s *Server) handleDeleteSessionAsset(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadOwnedSessionAsset(w, r)
	// Abort when asset lookup or session scoping returned 404.
	if !ok {
		return
	}
	// Surface storage deletion errors as HTTP 500.
	if err := s.assets.Delete(r.Context(), rec.ID); err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveAssetRecord writes a single byte range (206) or the full binary payload (200).
func serveAssetRecord(w http.ResponseWriter, r *http.Request, rec *contract.AssetRecord) {
	size := len(rec.Data)
	// Stream the full asset body when no Range header was supplied.
	if _, present := r.Header["Range"]; !present {
		setAssetDownloadHeaders(w, rec, size)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rec.Data)
		return
	}
	start, end, valid := parseSingleAssetByteRange(r.Header.Get("Range"), size)
	// Reject malformed or out-of-bounds byte ranges with 416 Range Not Satisfiable.
	if !valid {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		writeErrorJSON(w, http.StatusRequestedRangeNotSatisfiable, "Invalid asset range")
		return
	}
	slice := rec.Data[start : end+1]
	setAssetDownloadHeaders(w, rec, len(slice))
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(slice)
}

// parseSingleAssetByteRange parses a single inclusive "bytes=start-end" HTTP Range header against total size.
func parseSingleAssetByteRange(raw string, size int) (int, int, bool) {
	startStr, endStr, ok := splitSingleByteRangeSpec(raw)
	// Reject malformed range units, multipart lists, or non-digit bounds.
	if !ok {
		return 0, 0, false
	}
	start, _ := strconv.Atoi(startStr)
	end := size - 1
	// Use the explicit inclusive end when supplied.
	if endStr != "" {
		end, _ = strconv.Atoi(endStr)
	}
	// Reject ranges starting past EOF or ending before they start.
	if start >= size || end < start {
		return 0, 0, false
	}
	// Clamp end offsets exceeding size-1 per RFC 9110.
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

// splitSingleByteRangeSpec validates "bytes=<digits>-[<digits>]" without multipart commas.
func splitSingleByteRangeSpec(raw string) (string, string, bool) {
	// Reject unsupported multipart or non-bytes range units.
	if !strings.HasPrefix(raw, "bytes=") || strings.Contains(raw, ",") {
		return "", "", false
	}
	startStr, endStr, hasSep := strings.Cut(strings.TrimPrefix(raw, "bytes="), "-")
	// Require an explicit numeric start offset and an optional numeric end.
	if !hasSep || !isDigits(startStr) || (endStr != "" && !isDigits(endStr)) {
		return "", "", false
	}
	return startStr, endStr, true
}

// isDigits reports whether raw is a non-empty run of ASCII digits.
func isDigits(raw string) bool {
	// Empty strings are not numbers.
	if raw == "" {
		return false
	}
	for _, ch := range raw {
		// Any non-digit invalidates the range bound.
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

// setAssetCommonHeaders populates the trusted metadata headers shared by HEAD and GET.
func setAssetCommonHeaders(w http.ResponseWriter, rec *contract.AssetRecord, contentLen int) {
	w.Header().Set("Content-Type", firstNonEmptyStr(rec.MimeType, "application/octet-stream"))
	w.Header().Set("Content-Length", strconv.Itoa(contentLen))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

// setAssetDownloadHeaders preserves filenames while restricting inline rendering to inspected formats.
func setAssetDownloadHeaders(w http.ResponseWriter, rec *contract.AssetRecord, contentLen int) {
	setAssetCommonHeaders(w, rec, contentLen)
	disposition := "attachment"
	// Uninspected uploader-chosen types such as HTML and SVG must never render in place.
	if assets.InspectedMediaType(rec.MimeType) {
		disposition = "inline"
	}
	// Encode Unicode and quoted filenames safely on full downloads, ranges and HEAD.
	if name := assets.Filename(rec.Filename); name != "" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
	} else if disposition == "attachment" {
		// Unnamed, uninspected downloads still require an explicit attachment disposition.
		w.Header().Set("Content-Disposition", disposition)
	}
}

// loadOwnedSessionAsset verifies session scope, principal ownership, and matching AssetRecord.SessionID.
func (s *Server) loadOwnedSessionAsset(w http.ResponseWriter, r *http.Request) (*contract.AssetRecord, bool) {
	principal, sessionID, ok := s.assetScope(w, r)
	// assetScope already wrote 401 or 404.
	if !ok {
		return nil, false
	}
	rec, err := s.assets.Get(r.Context(), r.PathValue("assetId"))
	// Surface storage read errors as HTTP 500.
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	// Hide missing, cross-user, and cross-session assets identically with HTTP 404.
	if !rec.OwnedBy(sessionID, principal.UserID) {
		writeErrorJSON(w, http.StatusNotFound, "Asset not found")
		return nil, false
	}
	return rec, true
}

// assetSize returns the recorded size, falling back to the stored byte length.
func assetSize(rec *contract.AssetRecord) int {
	// Prefer the store's recorded size when it was populated.
	if rec.SizeBytes > 0 {
		return int(rec.SizeBytes)
	}
	return len(rec.Data)
}

// normalizeMediaType strips media-type parameters (such as ; charset=utf-8) and lowercases the MIME type.
func normalizeMediaType(raw string) string {
	base, _, _ := strings.Cut(raw, ";")
	return strings.ToLower(strings.TrimSpace(base))
}
