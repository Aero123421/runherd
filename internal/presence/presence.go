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

	mu      sync.Mutex
	last    time.Time // zero: never since the start
	blind   bool      // true when input monitoring cannot be trusted
	problem string    // last logged blind reason
}

// Watch observes the machine until ctx ends. It starts blind until the first
// successful observation so that a shared machine does not take jobs before it
// knows whether somebody is using it.
func Watch(ctx context.Context, log *slog.Logger) *Watcher {
	w := newWatched(log)
	go w.run(ctx)
	return w
}

func newWatched(log *slog.Logger) *Watcher {
	return &Watcher{log: log, blind: true}
}

// Idle returns for how long nobody has used the machine. Where nobody was seen
// at all, that is forever. While input cannot be observed, it returns 0 so that
// a shared machine does not take jobs while its owner may be using it.
func (w *Watcher) Idle() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.blind {
		return 0
	}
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

// blinded marks the watcher as unable to observe activity and records activity
// at now so that recovery waits for the configured idle period.
func (w *Watcher) blinded(err error) {
	w.mu.Lock()
	w.blind = true
	if now := time.Now(); now.After(w.last) {
		w.last = now
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	notify := msg != "" && msg != w.problem
	if notify {
		w.problem = msg
	}
	log := w.log
	w.mu.Unlock()
	if notify && log != nil {
		log.Warn("cannot tell whether somebody uses this computer, so it takes no jobs", "error", err)
	}
}

// clearBlind marks activity monitoring as healthy again.
func (w *Watcher) clearBlind() {
	w.mu.Lock()
	w.blind = false
	w.problem = ""
	w.mu.Unlock()
}
