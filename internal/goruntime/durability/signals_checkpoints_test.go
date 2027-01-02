// Package durability tests signal wait/deliver/reject-unawaited and checkpoint rewind/fork on RunCoordinator.
package durability

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestRunCoordinatorSignalsWaitDeliverAndReject verifies unawaited rejection, live delivery, and timeout behavior.
func TestRunCoordinatorSignalsWaitDeliverAndReject(t *testing.T) {
	coord := NewRunCoordinator()
	// Unawaited signal delivery must be rejected explicitly.
	if err := coord.DeliverSignal("run-1", "approve", map[string]any{"ok": true}); !errors.Is(err, ErrSignalNotAwaited) {
		t.Fatalf("expected ErrSignalNotAwaited, got %v", err)
	}
	resCh := make(chan map[string]any, 1)
	errCh := make(chan error, 1)
	go func() {
		payload, err := coord.WaitForSignal(context.Background(), "run-1", "approve", time.Second)
		resCh <- payload
		errCh <- err
	}()
	// Wait briefly until waiter registers.
	deadline := time.Now().Add(500 * time.Millisecond)
	for !coord.HasSignalWaiter("run-1", "approve") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !coord.HasSignalWaiter("run-1", "approve") {
		t.Fatalf("expected signal waiter to be registered")
	}
	if err := coord.DeliverSignal("run-1", "approve", map[string]any{"decision": "yes"}); err != nil {
		t.Fatalf("DeliverSignal: %v", err)
	}
	payload := <-resCh
	if err := <-errCh; err != nil || payload["decision"] != "yes" {
		t.Fatalf("unexpected WaitForSignal result: %+v err=%v", payload, err)
	}
	if _, err := coord.WaitForSignal(context.Background(), "run-1", "late", 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout error, got %v", err)
	}
}

// TestRunCoordinatorCheckpointRewindAndFork verifies snapshot persistence, timeline rewind, and isolated fork lineage.
func TestRunCoordinatorCheckpointRewindAndFork(t *testing.T) {
	coord := NewRunCoordinator()
	c1, err := coord.SaveCheckpoint(CheckpointSnapshot{RunID: "r1", Step: 1, State: map[string]any{"n": 1}})
	if err != nil {
		t.Fatalf("SaveCheckpoint c1: %v", err)
	}
	_, _ = coord.SaveCheckpoint(CheckpointSnapshot{RunID: "r1", Step: 2, State: map[string]any{"n": 2}})
	if len(coord.ListCheckpoints("r1")) != 2 {
		t.Fatalf("expected 2 checkpoints before rewind")
	}
	// Fork from c1 before rewinding.
	forked, err := coord.ForkCheckpoint("r1", c1.ID, "r2")
	if err != nil || forked.RunID != "r2" || forked.ParentID != c1.ID {
		t.Fatalf("unexpected fork result: %+v err=%v", forked, err)
	}
	rewound, err := coord.RewindCheckpoint("r1", c1.ID)
	if err != nil || rewound.ID != c1.ID || len(coord.ListCheckpoints("r1")) != 1 {
		t.Fatalf("unexpected rewind result: %+v err=%v", rewound, err)
	}
	if _, err := coord.RewindCheckpoint("r1", "missing"); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("expected ErrCheckpointNotFound, got %v", err)
	}
}
