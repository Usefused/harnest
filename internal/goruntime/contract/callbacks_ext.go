// File callbacks_ext.go defines additive unit callback companion interfaces without breaking HarnessCallbacks implementors.
package contract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// MaxUIEventBytes caps a single emitted UI event payload at 64 KiB to protect streaming transports.
const MaxUIEventBytes = 65536

// SessionStateCallbacks exposes writable public session state and server-private session state operations.
type SessionStateCallbacks interface {
	StateSet(ctx context.Context, sessionID, key string, value any) error
	StateUpdate(ctx context.Context, sessionID string, updates map[string]any) error
	StateDelete(ctx context.Context, sessionID, key string) error
	ServerStateGet(ctx context.Context, sessionID, key string) (any, bool, error)
	ServerStateSet(ctx context.Context, sessionID, key string, value any) error
	ServerStateDelete(ctx context.Context, sessionID, key string) error
	ServerStateSnapshot(ctx context.Context, sessionID string) (map[string]any, error)
}

// ClientToolCallbacks lets unit runtimes dispatch client-hosted tool invocations through the host.
type ClientToolCallbacks interface {
	ClientToolRequest(ctx context.Context, req ClientToolRequest) (ToolCallResult, error)
}

// AssetCallbacks exposes asset metadata inspection, deletion, and signed URL lookup beyond Get/Put.
type AssetCallbacks interface {
	AssetStat(ctx context.Context, assetID string) (*AssetRecord, error)
	AssetDelete(ctx context.Context, assetID string) error
	AssetURL(ctx context.Context, assetID string, ttlSeconds int) (string, error)
}

// MemoryCallbacks exposes long-term memory search and write operations to unit runtimes.
type MemoryCallbacks interface {
	MemorySearch(ctx context.Context, scope, prefix string, limit int) (map[string]any, error)
	MemoryStore(ctx context.Context, scope, key string, value any) error
}

// ResourceCallbacks exposes skill loading, MCP tool dispatch, and generic resource reads to unit runtimes.
type ResourceCallbacks interface {
	SkillLoad(ctx context.Context, id, version string) (SkillDocument, error)
	MCPCall(ctx context.Context, server, tool string, args map[string]any) (any, error)
	Resource(ctx context.Context, uri string) (any, error)
}

// SkillLearningCallbacks exposes skill-learning outcome recording and proposal hooks to unit runtimes.
type SkillLearningCallbacks interface {
	SkillRecordOutcome(ctx context.Context, successful bool) error
	SkillPropose(ctx context.Context, name, reason string) (bool, error)
}

// StepRunRequest asks for Harnest's version of a feature step, written as "feature.step".
type StepRunRequest struct {
	Step    string
	Builtin string
	With    map[string]any
	Input   any
}

// StepExecutor is a hook unit that can also do one step of a feature. It gets the step's input and returns its plain result.
type StepExecutor interface {
	ExecuteStep(ctx context.Context, call ToolCallRequest) (ToolCallResult, error)
}

// StepCallbacks lets lifecycle code that replaces a step still call the built-in one.
type StepCallbacks interface {
	StepRun(ctx context.Context, req StepRunRequest) (any, error)
}

// UICallbacks emits bounded UI events whose JSON representation must not exceed MaxUIEventBytes.
type UICallbacks interface {
	EmitUI(ctx context.Context, event map[string]any) error
}

// ExtendedUnitCallbacks bundles all additive companion callback interfaces for unit runtimes that opt in.
type ExtendedUnitCallbacks interface {
	SessionStateCallbacks
	ClientToolCallbacks
	AssetCallbacks
	MemoryCallbacks
	ResourceCallbacks
	UICallbacks
}

// ValidateUIEventSize verifies that event encodes cleanly to JSON within MaxUIEventBytes (64 KiB).
func ValidateUIEventSize(event map[string]any) error {
	encoded, err := json.Marshal(event)
	// Reject unserializable payloads before attempting to deliver them to stream sinks.
	if err != nil {
		return fmt.Errorf("encode ui event: %w", err)
	}
	// Enforce the 64 KiB ceiling to prevent oversized events from stalling SSE or websocket clients.
	if len(encoded) > MaxUIEventBytes {
		return fmt.Errorf("ui event exceeds %d bytes (got %d)", MaxUIEventBytes, len(encoded))
	}
	return nil
}

// UnimplementedExtendedCallbacks provides default unavailable responses for additive companion methods
// without duplicating EmitUI so it can be embedded alongside UnimplementedCallbacks unambiguously.
type UnimplementedExtendedCallbacks struct{}

// StateSet returns an unavailable error when writable session state is not wired.
func (UnimplementedExtendedCallbacks) StateSet(context.Context, string, string, any) error {
	return errors.New("writable session state unavailable")
}

// StateUpdate returns an unavailable error when writable session state is not wired.
func (UnimplementedExtendedCallbacks) StateUpdate(context.Context, string, map[string]any) error {
	return errors.New("writable session state unavailable")
}

// StateDelete returns an unavailable error when writable session state is not wired.
func (UnimplementedExtendedCallbacks) StateDelete(context.Context, string, string) error {
	return errors.New("writable session state unavailable")
}

// ServerStateGet returns an unavailable error when server state is not wired.
func (UnimplementedExtendedCallbacks) ServerStateGet(context.Context, string, string) (any, bool, error) {
	return nil, false, errors.New("server state unavailable")
}

// ServerStateSet returns an unavailable error when server state is not wired.
func (UnimplementedExtendedCallbacks) ServerStateSet(context.Context, string, string, any) error {
	return errors.New("server state unavailable")
}

// ServerStateDelete returns an unavailable error when server state is not wired.
func (UnimplementedExtendedCallbacks) ServerStateDelete(context.Context, string, string) error {
	return errors.New("server state unavailable")
}

// ServerStateSnapshot returns an unavailable error when server state is not wired.
func (UnimplementedExtendedCallbacks) ServerStateSnapshot(context.Context, string) (map[string]any, error) {
	return nil, errors.New("server state unavailable")
}

// ClientToolRequest returns an unavailable error when client tool dispatch is not wired.
func (UnimplementedExtendedCallbacks) ClientToolRequest(context.Context, ClientToolRequest) (ToolCallResult, error) {
	return ToolCallResult{}, errors.New("client tool callback unavailable")
}

// AssetStat returns an unavailable error when asset stat is not wired.
func (UnimplementedExtendedCallbacks) AssetStat(context.Context, string) (*AssetRecord, error) {
	return nil, errors.New("asset stat unavailable")
}

// AssetDelete returns an unavailable error when asset deletion is not wired.
func (UnimplementedExtendedCallbacks) AssetDelete(context.Context, string) error {
	return errors.New("asset delete unavailable")
}

// AssetURL returns an unavailable error when signed asset URLs are not wired.
func (UnimplementedExtendedCallbacks) AssetURL(context.Context, string, int) (string, error) {
	return "", errors.New("asset url unavailable")
}

// MemorySearch returns an unavailable error when memory search is not wired.
func (UnimplementedExtendedCallbacks) MemorySearch(context.Context, string, string, int) (map[string]any, error) {
	return nil, errors.New("memory search unavailable")
}

// MemoryStore returns an unavailable error when memory writes are not wired.
func (UnimplementedExtendedCallbacks) MemoryStore(context.Context, string, string, any) error {
	return errors.New("memory store unavailable")
}

// SkillLoad returns an unavailable error when skill loading is not wired.
func (UnimplementedExtendedCallbacks) SkillLoad(context.Context, string, string) (SkillDocument, error) {
	return SkillDocument{}, errors.New("skill load unavailable")
}

// MCPCall returns an unavailable error when MCP calls are not wired.
func (UnimplementedExtendedCallbacks) MCPCall(context.Context, string, string, map[string]any) (any, error) {
	return nil, errors.New("mcp call unavailable")
}

// Resource returns an unavailable error when resource reads are not wired.
func (UnimplementedExtendedCallbacks) Resource(context.Context, string) (any, error) {
	return nil, errors.New("resource callback unavailable")
}

// SkillRecordOutcome returns an unavailable error when skill learning outcome recording is not wired.
func (UnimplementedExtendedCallbacks) SkillRecordOutcome(context.Context, bool) error {
	return errors.New("skill record outcome unavailable")
}

// SkillPropose returns an unavailable error when skill proposal callbacks are not wired.
func (UnimplementedExtendedCallbacks) SkillPropose(context.Context, string, string) (bool, error) {
	return false, errors.New("skill propose unavailable")
}
