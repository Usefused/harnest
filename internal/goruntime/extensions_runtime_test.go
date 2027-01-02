// Package goruntime verifies ExtensionManager topological ordering, lifecycle teardown, and capability checks for Harnest by Fused.
package goruntime

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// recordingExtension records Start/Stop ordering, startup contexts, and declared capabilities.
type recordingExtension struct {
	name     string
	caps     []string
	events   *[]string
	startCtx *contract.ExtensionStartContext
	startErr error
}

// Name returns the extension identifier.
func (e *recordingExtension) Name() string { return e.name }

// Capabilities returns a copy of the extension runtime's claimed capabilities.
func (e *recordingExtension) Capabilities() []string { return append([]string(nil), e.caps...) }

// HasCapability reports whether the extension runtime claims capability.
func (e *recordingExtension) HasCapability(capability string) bool {
	for _, c := range e.caps {
		if strings.EqualFold(c, capability) {
			return true
		}
	}
	return false
}

// Start records the startup event and captures startCtx, returning startErr when configured to fail.
func (e *recordingExtension) Start(_ context.Context, startCtx contract.ExtensionStartContext) error {
	if e.startErr != nil {
		return e.startErr
	}
	cp := startCtx
	e.startCtx = &cp
	*e.events = append(*e.events, "start:"+e.name)
	return nil
}

// Stop records the reverse-order shutdown event.
func (e *recordingExtension) Stop(context.Context) error {
	*e.events = append(*e.events, "stop:"+e.name)
	return nil
}

// newExtensionTestDoc builds a minimal valid Document carrying the provided extensions map.
func newExtensionTestDoc(exts map[string]agentir.ExtensionSpec) *agentir.Document {
	return &agentir.Document{
		APIVersion: agentir.APIVersion,
		Metadata:   agentir.Metadata{Name: "ext_test"},
		Entrypoint: agentir.Entrypoint{Kind: "agent", ID: "main"},
		Models:     map[string]agentir.ModelSpec{"m": {Provider: "openai", Model: "gpt-4o", APIStyle: "chat_completions"}},
		Agents:     map[string]agentir.AgentSpec{"main": {Name: "main", Model: "m"}},
		Extensions: exts,
		Runtime:    agentir.RuntimeSpec{Python: agentir.PythonRuntimeSpec{Packaging: "none"}},
	}
}

// TestExtensionManagerTopologicalOrderAndCapabilities verifies topo start, LIFO stop, StartContext, and capability gating.
func TestExtensionManagerTopologicalOrderAndCapabilities(t *testing.T) {
	var events []string
	baseExt := &recordingExtension{name: "base", caps: []string{"telemetry.exporter", "content.mcp"}, events: &events}
	midExt := &recordingExtension{name: "mid", caps: []string{"content.tools"}, events: &events}
	topExt := &recordingExtension{name: "top", caps: []string{}, events: &events}
	doc := newExtensionTestDoc(map[string]agentir.ExtensionSpec{
		"top":  {Name: "top", Version: "1.0.0", Path: "extensions/top", Requires: []string{"mid"}},
		"mid":  {Name: "mid", Version: "1.0.0", Path: "extensions/mid", Requires: []string{"base"}, Capabilities: []string{"content.tools"}},
		"base": {Name: "base", Version: "1.0.0", Path: "extensions/base", Capabilities: []string{"telemetry.exporter"}},
	})
	workDir := t.TempDir()
	rt, err := BuildFull(context.Background(), doc, workDir, BuildOptions{
		Extensions: map[string]contract.ExtensionRuntime{"base": baseExt, "mid": midExt, "top": topExt},
	})
	if err != nil {
		t.Fatalf("BuildFull failed: %v", err)
	}
	wantStart := []string{"start:base", "start:mid", "start:top"}
	if !reflect.DeepEqual(events, wantStart) {
		t.Fatalf("unexpected start order: got=%v want=%v", events, wantStart)
	}
	if baseExt.startCtx == nil || baseExt.startCtx.WorkDir != workDir || baseExt.startCtx.Name != "base" {
		t.Fatalf("unexpected startCtx for base: %+v", baseExt.startCtx)
	}
	if !rt.Extensions.HasCapability("base", "telemetry.exporter") {
		t.Fatalf("expected declared capability telemetry.exporter to be granted")
	}
	// Manifest capability enforcement must block undeclared capabilities even if the runtime claims them.
	if rt.Extensions.HasCapability("base", "content.mcp") {
		t.Fatalf("expected undeclared capability content.mcp to be denied")
	}
	if err := rt.Extensions.RequireCapability("base", "content.mcp"); err == nil {
		t.Fatalf("expected RequireCapability to fail for undeclared capability")
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	assertExtensionLifecycleEvents(t, events, []string{"start:base", "start:mid", "start:top", "stop:top", "stop:mid", "stop:base"})
}

// assertExtensionLifecycleEvents verifies recorded extension Start/Stop ordering matches want.
func assertExtensionLifecycleEvents(t *testing.T, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected lifecycle order: got=%v want=%v", got, want)
	}
}

// TestExtensionManagerCycleMissingAndRollback verifies cycle detection, missing deps, and startup rollback.
func TestExtensionManagerCycleMissingAndRollback(t *testing.T) {
	cycleDoc := newExtensionTestDoc(map[string]agentir.ExtensionSpec{
		"a": {Name: "a", Requires: []string{"b"}},
		"b": {Name: "b", Requires: []string{"a"}},
	})
	if _, err := Build(context.Background(), cycleDoc, t.TempDir(), BuildOptions{}); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("expected cyclic dependency error, got %v", err)
	}
	missingDoc := newExtensionTestDoc(map[string]agentir.ExtensionSpec{
		"a": {Name: "a", Requires: []string{"nope"}},
	})
	if _, err := Build(context.Background(), missingDoc, t.TempDir(), BuildOptions{}); err == nil || !strings.Contains(err.Error(), "unknown extension") {
		t.Fatalf("expected unknown extension error, got %v", err)
	}
	var events []string
	good := &recordingExtension{name: "alpha", events: &events}
	bad := &recordingExtension{name: "beta", events: &events, startErr: errors.New("boom")}
	rollDoc := newExtensionTestDoc(map[string]agentir.ExtensionSpec{
		"alpha": {Name: "alpha"},
		"beta":  {Name: "beta", Requires: []string{"alpha"}},
	})
	if _, err := Build(context.Background(), rollDoc, t.TempDir(), BuildOptions{
		Extensions: map[string]contract.ExtensionRuntime{"alpha": good, "beta": bad},
	}); err == nil {
		t.Fatalf("expected startup failure for beta")
	}
	if !reflect.DeepEqual(events, []string{"start:alpha", "stop:alpha"}) {
		t.Fatalf("expected alpha rollback stop, got %v", events)
	}
}
