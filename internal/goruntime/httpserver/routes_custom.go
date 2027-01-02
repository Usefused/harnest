// Package httpserver mounts application-defined CustomRoute handlers with reserved-path guards, auth, and AgentInvoker binding.
package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// reservedCustomRoutePrefixes enumerates core runtime path prefixes that custom routes cannot shadow.
var reservedCustomRoutePrefixes = []string{
	"/healthz",
	"/agent",
	"/responses",
	"/sessions",
	"/approvals",
	"/client-tools",
	"/live",
	"/agui",
	"/openapi.",
	"/docs",
	"/redoc",
	"/a2a",
	"/feedback",
	"/evaluations",
	"/mcp",
	"/_harnest",
	"/.well-known",
}

// allowedInternalHarnestPrefixes lists internal runtime packages (devstudio, connectors) mounted via CustomRoutes.
var allowedInternalHarnestPrefixes = []string{
	"/_harnest/authoring",
	"/_harnest/studio",
	"/_harnest/mcp",
	"/_harnest/connectors",
	"/_harnest/work/dynamic-crons",
	"/_harnest/skills/learning",
}

// AgentInvokerFromContext returns the AgentInvokerFunc bound to a custom route request context, if present.
func AgentInvokerFromContext(ctx context.Context) AgentInvokerFunc {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(agentInvokerCtxKey).(AgentInvokerFunc)
	return fn
}

// mountCustomRoutes validates and registers application-defined CustomRoute handlers on the server mux.
func (s *Server) mountCustomRoutes() error {
	for _, cr := range s.customRoutes {
		pattern := strings.TrimSpace(cr.Pattern)
		// Skip empty patterns or nil handlers so misconfigured slices cannot panic ServeMux.
		if pattern == "" || cr.Handler == nil {
			continue
		}
		pathPart := extractRoutePath(pattern)
		// Reject custom routes colliding with reserved runtime endpoints before serving traffic.
		if isReservedCustomRoutePath(pathPart) {
			return fmt.Errorf("custom route %q collides with reserved runtime path %q", pattern, pathPart)
		}
		s.mux.Handle(pattern, s.wrapCustomRoute(pathPart, cr.Handler))
	}
	return nil
}

// wrapCustomRoute binds AgentInvoker and (for user custom routes) enforces authentication and agent_principal hooks.
func (s *Server) wrapCustomRoute(pathPart string, next http.Handler) http.Handler {
	internal := hasPathPrefix(pathPart, allowedInternalHarnestPrefixes)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		// Enforce caller auth and agent_principal hook binding on non-internal custom routes.
		if !internal {
			principal, ap, ok := s.authenticateWithAgentPrincipal(w, r)
			if !ok {
				return
			}
			ctx = context.WithValue(ctx, authPrincipalCtxKey, principal)
			if ap != nil {
				ctx = context.WithValue(ctx, agentPrincipalCtxKey, ap)
				ctx = contract.WithAgentPrincipal(ctx, ap)
			}
		}
		if s.agentInvoker != nil {
			ctx = context.WithValue(ctx, agentInvokerCtxKey, s.agentInvoker)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// extractRoutePath extracts the URL path component from a Go ServeMux pattern such as "GET /foo/bar".
func extractRoutePath(pattern string) string {
	fields := strings.Fields(pattern)
	// Method-qualified patterns place the path in the second token.
	if len(fields) >= 2 {
		return fields[1]
	}
	return fields[0]
}

// isReservedCustomRoutePath reports whether pathPart shadows a core runtime route outside internal extension prefixes.
func isReservedCustomRoutePath(pathPart string) bool {
	if hasPathPrefix(pathPart, allowedInternalHarnestPrefixes) {
		return false
	}
	return hasPathPrefix(pathPart, reservedCustomRoutePrefixes)
}

// hasPathPrefix reports whether pathPart equals or falls underneath any prefix on a slash (or dot-stem) boundary.
func hasPathPrefix(pathPart string, prefixes []string) bool {
	clean := strings.TrimSpace(pathPart)
	for _, prefix := range prefixes {
		// Dot-terminated prefixes like "/openapi." reserve sibling files such as "/openapi.json" and "/openapi.yaml".
		if strings.HasSuffix(prefix, ".") && strings.HasPrefix(clean, prefix) {
			return true
		}
		// Match exact path or slash-delimited subtree so "/agentic" does not collide with "/agent".
		if clean == prefix || strings.HasPrefix(clean, prefix+"/") {
			return true
		}
	}
	return false
}
