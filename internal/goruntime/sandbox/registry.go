// File registry.go implements a multi-sandbox Registry enforcing explicit per-agent non-inheriting sandbox grants.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// ErrSandboxAccessDenied signals that an agent attempted to run a sandbox without an explicit grant.
var ErrSandboxAccessDenied = errors.New("sandbox access denied")

// ErrUnknownSandbox signals that the requested sandbox profile is not registered.
var ErrUnknownSandbox = errors.New("unknown sandbox profile")

// Registry maps named sandbox profiles to executors and enforces explicit per-agent non-inheriting grants.
type Registry struct {
	mu       sync.RWMutex
	profiles map[string]contract.SandboxExecutor
	grants   map[string]map[string]struct{}
}

// NewRegistry constructs an empty multi-sandbox Registry.
func NewRegistry() *Registry {
	return &Registry{
		profiles: make(map[string]contract.SandboxExecutor),
		grants:   make(map[string]map[string]struct{}),
	}
}

// RegisterProfile binds a named sandbox profile to an executor.
func (r *Registry) RegisterProfile(name string, exec contract.SandboxExecutor) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || exec == nil {
		return errors.New("sandbox profile requires non-empty name and executor")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.profiles[trimmed] = exec
	return nil
}

// GrantAgent explicitly grants agentName access to the listed sandbox profiles without inheriting parent grants.
func (r *Registry) GrantAgent(agentName string, sandboxNames []string) {
	trimmedAgent := strings.TrimSpace(agentName)
	if trimmedAgent == "" {
		return
	}
	set := make(map[string]struct{}, len(sandboxNames))
	for _, s := range sandboxNames {
		if name := strings.TrimSpace(s); name != "" {
			set[name] = struct{}{}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.grants[trimmedAgent] = set
}

// HasGrant reports whether agentName holds an explicit grant for sandboxName.
func (r *Registry) HasGrant(agentName, sandboxName string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	set, ok := r.grants[strings.TrimSpace(agentName)]
	if !ok {
		return false
	}
	_, granted := set[strings.TrimSpace(sandboxName)]
	return granted
}

// AllowedForAgent returns sorted sandbox profile names explicitly granted to agentName.
func (r *Registry) AllowedForAgent(agentName string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	set := r.grants[strings.TrimSpace(agentName)]
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// RunForAgent executes req inside the named sandbox only when agentName explicitly holds a grant for req.Name.
func (r *Registry) RunForAgent(ctx context.Context, agentName string, req contract.SandboxRunRequest) (contract.SandboxRunResult, error) {
	profile := strings.TrimSpace(req.Name)
	if profile == "" {
		return contract.SandboxRunResult{}, fmt.Errorf("%w: empty name", ErrUnknownSandbox)
	}
	// Never inherit grants from parent agents; enforce exact per-agent allowlist lookup.
	r.mu.RLock()
	exec, exists := r.profiles[profile]
	allowed := r.grants[strings.TrimSpace(agentName)]
	_, granted := allowed[profile]
	r.mu.RUnlock()
	if !granted {
		return contract.SandboxRunResult{}, fmt.Errorf("%w: agent %q may not invoke sandbox %q", ErrSandboxAccessDenied, agentName, profile)
	}
	if !exists {
		return contract.SandboxRunResult{}, fmt.Errorf("%w: %q", ErrUnknownSandbox, profile)
	}
	return exec.Run(ctx, req)
}
