// Package store provides a registry for named custom storage backends invoked via Call(storeName, method, args).
package store

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// CustomStoreHandler executes a named method against a registered custom store.
type CustomStoreHandler func(ctx context.Context, method string, args map[string]any) (any, error)

// CustomStoreRegistry dispatches dynamic store operations across named registered backends.
type CustomStoreRegistry struct {
	mu     sync.RWMutex
	stores map[string]CustomStoreHandler
}

// NewCustomStoreRegistry initializes an empty custom store registry.
func NewCustomStoreRegistry() *CustomStoreRegistry {
	return &CustomStoreRegistry{
		stores: make(map[string]CustomStoreHandler),
	}
}

// Register binds handler under storeName, rejecting blank names or nil handlers.
func (r *CustomStoreRegistry) Register(storeName string, handler CustomStoreHandler) error {
	name := strings.TrimSpace(storeName)
	// Reject blank names to keep routing unambiguous.
	if name == "" {
		return fmt.Errorf("custom store name must be non-empty")
	}
	// Reject nil handlers so Call never panics on invocation.
	if handler == nil {
		return fmt.Errorf("custom store %q handler must be non-nil", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stores[name] = handler
	return nil
}

// RegisterMemoryStore exposes a contract.MemoryStore through standard get/put/search/delete methods.
func (r *CustomStoreRegistry) RegisterMemoryStore(storeName string, ms contract.MemoryStore) error {
	// Reject nil MemoryStore implementations before wrapping.
	if ms == nil {
		return fmt.Errorf("custom memory store %q must be non-nil", storeName)
	}
	return r.Register(storeName, func(ctx context.Context, method string, args map[string]any) (any, error) {
		return dispatchMemoryStoreMethod(ctx, ms, method, args)
	})
}

// RegisterCustomStore registers an application-defined contract.CustomStore provider under storeName.
func (r *CustomStoreRegistry) RegisterCustomStore(storeName string, cs contract.CustomStore) error {
	// Reject nil CustomStore providers so Call never panics at runtime.
	if cs == nil {
		return fmt.Errorf("custom store %q must be non-nil", storeName)
	}
	return r.Register(storeName, cs.Call)
}

// dispatchMemoryStoreMethod adapts dynamic custom-store calls onto contract.MemoryStore operations.
func dispatchMemoryStoreMethod(ctx context.Context, ms contract.MemoryStore, method string, args map[string]any) (any, error) {
	scope := stringArg(args, "scope")
	key := stringArg(args, "key")
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "put":
		return map[string]any{"ok": true}, ms.Put(ctx, scope, key, args["value"])
	case "get":
		val, ok, err := ms.Get(ctx, scope, key)
		return map[string]any{"value": val, "found": ok}, err
	case "search":
		return ms.Search(ctx, scope, stringArg(args, "prefix"), intArg(args, "limit"))
	case "delete":
		return map[string]any{"ok": true}, ms.Delete(ctx, scope, key)
	default:
		return nil, fmt.Errorf("unsupported custom memory store method %q", method)
	}
}

// Has reports whether a store with storeName is registered.
func (r *CustomStoreRegistry) Has(storeName string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.stores[strings.TrimSpace(storeName)]
	return ok
}

// List returns the sorted names of all registered custom stores.
func (r *CustomStoreRegistry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.stores))
	for name := range r.stores {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Call invokes method on the named registered custom store with args.
func (r *CustomStoreRegistry) Call(ctx context.Context, storeName, method string, args map[string]any) (any, error) {
	name := strings.TrimSpace(storeName)
	op := strings.TrimSpace(method)
	// Reject empty store or method names before lookup.
	if name == "" || op == "" {
		return nil, fmt.Errorf("custom store name and method must be non-empty")
	}
	r.mu.RLock()
	handler, ok := r.stores[name]
	r.mu.RUnlock()
	// Fail explicitly when calling an unregistered store.
	if !ok {
		return nil, fmt.Errorf("custom store %q not registered", name)
	}
	return handler(ctx, op, args)
}

// stringArg extracts a string argument or returns an empty string if absent or mismatched.
func stringArg(args map[string]any, key string) string {
	// Guard against nil argument maps.
	if args == nil {
		return ""
	}
	s, _ := args[key].(string)
	return s
}

// intArg extracts an integer argument from common numeric JSON types.
func intArg(args map[string]any, key string) int {
	// Guard against nil argument maps.
	if args == nil {
		return 0
	}
	switch v := args[key].(type) {
	case int:
		return v
	case float64:
		return int(v)
	case int64:
		return int(v)
	default:
		return 0
	}
}
