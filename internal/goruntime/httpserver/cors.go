// Package httpserver implements CORS header handling and OPTIONS preflight responses from ServerRuntimeSpec.CORS.
package httpserver

import (
	"net/http"
	"strconv"
	"strings"

	"harnest.dev/harnest/internal/agentir"
)

// withCORS enforces ServerRuntimeSpec.CORS headers and handles OPTIONS preflight requests when configured.
func (s *Server) withCORS(next http.Handler) http.Handler {
	cfg := s.doc.Runtime.Server.CORS
	// Bypass CORS middleware entirely when no CORS policy is declared.
	if cfg == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		// Allow non-CORS requests without an Origin header to proceed untouched.
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		allowOrigin, allowed := matchCORSOrigin(cfg, origin)
		// Reject disallowed origins on preflight and omit CORS headers on regular requests.
		if !allowed {
			if r.Method == http.MethodOptions {
				writeErrorJSON(w, http.StatusForbidden, "CORS origin not allowed")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		applyCORSResponseHeaders(w.Header(), cfg, allowOrigin)
		// Terminate OPTIONS preflight requests immediately with HTTP 204 No Content.
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// matchCORSOrigin checks origin against cfg.AllowedOrigins and returns the response header value.
func matchCORSOrigin(cfg *agentir.CORSSpec, origin string) (string, bool) {
	// Refuse all cross-origin requests when AllowedOrigins is empty.
	if len(cfg.AllowedOrigins) == 0 {
		return "", false
	}
	for _, candidate := range cfg.AllowedOrigins {
		trimmed := strings.TrimSpace(candidate)
		// Wildcard reflects the request origin when credentials are enabled, otherwise emits "*".
		if trimmed == "*" {
			if cfg.AllowCredentials {
				return origin, true
			}
			return "*", true
		}
		if strings.EqualFold(trimmed, origin) {
			return origin, true
		}
	}
	return "", false
}

// applyCORSResponseHeaders writes Allow-Origin, Vary, Credentials, Methods, Headers, and Max-Age headers.
func applyCORSResponseHeaders(hdr http.Header, cfg *agentir.CORSSpec, allowOrigin string) {
	hdr.Set("Access-Control-Allow-Origin", allowOrigin)
	// Always vary on Origin when reflecting a specific origin so caches never cross-contaminate responses.
	if allowOrigin != "*" {
		hdr.Add("Vary", "Origin")
	}
	if cfg.AllowCredentials {
		hdr.Set("Access-Control-Allow-Credentials", "true")
	}
	if len(cfg.AllowedMethods) > 0 {
		hdr.Set("Access-Control-Allow-Methods", strings.Join(cfg.AllowedMethods, ", "))
	}
	if len(cfg.AllowedHeaders) > 0 {
		hdr.Set("Access-Control-Allow-Headers", strings.Join(cfg.AllowedHeaders, ", "))
	}
	// Honor non-negative MaxAgeSeconds values for preflight caching.
	if cfg.MaxAgeSeconds != nil && *cfg.MaxAgeSeconds >= 0 {
		hdr.Set("Access-Control-Max-Age", strconv.Itoa(*cfg.MaxAgeSeconds))
	}
}
