// Package mcp resolves and opens built-in in-memory or local SQLite MCP OAuth 2.1 token and PKCE flow stores.
package mcp

import (
	"context"
	"fmt"
	"strings"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/store"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// OAuthStoreFor selects the declared storage.MCPOAuth backend or inherits SQLite/memory from storage.Sessions.
func OAuthStoreFor(storage agentir.StorageRuntimeSpec) (spec *agentir.StorageBackendSpec, shared bool) {
	// Prefer a dedicated spec.storage.mcpOAuth backend whenever explicitly configured.
	if storage.MCPOAuth != nil {
		return storage.MCPOAuth, false
	}
	// Inherit storage.sessions only when it uses a built-in backend (memory or sqlite); remote DBs attach via lifecycle.mcpOAuthStore.
	if storage.Sessions != nil {
		kind := strings.ToLower(strings.TrimSpace(storage.Sessions.Kind))
		if kind == "" || kind == "memory" || kind == "sqlite" {
			return storage.Sessions, true
		}
	}
	return nil, true
}

// OpenOAuthTokenStore opens the built-in memory or local SQLite MCP OAuth store, resolving relative paths under dir.
func OpenOAuthTokenStore(ctx context.Context, storage agentir.StorageRuntimeSpec, dir string) (MCPOAuthTokenStore, error) {
	spec, shared := OAuthStoreFor(storage)
	// Default to zero-config in-memory storage when neither mcpOAuth nor SQLite sessions storage is configured.
	if spec == nil {
		return NewMemoryOAuthTokenStore(), nil
	}
	switch strings.ToLower(strings.TrimSpace(spec.Kind)) {
	case "", "memory":
		return NewMemoryOAuthTokenStore(), nil
	case "sqlite":
		// Fail closed when SQLite was excluded from a slim executable build.
		if !features.SQLite {
			return nil, fmt.Errorf("SQLite driver not linked for MCP OAuth storage")
		}
		fallback := store.DefaultMCPOAuthSQLitePath
		// Share the sessions SQLite file when storage.mcpOAuth inherited storage.sessions.
		if shared {
			fallback = store.DefaultSQLitePath
		}
		return NewSQLiteOAuthTokenStore(ctx, store.PathIn(dir, spec, fallback))
	default:
		return nil, fmt.Errorf("unsupported MCP OAuth storage backend %q; use memory or sqlite in config.yaml, or register a custom DB via lifecycle.mcpOAuthStore", spec.Kind)
	}
}
