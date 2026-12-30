package agent

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"runherd/internal/api"
	"runherd/internal/httpjson"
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

func (b *slowBackend) Images() vm.Images { return noImages{} }

type noImages struct{}

func (noImages) Want(api.AgentSettings)   {}
func (noImages) States() []api.ImageState { return nil }

// TestRefusals has a server that refuses a machine in one way or another.
func TestRefusals(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	var requests, gone atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close") // time stands still while one is open
		code := api.CodeRemoved
		if requests.Add(1)%3 == 0 && gone.Load() == 0 {
			code = api.CodeUnauthorized
		}
		httpjson.WriteError(log, w, r, httpjson.Errorf(code, "go away"))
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
