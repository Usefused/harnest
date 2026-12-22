// Package assets validates chat attachments and separates invocation-only media from durable message content.
package assets

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// ErrNotFound deliberately conceals which ownership or lookup check failed.
var ErrNotFound = errors.New("Asset not found")

// Filename keeps only a printable basename for downloads, tool metadata, and provider requests.
func Filename(raw string) string {
	name := path.Base(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	// Omit invalid names rather than propagating paths or control characters into headers.
	if name == "." || name == ".." || name == "/" || !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return ""
	}
	return name
}

// ResolveParts validates a whole ordered turn before any model request or trace is created.
func ResolveParts(ctx context.Context, items []any, store contract.AssetStore, sessionID, userID string) ([]contract.ContentPart, error) {
	parts := make([]contract.ContentPart, 0, len(items))
	var total int64
	// Reject the entire request on a bad part so the agent never answers a partial question.
	for _, item := range items {
		part, err := parsePart(item)
		// Reject malformed input before touching the store.
		if err != nil {
			return nil, err
		}
		// Text is already complete. Media needs inspection even when supplied by a custom store.
		if part.Type != "text" {
			part, err = resolveMedia(ctx, part, store, sessionID, userID)
			// Keep ownership failures distinct from invalid content.
			if err != nil {
				return nil, err
			}
			total += part.SizeBytes
			// Bound expansion when a small request repeats a large asset reference.
			if total > DefaultMaxTotalBytes {
				return nil, errors.New("attachment size limit exceeded")
			}
		}
		parts = append(parts, part)
	}
	// Match the non-empty requirement for plain string inputs.
	if len(parts) == 0 {
		return nil, errors.New("empty message")
	}
	return parts, nil
}

// parsePart allows only user content, never client-supplied tool calls or provider instructions.
func parsePart(item any) (contract.ContentPart, error) {
	m, _ := item.(map[string]any)
	kind, _ := m["type"].(string)
	// Support the documented wire names and the canonical runtime JSON names.
	switch kind {
	case "text":
		text, _ := m["text"].(string)
		// Forbid hidden payloads alongside otherwise valid text.
		if len(m) != 2 || strings.TrimSpace(text) == "" {
			return contract.ContentPart{}, errors.New("invalid text part")
		}
		return contract.ContentPart{Type: kind, Text: text}, nil
	case "image", "audio", "video", "file", "asset_ref":
		return parseMedia(kind, m)
	default:
		return contract.ContentPart{}, errors.New("invalid message part")
	}
}

// parseMedia rejects conflicting aliases and requires exactly one source per attachment.
func parseMedia(kind string, m map[string]any) (contract.ContentPart, error) {
	p := contract.ContentPart{Type: kind}
	fields := map[string]*string{
		"mediaType": &p.MimeType, "mimeType": &p.MimeType, "mime_type": &p.MimeType,
		"assetId": &p.AssetID, "asset_id": &p.AssetID, "data": &p.Base64, "base64": &p.Base64,
		"filename": &p.Filename,
	}
	// Reject unrecognized attributes instead of forwarding arbitrary maps to the model.
	for key, value := range m {
		// The caller already checked the discriminator.
		if key == "type" {
			continue
		}
		dest := fields[key]
		s, _ := value.(string)
		// Values must be non-empty strings with a single spelling per field.
		if dest == nil || *dest != "" || strings.TrimSpace(s) == "" {
			return contract.ContentPart{}, errors.New("invalid attachment field")
		}
		*dest = s
	}
	// A reference may omit its MIME type because storage supplies authoritative metadata.
	if (p.AssetID == "") == (p.Base64 == "") || (p.AssetID == "" && (kind == "asset_ref" || p.MimeType == "")) {
		return contract.ContentPart{}, errors.New("invalid attachment source")
	}
	p.Filename = Filename(p.Filename)
	return p, nil
}

// resolveMedia inspects both input paths and only expands model-readable assets.
func resolveMedia(ctx context.Context, p contract.ContentPart, store contract.AssetStore, sessionID, userID string) (contract.ContentPart, error) {
	var data []byte
	// Resolve IDs exclusively within the authenticated session, ignoring caller-supplied names.
	if p.AssetID != "" {
		rec, err := loadAttachment(ctx, store, p.AssetID, sessionID, userID)
		// Conceal both absent and out-of-scope records.
		if err != nil {
			return contract.ContentPart{}, err
		}
		// A caller must not relabel a stored file to change how the provider interprets it.
		if p.MimeType != "" && !strings.EqualFold(rec.MimeType, p.MimeType) {
			return contract.ContentPart{}, errors.New("attachment media type mismatch")
		}
		p.Filename, p.MimeType, data = Filename(rec.Filename), rec.MimeType, rec.Data
	} else {
		// Decode inline data strictly and never echo it in a failure.
		var err error
		data, err = base64.StdEncoding.Strict().DecodeString(p.Base64)
		if err != nil {
			return contract.ContentPart{}, errors.New("invalid attachment encoding")
		}
	}
	_, mime, err := InspectAsset(data, p.MimeType)
	// Reuse the upload route's signature, size, duration and dimension checks.
	if err != nil {
		return contract.ContentPart{}, err
	}
	p.MimeType, p.SizeBytes = mime, int64(len(data))
	return modelPart(p, data)
}

// loadAttachment looks up only valid single-segment IDs and checks both owner fields before use.
func loadAttachment(ctx context.Context, store contract.AssetStore, id, sessionID, userID string) (*contract.AssetRecord, error) {
	// Missing stores and invalid identifiers behave like unknown assets.
	if store == nil || validateAssetID(id) != nil {
		return nil, ErrNotFound
	}
	rec, err := store.Get(ctx, id)
	// Do not disclose a storage path or the existence of another session's files.
	if err != nil || !rec.OwnedBy(sessionID, userID) {
		return nil, ErrNotFound
	}
	return rec, nil
}

// modelPart selects the provider block from inspected bytes and keeps arbitrary uploads tool-readable by ID.
func modelPart(p contract.ContentPart, data []byte) (contract.ContentPart, error) {
	kind := "file"
	// Prefer native media blocks even when a client supplied a generic file reference.
	if inspectedMediaTypes[p.MimeType] && p.MimeType != "application/pdf" {
		kind, _, _ = strings.Cut(p.MimeType, "/")
	}
	// An explicit media kind must match the verified MIME family.
	if p.Type != "file" && p.Type != "asset_ref" && p.Type != kind {
		return contract.ContentPart{}, errors.New("attachment kind mismatch")
	}
	// Keep unsupported binary formats out of provider document blocks and expose their ID to tools.
	if p.AssetID != "" && !inspectedMediaTypes[p.MimeType] {
		p.Type = "asset_ref"
		return p, nil
	}
	p.Type = kind
	p.Base64 = base64.StdEncoding.EncodeToString(data)
	// File-based providers require a filename for PDF data URIs.
	if p.MimeType == "application/pdf" && p.Filename == "" {
		p.Filename = "attachment.pdf"
	}
	return p, nil
}

// toolFileKey limits arbitrary inline file lookups to callbacks in the originating invocation.
type toolFileKey struct{}

// BindToolFiles replaces inline non-model files with temporary IDs, without writing to persistent storage.
func BindToolFiles(ctx context.Context, req *contract.RunRequest) (context.Context, error) {
	var files *MemoryAssetStore
	// Keep PDFs and inspected media in their native model blocks.
	for i, p := range req.ModelInput {
		// Arbitrary inline files need a tool reference just like uploaded CSVs or spreadsheets.
		if p.Type != "file" || p.MimeType == "application/pdf" || p.Base64 == "" {
			continue
		}
		// Allocate a bounded store and a private copy only for turns that need them.
		if files == nil {
			files = NewMemoryAssetStore(Config{})
			req.ModelInput = slices.Clone(req.ModelInput)
			ctx = context.WithValue(ctx, toolFileKey{}, files)
		}
		data, err := base64.StdEncoding.Strict().DecodeString(p.Base64)
		// Typed callers may have supplied an invalid payload outside HTTP validation.
		if err != nil {
			return ctx, errors.New("invalid attachment encoding")
		}
		rec, err := files.Put(ctx, contract.AssetPutRequest{SessionID: req.SessionID, UserID: req.Principal.UserID, Filename: p.Filename, MimeType: p.MimeType, Data: data, Transient: true})
		// Fail the whole turn if the temporary quota is exhausted.
		if err != nil {
			return ctx, err
		}
		p.Type, p.AssetID, p.Base64 = "asset_ref", rec.ID, ""
		req.ModelInput[i] = p
	}
	return ctx, nil
}

// ToolFile looks up a temporary tool input without making it accessible to session download routes.
func ToolFile(ctx context.Context, id string) *contract.AssetRecord {
	files, _ := ctx.Value(toolFileKey{}).(*MemoryAssetStore)
	// Most invocations only use the normal session store.
	if files == nil {
		return nil
	}
	rec, _ := files.Get(ctx, id)
	return rec
}

// StoredParts prevents older sessions with serialized AG-UI input from replaying inline data.
func StoredParts(msg contract.Message) []contract.ContentPart {
	// Only a user message with a single text field can be the old JSON fallback.
	if msg.Role == "user" && len(msg.Content) == 1 && msg.Content[0].Type == "text" {
		// Leave unrelated JSON text and code examples alone.
		if parts := legacyMedia(msg.Content[0].Text); parts != nil {
			return HistoryParts(parts)
		}
	}
	// Older callers could also persist typed media directly through RunRequest.Messages.
	for _, p := range msg.Content {
		// Avoid copying ordinary message slices when no media must be removed.
		if p.Base64 != "" || p.URL != "" {
			return HistoryParts(msg.Content)
		}
	}
	return msg.Content
}

// legacyMedia recognizes complete compact chat arrays written by the previous JSON text fallback.
func legacyMedia(text string) []contract.ContentPart {
	// Skip parsing normal prompts unless they contain a supported binary payload key.
	if !strings.HasPrefix(text, "[{") || (!strings.Contains(text, `"data":"`) && !strings.Contains(text, `"base64":"`)) {
		return nil
	}
	var items []any
	// Never transform fragments embedded in natural language or malformed JSON.
	if json.Unmarshal([]byte(text), &items) != nil {
		return nil
	}
	var parts []contract.ContentPart
	hasMedia := false
	// Reuse the strict chat shape without resolving old IDs or loading file bytes.
	for _, item := range items {
		p, err := parsePart(item)
		// A single non-chat object means this is application data, not a prior chat array.
		if err != nil {
			return nil
		}
		hasMedia = hasMedia || p.Base64 != ""
		parts = append(parts, p)
	}
	// A plain text or reference-only array carries no sensitive bytes.
	if !hasMedia {
		return nil
	}
	return parts
}

// HistoryParts copies only byte-free metadata for hooks, traces, checkpoints and subsequent model calls.
func HistoryParts(parts []contract.ContentPart) []contract.ContentPart {
	out := slices.Clone(parts)
	// Retain order and useful metadata without retaining data URLs or inline payloads.
	for i, p := range out {
		// Skip text and structured tool content so transcript semantics remain unchanged.
		switch p.Type {
		case "file", "image", "video", "audio", "asset_ref":
			out[i] = contract.ContentPart{Type: p.Type, MimeType: p.MimeType, Filename: p.Filename, SizeBytes: p.SizeBytes, AssetID: p.AssetID}
			// A durable ID is a tool reference on later turns, never an implicit re-upload.
			if p.AssetID != "" {
				out[i].Type = "asset_ref"
			}
		}
	}
	return out
}
