package fleet

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
)

func TestEndIfAndEndIfPaused(t *testing.T) {
	t.Run("EndIf evaluates predicate under lock and rejects mismatch or missing VM", func(t *testing.T) {
		p := newPool(t, Config{})
		p.add("m", 8, 16)
		p.rawSync("m", "ses-1", 1, "")
		id := p.launch("small", "ss-1")

		if err := p.EndIf(t.Context(), "missing", "gone", func(*store.Instance) bool { return true }); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("missing err = %v, want ErrNotFound", err)
		}

		// Hold f.mu to simulate a concurrent transition winning the lock before EndIf.
		p.mu.Lock()
		done := make(chan error, 1)
		go func() {
			done <- p.EndIf(t.Context(), id, "timeout", func(i *store.Instance) bool {
				return !i.Listening && i.StartedAt.IsZero()
			})
		}()
		// Wait until EndIf is blocked on f.mu, then mark the VM listening and release.
		time.Sleep(10 * time.Millisecond)
		if err := p.save(t.Context(), p.live[id], func(i *store.Instance) { i.Listening = true }); err != nil {
			p.mu.Unlock()
			t.Fatal(err)
		}
		p.mu.Unlock()

		if err := <-done; !errors.Is(err, ErrState) {
			t.Fatalf("EndIf err = %v, want ErrState after Listening became true", err)
		}
		if i, ok := p.Instance(id); !ok || i.State == api.InstanceEnding || !i.Listening {
			t.Fatalf("VM should have been spared, got %+v (ok=%v)", i, ok)
		}

		// Also verify StartedAt transition wins the lock deterministically.
		p.mu.Lock()
		done = make(chan error, 1)
		go func() {
			done <- p.EndIf(t.Context(), id, "timeout", func(i *store.Instance) bool {
				return !i.Listening && i.StartedAt.IsZero()
			})
		}()
		time.Sleep(10 * time.Millisecond)
		if err := p.save(t.Context(), p.live[id], func(i *store.Instance) {
			i.Listening = false
			i.StartedAt = p.clock
		}); err != nil {
			p.mu.Unlock()
			t.Fatal(err)
		}
		p.mu.Unlock()

		if err := <-done; !errors.Is(err, ErrState) {
			t.Fatalf("EndIf err = %v, want ErrState after StartedAt became set", err)
		}
		if i, ok := p.Instance(id); !ok || i.State == api.InstanceEnding || i.StartedAt.IsZero() {
			t.Fatalf("started VM should have been spared, got %+v (ok=%v)", i, ok)
		}

		// Matching predicate ends the VM.
		if err := p.EndIf(t.Context(), id, "requested", func(i *store.Instance) bool { return !i.StartedAt.IsZero() }); err != nil {
			t.Fatalf("matching EndIf err = %v", err)
		}
		if i, ok := p.Instance(id); !ok || i.State != api.InstanceEnding || i.Reason != "requested" {
			t.Fatalf("VM after matching EndIf = %+v (ok=%v)", i, ok)
		}
	})

	t.Run("EndIfPaused rechecks paused and predicate under lock", func(t *testing.T) {
		p := newPool(t, Config{})
		p.add("m", 8, 16)
		p.rawSync("m", "ses-1", 1, "")
		id := p.launch("small", "ss-1")
		if err := p.Pause(t.Context(), &api.Pause{Reason: "maintenance"}); err != nil {
			t.Fatal(err)
		}

		if err := p.EndIfPaused(t.Context(), "missing", "paused", func(*store.Instance) bool { return true }); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("missing err = %v, want ErrNotFound", err)
		}

		// Unpause wins the lock before EndIfPaused runs.
		p.mu.Lock()
		done := make(chan error, 1)
		go func() {
			done <- p.EndIfPaused(t.Context(), id, "new work is paused", func(i *store.Instance) bool {
				return i.StartedAt.IsZero()
			})
		}()
		time.Sleep(10 * time.Millisecond)
		p.paused = nil
		p.mu.Unlock()

		if err := <-done; !errors.Is(err, ErrState) {
			t.Fatalf("EndIfPaused after unpause err = %v, want ErrState", err)
		}
		if i, ok := p.Instance(id); !ok || i.State == api.InstanceEnding {
			t.Fatalf("VM should survive unpause race, got %+v (ok=%v)", i, ok)
		}

		// Re-pause and verify StartedAt transition wins the lock.
		if err := p.Pause(t.Context(), &api.Pause{Reason: "maintenance"}); err != nil {
			t.Fatal(err)
		}
		p.mu.Lock()
		done = make(chan error, 1)
		go func() {
			done <- p.EndIfPaused(t.Context(), id, "new work is paused", func(i *store.Instance) bool {
				return i.StartedAt.IsZero()
			})
		}()
		time.Sleep(10 * time.Millisecond)
		if err := p.save(t.Context(), p.live[id], func(i *store.Instance) { i.StartedAt = p.clock }); err != nil {
			p.mu.Unlock()
			t.Fatal(err)
		}
		p.mu.Unlock()

		if err := <-done; !errors.Is(err, ErrState) {
			t.Fatalf("EndIfPaused after StartedAt err = %v, want ErrState", err)
		}
		if i, ok := p.Instance(id); !ok || i.State == api.InstanceEnding {
			t.Fatalf("started VM should survive paused race, got %+v (ok=%v)", i, ok)
		}

		// Unplaced idle VM while paused is ended (immediately transitions to gone).
		id2 := p.launch("small", "ss-2")
		if err := p.EndIfPaused(t.Context(), id2, "new work is paused", func(i *store.Instance) bool {
			return i.StartedAt.IsZero()
		}); err != nil {
			t.Fatalf("EndIfPaused err = %v", err)
		}
		if _, ok := p.Instance(id2); ok {
			t.Fatalf("unplaced VM %s should be removed from live map", id2)
		}
		gone, err := p.db.Instance(t.Context(), id2)
		if err != nil {
			t.Fatal(err)
		}
		if gone.State != api.InstanceGone || gone.Reason != "new work is paused" {
			t.Fatalf("idle paused VM = %+v, want gone with paused reason", gone)
		}
	})

	t.Run("concurrent Listening and Started races never end healthy VM", func(t *testing.T) {
		p := newPool(t, Config{})
		p.add("m", 128, 256)
		p.rawSync("m", "ses-1", 1, "")
		for range 40 {
			id := p.launch("small", "ss-1")
			start := make(chan struct{})
			var sawStarted atomic.Bool
			var endErr error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				endErr = p.EndIf(t.Context(), id, "timeout", func(i *store.Instance) bool {
					if !i.StartedAt.IsZero() {
						sawStarted.Store(true)
						return false
					}
					return !i.Listening
				})
			}()
			go func() {
				defer wg.Done()
				<-start
				_ = p.Started(t.Context(), id, "")
			}()
			close(start)
			wg.Wait()

			i, ok := p.Instance(id)
			if !ok {
				t.Fatalf("VM %s disappeared", id)
			}
			// If EndIf observed StartedAt under lock, it must have returned ErrState
			// and left the VM running. (If EndIf won the lock first while StartedAt
			// was still zero, Started() may record StartedAt afterwards.)
			if sawStarted.Load() && (!errors.Is(endErr, ErrState) || i.State == api.InstanceEnding) {
				t.Fatalf("race ended started VM %s: endErr=%v inst=%+v", id, endErr, i)
			}
		}
	})
}
