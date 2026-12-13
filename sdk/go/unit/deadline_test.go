package unit

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDeadlinePausesWhileWaitingOnHarnest(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	limit := newDeadline(50*time.Millisecond, cancel)
	limit.pause()
	time.Sleep(120 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("the deadline fired while the unit was waiting on Harnest")
	}
	limit.resume()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("the deadline never fired after resuming")
	}
	if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatalf("cause = %v, want deadline exceeded", context.Cause(ctx))
	}
}
