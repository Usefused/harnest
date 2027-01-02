// Package loop commits a completed turn against the latest session without replaying inference.
package loop

import (
	"context"
	"fmt"
	"reflect"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// saveSession retries only the transcript and state merge, never model or tool effects.
func (a *Agent) saveSession(ctx context.Context, st *turnState, cp *contract.SuspendInfo) error {
	// Stateless invocations have no durable session to update.
	if a.cfg.Store == nil || st.sessionID == "" {
		return nil
	}
	// Merge the current turn into each fresh revision until the store accepts it.
	return contract.UpdateSession(ctx, a.cfg.Store, st.sessionID, func(current *contract.SessionRecord) (*contract.SessionRecord, error) {
		st.savedMessages = 0
		// A deleted or replaced session wins over an in-flight response.
		if !contract.SameSession(st.base, current, st.principal.UserID) {
			// A suspended operation cannot safely continue without a durable owner.
			if cp != nil {
				return nil, fmt.Errorf("session removed during suspension")
			}
			return nil, nil
		}
		rec := st.savedRecord(current, cp)
		st.savedMessages = len(rec.Messages)
		// Strip raw metadata after merging so a prior value cannot reappear.
		if !effectiveOutputPolicy(a.cfg).PersistRawAgentMetadata {
			delete(rec.Metadata, "raw_agent_metadata")
		}
		return rec, nil
	})
}

// savedRecord preserves concurrent policy edits and appends only this turn's new messages.
func (st *turnState) savedRecord(current *contract.SessionRecord, cp *contract.SuspendInfo) *contract.SessionRecord {
	rec := contract.SessionRecord{ID: st.sessionID, UserID: st.principal.UserID}
	// Copy the latest record to retain its timestamps, visibility, and TTL.
	if current != nil {
		rec = *current
	}
	rec.Messages, rec.State, rec.ServerState, rec.Metadata = st.transcript, st.state, st.serverState, cloneMap(st.metadata)
	rec.Checkpoint = cp
	// Only a changed revision requires rebasing the turn on a different history.
	if current != nil && (st.base == nil || !current.UpdatedAt.Equal(st.base.UpdatedAt)) {
		base := contract.SessionRecord{}
		// Simultaneous creation starts with an empty baseline.
		if st.base != nil {
			base = *st.base
		}
		rec.Messages = append(historyMessages(current.Messages), st.transcript[st.start:]...)
		rec.State = mergeChanges(base.State, current.State, st.state)
		rec.ServerState = mergeChanges(base.ServerState, current.ServerState, st.serverState)
		rec.Metadata = mergeChanges(base.Metadata, current.Metadata, st.metadata)
		// A parallel suspension owns its checkpoint until that continuation is consumed.
		if current.Checkpoint != nil && !reflect.DeepEqual(current.Checkpoint, base.Checkpoint) {
			rec.Checkpoint = current.Checkpoint
		}
	}
	return &rec
}

// mergeChanges overlays only keys touched by this turn so independent writes survive.
func mergeChanges(base, latest, local map[string]any) map[string]any {
	out := cloneMap(latest)
	for k, v := range local {
		// A missing key differs from one explicitly set to null.
		if original, ok := base[k]; !ok || !reflect.DeepEqual(v, original) {
			out[k] = v
		}
	}
	return out
}
