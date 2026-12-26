// Package store constructs contract.SessionStore backends with fail-closed validation.
package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// Optional drivers register only in builds or host apps that import their package.
type sessionFactory func(context.Context, string) (contract.SessionStore, error)

var remoteStores = map[string]sessionFactory{}

// RegisterSessionBackend registers an opt-in SessionStore constructor for kind (such as "postgres" or "redis").
func RegisterSessionBackend(kind string, factory func(context.Context, string) (contract.SessionStore, error)) {
	normalized := strings.ToLower(strings.TrimSpace(kind))
	// Ignore blank names or nil constructors to keep lookup fail-closed.
	if normalized == "" || factory == nil {
		return
	}
	remoteStores[normalized] = factory
}

// NewSessionStore constructs the configured SessionStore backend and fails closed on missing DSNs or unknown kinds.
func NewSessionStore(ctx context.Context, spec *agentir.StorageBackendSpec) (contract.SessionStore, error) {
	// Default to MemoryStore when no storage backend is configured.
	if spec == nil {
		return NewMemoryStore(), nil
	}
	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
	switch kind {
	case "", "memory":
		return NewMemoryStore(), nil
	case "sqlite":
		if !features.SQLite {
			return nil, fmt.Errorf("SQLite driver not linked")
		}
		return NewSQLiteStore(resolveSQLitePath(spec, DefaultSQLitePath))
	default:
		if open, ok := remoteStores[kind]; ok {
			dsn, err := requireURLEnv(kind, spec.URLEnv)
			if err != nil {
				return nil, err
			}
			return open(ctx, dsn)
		}
		// Give actionable opt-in package guidance when postgres or redis is requested on the lean default CLI.
		return nil, unregisteredBackendError(kind, spec.Kind)
	}
}

// unregisteredBackendError formats an actionable opt-in package hint for postgres/redis or an unsupported-kind error.
func unregisteredBackendError(kind, raw string) error {
	if kind == "postgres" || kind == "postgresql" {
		return fmt.Errorf("storage backend %q is not bundled in the default CLI (use sdk/go/stores/postgres or rebuild with -tags harnest_postgres)", raw)
	}
	if kind == "redis" {
		return fmt.Errorf("storage backend %q is not bundled in the default CLI (use sdk/go/stores/redis or rebuild with -tags harnest_redis)", raw)
	}
	return fmt.Errorf("unsupported storage backend kind %q", raw)
}

// requireURLEnv resolves a mandatory DSN env var and returns a descriptive error when unset or blank.
func requireURLEnv(kind string, urlEnv *string) (string, error) {
	// Reject specs that omit urlEnv entirely for remote backends.
	if urlEnv == nil || strings.TrimSpace(*urlEnv) == "" {
		return "", fmt.Errorf("storage backend %q requires urlEnv to be configured", kind)
	}
	envName := strings.TrimSpace(*urlEnv)
	dsn := strings.TrimSpace(os.Getenv(envName))
	// Fail closed rather than degrading durable storage silently to in-memory.
	if dsn == "" {
		return "", fmt.Errorf("storage backend %q requires non-empty env var %s", kind, envName)
	}
	return dsn, nil
}

// resolveSQLitePath picks spec.Path, then the value of spec.URLEnv, falling back to fallbackPath.
func resolveSQLitePath(spec *agentir.StorageBackendSpec, fallbackPath string) string {
	// Prefer an explicit filesystem path when declared in IR.
	if spec.Path != nil && strings.TrimSpace(*spec.Path) != "" {
		return strings.TrimSpace(*spec.Path)
	}
	// Accept URLEnv for SQLite paths or :memory: URIs when Path is omitted.
	if dsn := resolveURLEnv(spec.URLEnv); dsn != "" {
		return dsn
	}
	return fallbackPath
}

// resolveURLEnv looks up the connection DSN named by an optional IR env variable reference.
func resolveURLEnv(urlEnv *string) string {
	// Return empty string when no env var reference was declared.
	if urlEnv == nil || strings.TrimSpace(*urlEnv) == "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv(strings.TrimSpace(*urlEnv)))
}

// PathIn returns a SQLite path. Relative files start at dir, and in-memory databases and URIs stay as they are.
func PathIn(dir string, spec *agentir.StorageBackendSpec, fallback string) string {
	path := resolveSQLitePath(spec, fallback)
	if path == ":memory:" || strings.HasPrefix(path, "file:") || filepath.IsAbs(path) || strings.TrimSpace(dir) == "" {
		return path
	}
	return filepath.Join(dir, path)
}

// PlaceStorage returns the settings with every relative file and folder below dir. Without it they would start at the
// folder that the command happened to run in. An empty dir changes nothing.
func PlaceStorage(storage agentir.StorageRuntimeSpec, dir string) agentir.StorageRuntimeSpec {
	if strings.TrimSpace(dir) == "" {
		return storage
	}
	for spec, fallback := range map[**agentir.StorageBackendSpec]string{
		&storage.Sessions: DefaultSQLitePath, &storage.Memory: DefaultMemorySQLitePath,
		&storage.Durability: DefaultDurabilitySQLitePath, &storage.Feedback: DefaultFeedbackSQLitePath,
		&storage.Evals: DefaultEvalsSQLitePath, &storage.Skills: DefaultSkillsSQLitePath,
		&storage.Assets: DefaultAssetsPath,
	} {
		*spec = placeBackend(*spec, dir, fallback)
	}
	custom := make(map[string]agentir.StorageBackendSpec, len(storage.Custom))
	for name, spec := range storage.Custom {
		custom[name] = *placeBackend(&spec, dir, filepath.Join(".harnest", "custom_"+name+".db"))
	}
	storage.Custom = custom
	return storage
}

// placeBackend returns a copy of a file-backed setting with its full path. Other kinds stay as they are.
func placeBackend(spec *agentir.StorageBackendSpec, dir, fallback string) *agentir.StorageBackendSpec {
	if spec == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(spec.Kind)) {
	case "sqlite", "filesystem", "fs":
	default:
		return spec
	}
	placed, path := *spec, PathIn(dir, spec, fallback)
	placed.Path = &path
	return &placed
}

// RequiredURL reads a database address from its environment variable.
func RequiredURL(kind string, urlEnv *string) (string, error) {
	return requireURLEnv(kind, urlEnv)
}
