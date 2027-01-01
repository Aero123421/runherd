package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/secrets"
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
	for _, skew := range []time.Duration{-9 * time.Hour, 0, 9 * time.Hour} {
		t.Run(skew.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := &slowBackend{vms: map[string]bool{}}
				a := &Agent{
					Options: Options{Backend: b, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
					wake:    make(chan struct{}, 1), instances: map[string]*instance{},
				}
				saved := time.Now().Add(skew)
				records := []record{
					{Spec: api.InstanceSpec{ID: "ins-boots", BootSeconds: 3600}, Status: api.InstanceStatus{Phase: api.PhaseBooting}, CreatedAt: saved},
					{Spec: api.InstanceSpec{ID: "ins-works"}, Status: api.InstanceStatus{Phase: api.PhaseRunning}, CreatedAt: saved, HandedAt: saved, MaxSeconds: 3600},
					{Spec: api.InstanceSpec{ID: "ins-unlimited"}, Status: api.InstanceStatus{Phase: api.PhaseRunning}, CreatedAt: saved, HandedAt: saved},
				}
				for _, r := range records {
					b.vms[r.Spec.ID] = true
					if err := a.newInstance(r).store(); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(59 * time.Minute)
				if err := a.adopt(t.Context()); err != nil {
					t.Fatal(err)
				}
				check := func(expired bool) {
					t.Helper()
					a.mu.Lock()
					defer a.mu.Unlock()
					if len(a.instances) != len(records) {
						t.Fatalf("have %d records, want %d", len(a.instances), len(records))
					}
					for _, r := range records {
						i := a.instances[r.Spec.ID]
						if i == nil {
							t.Fatalf("%s missing", r.Spec.ID)
						}
						want := r.Status.Phase
						if expired && (r.Spec.BootSeconds > 0 || r.MaxSeconds > 0) {
							want = api.PhaseFailed
						}
						if i.Status.Phase != want {
							t.Errorf("%s is %s (%s), want %s", r.Spec.ID, i.Status.Phase, i.Status.Message, want)
						}
					}
				}
				check(false)
				ctx, stop := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() { a.watch(ctx); close(done) }()
				defer func() { stop(); <-done }()
				time.Sleep(59 * time.Minute)
				check(false)
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				check(true)
				b.mu.Lock()
				defer b.mu.Unlock()
				if len(b.vms) != 1 || !b.vms["ins-unlimited"] {
					t.Errorf("remaining VMs: %v", b.vms)
				}
			})
		})
	}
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

type recBackend struct {
	vm.Backend
	Cache
	mu                        sync.Mutex
	dir                       string
	vms                       map[string]bool
	started, destroyed, ended []string
	saved                     record
}

func (b *recBackend) Start(_ context.Context, s vm.Spec) error {
	b.mu.Lock()
	if data, err := os.ReadFile(filepath.Join(b.dir, s.ID+".json")); err == nil {
		_ = json.Unmarshal(data, &b.saved)
	}
	b.started, b.vms[s.ID] = append(b.started, s.ID), true
	b.mu.Unlock()
	return nil
}
func (b *recBackend) List(context.Context) (out []vm.State, _ error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, running := range b.vms {
		out = append(out, vm.State{ID: id, Running: running})
	}
	return out, nil
}
func (b *recBackend) Destroy(_ context.Context, id string) error {
	b.mu.Lock()
	delete(b.vms, id)
	b.destroyed = append(b.destroyed, id)
	b.mu.Unlock()
	return nil
}
func (b *recBackend) Images() vm.Images                          { return noImages{} }
func (b *recBackend) Configure(context.Context, api.Reach) error { return nil }
func (b *recBackend) Ended(id string)                            { b.mu.Lock(); b.ended = append(b.ended, id); b.mu.Unlock() }
func (b *recBackend) Tiers() []api.TierState                     { return nil }
func (b *recBackend) SetReplicas([]api.ReplicaSpec)              {}
func (b *recBackend) snap() (started, destroyed, ended []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	started, destroyed, ended = slices.Clone(b.started), slices.Clone(b.destroyed), slices.Clone(b.ended)
	for _, s := range [][]string{started, destroyed, ended} {
		slices.Sort(s)
	}
	return started, destroyed, ended
}

// TestCreateSaveFailure ensures failed initial persistence prevents launch,
// avoids retry loops, keeps terminal state, and never removes unowned paths.
func TestCreateSaveFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vmDir, blocked := t.TempDir(), "ins-new"
		var logs bytes.Buffer
		var helpers atomic.Int32
		b := &recBackend{dir: vmDir, vms: map[string]bool{"ins-kept": true, "ins-cancel": true, "ins-gone": false}}
		a := &Agent{
			Options: Options{
				Backend: b, VMDir: vmDir, Cache: b, Log: slog.New(slog.NewTextHandler(&logs, nil)),
				GuestBinary: func(api.Platform) (string, error) { helpers.Add(1); return "/guest", nil },
				Facts:       func(context.Context) (api.Facts, error) { return api.Facts{}, nil },
				State:       func() api.AgentState { return api.AgentState{} },
			},
			wake: make(chan struct{}, 1), instances: map[string]*instance{},
		}
		for _, id := range []string{"ins-kept", "ins-cancel", "ins-gone"} {
			phase := api.PhaseRunning
			if id == "ins-gone" {
				phase = api.PhaseBooting
			}
			r := record{Spec: api.InstanceSpec{ID: id, BootSeconds: 60}, TokenHash: secrets.Hash(id), Status: api.InstanceStatus{ID: id, Phase: phase}, CreatedAt: time.Now(), HandedAt: time.Now()}
			if err := a.newInstance(r).store(); err != nil {
				t.Fatal(err)
			}
		}
		if err := a.adopt(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Block after adopt (which removes unreadable ins-*.json files).
		if err := os.MkdirAll(filepath.Join(vmDir, blocked+".json", "keep"), 0o700); err != nil {
			t.Fatal(err)
		}
		asgn := &api.Assignment{MaxSeconds: 60}
		resp := &api.SyncResponse{Revision: "rev-1", Instances: []api.InstanceSpec{
			{ID: "ins-kept", BootSeconds: 60}, {ID: "ins-ok", BootSeconds: 60},
			{ID: "ins-gone", BootSeconds: 60, Assignment: asgn}, {ID: blocked, BootSeconds: 60, Assignment: asgn},
		}}
		a.apply(t.Context(), resp)
		synctest.Wait()
		// On Windows, os.Rename onto an existing directory returns ERROR_ACCESS_DENIED,
		// so private.Write retries with backoff via time.Sleep; advance fake time until
		// the initial save attempt settles.
		for range 20 {
			a.mu.Lock()
			i := a.instances[blocked]
			pending := i != nil && i.initPending
			a.mu.Unlock()
			if !pending {
				break
			}
			time.Sleep(200 * time.Millisecond)
			synctest.Wait()
		}

		started, destroyed, ended := b.snap()
		wantDestroyed := []string{"ins-cancel", "ins-gone"}
		b.mu.Lock()
		saved := b.saved
		b.mu.Unlock()
		if !slices.Equal(started, []string{"ins-ok"}) || helpers.Load() != 1 || saved.Spec.ID != "ins-ok" || saved.TokenHash == "" {
			t.Fatalf("started=%v helpers=%d saved=%+v", started, helpers.Load(), saved)
		}
		if !slices.Equal(destroyed, wantDestroyed) || !slices.Equal(ended, wantDestroyed) {
			t.Fatalf("destroyed=%v ended=%v, want %v", destroyed, ended, wantDestroyed)
		}
		req, err := a.request(t.Context())
		if err != nil || !slices.ContainsFunc(req.Instances, func(s api.InstanceStatus) bool {
			return s.ID == blocked && s.Phase == api.PhaseFailed && strings.Contains(s.Message, "could not save")
		}) {
			t.Fatalf("sync request=%+v err=%v", req.Instances, err)
		}
		a.mu.Lock()
		n, k, g := a.instances[blocked], a.instances["ins-kept"], a.instances["ins-gone"]
		if n == nil || !n.gone || !n.destroyed || n.assignment != nil || n.set(api.PhaseRunning, "") {
			t.Fatalf("ins-new=%+v, want terminal gone/destroyed/unassigned", n)
		}
		n.assign(asgn)
		if n.assignment != nil || k == nil || k.Status.Phase != api.PhaseRunning || g == nil || !g.gone || g.assignment != nil || a.instances["ins-cancel"] != nil {
			t.Errorf("unexpected state: new=%+v kept=%+v gone=%+v cancel=%+v", n, k, g, a.instances["ins-cancel"])
		}
		a.mu.Unlock()
		keptReq := post("")
		keptReq.Header.Set("X-Runherd-Token", "ins-kept")
		if _, err := a.caller(keptReq); err != nil || a.VMs() != 2 {
			t.Errorf("caller(ins-kept)=%v VMs=%d, want nil and 2", err, a.VMs())
		}

		// Re-apply must not recreate ins-new or log another save error.
		a.apply(t.Context(), resp)
		synctest.Wait()
		if started, _, _ = b.snap(); !slices.Equal(started, []string{"ins-ok"}) || helpers.Load() != 1 || strings.Count(logs.String(), "could not save the state of a VM") != 1 {
			t.Fatalf("re-apply retried: started=%v helpers=%d logs:\n%s", started, helpers.Load(), logs.String())
		}

		// Dropping ins-new removes it without Destroy, Cache.Ended, or touching the blocking dir.
		a.apply(t.Context(), &api.SyncResponse{Revision: "rev-2", Instances: []api.InstanceSpec{{ID: "ins-kept", BootSeconds: 60}, {ID: "ins-ok", BootSeconds: 60}}})
		synctest.Wait()
		if _, destroyed, ended = b.snap(); !slices.Equal(destroyed, wantDestroyed) || !slices.Equal(ended, wantDestroyed) {
			t.Errorf("after drop destroyed=%v ended=%v", destroyed, ended)
		}
		if st, err := os.Stat(filepath.Join(vmDir, blocked+".json", "keep")); err != nil || !st.IsDir() || strings.Contains(logs.String(), "could not remove a VM record") {
			t.Errorf("blocking path altered or remove error logged: st=%v err=%v logs:\n%s", st, err, logs.String())
		}
		a.mu.Lock()
		left := len(a.instances)
		a.mu.Unlock()
		if a.VMs() != 2 || left != 2 {
			t.Errorf("after drop VMs=%d instances=%d, want 2 and 2", a.VMs(), left)
		}
	})
}
