// Package llm provides shared header expansion and multimodal content-part serialization helpers.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// resolveModelHeaders expands env-backed custom HTTP headers while omitting unresolved entries.
func resolveModelHeaders(headersEnv map[string]string) map[string]string {
	// Skip allocation when no custom headers are declared.
	if len(headersEnv) == 0 {
		return nil
	}
	out := make(map[string]string, len(headersEnv))
	for name, raw := range headersEnv {
		key := strings.TrimSpace(name)
		// Ignore empty header names so invalid map keys never pollute requests.
		if key == "" {
			continue
		}
		if val, ok := expandHeaderValue(raw); ok {
			out[key] = val
		}
	}
	// Return nil when no entries resolved to avoid carrying an empty map.
	if len(out) == 0 {
		return nil
	}
	return out
}

// expandHeaderValue expands ${VAR} templates or resolves bare env var names.
func expandHeaderValue(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	// Empty header expressions cannot resolve to a useful header value.
	if trimmed == "" {
		return "", false
	}
	// Expand ${VAR} templates while dropping entries referencing unset variables.
	if strings.Contains(trimmed, "${") {
		missing := false
		expanded := os.Expand(trimmed, func(key string) string {
			val, ok := os.LookupEnv(key)
			if !ok || strings.TrimSpace(val) == "" {
				missing = true
			}
			return val
		})
		if missing || strings.TrimSpace(expanded) == "" {
			return "", false
		}
		return strings.TrimSpace(expanded), true
	}
	// Treat strings without template syntax as bare environment variable names.
	val := strings.TrimSpace(os.Getenv(trimmed))
	if val == "" {
		return "", false
	}
	return val, true
}

// applyCustomHeaders attaches resolved ModelConfig headers onto an outgoing HTTP request.
func applyCustomHeaders(req *http.Request, headers map[string]string) {
	// Guard against empty maps to keep the fast path allocation-free.
	if len(headers) == 0 {
		return
	}
	for name, value := range headers {
		// Skip blank keys or values defensively.
		if strings.TrimSpace(name) == "" || value == "" {
			continue
		}
		req.Header.Set(name, value)
	}
}

// MediaSafeError retains transport status without echoing an attachment or selected cells.
func MediaSafeError(messages []contract.Message, err error) error {
	// Preserve the normal diagnostics for text requests and history placeholders.
	for _, msg := range messages {
		// Inspect every attachment because a rejection may refer to a later part.
		for _, p := range msg.Content {
			// A CSV tool result contains plain text and can be quoted even on a CSV-only turn.
			if p.Base64 == "" && !p.Sensitive {
				continue
			}
			var status *HTTPStatusError
			// HTTP snippets may contain a truncated echo. Keep the useful transport metadata.
			if errors.As(err, &status) {
				return &HTTPStatusError{StatusCode: status.StatusCode, RetryAfter: status.RetryAfter}
			}
			// Partial SSE echoes can start anywhere in a cell or encoded document.
			return safeAttachmentFailure(err)
		}
	}
	return err
}

// safeAttachmentFailure preserves cancellation semantics while discarding arbitrary provider text.
func safeAttachmentFailure(err error) error {
	// Return only the cause, excluding any provider-supplied wrapper.
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		// Keep deadline and cancellation distinct for the HTTP response path.
		if errors.Is(err, cause) {
			return cause
		}
	}
	return errors.New("model request with attachments failed")
}

// isTextPart reports whether part represents plain text content.
func isTextPart(part contract.ContentPart) bool {
	return part.Type == "" || part.Type == "text" || part.Type == "output_text"
}

// hasMultimodalParts reports whether msg contains any non-text, non-tool_call content parts.
func hasMultimodalParts(msg contract.Message) bool {
	for _, part := range msg.Content {
		if part.Type == "tool_call" {
			continue
		}
		if !isTextPart(part) {
			return true
		}
	}
	return false
}

// urlOrDataURI returns part.URL when present or constructs a base64 data URI fallback.
func urlOrDataURI(part contract.ContentPart, defaultMime string) string {
	// Prefer explicit remote URLs when provided.
	if part.URL != "" {
		return part.URL
	}
	if part.Base64 == "" {
		return ""
	}
	return fmt.Sprintf("data:%s;base64,%s", mimeOrDefault(part.MimeType, defaultMime), part.Base64)
}

// mimeOrDefault returns mime when non-empty, otherwise fallback.
func mimeOrDefault(mime, fallback string) string {
	if strings.TrimSpace(mime) != "" {
		return strings.TrimSpace(mime)
	}
	return fallback
}

// audioFormat derives a short audio format token from a MIME type for OpenAI input_audio blocks.
func audioFormat(mime string) string {
	lower := strings.ToLower(strings.TrimSpace(mime))
	switch {
	case strings.Contains(lower, "mpeg"), strings.Contains(lower, "mp3"):
		return "mp3"
	case strings.Contains(lower, "ogg"):
		return "ogg"
	case strings.Contains(lower, "webm"):
		return "webm"
	case strings.Contains(lower, "flac"):
		return "flac"
	default:
		return "wav"
	}
}

// marshalDataPart encodes a structured data part deterministically as compact JSON text.
func marshalDataPart(data map[string]any) string {
	// Return an empty JSON object when callers passed a nil data map.
	if data == nil {
		return "{}"
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Sprint(data)
	}
	return string(raw)
}

// formatAssetRef renders a concise descriptive marker for unresolved asset_ref parts.
func formatAssetRef(part contract.ContentPart) string {
	mime := mimeOrDefault(part.MimeType, "application/octet-stream")
	// Include filename when supplied so downstream models retain semantic context.
	if part.Filename != "" {
		return fmt.Sprintf("[asset_ref id=%s filename=%s mime_type=%s]", part.AssetID, part.Filename, mime)
	}
	return fmt.Sprintf("[asset_ref id=%s mime_type=%s]", part.AssetID, mime)
}

// formatMediaPlaceholder formats a text fallback for media types unsupported natively by a provider.
func formatMediaPlaceholder(kind string, part contract.ContentPart) string {
	// Keep an uploaded file addressable by tools when a provider lacks its native media block.
	if part.AssetID != "" {
		return formatAssetRef(part)
	}
	mime := mimeOrDefault(part.MimeType, "application/octet-stream")
	if part.URL != "" {
		return fmt.Sprintf("[%s url=%s mime_type=%s]", kind, part.URL, mime)
	}
	if part.Filename != "" {
		return fmt.Sprintf("[%s filename=%s mime_type=%s]", kind, part.Filename, mime)
	}
	return fmt.Sprintf("[%s mime_type=%s]", kind, mime)
}

// formatToolMessageText returns textual content including structured data/asset markers for string-only tool outputs.
func formatToolMessageText(msg contract.Message) string {
	var parts []string
	for _, part := range msg.Content {
		if text := toolPartText(part); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "")
}

// toolPartText converts a single tool message ContentPart into text.
func toolPartText(part contract.ContentPart) string {
	if isTextPart(part) {
		return part.Text
	}
	switch part.Type {
	case "data":
		return marshalDataPart(part.Data)
	case "asset_ref":
		return formatAssetRef(part)
	case "image", "audio", "video", "file":
		return formatMediaPlaceholder(part.Type, part)
	default:
		return part.Text
	}
}
