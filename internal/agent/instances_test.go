package agent

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/vm"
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

func (b *slowBackend) Images() vm.Images { return noImages{} }

func (b *slowBackend) Configure(context.Context, api.Reach) error { return nil }

type noImages struct{}

func (noImages) Want(api.AgentSettings)   {}
func (noImages) States() []api.ImageState { return nil }

// TestRefusals has a server that refuses a machine in one way or another, but not
// always.
func TestRefusals(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	var requests, gone atomic.Int32
	answer := httpjson.Handle(log, func(*http.Request) (any, error) {
		switch n := requests.Add(1); {
		case n%3 > 0 || gone.Load() > 0:
			return nil, httpjson.Errorf(api.CodeRemoved, "go away")
		case n%2 > 0:
			return nil, httpjson.Errorf(api.CodeUnauthorized, "go away")
		}
		return api.SyncResponse{Instances: []api.InstanceSpec{{ID: "ins-1"}}}, nil
	})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close") // time stands still while one is open
		answer.ServeHTTP(w, r)
	}))
	defer s.Close()
	synctest.Test(t, func(t *testing.T) {
		a := &Agent{
			Options: Options{
				Link: &Link{id: &Identity{Servers: []string{s.URL}}}, Backend: &slowBackend{}, VMDir: t.TempDir(), Log: log,
				Facts: func(context.Context) (api.Facts, error) { return api.Facts{}, nil },
				State: func() api.AgentState { return api.AgentState{} },
			},
			wake: make(chan struct{}, 1), instances: map[string]*instance{},
		}
		a.Link.reconnect()
		a.instances["ins-1"] = a.newInstance(record{Spec: api.InstanceSpec{ID: "ins-1"}, Status: api.InstanceStatus{ID: "ins-1", Phase: api.PhaseRunning}})
		done := make(chan error, 1)
		go func() { done <- a.sync(t.Context()) }()
		time.Sleep(time.Hour)
		if a.VMs() != 1 || len(done) > 0 {
			t.Fatal("a refusal that may pass has ended the VMs")
		}
		gone.Store(1)
		if err := <-done; !errors.Is(err, ErrRemoved) || a.VMs() != 0 {
			t.Errorf("a machine that was removed has %d VMs, %v", a.VMs(), err)
		}
	})
}

// TestOldTimes takes over VMs from an agent that ran while the clock was wrong.
func TestOldTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &slowBackend{vms: map[string]bool{"boots": true, "works": true}}
		a := &Agent{
			Options: Options{Backend: b, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
			wake:    make(chan struct{}, 1), instances: map[string]*instance{},
		}
		old := time.Now().Add(-9 * time.Hour)
		for _, r := range []record{
			{Spec: api.InstanceSpec{ID: "boots", BootSeconds: 3600}, Status: api.InstanceStatus{Phase: api.PhaseBooting}, CreatedAt: old},
			{Spec: api.InstanceSpec{ID: "works"}, Status: api.InstanceStatus{Phase: api.PhaseRunning}, CreatedAt: old, HandedAt: old, MaxSeconds: 3600},
		} {
			a.newInstance(r).store()
		}
		if err := a.adopt(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { a.watch(ctx); close(done) }()
		defer func() { stop(); <-done }()
		for _, over := range []bool{false, true} {
			time.Sleep(50 * time.Minute)
			a.mu.Lock()
			for id, i := range a.instances {
				if i.Status.Phase.Ended() != over {
					t.Errorf("the VM that %s is %s: %s", id, i.Status.Phase, i.Status.Message)
				}
			}
			a.mu.Unlock()
		}
	})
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

// TestAdoptBesideOthers starts an agent in a directory where a backend and the
// last agent have left files.
func TestAdoptBesideOthers(t *testing.T) {
	dir := t.TempDir()
	left := map[string]bool{"reach.json": true, "ins-1.json": true, "ins-2.json": false} // and whether it stays
	for name := range left {
		text := `{"spec": {"id": "ins-1"}}`
		if name == "reach.json" {
			text = `{"block": ["203.0.113.0/24"]}`
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := &Agent{
		Options:   Options{Backend: &herd{written: map[string]int64{"ins-1": 0}}, VMDir: dir, Log: slog.New(slog.DiscardHandler)},
		instances: map[string]*instance{},
	}
	if err := a.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(a.instances) != 1 || a.instances["ins-1"] == nil {
		t.Errorf("the agent has these VMs: %v", a.instances)
	}
	for name, stays := range left {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != stays {
			t.Errorf("%s: %v", name, err)
		}
	}
}
