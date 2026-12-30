package agent

import (
	"context"
	"log/slog"
	"maps"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"runherd/internal/api"
	"runherd/internal/vm"
)

// slowBackend takes its time, as those on Macs and Windows do.
type slowBackend struct {
	vm.Backend // nothing else is called
	mu         sync.Mutex
	vms        map[string]bool
}

func (b *slowBackend) Start(_ context.Context, s vm.Spec) error {
	time.Sleep(2500 * time.Millisecond)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.vms[s.ID] = true
	return nil
}

func (b *slowBackend) List(context.Context) (out []vm.State, err error) {
	b.mu.Lock()
	vms := maps.Clone(b.vms)
	b.mu.Unlock()
	time.Sleep(time.Second)
	for id, running := range vms {
		out = append(out, vm.State{ID: id, Running: running})
	}
	return out, nil
}

func (b *slowBackend) Destroy(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.vms, id)
	return nil
}

// TestStartWhileListing starts a VM while a list is made that does not have it yet.
func TestStartWhileListing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &slowBackend{vms: map[string]bool{}}
		a := &Agent{
			Options: Options{
				Backend: b, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler),
				GuestBinary: func(api.Platform) (string, error) { return "", nil },
			},
			wake: make(chan struct{}, 1), instances: map[string]*instance{},
		}
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { a.watch(ctx); close(done) }()
		defer func() { stop(); <-done }()
		a.mu.Lock()
		i := a.create(ctx, api.InstanceSpec{ID: "ins-1", BootSeconds: 60})
		a.mu.Unlock()
		phase := func() api.InstancePhase {
			a.mu.Lock()
			defer a.mu.Unlock()
			return i.Status.Phase
		}
		time.Sleep(10 * time.Second)
		if p := phase(); p != api.PhaseBooting {
			t.Errorf("a VM that runs is %s", p)
		}
		b.mu.Lock()
		b.vms["ins-1"] = false
		b.mu.Unlock()
		time.Sleep(10 * time.Second)
		if p := phase(); p != api.PhaseFailed {
			t.Errorf("a VM that stopped is %s", p)
		}
	})
}
