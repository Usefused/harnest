// Package durability defines portable checkpoint ownership and in-progress execution storage.
package durability

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
)

// Error values returned by the checkpoint storage contract.
var (
	// ErrCheckpointRunNotFound hides the distinction between a missing and a foreign run.
	ErrCheckpointRunNotFound = errors.New("checkpoint run not found")
	// ErrCheckpointConflict reports a compare-and-swap or run exclusivity failure.
	ErrCheckpointConflict = errors.New("checkpoint conflict")
)

// reverseRevisionBase is the exclusive upper bound used to build descending,
// zero-padded revision keys, so a newer (larger) revision sorts earlier.
const reverseRevisionBase = int64(9_000_000_000_000_000_000)

// RunStatus is the portable terminal-or-active outcome of a durable run.
type RunStatus string

const (
	// RunStatusRunning indicates the run is actively executing.
	RunStatusRunning RunStatus = "running"
	// RunStatusWaiting indicates the run is paused on a durable wait.
	RunStatusWaiting RunStatus = "waiting"
	// RunStatusCompleted indicates the run finished normally.
	RunStatusCompleted RunStatus = "completed"
	// RunStatusFailed indicates the run ended with an error.
	RunStatusFailed RunStatus = "failed"
	// RunStatusCancelled indicates the run was cancelled.
	RunStatusCancelled RunStatus = "cancelled"
)

// isTerminal reports whether status is a terminal outcome.
func isTerminal(status RunStatus) bool {
	switch status {
	case RunStatusCompleted, RunStatusFailed, RunStatusCancelled:
		return true
	default:
		return false
	}
}

// PendingAction is the portable description of a durable wait without customer payloads.
type PendingAction struct {
	Type       string `json:"type"` // human_approval, client_tool, external_continuation
	ActionID   string `json:"action_id"`
	Capability string `json:"capability"`
}

// RunScope is the complete ownership key required at the store boundary for one run.
type RunScope struct {
	ApplicationID string `json:"application_id"`
	UserID        string `json:"user_id"`
	SessionID     string `json:"session_id"`
	RunID         string `json:"run_id"`
}

// RunRecord is one framework execution associated with a committed public session.
type RunRecord struct {
	ApplicationID string         `json:"application_id"`
	UserID        string         `json:"user_id"`
	SessionID     string         `json:"session_id"`
	RunID         string         `json:"run_id"`
	Framework     string         `json:"framework"`
	Status        RunStatus      `json:"status"`
	Revision      int64          `json:"revision"`
	PendingAction *PendingAction `json:"pending_action,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
}

// CheckpointRecord is an opaque framework checkpoint with portable lineage and CAS revision.
type CheckpointRecord struct {
	RunID              string    `json:"run_id"`
	CheckpointID       string    `json:"checkpoint_id"`
	Namespace          string    `json:"namespace"`
	Framework          string    `json:"framework"`
	TypeName           string    `json:"type_name"`
	Payload            []byte    `json:"payload"`
	MetadataType       string    `json:"metadata_type"`
	Metadata           []byte    `json:"metadata"`
	VersionsType       string    `json:"versions_type"`
	Versions           []byte    `json:"versions"`
	ParentCheckpointID string    `json:"parent_checkpoint_id,omitempty"`
	Revision           int64     `json:"revision"`
	CreatedAt          time.Time `json:"created_at"`
}

// CheckpointWrite is an opaque framework write attached to a checkpoint task.
type CheckpointWrite struct {
	TaskID   string `json:"task_id"`
	Channel  string `json:"channel"`
	TypeName string `json:"type_name"`
	Payload  []byte `json:"payload"`
	TaskPath string `json:"task_path,omitempty"`
}

// DurableRunResult is the versioned, bounded public result retained beside a completed run.
type DurableRunResult struct {
	Text          string           `json:"text"`
	Result        any              `json:"result,omitempty"`
	Metadata      map[string]any   `json:"metadata,omitempty"`
	Output        []map[string]any `json:"output,omitempty"`
	AgentMetadata []map[string]any `json:"agent_metadata,omitempty"`
	Usage         map[string]any   `json:"usage,omitempty"`
}

// durableRunResultSchema is the version tag stored with every durable result document.
const durableRunResultSchema = "harnest.invocation-result/v1"

// CheckpointStore is the storage contract for resumable, in-progress framework execution.
type CheckpointStore interface {
	// BeginRun creates or recovers the active checkpoint run for a session.
	BeginRun(ctx context.Context, applicationID, userID, sessionID, runID, framework string) (*RunRecord, error)
	// GetRun reads a checkpoint run through its complete ownership scope.
	GetRun(ctx context.Context, scope RunScope) (*RunRecord, error)
	// GetCheckpoint reads an exact or latest checkpoint within an owned run.
	GetCheckpoint(ctx context.Context, scope RunScope, checkpointID *string, namespace string) (*CheckpointRecord, error)
	// ListCheckpoints returns a bounded checkpoint history for an owned run.
	ListCheckpoints(ctx context.Context, scope RunScope, namespace *string, before string, limit int) ([]CheckpointRecord, error)
	// Put persists a checkpoint when its expected revision still matches.
	Put(ctx context.Context, checkpoint CheckpointRecord, scope RunScope, expectedRevision *int64) (*CheckpointRecord, error)
	// PutWrites persists pending task writes for one checkpoint.
	PutWrites(ctx context.Context, scope RunScope, checkpointID string, writes []CheckpointWrite) error
	// GetWrites reads pending writes for one owned checkpoint.
	GetWrites(ctx context.Context, scope RunScope, checkpointID string) ([]CheckpointWrite, error)
	// GetWritesBatch reads pending writes for several owned checkpoints in one call.
	GetWritesBatch(ctx context.Context, scope RunScope, checkpointIDs []string) (map[string][]CheckpointWrite, error)
	// Transition applies one compare-and-swap run-state transition.
	Transition(ctx context.Context, scope RunScope, expectedStatus, status RunStatus, pendingAction *PendingAction) (*RunRecord, error)
	// DeleteRun deletes an owned run and all of its checkpoint state.
	DeleteRun(ctx context.Context, scope RunScope) error
	// Close releases resources owned by the checkpoint store.
	Close() error
}

// digest returns a framed SHA-256 identity so arbitrary application IDs cannot alias.
func digest(parts ...string) string {
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// sessionKey derives the single CAS slot enforcing exclusivity across replicas for a session.
func sessionKey(scope RunScope) string {
	return digest(scope.ApplicationID, scope.UserID, scope.SessionID)
}

// archiveKey addresses a terminal run after its session has moved to another turn.
func archiveKey(scope RunScope) string {
	return sessionKey(scope) + "/" + digest(scope.RunID)
}

// runState is the durable document stored under the session/archive key.
type runState struct {
	Run     RunRecord                             `json:"run"`
	Prefix  string                                `json:"prefix"`
	History map[string]map[string]checkpointEntry `json:"history"`
	Writes  map[string]map[string]string          `json:"writes"`
	Waits   map[string]any                        `json:"waits"`
	Next    int64                                 `json:"next"`
	Owner   string                                `json:"owner,omitempty"`
}

// checkpointEntry indexes one immutable checkpoint blob by revision and key.
type checkpointEntry struct {
	Revision int64  `json:"revision"`
	Key      string `json:"key"`
}

// RecordCheckpoints implements CheckpointStore on top of any LeasedDurabilityStore.
//
// The current run lives at the session key. Before a new run replaces a terminal
// one, the terminal index is archived so a crash between the two writes leaves the
// same run readable at either key.
type RecordCheckpoints struct {
	records   LeasedDurabilityStore
	retention time.Duration
	now       func() time.Time
}

// NewRecordCheckpoints wraps a tier-2 (or higher) record store as a CheckpointStore.
func NewRecordCheckpoints(records LeasedDurabilityStore) *RecordCheckpoints {
	return &RecordCheckpoints{
		records: records,
		now:     func() time.Time { return time.Now().UTC() },
	}
}

// SetRetention configures how long terminal run generations are retained before expiry.
func (c *RecordCheckpoints) SetRetention(d time.Duration) *RecordCheckpoints {
	c.retention = d
	return c
}

// Close releases resources owned by the underlying store when it exposes a Close method.
func (c *RecordCheckpoints) Close() error {
	if closer, ok := c.records.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}

// nowSeconds returns the current UTC epoch seconds.
func (c *RecordCheckpoints) nowSeconds() float64 {
	return float64(c.now().UnixNano()) / 1e9
}

// BeginRun reserves the single session slot, preserving completed invocation IDs.
func (c *RecordCheckpoints) BeginRun(ctx context.Context, applicationID, userID, sessionID, runID, framework string) (*RunRecord, error) {
	run := RunRecord{
		ApplicationID: applicationID,
		UserID:        userID,
		SessionID:     sessionID,
		RunID:         runID,
		Framework:     framework,
		Status:        RunStatusRunning,
		CreatedAt:     c.now(),
		UpdatedAt:     c.now(),
	}
	if err := requireCheckpointFields(applicationID, userID, sessionID, runID, framework); err != nil {
		return nil, err
	}
	key := sessionKey(runScopeOf(run))
	for {
		current, err := c.records.GetRecord(ctx, "run_state", key)
		if err != nil {
			return nil, err
		}
		previous, err := c.previousRun(ctx, current, &run)
		if err != nil {
			return nil, err
		}
		if previous != nil {
			return previous, nil
		}
		state := runState{
			Run:     run,
			Prefix:  archiveKey(runScopeOf(run)) + "/" + randomToken() + "/",
			History: map[string]map[string]checkpointEntry{},
			Writes:  map[string]map[string]string{},
			Waits:   map[string]any{},
			Next:    0,
		}
		var opts PutRecordOptions
		opts.IfAbsent = current == nil
		if current != nil {
			v := current.Version
			opts.ExpectedVersion = &v
		}
		written, err := c.records.PutRecord(ctx, "run_state", key, state, opts)
		if err != nil {
			return nil, err
		}
		if written != nil {
			return &run, nil
		}
		// Lost the CAS race; retry against the freshest row.
	}
}

// previousRun returns an idempotent retry or archives a terminal predecessor before reuse.
func (c *RecordCheckpoints) previousRun(ctx context.Context, current *Record, run *RunRecord) (*RunRecord, error) {
	scope := runScopeOf(*run)
	existing, err := c.lookupRun(ctx, scope, current)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		state, err := loadRunState(existing)
		if err != nil {
			return nil, err
		}
		return validateSameRun(&state.Run, run)
	}
	if current == nil {
		return nil, nil
	}
	state, err := loadRunState(current)
	if err != nil {
		return nil, err
	}
	if !isTerminal(state.Run.Status) {
		return nil, fmt.Errorf("%w: session already has an active checkpoint run", ErrCheckpointConflict)
	}
	// Archive the terminal predecessor so its slot can be reused.
	_, err = c.records.PutRecord(ctx, "run_archive", archiveKey(runScopeOf(state.Run)), current.Value, PutRecordOptions{IfAbsent: true})
	if err != nil {
		return nil, err
	}
	return nil, nil
}

// lookupRun reads the active slot first to avoid a gap during archival.
func (c *RecordCheckpoints) lookupRun(ctx context.Context, scope RunScope, current *Record) (*Record, error) {
	if current != nil {
		state, err := loadRunState(current)
		if err != nil {
			return nil, err
		}
		if runScopeOf(state.Run) == scope {
			return current, nil
		}
	}
	return c.records.GetRecord(ctx, "run_archive", archiveKey(scope))
}

// GetRun reads the portable status for an exact session and invocation.
func (c *RecordCheckpoints) GetRun(ctx context.Context, scope RunScope) (*RunRecord, error) {
	row, err := c.row(ctx, scope)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, nil
	}
	state, err := loadRunState(row)
	if err != nil {
		return nil, err
	}
	run := state.Run
	return &run, nil
}

// Transition applies a CAS run-state transition, retrying only concurrent unrelated writes.
func (c *RecordCheckpoints) Transition(ctx context.Context, scope RunScope, expectedStatus, status RunStatus, pendingAction *PendingAction) (*RunRecord, error) {
	if err := validateTransition(expectedStatus, status, pendingAction); err != nil {
		return nil, err
	}
	var updated RunRecord
	err := c.change(ctx, scope, func(row *Record, state *runState) (bool, error) {
		if state.Run.Status != expectedStatus {
			return false, fmt.Errorf("%w: checkpoint run status changed", ErrCheckpointConflict)
		}
		updated = state.Run
		updated.Status = status
		updated.PendingAction = pendingAction
		updated.Revision = state.Run.Revision + 1
		updated.UpdatedAt = c.now()
		state.Run = updated
		return c.commit(ctx, row, state)
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// change edits the newest state of a run and starts again when another writer was faster. edit reports whether its
// result was saved.
func (c *RecordCheckpoints) change(ctx context.Context, scope RunScope, edit func(row *Record, state *runState) (bool, error)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := c.required(ctx, scope)
		if err != nil {
			return err
		}
		state, err := loadRunState(row)
		if err != nil {
			return err
		}
		if saved, err := edit(row, state); saved || err != nil {
			return err
		}
	}
}

// Put stages an immutable checkpoint blob, returning the stored revision.
func (c *RecordCheckpoints) Put(ctx context.Context, checkpoint CheckpointRecord, scope RunScope, expectedRevision *int64) (*CheckpointRecord, error) {
	if checkpoint.RunID != scope.RunID {
		return nil, errors.New("checkpoint run_id does not match ownership scope")
	}
	stored := checkpoint
	err := c.change(ctx, scope, func(row *Record, state *runState) (bool, error) {
		entry, err := state.addCheckpoint(checkpoint, expectedRevision)
		if err != nil {
			return false, err
		}
		stored.Revision = entry.Revision
		return c.publish(ctx, row, entry.Key, encodeCheckpointBytes(stored), state)
	})
	if err != nil {
		return nil, err
	}
	return &stored, nil
}

// addCheckpoint gives a checkpoint the run's next revision. The caller must know the revision that it replaces.
func (s *runState) addCheckpoint(checkpoint CheckpointRecord, expectedRevision *int64) (checkpointEntry, error) {
	if !isRunning(s.Run.Status) {
		return checkpointEntry{}, fmt.Errorf("%w: checkpoint run is already terminal", ErrCheckpointConflict)
	}
	entries := s.History[checkpoint.Namespace]
	if entries == nil {
		entries = map[string]checkpointEntry{}
		s.History[checkpoint.Namespace] = entries
	}
	var currentRevision *int64
	if current, exists := entries[checkpoint.CheckpointID]; exists {
		currentRevision = &current.Revision
	}
	if !int64PtrEqual(currentRevision, expectedRevision) {
		return checkpointEntry{}, fmt.Errorf("%w: checkpoint revision changed", ErrCheckpointConflict)
	}
	revision := s.Next
	entry := checkpointEntry{
		Revision: revision,
		Key:      s.Prefix + digest(checkpoint.Namespace) + fmt.Sprintf("/%020d/", reverseRevisionBase-revision) + randomToken(),
	}
	entries[checkpoint.CheckpointID] = entry
	s.Next = revision + 1
	return entry, nil
}

// GetCheckpoint reads a single committed entry even during concurrent publication.
func (c *RecordCheckpoints) GetCheckpoint(ctx context.Context, scope RunScope, checkpointID *string, namespace string) (*CheckpointRecord, error) {
	state, err := c.state(ctx, scope)
	if err != nil || state == nil {
		return nil, err
	}
	entry, found := findCheckpoint(state.History[namespace], checkpointID)
	if !found {
		return nil, nil
	}
	return c.checkpoint(ctx, entry)
}

// findCheckpoint returns the entry with the given ID, or the newest one without an ID.
func findCheckpoint(entries map[string]checkpointEntry, checkpointID *string) (checkpointEntry, bool) {
	if checkpointID != nil {
		entry, ok := entries[*checkpointID]
		return entry, ok
	}
	var newest checkpointEntry
	for _, entry := range entries {
		if entry.Revision >= newest.Revision {
			newest = entry
		}
	}
	return newest, len(entries) > 0
}

// state reads a run's state, or nil when the run does not exist.
func (c *RecordCheckpoints) state(ctx context.Context, scope RunScope) (*runState, error) {
	row, err := c.row(ctx, scope)
	if err != nil || row == nil {
		return nil, err
	}
	return loadRunState(row)
}

// checkpoint reads the payload that an entry points at.
func (c *RecordCheckpoints) checkpoint(ctx context.Context, entry checkpointEntry) (*CheckpointRecord, error) {
	blob, err := c.records.GetRecord(ctx, "checkpoint", entry.Key)
	if err != nil {
		return nil, err
	}
	if blob == nil {
		return nil, errors.New("missing checkpoint payload")
	}
	return decodeCheckpointBytes(blob.Value)
}

// ListCheckpoints returns a bounded checkpoint history in descending revision order.
func (c *RecordCheckpoints) ListCheckpoints(ctx context.Context, scope RunScope, namespace *string, before string, limit int) ([]CheckpointRecord, error) {
	if limit < 1 {
		return nil, errors.New("checkpoint list limit must be positive")
	}
	state, err := c.state(ctx, scope)
	if err != nil || state == nil {
		return nil, err
	}
	groups := state.History
	if namespace != nil {
		groups = map[string]map[string]checkpointEntry{*namespace: state.History[*namespace]}
	}
	entries := checkpointsBefore(groups, before)
	entries = entries[:min(limit, len(entries))]
	out := make([]CheckpointRecord, 0, len(entries))
	for _, entry := range entries {
		rec, err := c.checkpoint(ctx, entry)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, nil
}

// checkpointsBefore lists entries whose ID sorts before the given one, newest first. An empty ID lists all.
func checkpointsBefore(groups map[string]map[string]checkpointEntry, before string) []checkpointEntry {
	var all []checkpointEntry
	for _, items := range groups {
		for identity, entry := range items {
			if before == "" || identity < before {
				all = append(all, entry)
			}
		}
	}
	// Every checkpoint of a run has its own revision, so the order never depends on the map.
	sort.Slice(all, func(i, j int) bool { return all[i].Revision > all[j].Revision })
	return all
}

// PutWrites merges parallel branches without repeating an existing task/channel pair.
func (c *RecordCheckpoints) PutWrites(ctx context.Context, scope RunScope, checkpointID string, writes []CheckpointWrite) error {
	return c.change(ctx, scope, func(row *Record, state *runState) (bool, error) {
		if !isRunning(state.Run.Status) {
			return false, fmt.Errorf("%w: checkpoint run is already terminal", ErrCheckpointConflict)
		}
		key := state.Prefix + "writes/" + randomToken()
		batch := state.addWrites(checkpointID, key, writes)
		// Every write is stored already.
		if len(batch) == 0 {
			return true, nil
		}
		return c.publish(ctx, row, key, batch, state)
	})
}

// addWrites points new task and channel pairs at key and returns their encoded form.
func (s *runState) addWrites(checkpointID, key string, writes []CheckpointWrite) []any {
	entries := s.Writes[checkpointID]
	if entries == nil {
		entries = map[string]string{}
		s.Writes[checkpointID] = entries
	}
	batch := make([]any, 0, len(writes))
	for _, item := range writes {
		identity := digest(item.TaskID, item.Channel)
		if _, exists := entries[identity]; exists {
			continue
		}
		entries[identity] = key
		batch = append(batch, encodeWrite(item))
	}
	return batch
}

// GetWrites reads all published branches for one checkpoint.
func (c *RecordCheckpoints) GetWrites(ctx context.Context, scope RunScope, checkpointID string) ([]CheckpointWrite, error) {
	batch, err := c.GetWritesBatch(ctx, scope, []string{checkpointID})
	if err != nil {
		return nil, err
	}
	return batch[checkpointID], nil
}

// GetWritesBatch reads the requested checkpoint branches as one bounded set.
func (c *RecordCheckpoints) GetWritesBatch(ctx context.Context, scope RunScope, checkpointIDs []string) (map[string][]CheckpointWrite, error) {
	state, err := c.state(ctx, scope)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]CheckpointWrite, len(checkpointIDs))
	if state == nil {
		return out, nil
	}
	for _, id := range checkpointIDs {
		writes, err := c.readWrites(ctx, state.Writes[id])
		if err != nil {
			return nil, err
		}
		if len(writes) > 0 {
			out[id] = writes
		}
	}
	return out, nil
}

// readWrites reads the batches that a checkpoint's writes were stored in, each one once.
func (c *RecordCheckpoints) readWrites(ctx context.Context, entries map[string]string) ([]CheckpointWrite, error) {
	// A map has no order, so sorting gives every read the same result.
	keys := slices.Compact(slices.Sorted(maps.Values(entries)))
	var out []CheckpointWrite
	for _, key := range keys {
		blob, err := c.records.GetRecord(ctx, "checkpoint", key)
		if err != nil {
			return nil, err
		}
		if blob == nil {
			continue
		}
		items, err := decodeWriteBatch(blob.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

// DeleteRun unpublishes the owned generation before reclaiming its private blobs.
func (c *RecordCheckpoints) DeleteRun(ctx context.Context, scope RunScope) error {
	row, err := c.row(ctx, scope)
	if err != nil || row == nil {
		return err
	}
	version := row.Version
	removed, err := c.records.DeleteRecord(ctx, row.Kind, row.Key, &version)
	if err != nil {
		return err
	}
	if !removed {
		return fmt.Errorf("%w: checkpoint run changed during deletion", ErrCheckpointConflict)
	}
	state, err := loadRunState(row)
	if err != nil {
		return err
	}
	return c.deleteBlobs(ctx, state.Prefix)
}

// deleteBlobs removes every checkpoint blob under a run's private prefix.
func (c *RecordCheckpoints) deleteBlobs(ctx context.Context, prefix string) error {
	cursor := ""
	for {
		page, err := c.records.ListRecords(ctx, "checkpoint", prefix, 100, cursor)
		if err != nil {
			return err
		}
		for _, blob := range page.Records {
			if _, err := c.records.DeleteRecord(ctx, blob.Kind, blob.Key, nil); err != nil {
				return err
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		cursor = page.NextCursor
	}
}

// row reads only records within the full ownership scope.
func (c *RecordCheckpoints) row(ctx context.Context, scope RunScope) (*Record, error) {
	current, err := c.records.GetRecord(ctx, "run_state", sessionKey(scope))
	if err != nil {
		return nil, err
	}
	return c.lookupRun(ctx, scope, current)
}

// required hides the distinction between a missing and a foreign run.
func (c *RecordCheckpoints) required(ctx context.Context, scope RunScope) (*Record, error) {
	row, err := c.row(ctx, scope)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, ErrCheckpointRunNotFound
	}
	return row, nil
}

// commit saves a complete state change against the revision just read. It reports false when another writer was faster.
func (c *RecordCheckpoints) commit(ctx context.Context, row *Record, state *runState) (bool, error) {
	if row.Kind != "run_state" {
		return false, fmt.Errorf("%w: checkpoint run is already terminal", ErrCheckpointConflict)
	}
	version := row.Version
	written, err := c.records.PutRecord(ctx, row.Kind, row.Key, state, PutRecordOptions{ExpectedVersion: &version})
	return written != nil, err
}

// publish stages a blob and only commits the index when the owning run's CAS still matches. It reports false when
// another writer was faster.
func (c *RecordCheckpoints) publish(ctx context.Context, row *Record, key string, value any, state *runState) (bool, error) {
	if _, err := c.records.PutRecord(ctx, "checkpoint", key, value, PutRecordOptions{IfAbsent: true}); err != nil {
		return false, err
	}
	saved, err := c.commit(ctx, row, state)
	// After an error the index may have been saved anyway, so the blob stays until the run is deleted.
	if !saved && err == nil {
		_, _ = c.records.DeleteRecord(ctx, "checkpoint", key, nil)
	}
	return saved, err
}

// loadRunState decodes a stored run_state value back into its typed form.
func loadRunState(row *Record) (*runState, error) {
	raw, err := json.Marshal(row.Value)
	if err != nil {
		return nil, err
	}
	var state runState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, err
	}
	if state.History == nil {
		state.History = map[string]map[string]checkpointEntry{}
	}
	if state.Writes == nil {
		state.Writes = map[string]map[string]string{}
	}
	if state.Waits == nil {
		state.Waits = map[string]any{}
	}
	return &state, nil
}

// runScopeOf projects a RunRecord back to its complete ownership scope.
func runScopeOf(run RunRecord) RunScope {
	return RunScope{
		ApplicationID: run.ApplicationID,
		UserID:        run.UserID,
		SessionID:     run.SessionID,
		RunID:         run.RunID,
	}
}

// validateSameRun keeps idempotent run creation scoped to the original execution.
func validateSameRun(existing, requested *RunRecord) (*RunRecord, error) {
	if existing.ApplicationID != requested.ApplicationID ||
		existing.UserID != requested.UserID ||
		existing.SessionID != requested.SessionID ||
		existing.Framework != requested.Framework {
		return nil, fmt.Errorf("%w: run_id belongs to another execution", ErrCheckpointConflict)
	}
	return existing, nil
}

// validateTransition enforces the portable run-state machine before any backend mutation.
func validateTransition(current, target RunStatus, pending *PendingAction) error {
	allowed := map[RunStatus]map[RunStatus]bool{
		RunStatusRunning: {
			RunStatusWaiting:   true,
			RunStatusCompleted: true,
			RunStatusFailed:    true,
			RunStatusCancelled: true,
		},
		RunStatusWaiting: {
			RunStatusRunning:   true,
			RunStatusFailed:    true,
			RunStatusCancelled: true,
		},
	}
	if !allowed[current][target] {
		return fmt.Errorf("%w: invalid run transition %s -> %s", ErrCheckpointConflict, current, target)
	}
	if (target == RunStatusWaiting) != (pending != nil) {
		return errors.New("pending_action is required only for waiting runs")
	}
	return nil
}

// isRunning reports whether a run may still accept checkpoint writes.
func isRunning(status RunStatus) bool {
	return status == RunStatusRunning || status == RunStatusWaiting
}

// requireCheckpointFields validates non-empty run identifiers.
func requireCheckpointFields(applicationID, userID, sessionID, runID, framework string) error {
	for _, v := range []struct{ name, value string }{
		{"application_id", applicationID},
		{"user_id", userID},
		{"session_id", sessionID},
		{"run_id", runID},
		{"framework", framework},
	} {
		if strings.TrimSpace(v.value) == "" {
			return fmt.Errorf("checkpoint %s must be non-empty", v.name)
		}
	}
	return nil
}

// int64PtrEqual compares two optional int64 values.
func int64PtrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// encodeCheckpointBytes base64-encodes the opaque binary fields for the JSON contract.
func encodeCheckpointBytes(rec CheckpointRecord) map[string]any {
	return map[string]any{
		"run_id":               rec.RunID,
		"checkpoint_id":        rec.CheckpointID,
		"namespace":            rec.Namespace,
		"framework":            rec.Framework,
		"type_name":            rec.TypeName,
		"payload":              base64.StdEncoding.EncodeToString(rec.Payload),
		"metadata_type":        rec.MetadataType,
		"metadata":             base64.StdEncoding.EncodeToString(rec.Metadata),
		"versions_type":        rec.VersionsType,
		"versions":             base64.StdEncoding.EncodeToString(rec.Versions),
		"parent_checkpoint_id": rec.ParentCheckpointID,
		"revision":             rec.Revision,
		"created_at":           rec.CreatedAt.Format(time.RFC3339Nano),
	}
}

// decodeCheckpointBytes reverses encodeCheckpointBytes.
func decodeCheckpointBytes(value any) (*CheckpointRecord, error) {
	m, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("checkpoint payload is not an object")
	}
	var rec CheckpointRecord
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	type alias struct {
		Payload  string `json:"payload"`
		Metadata string `json:"metadata"`
		Versions string `json:"versions"`
	}
	var a struct {
		alias
		RunID              string `json:"run_id"`
		CheckpointID       string `json:"checkpoint_id"`
		Namespace          string `json:"namespace"`
		Framework          string `json:"framework"`
		TypeName           string `json:"type_name"`
		MetadataType       string `json:"metadata_type"`
		VersionsType       string `json:"versions_type"`
		ParentCheckpointID string `json:"parent_checkpoint_id"`
		Revision           int64  `json:"revision"`
		CreatedAt          string `json:"created_at"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	payload, err := base64.StdEncoding.DecodeString(a.Payload)
	if err != nil {
		return nil, errors.New("checkpoint payload is not valid base64")
	}
	metadata, err := base64.StdEncoding.DecodeString(a.Metadata)
	if err != nil {
		return nil, errors.New("checkpoint metadata is not valid base64")
	}
	versions, err := base64.StdEncoding.DecodeString(a.Versions)
	if err != nil {
		return nil, errors.New("checkpoint versions are not valid base64")
	}
	rec = CheckpointRecord{
		RunID:              a.RunID,
		CheckpointID:       a.CheckpointID,
		Namespace:          a.Namespace,
		Framework:          a.Framework,
		TypeName:           a.TypeName,
		Payload:            payload,
		MetadataType:       a.MetadataType,
		Metadata:           metadata,
		VersionsType:       a.VersionsType,
		Versions:           versions,
		ParentCheckpointID: a.ParentCheckpointID,
		Revision:           a.Revision,
	}
	if a.CreatedAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, a.CreatedAt); err == nil {
			rec.CreatedAt = t
		}
	}
	return &rec, nil
}

// encodeWrite base64-encodes the opaque payload of a checkpoint write.
func encodeWrite(w CheckpointWrite) map[string]any {
	return map[string]any{
		"task_id":   w.TaskID,
		"channel":   w.Channel,
		"type_name": w.TypeName,
		"payload":   base64.StdEncoding.EncodeToString(w.Payload),
		"task_path": w.TaskPath,
	}
}

// decodeWriteBatch decodes a stored batch of checkpoint writes.
func decodeWriteBatch(value any) ([]CheckpointWrite, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var items []struct {
		TaskID   string `json:"task_id"`
		Channel  string `json:"channel"`
		TypeName string `json:"type_name"`
		Payload  string `json:"payload"`
		TaskPath string `json:"task_path"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	out := make([]CheckpointWrite, 0, len(items))
	for _, it := range items {
		payload, err := base64.StdEncoding.DecodeString(it.Payload)
		if err != nil {
			return nil, errors.New("checkpoint write payload is not valid base64")
		}
		out = append(out, CheckpointWrite{
			TaskID:   it.TaskID,
			Channel:  it.Channel,
			TypeName: it.TypeName,
			Payload:  payload,
			TaskPath: it.TaskPath,
		})
	}
	return out, nil
}
