// Package security provides secret handle resolution, outbound URL/filesystem permission checks, and principal authorization helpers.
package security

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// SecretBackend resolves opaque secret reference handles from an external or environment backing store.
type SecretBackend interface {
	Resolve(secretRef string) (string, bool)
}

// EnvSecretBackend resolves secretRef handles from process environment variables.
type EnvSecretBackend struct{}

// Resolve looks up secretRef directly in the current environment.
func (EnvSecretBackend) Resolve(secretRef string) (string, bool) {
	val, ok := os.LookupEnv(strings.TrimSpace(secretRef))
	return val, ok && val != ""
}

// SecretResolver resolves declared agentir.SecretBindingSpec entries via a pluggable SecretBackend.
type SecretResolver struct {
	backend  SecretBackend
	bindings map[string]string
}

// NewSecretResolver creates a resolver over bindings using backend (defaulting to EnvSecretBackend).
func NewSecretResolver(bindings []agentir.SecretBindingSpec, backend SecretBackend) *SecretResolver {
	if backend == nil {
		backend = EnvSecretBackend{}
	}
	m := make(map[string]string, len(bindings))
	for _, b := range bindings {
		if strings.TrimSpace(b.EnvironmentVariable) != "" && strings.TrimSpace(b.SecretRef) != "" {
			m[b.EnvironmentVariable] = b.SecretRef
		}
	}
	return &SecretResolver{backend: backend, bindings: m}
}

// ResolveEnv resolves the secret bound to envVarName, falling back to checking envVarName directly if unbound.
func (r *SecretResolver) ResolveEnv(envVarName string) (string, error) {
	ref, bound := r.bindings[envVarName]
	if !bound {
		return "", fmt.Errorf("secret binding for %q not declared", envVarName)
	}
	val, ok := r.backend.Resolve(ref)
	if !ok {
		return "", fmt.Errorf("secret reference %q for %q could not be resolved", ref, envVarName)
	}
	return val, nil
}

// ResolveAll resolves every declared SecretBindingSpec into an env-var map, failing closed on missing secrets.
func (r *SecretResolver) ResolveAll() (map[string]string, error) {
	out := make(map[string]string, len(r.bindings))
	for envName := range r.bindings {
		val, err := r.ResolveEnv(envName)
		if err != nil {
			return nil, err
		}
		out[envName] = val
	}
	return out, nil
}

// PermissionPolicy enforces network outbound allowlists and symlink-safe filesystem containment.
type PermissionPolicy struct {
	outbound []string
	readOnly []string
	readWrit []string
}

// NewPermissionPolicy compiles an agentir.PermissionsSpec into a reusable runtime policy checker.
func NewPermissionPolicy(spec *agentir.PermissionsSpec) (*PermissionPolicy, error) {
	if spec == nil {
		return &PermissionPolicy{}, nil
	}
	ro, err := canonicalizeRoots(spec.FilesystemReadOnly)
	if err != nil {
		return nil, err
	}
	rw, err := canonicalizeRoots(spec.FilesystemReadWrite)
	if err != nil {
		return nil, err
	}
	outbound := make([]string, 0, len(spec.NetworkOutbound))
	for _, entry := range spec.NetworkOutbound {
		trimmed := strings.ToLower(strings.TrimSpace(entry))
		if trimmed != "" {
			outbound = append(outbound, trimmed)
		}
	}
	return &PermissionPolicy{outbound: outbound, readOnly: ro, readWrit: rw}, nil
}

// AllowURL reports whether an outbound HTTP/HTTPS/WS URL matches the configured host or host:port allowlist.
func (p *PermissionPolicy) AllowURL(rawURL string) error {
	// Deny by default when no allowlist entries are configured.
	if len(p.outbound) == 0 {
		return fmt.Errorf("outbound network access denied: allowlist is empty")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("invalid outbound url %q", rawURL)
	}
	host := strings.ToLower(u.Hostname())
	hostPort := strings.ToLower(u.Host)
	for _, pattern := range p.outbound {
		if matchesHostPattern(pattern, host, hostPort) {
			return nil
		}
	}
	return fmt.Errorf("outbound host %q not permitted by policy", hostPort)
}

// matchesHostPattern matches exact host, host:port, or wildcard subdomain "*.example.com".
func matchesHostPattern(pattern, host, hostPort string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:]
		// Match subdomains only (not the bare apex domain) against either host or host:port.
		if strings.Contains(suffix, ":") {
			return strings.HasSuffix(hostPort, suffix) && len(hostPort) > len(suffix)
		}
		return strings.HasSuffix(host, suffix) && len(host) > len(suffix)
	}
	if strings.Contains(pattern, ":") {
		return hostPort == pattern
	}
	return host == pattern
}

// AllowRead verifies path resolves strictly within either read-only or read-write allowed roots.
func (p *PermissionPolicy) AllowRead(target string) error {
	allowed := append(append([]string{}, p.readOnly...), p.readWrit...)
	return checkPathContained(target, allowed, "read")
}

// AllowWrite verifies path resolves strictly within read-write allowed roots.
func (p *PermissionPolicy) AllowWrite(target string) error {
	return checkPathContained(target, p.readWrit, "write")
}

// checkPathContained canonicalizes target (resolving symlinks) and checks containment against roots.
func checkPathContained(target string, roots []string, op string) error {
	if len(roots) == 0 {
		return fmt.Errorf("filesystem %s denied: no allowed roots configured", op)
	}
	resolved, err := resolveCanonicalPath(target)
	if err != nil {
		return fmt.Errorf("resolve %s path %q: %w", op, target, err)
	}
	for _, root := range roots {
		if resolved == root || strings.HasPrefix(resolved, root+string(os.PathSeparator)) {
			return nil
		}
	}
	return fmt.Errorf("filesystem %s denied for %q", op, target)
}

// canonicalizeRoots resolves each declared root directory into its symlink-free absolute path.
func canonicalizeRoots(roots []string) ([]string, error) {
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		trimmed := strings.TrimSpace(root)
		if trimmed == "" {
			continue
		}
		resolved, err := resolveCanonicalPath(trimmed)
		if err != nil {
			return nil, fmt.Errorf("canonicalize root %q: %w", trimmed, err)
		}
		out = append(out, resolved)
	}
	return out, nil
}

// resolveCanonicalPath resolves existing and dangling symlinks even when trailing path segments do not exist.
func resolveCanonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return resolveCanonicalWithHops(filepath.Clean(abs), 0)
}

// resolveCanonicalWithHops resolves symlinks recursively with a hop ceiling to stop symlink loops.
func resolveCanonicalWithHops(cur string, depth int) (string, error) {
	const maxSymlinkHops = 40
	// Abort if a symlink cycle exceeds the standard OS resolution limit.
	if depth > maxSymlinkHops {
		return "", fmt.Errorf("too many symlink levels resolving %q", cur)
	}
	var suffix []string
	for {
		resolved, nextTarget, done, err := stepCanonicalPath(cur, suffix)
		if err != nil {
			return "", err
		}
		if done {
			return resolved, nil
		}
		if nextTarget != "" {
			// Follow dangling symlinks so writes through them cannot escape allowed roots.
			return resolveCanonicalWithHops(nextTarget, depth+1)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return joinReversedSuffix(cur, suffix), nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

// stepCanonicalPath inspects cur for direct resolution, symlink target redirection, or ancestor ascent.
func stepCanonicalPath(cur string, suffix []string) (resolved, nextTarget string, done bool, err error) {
	realPath, evalErr := filepath.EvalSymlinks(cur)
	if evalErr == nil {
		return joinReversedSuffix(realPath, suffix), "", true, nil
	}
	if !os.IsNotExist(evalErr) {
		return "", "", false, evalErr
	}
	// EvalSymlinks returns ErrNotExist for dangling symlinks; inspect Lstat to follow the link target.
	info, lstatErr := os.Lstat(cur)
	if lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
		target, readErr := os.Readlink(cur)
		if readErr != nil {
			return "", "", false, readErr
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(cur), target)
		}
		return "", joinReversedSuffix(target, suffix), false, nil
	}
	return "", "", false, nil
}

// joinReversedSuffix appends non-existent child segments recorded during ancestor traversal.
func joinReversedSuffix(base string, suffix []string) string {
	out := base
	for i := len(suffix) - 1; i >= 0; i-- {
		out = filepath.Join(out, suffix[i])
	}
	return filepath.Clean(out)
}

// PrincipalHasPermissions reports whether principal satisfies every required permission claim.
func PrincipalHasPermissions(principal contract.Principal, required []string) bool {
	if len(required) == 0 {
		return true
	}
	granted := extractPrincipalPermissions(principal)
	for _, need := range required {
		if !granted[strings.TrimSpace(need)] {
			return false
		}
	}
	return true
}

// extractPrincipalPermissions collects permission/scope strings from Principal.Claims.
func extractPrincipalPermissions(p contract.Principal) map[string]bool {
	out := make(map[string]bool)
	if p.Claims == nil {
		return out
	}
	for _, key := range []string{"permissions", "scopes", "scope"} {
		addPermissionClaimValues(out, p.Claims[key])
	}
	return out
}

// addPermissionClaimValues normalizes string, []string, and []any claims into the granted set.
func addPermissionClaimValues(out map[string]bool, raw any) {
	switch v := raw.(type) {
	case string:
		for _, tok := range strings.Fields(v) {
			out[tok] = true
		}
	case []string:
		for _, tok := range v {
			out[strings.TrimSpace(tok)] = true
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				out[strings.TrimSpace(s)] = true
			}
		}
	}
}
