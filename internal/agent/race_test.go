package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/vm"
)

type blockingDestroyBackend struct {
	vm.Backend
	started      chan string
	release      chan struct{}
	startGate    chan struct{}
	startEntered chan struct{}
	mu           sync.Mutex
	failNext     int
	destroyed    []string
}

func (b *blockingDestroyBackend) Start(context.Context, vm.Spec) error {
	if b.startEntered != nil {
		b.startEntered <- struct{}{}
	}
	if b.startGate != nil {
		<-b.startGate
	}
	return nil
}

func (b *blockingDestroyBackend) Destroy(_ context.Context, id string) error {
	select {
	case b.started <- id:
	default:
	}
	if b.release != nil {
		<-b.release
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failNext > 0 {
		b.failNext--
		return errors.New("destroy failed")
	}
	b.destroyed = append(b.destroyed, id)
	return nil
}

func (b *blockingDestroyBackend) Images() vm.Images                          { return noImages{} }
func (b *blockingDestroyBackend) Configure(context.Context, api.Reach) error { return nil }
func (b *blockingDestroyBackend) List(context.Context) ([]vm.State, error)   { return nil, nil }

type attachGateCache struct {
	Cache
	waitForCancel chan struct{}
	mu            sync.Mutex
	finishes      []bool
	serial        string
}

func (c *attachGateCache) PrepareVolume(ctx context.Context, _ string, r api.AttachRequest) (api.AttachResponse, string, func(bool), error) {
	if c.waitForCancel != nil {
		close(c.waitForCancel)
		<-ctx.Done()
		return api.AttachResponse{}, "", nil, ctx.Err()
	}
	serial := c.serial
	if serial == "" {
		serial = r.Key
	}
	finish := func(ok bool) {
		c.mu.Lock()
		c.finishes = append(c.finishes, ok)
		c.mu.Unlock()
	}
	return api.AttachResponse{Hit: true, MatchedKey: r.Key, Serial: serial, Size: 128}, "/cache/" + serial, finish, nil
}

func (c *attachGateCache) Ended(string)                  {}
func (c *attachGateCache) SetReplicas([]api.ReplicaSpec) {}

type gateAttachBackend struct {
	vm.Backend
	entered   chan vm.Disk
	release   chan error
	active    atomic.Int32
	maxActive atomic.Int32
	mu        sync.Mutex
	calls     []vm.Disk
	err       error
}

func (b *gateAttachBackend) Attach(ctx context.Context, _ string, d vm.Disk) error {
	cur := b.active.Add(1)
	for {
		prev := b.maxActive.Load()
		if cur <= prev || b.maxActive.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer b.active.Add(-1)

	b.mu.Lock()
	b.calls = append(b.calls, d)
	err := b.err
	b.mu.Unlock()
	if b.entered != nil {
		b.entered <- d
	}
	if b.release != nil {
		select {
		case err = <-b.release:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	return err
}

func TestUnwantedBlocksHandOutAndJobStartedSynchronously(t *testing.T) {
	vmDir := t.TempDir()
	b := &blockingDestroyBackend{
		started: make(chan string, 4),
		release: make(chan struct{}),
	}
	cache := &attachGateCache{}
	a := &Agent{
		Options:   Options{Backend: b, Cache: cache, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	i := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-cancel", BootSeconds: 60},
		TokenHash: secrets.Hash("tok"),
		Status:    api.InstanceStatus{ID: "ins-cancel", Phase: api.PhaseReady},
		CreatedAt: time.Now(),
	})
	if err := i.store(); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.instances[i.Spec.ID] = i
	a.wanted = map[string]bool{i.Spec.ID: true}
	i.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{ServerURL: "https://github.com"}})
	a.mu.Unlock()

	// Confirmed cancellation marks Unwanted synchronously under lock while Destroy is blocked.
	a.apply(t.Context(), &api.SyncResponse{Revision: "rev-cancel", Instances: nil})
	<-b.started

	a.mu.Lock()
	if !i.Unwanted || !i.doneClosed {
		a.mu.Unlock()
		t.Fatalf("expected Unwanted=true and doneClosed=true before Destroy completes, got %+v", i)
	}
	i.assign(&api.Assignment{MaxSeconds: 120})
	a.mu.Unlock()

	if _, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), i); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("handOut after confirmed cancellation = %v, want conflict", err)
	}
	if _, err := a.jobStarted(post(`{"repository":"acme/site","started_at":"2026-12-30T00:00:00Z"}`), i); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("jobStarted after confirmed cancellation = %v, want conflict", err)
	}
	if _, err := a.attach(post(`{"key":"vol-1"}`), i); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("attach after confirmed cancellation = %v, want conflict", err)
	}
	if _, err := a.hello(post(`{"runner_version":"1.0"}`), i); err != nil {
		t.Fatalf("hello error = %v", err)
	}
	if _, err := a.listening(post(""), i); err != nil {
		t.Fatalf("listening error = %v", err)
	}
	a.mu.Lock()
	if !i.HandedAt.IsZero() || i.Status.Job != nil || i.Status.Listening {
		a.mu.Unlock()
		t.Fatalf("cancelled VM mutated: HandedAt=%v Job=%+v Listening=%v", i.HandedAt, i.Status.Job, i.Status.Listening)
	}
	a.mu.Unlock()

	// Persisted Unwanted survives agent restart/adoption even before first sync.
	data, err := os.ReadFile(filepath.Join(vmDir, "ins-cancel.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"unwanted":true`) {
		t.Fatalf("persisted record missing unwanted flag: %s", data)
	}
	restarted := &Agent{
		Options:   Options{Backend: b, Cache: cache, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	if err := restarted.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	ri := restarted.instances["ins-cancel"]
	if ri == nil || !ri.Unwanted || !ri.doneClosed {
		t.Fatalf("adopted cancelled VM = %+v, want Unwanted and doneClosed", ri)
	}
	if _, err := restarted.handOut(httptest.NewRequest(http.MethodGet, "/", nil), ri); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("restarted handOut = %v, want conflict", err)
	}

	close(b.release)
	for deadline := time.Now().Add(5 * time.Second); a.VMs() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("cancelled VM was not removed after Destroy completed")
		}
	}
}

func TestUnwantedBlocksJobStartedAfterHandOutAndWakesWaitingHandOut(t *testing.T) {
	b := &blockingDestroyBackend{
		started:      make(chan string, 4),
		release:      make(chan struct{}),
		startGate:    make(chan struct{}),
		startEntered: make(chan struct{}, 2),
	}
	a := &Agent{
		Options: Options{
			Backend:     b,
			VMDir:       t.TempDir(),
			Log:         slog.New(slog.DiscardHandler),
			GuestBinary: func(api.Platform) (string, error) { return "/guest", nil },
		},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}

	// Case 1: already handed out before cancellation; jobStarted arrives after confirmed cancellation.
	handed := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-handed", BootSeconds: 60},
		Status:    api.InstanceStatus{ID: "ins-handed", Phase: api.PhaseReady},
		CreatedAt: time.Now(),
	})
	// Case 2: waiting handOut with no assignment yet must wake immediately on cancellation.
	waiting := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-wait", BootSeconds: 60},
		Status:    api.InstanceStatus{ID: "ins-wait", Phase: api.PhaseReady},
		CreatedAt: time.Now(),
	})
	a.mu.Lock()
	a.instances[handed.Spec.ID] = handed
	a.instances[waiting.Spec.ID] = waiting
	a.wanted = map[string]bool{handed.Spec.ID: true, waiting.Spec.ID: true}
	handed.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{}})
	// Case 3: VM still busy in Start when cancelled must still be marked Unwanted synchronously.
	starting := a.create(t.Context(), api.InstanceSpec{ID: "ins-start", BootSeconds: 60})
	a.mu.Unlock()

	if _, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), handed); err != nil {
		t.Fatalf("initial handOut failed: %v", err)
	}

	waitErr := make(chan error, 1)
	go func() {
		_, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), waiting)
		waitErr <- err
	}()
	// Persisting the initial record can outlast a fixed delay. Ensure
	// cancellation actually overlaps Backend.Start, as the relist below
	// only models a server response while the old VM is still busy.
	select {
	case <-b.startEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("VM never entered Backend.Start")
	}

	a.apply(t.Context(), &api.SyncResponse{Revision: "rev-drop", Instances: nil})

	select {
	case err := <-waitErr:
		if !httpjson.IsCode(err, api.CodeConflict) {
			t.Fatalf("waiting handOut returned %v, want conflict", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting handOut did not wake on cancellation")
	}

	if _, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), handed); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("retried handOut after cancellation = %v, want conflict", err)
	}
	if _, err := a.jobStarted(post(`{"repository":"acme/site","started_at":"2026-12-30T00:00:00Z"}`), handed); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("jobStarted after cancellation = %v, want conflict", err)
	}
	if _, err := a.jobStarted(post(`{"repository":"acme/site","started_at":"2026-12-30T00:00:00Z"}`), starting); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("jobStarted while starting+cancelled = %v, want conflict", err)
	}

	// Re-listing an already-cancelled VM while Start/Destroy is in flight must not assign it.
	a.apply(t.Context(), &api.SyncResponse{
		Revision:  "rev-relist",
		Instances: []api.InstanceSpec{{ID: "ins-start", BootSeconds: 60, Assignment: &api.Assignment{MaxSeconds: 60}}},
	})
	a.mu.Lock()
	if starting.assignment != nil || !starting.Unwanted {
		a.mu.Unlock()
		t.Fatalf("cancelled busy VM accepted assignment: %+v", starting)
	}
	a.mu.Unlock()

	close(b.startGate)
	close(b.release)
	for deadline := time.Now().Add(5 * time.Second); a.VMs() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("VMs left after unblock: %d", a.VMs())
		}
	}
}

func TestCancelInFlightVolume(t *testing.T) {
	for _, step := range []string{"prepare", "attach"} {
		t.Run(step, func(t *testing.T) {
			c := &attachGateCache{}
			b := &gateAttachBackend{entered: make(chan vm.Disk, 1), release: make(chan error)}
			if step == "prepare" {
				c.waitForCancel = make(chan struct{})
			}
			a := &Agent{Options: Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)}, instances: map[string]*instance{}}
			i := a.newInstance(record{Spec: api.InstanceSpec{ID: "ins-1"}, Status: api.InstanceStatus{ID: "ins-1", Phase: api.PhaseRunning}})
			done := make(chan error, 1)
			go func() {
				_, err := a.attach(post(`{"key":"volume"}`).WithContext(t.Context()), i)
				done <- err
			}()
			select {
			case <-b.entered:
			case <-c.waitForCancel:
			case <-time.After(3 * time.Second):
				t.Fatal("volume operation did not start")
			}
			a.mu.Lock()
			i.cancel()
			a.mu.Unlock()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("attach returned %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("operation continued after the VM was cancelled")
			}
			if step == "attach" && !slices.Equal(c.finishes, []bool{false}) {
				t.Fatalf("finish calls = %v", c.finishes)
			}
		})
	}
}

func waitForAttachWaiter(t *testing.T, a *Agent, i *instance) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		a.mu.Lock()
		waiting := i.attachWait != nil
		a.mu.Unlock()
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("second attach request did not reach lockAttach wait")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAttachConcurrentNoFalseSuccessAndReleasesFailedPin(t *testing.T) {
	t.Run("first fails then second fails without false success", func(t *testing.T) {
		c := &attachGateCache{serial: "rh001"}
		b := &gateAttachBackend{
			entered: make(chan vm.Disk, 2),
			release: make(chan error, 2),
		}
		a := &Agent{Options: Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)}, instances: map[string]*instance{}}
		i := a.newInstance(record{Spec: api.InstanceSpec{ID: "ins-1"}, Status: api.InstanceStatus{ID: "ins-1", Phase: api.PhaseRunning}})

		errs := make(chan error, 2)
		go func() {
			_, err := a.attach(post(`{"key":"vol-a"}`), i)
			errs <- err
		}()
		<-b.entered

		go func() {
			_, err := a.attach(post(`{"key":"vol-b"}`), i)
			errs <- err
		}()
		waitForAttachWaiter(t, a, i)
		// Second request must stay blocked rather than returning premature success.
		select {
		case err := <-errs:
			t.Fatalf("concurrent attach returned before first completed: %v", err)
		default:
		}

		b.release <- vm.ErrUnsupported
		<-b.entered
		b.release <- vm.ErrUnsupported

		for range 2 {
			if err := <-errs; !httpjson.IsCode(err, api.CodeUnsupported) {
				t.Fatalf("attach err = %v, want unsupported", err)
			}
		}
		if b.maxActive.Load() != 1 || len(i.attached) != 0 {
			t.Fatalf("maxActive=%d attached=%v, want 1 and empty", b.maxActive.Load(), i.attached)
		}
		c.mu.Lock()
		finishes := slices.Clone(c.finishes)
		c.mu.Unlock()
		if !slices.Equal(finishes, []bool{false, false}) {
			t.Fatalf("finishes = %v, want [false false]", finishes)
		}
	})

	t.Run("first succeeds then second returns own MatchedKey without second attach", func(t *testing.T) {
		c := &attachGateCache{serial: "rh002"}
		b := &gateAttachBackend{
			entered: make(chan vm.Disk, 2),
			release: make(chan error, 2),
		}
		a := &Agent{Options: Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)}, instances: map[string]*instance{}}
		i := a.newInstance(record{Spec: api.InstanceSpec{ID: "ins-2"}, Status: api.InstanceStatus{ID: "ins-2", Phase: api.PhaseRunning}})

		type res struct {
			key  string
			resp api.AttachResponse
			err  error
		}
		out := make(chan res, 2)
		call := func(key string) {
			v, err := a.attach(post(`{"key":"`+key+`"}`), i)
			var r api.AttachResponse
			if err == nil {
				r = v.(api.AttachResponse)
			}
			out <- res{key, r, err}
		}
		go call("vol-1")
		<-b.entered
		go call("vol-2")
		waitForAttachWaiter(t, a, i)

		select {
		case r := <-out:
			t.Fatalf("concurrent attach returned before first succeeded: %+v", r)
		default:
		}

		b.release <- nil
		gotKeys := map[string]string{}
		for range 2 {
			r := <-out
			if r.err != nil || !r.resp.Hit || r.resp.Serial != "rh002" {
				t.Fatalf("attach result = %+v", r)
			}
			gotKeys[r.key] = r.resp.MatchedKey
		}
		if gotKeys["vol-1"] != "vol-1" || gotKeys["vol-2"] != "vol-2" {
			t.Fatalf("MatchedKeys = %v, want each caller's own key", gotKeys)
		}
		b.mu.Lock()
		nCalls := len(b.calls)
		b.mu.Unlock()
		c.mu.Lock()
		finishes := slices.Clone(c.finishes)
		c.mu.Unlock()
		if nCalls != 1 || len(i.attached) != 1 || !slices.Equal(finishes, []bool{true, false}) {
			t.Fatalf("calls=%d attached=%v finishes=%v, want 1, 1, [true false]", nCalls, i.attached, finishes)
		}
	})

	t.Run("different serials serialize Backend.Attach per VM", func(t *testing.T) {
		b := &gateAttachBackend{
			entered: make(chan vm.Disk, 2),
			release: make(chan error, 2),
		}
		c := &attachGateCache{}
		a := &Agent{Options: Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)}, instances: map[string]*instance{}}
		i := a.newInstance(record{Spec: api.InstanceSpec{ID: "ins-3"}, Status: api.InstanceStatus{ID: "ins-3", Phase: api.PhaseRunning}})

		errs := make(chan error, 2)
		go func() { _, err := a.attach(post(`{"key":"s1"}`), i); errs <- err }()
		<-b.entered
		go func() { _, err := a.attach(post(`{"key":"s2"}`), i); errs <- err }()
		waitForAttachWaiter(t, a, i)
		if b.active.Load() != 1 {
			t.Fatalf("concurrent Backend.Attach active=%d, want 1", b.active.Load())
		}
		b.release <- nil
		<-b.entered
		b.release <- nil
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatalf("attach err = %v", err)
			}
		}
		if b.maxActive.Load() != 1 || len(i.attached) != 2 {
			t.Fatalf("maxActive=%d attached=%v", b.maxActive.Load(), i.attached)
		}
	})
}

type blockingConfigBackend struct {
	vm.Backend
	configureEntered chan struct{}
	configureRelease chan struct{}
	wantEntered      chan struct{}
	wantRelease      chan struct{}
	destroyStarted   chan string
	destroyRelease   chan struct{}
}

func (b *blockingConfigBackend) Configure(context.Context, api.Reach) error {
	if b.configureEntered != nil {
		close(b.configureEntered)
	}
	if b.configureRelease != nil {
		<-b.configureRelease
	}
	return nil
}

func (b *blockingConfigBackend) Images() vm.Images { return blockingImages{b} }

func (b *blockingConfigBackend) Destroy(_ context.Context, id string) error {
	if b.destroyStarted != nil {
		select {
		case b.destroyStarted <- id:
		default:
		}
	}
	if b.destroyRelease != nil {
		<-b.destroyRelease
	}
	return nil
}

type blockingImages struct{ b *blockingConfigBackend }

func (bi blockingImages) Want(api.AgentSettings) {
	if bi.b.wantEntered != nil {
		close(bi.b.wantEntered)
	}
	if bi.b.wantRelease != nil {
		<-bi.b.wantRelease
	}
}

func (blockingImages) States() []api.ImageState { return nil }

func TestApplyCancelsBeforeConfigureAndImages(t *testing.T) {
	for _, blockOn := range []string{"configure", "images"} {
		t.Run(blockOn, func(t *testing.T) {
			b := &blockingConfigBackend{
				destroyStarted: make(chan string, 2),
				destroyRelease: make(chan struct{}),
			}
			if blockOn == "configure" {
				b.configureEntered = make(chan struct{})
				b.configureRelease = make(chan struct{})
			} else {
				b.wantEntered = make(chan struct{})
				b.wantRelease = make(chan struct{})
			}
			c := &attachGateCache{waitForCancel: make(chan struct{})}
			a := &Agent{
				Options:   Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
				wake:      make(chan struct{}, 1),
				instances: map[string]*instance{},
				revision:  "rev-1",
			}
			cancelVM := a.newInstance(record{
				Spec:      api.InstanceSpec{ID: "ins-cancel", BootSeconds: 60},
				Status:    api.InstanceStatus{ID: "ins-cancel", Phase: api.PhaseReady},
				CreatedAt: time.Now(),
			})
			keepVM := a.newInstance(record{
				Spec:      api.InstanceSpec{ID: "ins-keep", BootSeconds: 60},
				Status:    api.InstanceStatus{ID: "ins-keep", Phase: api.PhaseReady},
				CreatedAt: time.Now(),
			})
			if err := cancelVM.store(); err != nil {
				t.Fatal(err)
			}
			a.mu.Lock()
			a.instances[cancelVM.Spec.ID] = cancelVM
			a.instances[keepVM.Spec.ID] = keepVM
			a.wanted = map[string]bool{cancelVM.Spec.ID: true, keepVM.Spec.ID: true}
			cancelVM.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{}})
			a.mu.Unlock()

			attachErr := make(chan error, 1)
			go func() {
				_, err := a.attach(post(`{"key":"vol"}`).WithContext(t.Context()), cancelVM)
				attachErr <- err
			}()
			<-c.waitForCancel

			applyDone := make(chan struct{})
			go func() {
				defer close(applyDone)
				a.apply(t.Context(), &api.SyncResponse{
					Revision:  "rev-2",
					Instances: []api.InstanceSpec{{ID: "ins-keep", BootSeconds: 60}},
				})
			}()

			if blockOn == "configure" {
				<-b.configureEntered
			} else {
				<-b.wantEntered
			}

			// While Configure / Images().Want is blocked, cancellation must already be active.
			a.mu.Lock()
			if !cancelVM.Unwanted || !cancelVM.doneClosed || keepVM.Unwanted || a.revision != "rev-1" {
				a.mu.Unlock()
				t.Fatalf("unexpected state while %s blocked: cancel=%+v keep=%+v rev=%q", blockOn, cancelVM.Unwanted, keepVM.Unwanted, a.revision)
			}
			a.mu.Unlock()

			if _, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), cancelVM); !httpjson.IsCode(err, api.CodeConflict) {
				t.Fatalf("handOut while %s blocked = %v, want conflict", blockOn, err)
			}
			if _, err := a.jobStarted(post(`{"repository":"acme/site","started_at":"2026-12-30T00:00:00Z"}`), cancelVM); !httpjson.IsCode(err, api.CodeConflict) {
				t.Fatalf("jobStarted while %s blocked = %v, want conflict", blockOn, err)
			}
			select {
			case err := <-attachErr:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("in-flight attach returned %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("in-flight attach was not cancelled while %s blocked", blockOn)
			}
			select {
			case id := <-b.destroyStarted:
				if id != "ins-cancel" {
					t.Fatalf("unexpected destroy target %q", id)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("Destroy did not start while %s blocked", blockOn)
			}

			if blockOn == "configure" {
				close(b.configureRelease)
			} else {
				close(b.wantRelease)
			}
			<-applyDone
			close(b.destroyRelease)

			a.mu.Lock()
			rev := a.revision
			a.mu.Unlock()
			if rev != "rev-2" {
				t.Fatalf("revision after apply = %q, want rev-2", rev)
			}
			for deadline := time.Now().Add(2 * time.Second); a.VMs() != 1; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("expected only ins-keep left, got %d VMs", a.VMs())
				}
			}
		})
	}
}

func TestCancelPersistFailureInvalidatesAndRetries(t *testing.T) {
	t.Run("stale regular record invalidated when cancel save and destroy fail", func(t *testing.T) {
		vmDir := t.TempDir()
		b := &blockingDestroyBackend{started: make(chan string, 4), failNext: 2}
		a := &Agent{
			Options:   Options{Backend: b, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)},
			wake:      make(chan struct{}, 1),
			instances: map[string]*instance{},
		}
		i := a.newInstance(record{
			Spec:      api.InstanceSpec{ID: "ins-cancel", BootSeconds: 60},
			TokenHash: secrets.Hash("tok"),
			Status:    api.InstanceStatus{ID: "ins-cancel", Phase: api.PhaseRunning},
			CreatedAt: time.Now(),
			HandedAt:  time.Now(),
		})
		if err := i.store(); err != nil {
			t.Fatal(err)
		}
		i.save = func(record) error { return errors.New("disk full") }
		a.mu.Lock()
		a.instances[i.Spec.ID] = i
		a.wanted = map[string]bool{i.Spec.ID: true}
		a.mu.Unlock()

		a.apply(t.Context(), &api.SyncResponse{Revision: "rev-cancel", Instances: nil})
		<-b.started

		if _, err := os.Stat(filepath.Join(vmDir, "ins-cancel.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale non-unwanted record should have been invalidated, stat err=%v", err)
		}

		// Simulate restart while VM is still running and backend Destroy fails again.
		restarted := &Agent{
			Options:   Options{Backend: &adoptListBackend{vms: []vm.State{{ID: "ins-cancel", Running: true}}, failDestroy: 1}, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)},
			wake:      make(chan struct{}, 1),
			instances: map[string]*instance{},
		}
		if err := restarted.adopt(t.Context()); err != nil {
			t.Fatalf("adopt failed: %v", err)
		}
		ri := restarted.instances["ins-cancel"]
		if ri == nil || !ri.Unwanted || !ri.Status.Phase.Ended() || !ri.destroyed || ri.gone {
			t.Fatalf("restarted orphan = %+v, want unwanted failed destroyed=true gone=false", ri)
		}
		if _, err := restarted.jobStarted(post(`{"repository":"acme/site","started_at":"2026-12-30T00:00:00Z"}`), ri); !httpjson.IsCode(err, api.CodeConflict) {
			t.Fatalf("jobStarted on restarted orphan = %v, want conflict", err)
		}
		if _, err := restarted.handOut(httptest.NewRequest(http.MethodGet, "/", nil), ri); !httpjson.IsCode(err, api.CodeConflict) {
			t.Fatalf("handOut on restarted orphan = %v, want conflict", err)
		}
	})

	t.Run("when save and remove both fail, retry persists unwanted on recovery", func(t *testing.T) {
		vmDir := t.TempDir()
		release := make(chan struct{})
		b := &blockingDestroyBackend{started: make(chan string, 4), failNext: 2}
		a := &Agent{
			Options:   Options{Backend: b, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)},
			wake:      make(chan struct{}, 1),
			instances: map[string]*instance{},
		}
		i := a.newInstance(record{
			Spec:      api.InstanceSpec{ID: "ins-ro", BootSeconds: 60},
			Status:    api.InstanceStatus{ID: "ins-ro", Phase: api.PhaseRunning},
			CreatedAt: time.Now(),
		})
		origSave := i.save
		if err := origSave(i.record); err != nil {
			t.Fatal(err)
		}
		var failSave atomic.Bool
		failSave.Store(true)
		i.save = func(r record) error {
			if failSave.Load() {
				return errors.New("read-only fs")
			}
			return origSave(r)
		}
		i.remove = func() error { return errors.New("read-only fs") }
		a.mu.Lock()
		a.instances[i.Spec.ID] = i
		a.wanted = map[string]bool{i.Spec.ID: true}
		a.mu.Unlock()

		ctx, cancel := context.WithCancel(t.Context())
		a.apply(ctx, &api.SyncResponse{Revision: "rev-ro", Instances: nil})
		<-b.started
		// Cancel retry sleep so destroy finishes quickly in this test.
		cancel()

		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			a.mu.Lock()
			busy := i.busy
			dirty := i.seq > i.savedSeq
			persisted := i.unwantedPersisted
			a.mu.Unlock()
			if !busy {
				if !dirty || persisted {
					t.Fatalf("expected unsaved unwanted state after failed save+remove: dirty=%v persisted=%v", dirty, persisted)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("destroy attempt did not settle")
			}
		}

		// Filesystem recovers; next sweep retries and persists unwanted:true even while Destroy still fails.
		failSave.Store(false)
		b.release = release
		ctx2, cancel2 := context.WithCancel(t.Context())
		defer cancel2()
		a.mu.Lock()
		a.sweep(ctx2)
		a.mu.Unlock()
		<-b.started

		data, err := os.ReadFile(filepath.Join(vmDir, "ins-ro.json"))
		if err != nil || !strings.Contains(string(data), `"unwanted":true`) {
			t.Fatalf("retry did not persist unwanted:true before second Destroy (err=%v data=%s)", err, data)
		}
		a.mu.Lock()
		persisted := i.unwantedPersisted
		a.mu.Unlock()
		if !persisted {
			t.Fatal("expected unwantedPersisted=true after successful retry")
		}
		cancel2()
		close(release)
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			a.mu.Lock()
			busy := i.busy
			a.mu.Unlock()
			if !busy {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("second destroy attempt did not settle")
			}
		}
	})

	t.Run("invalidateRecord never removes non-regular path", func(t *testing.T) {
		vmDir := t.TempDir()
		keep := filepath.Join(vmDir, "ins-dir.json", "keep")
		if err := os.MkdirAll(keep, 0o700); err != nil {
			t.Fatal(err)
		}
		a := &Agent{Options: Options{VMDir: vmDir, Log: slog.New(slog.DiscardHandler)}}
		i := a.newInstance(record{Spec: api.InstanceSpec{ID: "ins-dir"}})
		a.invalidateRecord(i)
		if st, err := os.Stat(keep); err != nil || !st.IsDir() {
			t.Fatalf("non-regular path was modified: st=%v err=%v", st, err)
		}
	})
}

func TestPersistDoesNotHoldAgentLock(t *testing.T) {
	vmDir := t.TempDir()
	b := &blockingDestroyBackend{started: make(chan string, 4), release: make(chan struct{})}
	a := &Agent{
		Options:   Options{Backend: b, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	slow := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-slow", BootSeconds: 60},
		Status:    api.InstanceStatus{ID: "ins-slow", Phase: api.PhaseRunning},
		CreatedAt: time.Now(),
	})
	other := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-other", BootSeconds: 60},
		TokenHash: secrets.Hash("other-tok"),
		Status:    api.InstanceStatus{ID: "ins-other", Phase: api.PhaseBooting},
		CreatedAt: time.Now(),
	})
	saveEntered := make(chan struct{}, 1)
	saveRelease := make(chan struct{})
	var writes atomic.Int32
	slow.save = func(r record) error {
		if writes.Add(1) == 1 {
			saveEntered <- struct{}{}
			<-saveRelease
		}
		return nil
	}
	a.mu.Lock()
	a.instances[slow.Spec.ID] = slow
	a.instances[other.Spec.ID] = other
	a.wanted = map[string]bool{slow.Spec.ID: true, other.Spec.ID: true}
	a.mu.Unlock()

	a.apply(t.Context(), &api.SyncResponse{
		Revision:  "rev-1",
		Instances: []api.InstanceSpec{{ID: "ins-other", BootSeconds: 60}},
	})
	<-saveEntered

	// While slow.save is blocked, Agent.mu must remain free for other VMs.
	req := post(`{"runner_version":"1.0"}`)
	req.Header.Set("X-Runherd-Token", "other-tok")
	callerInst, err := a.caller(req)
	if err != nil || callerInst != other {
		t.Fatalf("caller blocked or failed: inst=%v err=%v", callerInst, err)
	}
	if _, err := a.hello(req, other); err != nil {
		t.Fatalf("hello failed: %v", err)
	}
	if n := a.VMs(); n != 2 {
		t.Fatalf("VMs() = %d, want 2", n)
	}

	close(saveRelease)
	close(b.release)
	for deadline := time.Now().Add(2 * time.Second); a.VMs() != 1; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("expected ins-slow removed, got %d VMs", a.VMs())
		}
	}
}

type attachDestroyBackend struct {
	vm.Backend
	attachEntered chan struct{}
	attachRelease chan error
	activeAttach  atomic.Int32
	activeDestroy atomic.Int32
	overlap       atomic.Bool
	mu            sync.Mutex
	order         []string
	onAttach      func()
}

func (b *attachDestroyBackend) Attach(ctx context.Context, _ string, _ vm.Disk) error {
	b.activeAttach.Add(1)
	if b.activeDestroy.Load() > 0 {
		b.overlap.Store(true)
	}
	b.mu.Lock()
	b.order = append(b.order, "attach-enter")
	b.mu.Unlock()
	if b.attachEntered != nil {
		b.attachEntered <- struct{}{}
	}
	var err error
	if b.attachRelease != nil {
		err = <-b.attachRelease
	}
	if b.onAttach != nil {
		b.onAttach()
	}
	b.mu.Lock()
	b.order = append(b.order, "attach-exit")
	b.mu.Unlock()
	b.activeAttach.Add(-1)
	return err
}

func (b *attachDestroyBackend) Destroy(_ context.Context, _ string) error {
	b.activeDestroy.Add(1)
	if b.activeAttach.Load() > 0 {
		b.overlap.Store(true)
	}
	b.mu.Lock()
	b.order = append(b.order, "destroy-enter")
	b.mu.Unlock()
	b.activeDestroy.Add(-1)
	return nil
}

func (b *attachDestroyBackend) Images() vm.Images                          { return noImages{} }
func (b *attachDestroyBackend) Configure(context.Context, api.Reach) error { return nil }

type orderingCache struct {
	Cache
	mu       sync.Mutex
	order    *[]string
	finishes []bool
}

func (c *orderingCache) PrepareVolume(_ context.Context, _ string, r api.AttachRequest) (api.AttachResponse, string, func(bool), error) {
	return api.AttachResponse{Hit: true, MatchedKey: r.Key, Serial: r.Key}, "/cache/" + r.Key, func(ok bool) {
		c.mu.Lock()
		c.finishes = append(c.finishes, ok)
		if c.order != nil {
			*c.order = append(*c.order, "finish")
		}
		c.mu.Unlock()
	}, nil
}

func (c *orderingCache) Ended(string)                  {}
func (c *orderingCache) SetReplicas([]api.ReplicaSpec) {}

func TestAttachSerializedWithDestroyAndNoFalseSuccess(t *testing.T) {
	t.Run("destroy waits for in-flight attach and late nil does not publish", func(t *testing.T) {
		b := &attachDestroyBackend{
			attachEntered: make(chan struct{}, 1),
			attachRelease: make(chan error, 1),
		}
		c := &orderingCache{order: &b.order}
		a := &Agent{
			Options:   Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
			wake:      make(chan struct{}, 1),
			instances: map[string]*instance{},
		}
		i := a.newInstance(record{
			Spec:      api.InstanceSpec{ID: "ins-1", BootSeconds: 60},
			Status:    api.InstanceStatus{ID: "ins-1", Phase: api.PhaseRunning},
			CreatedAt: time.Now(),
		})
		a.mu.Lock()
		a.instances[i.Spec.ID] = i
		a.wanted = map[string]bool{i.Spec.ID: true}
		a.mu.Unlock()

		attachErr := make(chan error, 1)
		go func() {
			_, err := a.attach(post(`{"key":"vol"}`), i)
			attachErr <- err
		}()
		<-b.attachEntered

		// Cancel while Attach is in flight. Destroy must wait until Attach exits.
		a.apply(t.Context(), &api.SyncResponse{Revision: "rev-cancel", Instances: nil})
		a.mu.Lock()
		pending := i.destroyPending
		busy := i.busy
		a.mu.Unlock()
		if !pending || busy {
			t.Fatalf("expected destroyPending=true busy=false while attach active, got pending=%v busy=%v", pending, busy)
		}

		// Simulate backend ignoring cancellation and returning nil.
		b.attachRelease <- nil
		err := <-attachErr
		if !httpjson.IsCode(err, api.CodeConflict) && !errors.Is(err, context.Canceled) {
			t.Fatalf("late attach returned %v, want conflict or canceled", err)
		}

		for deadline := time.Now().Add(2 * time.Second); a.VMs() != 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("VM was not destroyed after attach exited")
			}
		}

		c.mu.Lock()
		finishes := slices.Clone(c.finishes)
		order := slices.Clone(b.order)
		c.mu.Unlock()
		if b.overlap.Load() {
			t.Fatalf("Attach and Destroy overlapped: order=%v", order)
		}
		if !slices.Equal(finishes, []bool{true}) || !i.attached["vol"] {
			t.Fatalf("finishes=%v attached=%v, want [true] and vol attached", finishes, i.attached)
		}
		wantOrder := []string{"attach-enter", "attach-exit", "finish", "destroy-enter"}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("order=%v, want %v", order, wantOrder)
		}
	})

	t.Run("request context cancellation before attach returns prevents publish", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		b := &attachDestroyBackend{onAttach: cancel}
		c := &orderingCache{}
		a := &Agent{
			Options:   Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
			wake:      make(chan struct{}, 1),
			instances: map[string]*instance{},
		}
		i := a.newInstance(record{Spec: api.InstanceSpec{ID: "ins-ctx"}, Status: api.InstanceStatus{ID: "ins-ctx", Phase: api.PhaseRunning}})

		_, err := a.attach(post(`{"key":"vol"}`).WithContext(ctx), i)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("attach err = %v, want context.Canceled", err)
		}
		c.mu.Lock()
		finishes := slices.Clone(c.finishes)
		c.mu.Unlock()
		if !slices.Equal(finishes, []bool{true}) || !i.attached["vol"] {
			t.Fatalf("finishes=%v attached=%v, want [true] and vol attached", finishes, i.attached)
		}
	})
}

type adoptListBackend struct {
	vm.Backend
	Cache
	mu          sync.Mutex
	vms         []vm.State
	failDestroy int
	destroyed   []string
	started     []string
	ended       []string
}

func (b *adoptListBackend) List(context.Context) ([]vm.State, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.vms), nil
}

func (b *adoptListBackend) Destroy(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.destroyed = append(b.destroyed, id)
	if b.failDestroy > 0 {
		b.failDestroy--
		return errors.New("busy destroying")
	}
	b.vms = slices.DeleteFunc(b.vms, func(v vm.State) bool { return v.ID == id })
	return nil
}

func (b *adoptListBackend) Start(_ context.Context, s vm.Spec) error {
	b.mu.Lock()
	b.started = append(b.started, s.ID)
	b.mu.Unlock()
	return nil
}

func (b *adoptListBackend) Images() vm.Images                          { return noImages{} }
func (b *adoptListBackend) Configure(context.Context, api.Reach) error { return nil }
func (b *adoptListBackend) Ended(id string) {
	b.mu.Lock()
	b.ended = append(b.ended, id)
	b.mu.Unlock()
}
func (b *adoptListBackend) Tiers() []api.TierState        { return nil }
func (b *adoptListBackend) SetReplicas([]api.ReplicaSpec) {}

func TestAdoptRetainsUnreadableRecordAndRetriesOrphan(t *testing.T) {
	t.Run("IO error retains record and does not destroy VM", func(t *testing.T) {
		vmDir := t.TempDir()
		keep := filepath.Join(vmDir, "ins-io.json", "keep")
		if err := os.MkdirAll(keep, 0o700); err != nil {
			t.Fatal(err)
		}
		b := &adoptListBackend{vms: []vm.State{{ID: "ins-io", Running: true}}}
		a := &Agent{
			Options:   Options{Backend: b, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)},
			instances: map[string]*instance{},
		}
		err := a.adopt(t.Context())
		if err == nil || !strings.Contains(err.Error(), "ins-io.json") {
			t.Fatalf("adopt err = %v, want read error mentioning ins-io.json", err)
		}
		if st, statErr := os.Stat(keep); statErr != nil || !st.IsDir() {
			t.Fatalf("unreadable record was deleted: st=%v err=%v", st, statErr)
		}
		b.mu.Lock()
		destroyed := slices.Clone(b.destroyed)
		b.mu.Unlock()
		if len(destroyed) != 0 {
			t.Fatalf("unexpected Destroy on unreadable record: %v", destroyed)
		}
	})

	t.Run("corrupt record removed and failed orphan destroy is tracked and retried", func(t *testing.T) {
		vmDir := t.TempDir()
		corruptPath := filepath.Join(vmDir, "ins-orphan.json")
		if err := os.WriteFile(corruptPath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		b := &adoptListBackend{
			vms:         []vm.State{{ID: "ins-orphan", Running: true}},
			failDestroy: 1,
		}
		a := &Agent{
			Options: Options{
				Backend: b, VMDir: vmDir, Cache: b, Log: slog.New(slog.DiscardHandler),
				GuestBinary: func(api.Platform) (string, error) { return "/guest", nil },
				Facts:       func(context.Context) (api.Facts, error) { return api.Facts{}, nil },
				State:       func() api.AgentState { return api.AgentState{} },
			},
			wake:      make(chan struct{}, 1),
			instances: map[string]*instance{},
		}
		if err := a.adopt(t.Context()); err != nil {
			t.Fatalf("adopt failed: %v", err)
		}
		if _, err := os.Stat(corruptPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("corrupt record should have been removed: err=%v", err)
		}
		if a.VMs() != 1 {
			t.Fatalf("VMs() = %d, want 1 for retained orphan", a.VMs())
		}
		req, err := a.request(t.Context())
		if err != nil || !slices.ContainsFunc(req.Instances, func(s api.InstanceStatus) bool {
			return s.ID == "ins-orphan" && s.Phase == api.PhaseFailed && strings.Contains(s.Message, "busy destroying")
		}) {
			t.Fatalf("orphan not surfaced in sync request: req=%+v err=%v", req.Instances, err)
		}

		// Server listing the same ID must NOT start a duplicate VM while the orphan lives.
		a.apply(t.Context(), &api.SyncResponse{
			Revision:  "rev-1",
			Instances: []api.InstanceSpec{{ID: "ins-orphan", BootSeconds: 60}},
		})
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			b.mu.Lock()
			endedLen := len(b.ended)
			b.mu.Unlock()
			if a.VMs() == 0 && endedLen > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("orphan was not retried/destroyed or Cache.Ended not called, VMs=%d ended=%d", a.VMs(), endedLen)
			}
		}
		// Even after cleanup finishes, a repeated desired ID must return
		// the terminal status until a sync acknowledges its removal.
		a.apply(t.Context(), &api.SyncResponse{
			Revision: "rev-2", Instances: []api.InstanceSpec{{ID: "ins-orphan", BootSeconds: 60}},
		})
		req, err = a.request(t.Context())
		if err != nil || a.VMs() != 0 || len(req.Instances) != 1 || req.Instances[0].Phase != api.PhaseFailed {
			t.Fatalf("repeated sync revived orphan: req=%+v err=%v", req.Instances, err)
		}
		a.apply(t.Context(), &api.SyncResponse{Revision: "rev-3", Instances: []api.InstanceSpec{}})
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			req, err = a.request(t.Context())
			if err == nil && len(req.Instances) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("acknowledged orphan still tracked: req=%+v err=%v", req.Instances, err)
			}
		}
		b.mu.Lock()
		started := slices.Clone(b.started)
		destroyed := slices.Clone(b.destroyed)
		ended := slices.Clone(b.ended)
		b.mu.Unlock()
		if len(started) != 0 {
			t.Fatalf("duplicate VM started for orphan ID: %v", started)
		}
		if len(destroyed) != 2 || !slices.Equal(ended, []string{"ins-orphan"}) {
			t.Fatalf("destroyed=%v ended=%v, want 2 destroys and [ins-orphan]", destroyed, ended)
		}
	})
}
