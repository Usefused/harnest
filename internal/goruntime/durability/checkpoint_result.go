// File checkpoint_result.go implements the reserved final-result checkpoint used to
// persist a bounded DurableRunResult beside a completed run, matching Python's
// put_durable_run_result / get_durable_run_result contract.
package durability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	// DurableRunResultNamespace is the reserved checkpoint namespace for invocation results.
	DurableRunResultNamespace = "harnest.invocation-result"
	// DurableRunResultCheckpointID is the reserved checkpoint id for invocation results.
	DurableRunResultCheckpointID = "final"
	// MaxDurableRunResultBytes caps one encoded durable result document at 4 MiB.
	MaxDurableRunResultBytes = 4 * 1024 * 1024
)

// EncodeDurableRunResult serializes a DurableRunResult deterministically and enforces the byte cap.
func EncodeDurableRunResult(result DurableRunResult) ([]byte, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("encode durable run result: %w", err)
	}
	if len(raw) > MaxDurableRunResultBytes {
		return nil, fmt.Errorf("durable run result exceeds %d encoded bytes", MaxDurableRunResultBytes)
	}
	return raw, nil
}

// DecodeDurableRunResult rejects oversized, malformed, or non-object result documents.
func DecodeDurableRunResult(payload []byte) (*DurableRunResult, error) {
	if len(payload) > MaxDurableRunResultBytes {
		return nil, fmt.Errorf("durable run result exceeds %d encoded bytes", MaxDurableRunResultBytes)
	}
	var probe map[string]any
	if err := json.Unmarshal(payload, &probe); err != nil {
		return nil, errors.New("durable run result checkpoint is not valid JSON")
	}
	if probe == nil {
		return nil, errors.New("durable run result checkpoint must contain an object")
	}
	var result DurableRunResult
	if err := json.Unmarshal(payload, &result); err != nil {
		return nil, fmt.Errorf("decode durable run result: %w", err)
	}
	return &result, nil
}

// PutDurableRunResult writes the reserved final-result checkpoint while its run is active.
func PutDurableRunResult(ctx context.Context, store CheckpointStore, scope RunScope, result DurableRunResult) (DurableRunResult, error) {
	if store == nil {
		return DurableRunResult{}, errors.New("checkpoint store is nil")
	}
	run, err := store.GetRun(ctx, scope)
	if err != nil {
		return DurableRunResult{}, err
	}
	if run == nil {
		return DurableRunResult{}, ErrCheckpointRunNotFound
	}
	payload, err := EncodeDurableRunResult(result)
	if err != nil {
		return DurableRunResult{}, err
	}
	metadata, _ := json.Marshal(map[string]string{"schema_id": durableRunResultSchema})
	checkpoint := CheckpointRecord{
		RunID:        scope.RunID,
		CheckpointID: DurableRunResultCheckpointID,
		Namespace:    DurableRunResultNamespace,
		Framework:    run.Framework,
		TypeName:     "json",
		Payload:      payload,
		MetadataType: "json",
		Metadata:     metadata,
		VersionsType: "json",
		Versions:     []byte("{}"),
	}
	if _, err := store.Put(ctx, checkpoint, scope, nil); err != nil {
		return DurableRunResult{}, err
	}
	return result, nil
}

// GetDurableRunResult reads a final result, treating pre-feature runs as having none.
func GetDurableRunResult(ctx context.Context, store CheckpointStore, scope RunScope) (*DurableRunResult, error) {
	if store == nil {
		return nil, errors.New("checkpoint store is nil")
	}
	id := DurableRunResultCheckpointID
	checkpoint, err := store.GetCheckpoint(ctx, scope, &id, DurableRunResultNamespace)
	if err != nil {
		return nil, err
	}
	if checkpoint == nil {
		return nil, nil
	}
	if strings.TrimSpace(checkpoint.TypeName) != "json" {
		return nil, errors.New("durable run result checkpoint must contain JSON")
	}
	return DecodeDurableRunResult(checkpoint.Payload)
}
