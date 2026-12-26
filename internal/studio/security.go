// Protects Studio's API: loopback requests only, one launch token, and a strict content policy.
package studio

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
)

// securityMiddleware enforces loopback Host, Origin/Sec-Fetch-Site, CSP headers, and API authentication.
func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.applySecurityHeaders(w)
		if err := validateLoopbackOrigin(r); err != nil {
			writeDetailError(w, http.StatusForbidden, err.Error())
			return
		}
		// Require bearer token or HMAC session cookie on all API and UI-pack asset endpoints.
		if requiresAuth(r.URL.Path) {
			if !s.isAuthenticated(r) {
				writeDetailError(w, http.StatusUnauthorized, "Authentication required. Open the Studio launch URL from your terminal.")
				return
			}
			// Issue the HttpOnly cookie on bearer-authenticated workspace bootstrap so host.js can clear its token.
			if r.URL.Path == "/api/workspace" && r.Method == http.MethodGet && s.hasValidBearer(r) {
				s.setSessionCookie(w)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// applySecurityHeaders attaches strict CSP, nosniff, and no-referrer headers on every Studio response.
func (s *Server) applySecurityHeaders(w http.ResponseWriter) {
	csp := fmt.Sprintf(
		"default-src 'self'; script-src 'self'; style-src 'self' 'nonce-%s'; img-src 'self' data:; connect-src 'self'; frame-src 'self'; object-src 'none'; base-uri 'self'",
		s.styleNonce,
	)
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// requiresAuth reports whether path belongs to an authenticated Studio API or UI-pack namespace.
func requiresAuth(urlPath string) bool {
	return strings.HasPrefix(urlPath, "/api/") || strings.HasPrefix(urlPath, "/ui-assets/")
}

// validateLoopbackOrigin rejects non-loopback Host headers, mismatched Origins, and cross-site Fetch metadata.
func validateLoopbackOrigin(r *http.Request) error {
	hostOnly := extractHostOnly(r.Host)
	// Reject DNS-rebinding attempts where Host is not a loopback address or localhost.
	if !isLoopbackHost(hostOnly) {
		return errors.New("Studio accepts loopback requests only")
	}
	// Reject browser requests originating from a different scheme/host/port.
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		want := requestScheme(r) + "://" + r.Host
		if origin != want {
			return errors.New("Cross-origin Studio requests are forbidden")
		}
	}
	// Permit only same-origin, direct navigation ("none"), or missing Sec-Fetch-Site headers.
	site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	// Fused sends the browser back from its own site. The one-time state protects this page.
	if r.Method == http.MethodGet && r.URL.Path == fusedCallbackPath {
		return nil
	}
	if site != "" && site != "same-origin" && site != "none" {
		return errors.New("Cross-site Studio requests are forbidden")
	}
	return nil
}

// isAuthenticated accepts either the launch bearer token or a valid HMAC-signed session cookie.
func (s *Server) isAuthenticated(r *http.Request) bool {
	return s.hasValidBearer(r) || s.hasValidSessionCookie(r)
}

// hasValidBearer checks Authorization: Bearer <token> in constant time.
func (s *Server) hasValidBearer(r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(auth, "Bearer ") {
		return false
	}
	candidate := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.token)) == 1
}

// sessionCookieValue computes the deterministic HMAC-SHA256 value bound to this launch token.
func (s *Server) sessionCookieValue() string {
	mac := hmac.New(sha256.New, s.cookieKey)
	_, _ = mac.Write([]byte(s.token))
	return hex.EncodeToString(mac.Sum(nil))
}

// hasValidSessionCookie verifies the HttpOnly session cookie in constant time.
func (s *Server) hasValidSessionCookie(r *http.Request) bool {
	s.mu.Lock()
	name := s.cookieName
	s.mu.Unlock()
	cookie, err := r.Cookie(name)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(s.sessionCookieValue())) == 1
}

// setSessionCookie sets the HttpOnly SameSite=Strict cookie scoped to the Studio loopback origin.
func (s *Server) setSessionCookie(w http.ResponseWriter) {
	s.mu.Lock()
	name := s.cookieName
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    s.sessionCookieValue(),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

// requestScheme detects http vs https for exact Origin comparison.
func requestScheme(r *http.Request) string {
	if r.TLS != nil || strings.EqualFold(r.URL.Scheme, "https") {
		return "https"
	}
	return "http"
}

// extractHostOnly strips optional ports and IPv6 brackets from a host[:port] string.
func extractHostOnly(addr string) string {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(trimmed, "[]")
}

// isLoopbackHost reports whether host is localhost or a loopback IP address.
func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
