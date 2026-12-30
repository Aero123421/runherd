// Package presence finds out whether somebody uses this machine, so that it only
// works for others when its owner does not need it.
package presence

import (
	"context"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"runherd/internal/config"
)

// Judge decides whether a machine takes new jobs. The reason is for people and
// completes "the machine does not take jobs because …".
func Judge(c *config.Agent, now time.Time, idle time.Duration, battery bool) (ok bool, reason string) {
	switch c.Mode {
	case "schedule":
		if !c.Hours.Contains(now) {
			return false, "it only works " + c.Hours.String()
		}
	case "shared":
		if !c.Hours.Contains(now) {
			return false, "it only works " + c.Hours.String()
		}
		if idle < c.Shared.IdleAfter.D() {
			return false, "its owner is using it"
		}
		if battery && !c.Shared.OnBattery {
			return false, "it runs on battery"
		}
	}
	return true, ""
}

// Watcher knows when somebody last used the keyboard, the mouse or a terminal.
// What was typed is of no interest and never looked at.
type Watcher struct {
	last atomic.Int64 // Unix nanoseconds; 0: never since the start
	log  *slog.Logger
}

// Watch observes the machine until ctx ends.
func Watch(ctx context.Context, log *slog.Logger) *Watcher {
	w := &Watcher{log: log}
	go w.run(ctx)
	return w
}

// Idle returns for how long nobody has used the machine. Where nobody was seen
// at all, that is forever.
func (w *Watcher) Idle() time.Duration {
	last := w.last.Load()
	if last == 0 {
		return math.MaxInt64
	}
	return time.Since(time.Unix(0, last))
}

func (w *Watcher) seen(at time.Time) {
	for {
		old := w.last.Load()
		if at.UnixNano() <= old || w.last.CompareAndSwap(old, at.UnixNano()) {
			return
		}
	}
}

// every calls fn now and then regularly until ctx ends.
func every(ctx context.Context, d time.Duration, fn func()) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		fn()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
