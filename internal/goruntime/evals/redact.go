// Package evals provides privacy redaction and sampling policy selection for online eval captures.
package evals

import (
	"hash/fnv"
	"regexp"
	"strings"
)

const redactedToken = "[REDACTED]"

var (
	// bearerPattern matches HTTP Bearer authorization headers and tokens.
	bearerPattern = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]+=*`)
	// apiKeyPattern matches common secret API key prefixes (sk-, api_, ghp_, AKIA).
	apiKeyPattern = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_\-]{8,}|api_[A-Za-z0-9_\-]{8,}|ghp_[A-Za-z0-9]{12,}|AKIA[0-9A-Z]{16})\b`)
	// passwordPattern matches key=value or key: value password assignments in text.
	passwordPattern = regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|api[_-]?key|access[_-]?token)\s*[:=]\s*["']?([^\s"',;]+)["']?`)
	// emailPattern matches standard email addresses for PII scrubbing.
	emailPattern = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)
)

// sensitiveKeyNames identifies map keys whose values must always be redacted regardless of format.
var sensitiveKeyNames = map[string]bool{
	"authorization": true,
	"api_key":       true,
	"apikey":        true,
	"token":         true,
	"access_token":  true,
	"refresh_token": true,
	"secret":        true,
	"password":      true,
	"passwd":        true,
	"pwd":           true,
	"cookie":        true,
	"set-cookie":    true,
	"email":         true,
}

// RedactText strips Bearer tokens, API keys, passwords/secrets, and email addresses from text.
func RedactText(input string) string {
	// Skip regex passes for empty strings.
	if input == "" {
		return ""
	}
	out := bearerPattern.ReplaceAllString(input, "Bearer "+redactedToken)
	out = apiKeyPattern.ReplaceAllString(out, redactedToken)
	out = passwordPattern.ReplaceAllString(out, "$1="+redactedToken)
	out = emailPattern.ReplaceAllString(out, redactedToken)
	return out
}

// RedactMap recursively clones a map while redacting sensitive keys and string values.
func RedactMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if isSensitiveKey(k) {
			out[k] = redactedToken
			continue
		}
		out[k] = redactValue(v)
	}
	return out
}

// redactValue recursively sanitizes nested maps, slices, and strings.
func redactValue(v any) any {
	switch typed := v.(type) {
	case string:
		return RedactText(typed)
	case map[string]any:
		return RedactMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, elem := range typed {
			out[i] = redactValue(elem)
		}
		return out
	case []string:
		out := make([]string, len(typed))
		for i, elem := range typed {
			out[i] = RedactText(elem)
		}
		return out
	default:
		return v
	}
}

// isSensitiveKey reports whether a field name represents a credential, header secret, or PII field.
func isSensitiveKey(key string) bool {
	return sensitiveKeyNames[strings.ToLower(strings.TrimSpace(key))]
}

// RedactionMode selects a privacy strategy for a Redactor.
//
// Default note: Go's RedactText/RedactMap keep the "scrub-and-retain" behavior
// (secrets are removed but benign content survives), whereas Python's
// default_redactor OMITS everything. To preserve backward compatibility for
// existing callers, Go defaults to RedactionScrub. Callers matching Python's
// omit-all contract must opt in via RedactionOmitAll.
type RedactionMode int

const (
	// RedactionScrub removes secrets and PII but retains benign content (Go default).
	RedactionScrub RedactionMode = iota
	// RedactionOmitAll blanks every input/output and tool payload, matching Python's default_redactor.
	RedactionOmitAll
)

// Redactor applies a configurable privacy strategy to text and maps.
type Redactor struct {
	Mode RedactionMode
}

// Text redacts s according to the configured mode.
func (r Redactor) Text(s string) string {
	if r.Mode == RedactionOmitAll {
		return RedactTextOmitAll(s)
	}
	return RedactText(s)
}

// Map redacts m according to the configured mode.
func (r Redactor) Map(m map[string]any) map[string]any {
	if r.Mode == RedactionOmitAll {
		return RedactMapOmitAll(m)
	}
	return RedactMap(m)
}

// RedactTextOmitAll returns an empty string, omitting the entire input (Python redact_text parity).
func RedactTextOmitAll(input string) string {
	_ = input
	return ""
}

// RedactMapOmitAll clones a map's structure while blanking every value:
// strings become empty, nested maps/slices are recursively omitted, and scalar
// values are nulled. This mirrors Python's default_redactor, which preserves
// structure-only records and nulls tool arguments/results.
func RedactMapOmitAll(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = omitValue(v)
	}
	return out
}

// omitValue blanks a value recursively, preserving keys and slice lengths but no content.
func omitValue(v any) any {
	switch typed := v.(type) {
	case string:
		return ""
	case map[string]any:
		return RedactMapOmitAll(typed)
	case []any:
		out := make([]any, len(typed))
		for i, elem := range typed {
			out[i] = omitValue(elem)
		}
		return out
	case []string:
		return make([]string, len(typed))
	default:
		return nil
	}
}

// Selector decides deterministically whether an evaluation capture should be recorded.
type Selector struct {
	SampleRate        float64
	AlwaysCaptureFail bool
	AllowedOutcomes   map[string]bool
}

// ShouldCapture applies outcome policy filters and deterministic hash sampling on captureKey.
func (s Selector) ShouldCapture(captureKey, outcome string) bool {
	norm := strings.ToLower(strings.TrimSpace(outcome))
	// Always retain failures/errors when configured so regressions are never dropped by sampling.
	if s.AlwaysCaptureFail && (norm == "failed" || norm == "error") {
		return true
	}
	if len(s.AllowedOutcomes) > 0 && !s.AllowedOutcomes[norm] {
		return false
	}
	if s.SampleRate <= 0 {
		return false
	}
	if s.SampleRate >= 1 {
		return true
	}
	return hashFraction(captureKey) < s.SampleRate
}

// hashFraction maps key deterministically into [0, 1) using FNV-1a.
func hashFraction(key string) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	const maxBuckets = 10000
	return float64(h.Sum64()%maxBuckets) / float64(maxBuckets)
}
