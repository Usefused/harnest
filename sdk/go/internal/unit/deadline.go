// A per-call deadline that pauses while the unit waits on Harnest.
package unit

import (
	"context"
	"sync"
	"time"
)

// deadline cancels a call's context when its time budget runs out. Time spent
// waiting on calls back into Harnest (often on a human) is not counted.
type deadline struct {
	mu        sync.Mutex
	remaining time.Duration
	started   time.Time
	timer     *time.Timer
	paused    int
	expired   bool
	expire    func()
}

// newDeadline returns nil when the call has no time limit.
func newDeadline(limit time.Duration, cancel context.CancelCauseFunc) *deadline {
	if limit <= 0 {
		return nil
	}
	d := &deadline{remaining: limit}
	d.expire = func() {
		d.mu.Lock()
		d.expired = true
		d.mu.Unlock()
		cancel(context.DeadlineExceeded)
	}
	d.start()
	return d
}

func (d *deadline) start() {
	d.started = time.Now()
	d.timer = time.AfterFunc(d.remaining, d.expire)
}

func (d *deadline) pause() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.paused++
	if d.paused > 1 || d.timer == nil {
		return
	}
	if d.timer.Stop() {
		d.remaining -= time.Since(d.started)
	}
	d.timer = nil
}

func (d *deadline) resume() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.paused--
	if d.paused > 0 || d.timer != nil || d.expired {
		return
	}
	if d.remaining > 0 {
		d.start()
	} else {
		go d.expire()
	}
}

func (d *deadline) stop() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
}
