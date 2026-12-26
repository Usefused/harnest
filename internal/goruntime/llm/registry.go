// Package llm provides a pluggable model provider registry for custom and built-in Go providers.
package llm

import (
	"net/http"
	"sort"
	"strings"
	"sync"
)

// ProviderFactory constructs a streaming LLM Client from resolved model configuration and an HTTP client.
type ProviderFactory func(cfg ModelConfig, hc *http.Client) (Client, error)

var (
	providerRegistryMu sync.RWMutex
	providerRegistry   = make(map[string]ProviderFactory)
)

// RegisterModelProvider registers a named ProviderFactory for runtime resolution alongside ModelLifecycle.
func RegisterModelProvider(name string, factory ProviderFactory) {
	key := normalizeProviderName(name)
	// Ignore empty names or nil factories so invalid registrations cannot break lookup paths.
	if key == "" || factory == nil {
		return
	}
	providerRegistryMu.Lock()
	defer providerRegistryMu.Unlock()
	providerRegistry[key] = factory
}

// ResolveModelProvider looks up a registered ProviderFactory by case-insensitive provider name.
func ResolveModelProvider(name string) (ProviderFactory, bool) {
	key := normalizeProviderName(name)
	// Fast-reject blank names without acquiring the registry lock.
	if key == "" {
		return nil, false
	}
	providerRegistryMu.RLock()
	defer providerRegistryMu.RUnlock()
	factory, ok := providerRegistry[key]
	return factory, ok
}

// ListModelProviders returns a sorted list of all registered model provider names.
func ListModelProviders() []string {
	providerRegistryMu.RLock()
	defer providerRegistryMu.RUnlock()
	names := make([]string, 0, len(providerRegistry))
	for name := range providerRegistry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// unregisterModelProvider removes a provider name from the registry; intended for isolated unit tests.
func unregisterModelProvider(name string) {
	key := normalizeProviderName(name)
	// Skip lock acquisition when called with a blank name.
	if key == "" {
		return
	}
	providerRegistryMu.Lock()
	defer providerRegistryMu.Unlock()
	delete(providerRegistry, key)
}

// normalizeProviderName lowercases and trims provider identifiers for consistent registry matching.
func normalizeProviderName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
