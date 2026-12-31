// Package presence finds out whether somebody uses this machine, so that it only
// works for others when its owner does not need it.
package presence

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/config"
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
			return false, "somebody used it in the last " + c.Shared.IdleAfter.String()
		}
		if battery && !c.Shared.OnBattery {
			return false, "it runs on battery"
		}
	}
	return true, ""
}

// Watcher knows when somebody last used the keyboard, the mouse or a terminal, or
// had a film or a game on. What was typed is of no interest and never looked at. The
// zero Watcher never sees anybody.
type Watcher struct {
	log *slog.Logger

	mu   sync.Mutex
	last time.Time // zero: never since the start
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
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Since(w.last)
}

// seen notes how long ago somebody used the machine. It keeps no time of day,
// because the clock may be wrong until the machine has asked others.
func (w *Watcher) seen(ago time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if at := time.Now().Add(-ago); at.After(w.last) {
		w.last = at
	}
}
