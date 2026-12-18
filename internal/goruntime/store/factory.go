// Package store implements contract.SessionStore backends for memory, PostgreSQL, and Redis.
package store

import (
	"context"
	"os"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// NewSessionStore constructs the configured SessionStore backend, falling back safely to MemoryStore.
func NewSessionStore(ctx context.Context, spec *agentir.StorageBackendSpec) (contract.SessionStore, error) {
	// Default to MemoryStore when no storage backend is configured.
	if spec == nil {
		return NewMemoryStore(), nil
	}
	dsn := resolveURLEnv(spec.URLEnv)
	switch strings.ToLower(strings.TrimSpace(spec.Kind)) {
	case "", "memory":
		return NewMemoryStore(), nil
	case "postgres", "postgresql":
		// Fall back safely to MemoryStore when connection env var is unset or empty.
		if dsn == "" {
			return NewMemoryStore(), nil
		}
		return NewPostgresStore(ctx, PostgresConfig{DSN: dsn, CreateSchema: true})
	case "redis":
		// Fall back safely to MemoryStore when connection env var is unset or empty.
		if dsn == "" {
			return NewMemoryStore(), nil
		}
		return NewRedisStore(dsn, "harnest")
	default:
		// Unknown storage kinds degrade safely to in-memory storage instead of breaking local startup.
		return NewMemoryStore(), nil
	}
}

// resolveURLEnv looks up the connection DSN named by an optional IR env variable reference.
func resolveURLEnv(urlEnv *string) string {
	// Return empty string when no env var reference was declared.
	if urlEnv == nil || strings.TrimSpace(*urlEnv) == "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv(*urlEnv))
}
