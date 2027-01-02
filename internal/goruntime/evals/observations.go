// File observations.go implements the worker-local evaluation registry that resolves
// authoritative MCP identities for observed tool calls, mirroring Python's
// EvaluationRegistry / RegistryEntry / resolve_calls contract.
package evals

import (
	"fmt"
	"regexp"
	"strings"
)

// observationIdentifierPattern bounds registry identifiers to the portable charset.
var observationIdentifierPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:~-]{0,255}$`)

// maxRegistryLabels caps how many labels one registry entry may publish.
const maxRegistryLabels = 64

// RegistryEntry is an authoritative catalog match for one observed MCP execution.
type RegistryEntry struct {
	ServerID string   `json:"server_id"`
	ToolID   string   `json:"tool_id"`
	Labels   []string `json:"labels,omitempty"`
	Revision string   `json:"revision,omitempty"`
}

// Validate enforces bounded identifiers on server, tool, revision, and labels.
func (e RegistryEntry) Validate() error {
	if err := validateObservationIdentifier(e.ServerID, "server_id"); err != nil {
		return err
	}
	if err := validateObservationIdentifier(e.ToolID, "tool_id"); err != nil {
		return err
	}
	if e.Revision != "" {
		if err := validateObservationIdentifier(e.Revision, "revision"); err != nil {
			return err
		}
	}
	if len(e.Labels) > maxRegistryLabels {
		return fmt.Errorf("registry labels must be at most %d identifiers", maxRegistryLabels)
	}
	for _, label := range e.Labels {
		if err := validateObservationIdentifier(label, "label"); err != nil {
			return err
		}
	}
	return nil
}

// validateObservationIdentifier checks one identifier against the portable pattern.
func validateObservationIdentifier(value, field string) error {
	if !observationIdentifierPattern.MatchString(value) {
		return fmt.Errorf("invalid registry %s", field)
	}
	return nil
}

// Failed reports whether the observation recorded an error (including recovered ones).
func (o ToolObservation) Failed() bool { return o.Error }

// EvaluationRegistry resolves against a worker-local catalog, returning nil for uncertain identity.
type EvaluationRegistry interface {
	Resolve(call ToolObservation) *RegistryEntry
}

// EvaluationRegistryFunc adapts a function into an EvaluationRegistry.
type EvaluationRegistryFunc func(call ToolObservation) *RegistryEntry

// Resolve delegates to the wrapped function.
func (f EvaluationRegistryFunc) Resolve(call ToolObservation) *RegistryEntry { return f(call) }

// ResolveCalls resolves each observation once in the worker and pins the policy's
// identities through capture. Any previously resolved identity is cleared first so
// one policy's catalog result never leaks into another policy's view.
//
// Resolution fails closed: a nil registry, a call without a client binding, a
// panicking resolver, and a malformed entry all leave the call unenriched.
func ResolveCalls(calls []ToolObservation, registry EvaluationRegistry) []ToolObservation {
	if len(calls) == 0 {
		return nil
	}
	resolved := make([]ToolObservation, 0, len(calls))
	for _, original := range calls {
		call := original
		// Strip inherited resolution so this policy resolves from its own catalog.
		call.ServerID = ""
		call.ToolID = ""
		call.RegistryRevision = ""
		call.Labels = nil
		if entry := resolveObservation(registry, call); entry != nil {
			call.ServerID = entry.ServerID
			call.ToolID = entry.ToolID
			call.RegistryRevision = entry.Revision
			call.Labels = append([]string(nil), entry.Labels...)
		}
		resolved = append(resolved, call)
	}
	return resolved
}

// resolveObservation calls registry.Resolve fail-closed, recovering panics and rejecting invalid entries.
func resolveObservation(registry EvaluationRegistry, call ToolObservation) (entry *RegistryEntry) {
	if registry == nil || strings.TrimSpace(call.Client) == "" {
		return nil
	}
	defer func() {
		// A misbehaving catalog must never fail an evaluation capture.
		if recover() != nil {
			entry = nil
		}
	}()
	candidate := registry.Resolve(call)
	if candidate == nil || candidate.Validate() != nil {
		return nil
	}
	return candidate
}
