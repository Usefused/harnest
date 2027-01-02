// File observations_test.go verifies EvaluationRegistry resolution and fail-closed behavior.
package evals

import "testing"

// TestGapRegistryEntryValidation verifies identifier bounds for registry entries.
func TestGapRegistryEntryValidation(t *testing.T) {
	good := RegistryEntry{ServerID: "srv_1", ToolID: "tool.lookup", Labels: []string{"prod", "read:only"}, Revision: "rev-3"}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid entry rejected: %v", err)
	}
	bad := []RegistryEntry{
		{ServerID: "", ToolID: "t"},
		{ServerID: "s", ToolID: "bad tool"},
		{ServerID: "s", ToolID: "t", Revision: "rev 1"},
		{ServerID: "s", ToolID: "t", Labels: []string{"ok", ""}},
		{ServerID: "s", ToolID: "t", Labels: make([]string, 65)},
	}
	for i, entry := range bad {
		if err := entry.Validate(); err == nil {
			t.Fatalf("case %d: expected validation error for %+v", i, entry)
		}
	}
}

// gapGatewayRegistry resolves only calls bound to the "gateway" client.
func gapGatewayRegistry() EvaluationRegistry {
	return EvaluationRegistryFunc(func(call ToolObservation) *RegistryEntry {
		if call.Client != "gateway" {
			return nil
		}
		return &RegistryEntry{ServerID: "srv_1", ToolID: "tool.lookup", Labels: []string{"prod"}, Revision: "rev-1"}
	})
}

// assertPinnedObservation verifies resolved identity fields on a bound call.
func assertPinnedObservation(t *testing.T, call ToolObservation) {
	t.Helper()
	if call.ServerID != "srv_1" || call.ToolID != "tool.lookup" || call.RegistryRevision != "rev-1" {
		t.Fatalf("resolved call = %+v", call)
	}
	if len(call.Labels) != 1 || call.Labels[0] != "prod" {
		t.Fatalf("resolved Labels = %+v", call.Labels)
	}
}

// assertClearedObservation verifies an unresolved call carries no identity fields.
func assertClearedObservation(t *testing.T, call ToolObservation) {
	t.Helper()
	if call.ServerID != "" || call.ToolID != "" || call.RegistryRevision != "" || len(call.Labels) != 0 {
		t.Fatalf("unbound call must stay unresolved (and stale identity cleared): %+v", call)
	}
}

// TestGapResolveCallsPinsIdentity verifies resolution enriches bound calls and clears stale identity.
func TestGapResolveCallsPinsIdentity(t *testing.T) {
	calls := []ToolObservation{
		{ToolName: "lookup", Client: "gateway", ServerID: "stale-server", ToolID: "stale-tool", RegistryRevision: "old", Labels: []string{"old"}},
		{ToolName: "lookup", Client: "unmanaged"},
	}
	resolved := ResolveCalls(calls, gapGatewayRegistry())
	if len(resolved) != 2 {
		t.Fatalf("resolved count = %d", len(resolved))
	}
	assertPinnedObservation(t, resolved[0])
	assertClearedObservation(t, resolved[1])
	// Original slice must not be mutated.
	if calls[0].ServerID != "stale-server" {
		t.Fatalf("ResolveCalls mutated the input call")
	}
}

// TestGapResolveCallsFailsClosed verifies nil registries, panics, and invalid entries are ignored.
func TestGapResolveCallsFailsClosed(t *testing.T) {
	calls := []ToolObservation{{ToolName: "lookup", Client: "gateway"}}
	if got := ResolveCalls(calls, nil); len(got) != 1 || got[0].ServerID != "" {
		t.Fatalf("nil registry must not enrich: %+v", got)
	}
	panicking := EvaluationRegistryFunc(func(ToolObservation) *RegistryEntry { panic("catalog down") })
	if got := ResolveCalls(calls, panicking); len(got) != 1 || got[0].ServerID != "" {
		t.Fatalf("panicking registry must fail closed: %+v", got)
	}
	invalid := EvaluationRegistryFunc(func(ToolObservation) *RegistryEntry {
		return &RegistryEntry{ServerID: "bad server id", ToolID: "t"}
	})
	if got := ResolveCalls(calls, invalid); len(got) != 1 || got[0].ServerID != "" {
		t.Fatalf("invalid entry must be ignored: %+v", got)
	}
	if got := ResolveCalls(nil, nil); got != nil {
		t.Fatalf("empty calls should return nil, got %+v", got)
	}
}

// TestGapToolObservationFailed verifies the Failed accessor mirrors the error flag.
func TestGapToolObservationFailed(t *testing.T) {
	if (ToolObservation{}).Failed() {
		t.Fatalf("zero observation must not be failed")
	}
	if !(ToolObservation{Error: true}).Failed() {
		t.Fatalf("Error=true must report Failed")
	}
}
