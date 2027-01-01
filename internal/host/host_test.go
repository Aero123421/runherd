package host

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/presence"
	"github.com/Aero123421/runherd/internal/vm"
)

func TestTiers(t *testing.T) {
	dir := t.TempDir()
	own, elsewhere := filepath.Join(dir, "data", "cache"), filepath.Join(dir, "disk", "runherd")
	cfg := config.Agent{DataDir: filepath.Join(dir, "data"), Mode: "shared"}
	cfg.Cache.Tiers = []config.Tier{{Path: own}, {Path: elsewhere}, {Path: own, Max: 3 * config.GiB}}
	got, err := tiers(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(own); err != nil {
		t.Error("the directory in data_dir should be there:", err)
	}
	if _, err := os.Stat(elsewhere); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a disk that is not mounted would go unnoticed: %v", err)
	}
	if got[0].Max <= 0 || got[0].Max > 50*config.GiB || got[2].Max != 3*config.GiB {
		t.Errorf("limits on somebody's own computer: %v and %v", got[0].Max, got[2].Max)
	}
	if cfg.Cache.Tiers[0].Max != 0 {
		t.Error("the settings themselves were changed")
	}
	cfg.Mode = "dedicated"
	if got, err := tiers(cfg); err != nil || got[0].Max != 0 {
		t.Errorf("a machine that is only there for jobs has the limit %v, %v", got, err)
	}
}

// hypervisor is there or not.
type hypervisor struct {
	vm.Backend
	missing error
	yields  atomic.Bool
	vms     []vm.State
}

func (h *hypervisor) Probe(context.Context) (api.BackendFacts, error) {
	return api.BackendFacts{Name: "test"}, h.missing
}

func (h *hypervisor) Yield(_ context.Context, yield bool) error {
	h.yields.Store(yield)
	return nil
}

func (h *hypervisor) List(context.Context) ([]vm.State, error) { return slices.Clone(h.vms), nil }

func (h *hypervisor) Destroy(_ context.Context, id string) error {
	h.vms = slices.DeleteFunc(h.vms, func(v vm.State) bool { return v.ID == id })
	return nil
}

func newMachine(b vm.Backend, space func() (hostinfo.Disk, error)) *machine {
	return &machine{
		cfg: config.Agent{Mode: "dedicated"}, info: hostinfo.Info{Hostname: "one", CPUs: 8, MemoryMiB: 32 << 10},
		backend: b, idle: new(presence.Watcher).Idle, log: slog.New(slog.DiscardHandler), wake: make(chan struct{}, 1), space: space,
	}
}

func TestEnd(t *testing.T) {
	h := &hypervisor{vms: []vm.State{{ID: "one", Running: true}, {ID: "two"}, {ID: "three", Running: true}}}
	if ran, err := end(t.Context(), h); err != nil || ran != 2 || len(h.vms) > 0 {
		t.Errorf("%d were running, %v are left, %v", ran, h.vms, err)
	}
}

type cleanableHypervisor struct {
	hypervisor
	listErr    error
	destroyErr error
	cleanRan   int
	cleanErr   error
	cleanCalls atomic.Int32
}

func (h *cleanableHypervisor) List(context.Context) ([]vm.State, error) {
	return slices.Clone(h.vms), h.listErr
}

func (h *cleanableHypervisor) Destroy(ctx context.Context, id string) error {
	if h.destroyErr != nil {
		return h.destroyErr
	}
	return h.hypervisor.Destroy(ctx, id)
}

func (h *cleanableHypervisor) Clean(context.Context) (int, error) {
	h.cleanCalls.Add(1)
	return h.cleanRan, h.cleanErr
}

func TestEndCallsOptionalClean(t *testing.T) {
	h := &cleanableHypervisor{
		hypervisor: hypervisor{vms: []vm.State{{ID: "one", Running: true}, {ID: "two"}}},
		cleanRan:   2,
	}
	ran, err := end(t.Context(), h)
	if err != nil || ran != 3 || h.cleanCalls.Load() != 1 || len(h.vms) != 0 {
		t.Fatalf("ran=%d err=%v cleanCalls=%d left=%v, want 3, nil, 1, []", ran, err, h.cleanCalls.Load(), h.vms)
	}

	destroyErr := errors.New("guest stuck")
	cleanErr := errors.New("work stuck")
	h2 := &cleanableHypervisor{
		hypervisor: hypervisor{vms: []vm.State{{ID: "one", Running: true}}},
		destroyErr: destroyErr,
		cleanRan:   1,
		cleanErr:   cleanErr,
	}
	ran, err = end(t.Context(), h2)
	if ran != 2 || !errors.Is(err, destroyErr) || !errors.Is(err, cleanErr) {
		t.Fatalf("ran=%d err=%v, want 2 and joined destroy+clean errors", ran, err)
	}

	listErr := errors.New("list failed")
	h3 := &cleanableHypervisor{listErr: listErr, cleanRan: 1}
	ran, err = end(t.Context(), h3)
	if ran != 1 || !errors.Is(err, listErr) || h3.cleanCalls.Load() != 1 {
		t.Fatalf("ran=%d err=%v cleanCalls=%d, want 1, listErr, 1", ran, err, h3.cleanCalls.Load())
	}
}

func TestDiskFillsUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := hostinfo.Disk{Total: 500 << 30, Free: 120 << 30}
		m := newMachine(&hypervisor{}, func() (hostinfo.Disk, error) { return disk, nil })
		look := func(when string, room int64, reason string) {
			t.Helper()
			time.Sleep(3 * time.Second)
			m.look()
			if s := m.currentState(); s.Room.DiskGiB != room || s.Accepting != (reason == "") || s.Reason != reason {
				t.Errorf("%s: room for %d GiB, accepting %v, reason %q", when, s.Room.DiskGiB, s.Accepting, s.Reason)
			}
		}
		look("at first", 192, "")
		// A job writes 80 GiB. That is no reason to say that the size of its own VM
		// does not fit on this machine.
		disk.Free = 40 << 30
		look("while a job runs", 192, "")
		disk.Free = 10 << 30
		look("when it is almost full", 192, "its disk is almost full, 10GiB are left")
		time.Sleep(20 * time.Minute)
		disk.Free = 120 << 30
		look("after the job", 192, "")
		// Somebody keeps 80 GiB for good.
		disk.Free = 40 << 30
		time.Sleep(20 * time.Minute)
		look("soon", 192, "")
		time.Sleep(40 * time.Minute)
		look("an hour later", 32, "")
	})
}

func TestRepairedHypervisor(t *testing.T) {
	h := &hypervisor{missing: errors.New("KVM is off")}
	m := newMachine(h, func() (hostinfo.Disk, error) { return hostinfo.Disk{Total: 500 << 30, Free: 400 << 30}, nil })
	news := func() bool {
		select {
		case <-m.wake:
			return true
		default:
			return false
		}
	}
	m.probe(t.Context())
	m.look()
	if s := m.currentState(); s.Accepting || !strings.Contains(s.Reason, "KVM is off") || len(m.facts.Backends) > 0 || !news() {
		t.Errorf("without a hypervisor the server hears %+v, %+v", m.facts, s)
	}
	m.probe(t.Context())
	if news() {
		t.Error("nothing has changed, but the server hears of it")
	}
	h.missing = nil
	m.probe(t.Context())
	m.look()
	if s := m.currentState(); !s.Accepting || len(m.facts.Backends) != 1 || !news() {
		t.Errorf("once it is repaired the server hears %+v, %+v", m.facts, s)
	}
}

func TestSharedComputer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var idle, nap atomic.Int64
		idle.Store(math.MaxInt64)
		h := &hypervisor{}
		m := newMachine(h, func() (hostinfo.Disk, error) {
			time.Sleep(time.Duration(nap.Swap(0))) // the whole computer
			return hostinfo.Disk{Total: 500 << 30, Free: 400 << 30}, nil
		})
		hours, err := config.ParseHours(time.Now().Format("15:04-") + time.Now().Add(6*time.Hour).Format("15:04"))
		if err != nil {
			t.Fatal(err)
		}
		m.cfg = config.Agent{Mode: "shared", Hours: hours, Shared: config.Shared{IdleAfter: config.Duration(5 * time.Minute), OnBattery: true}}
		m.idle = func() time.Duration { return time.Duration(idle.Load()) }
		var awake atomic.Bool
		m.stayAwake = func(ctx context.Context) error {
			awake.Store(true)
			<-ctx.Done()
			awake.Store(false)
			return nil
		}
		go m.watch(t.Context(), func() int { return 1 })
		after := func(d time.Duration, what string, accepting, yields, staysAwake bool) {
			t.Helper()
			time.Sleep(d + 4*time.Second)
			synctest.Wait()
			if s := m.currentState(); s.Accepting != accepting || h.yields.Load() != yields || awake.Load() != staysAwake {
				t.Errorf("%s: takes jobs: %v (%s), VMs step aside: %v, stays awake: %v", what, s.Accepting, s.Reason, h.yields.Load(), awake.Load())
			}
		}
		after(0, "just switched on", false, false, true)
		after(5*time.Minute, "nobody is there", true, false, true)
		idle.Store(0)
		after(0, "the owner is there", false, true, false)
		idle.Store(int64(time.Hour))
		after(0, "the owner has left", true, false, true)
		nap.Store(int64(time.Hour))
		after(time.Hour, "it was woken up", false, false, true)
		after(5*time.Minute, "and nobody is there", true, false, true)
		after(6*time.Hour, "outside of hours", false, true, true)
	})
}

func TestStaysAwake(t *testing.T) {
	for _, c := range []struct {
		mode  string
		hours string
		vms   int
		want  bool
	}{
		{"dedicated", "", 0, true},
		{"schedule", "00:00-12:00", 0, true}, // time starts at midnight here
		{"schedule", "12:00-24:00", 0, false},
		{"schedule", "12:00-24:00", 1, true},
		{"shared", "", 0, false},
		{"shared", "", 1, true},
	} {
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(&hypervisor{}, func() (hostinfo.Disk, error) { return hostinfo.Disk{Total: 500 << 30, Free: 400 << 30}, nil })
			hours, err := config.ParseHours(c.hours)
			if err != nil {
				t.Fatal(err)
			}
			m.cfg = config.Agent{Mode: c.mode, Hours: hours, Shared: config.Shared{IdleAfter: config.Duration(5 * time.Minute), OnBattery: true}}
			m.idle = func() time.Duration { return time.Hour }
			awake := false
			m.stayAwake = func(ctx context.Context) error {
				awake = true
				<-ctx.Done()
				return nil
			}
			go m.watch(t.Context(), func() int { return c.vms })
			time.Sleep(10 * time.Second)
			synctest.Wait()
			if awake != c.want {
				t.Errorf("%s %s with %d VMs: stays awake: %v", c.mode, c.hours, c.vms, awake)
			}
		})
	}
}

func TestCancelBeforeRestoreReleasesTiers(t *testing.T) {
	opts := blob.Options{Tiers: []config.Tier{{Kind: "ssd", Path: t.TempDir(), Max: config.GiB}}, Log: slog.New(slog.DiscardHandler)}
	// Reopen immediately to ensure cancellation released the previous lock.
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		b, err := blob.Open(ctx, opts)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if err := runBlobUpkeep(ctx, b, make(chan struct{})); err != nil {
			t.Fatal(err)
		}
	}
}

type dynamicLimitHypervisor struct {
	hypervisor
	limit atomic.Int32
}

func (h *dynamicLimitHypervisor) Probe(context.Context) (api.BackendFacts, error) {
	return api.BackendFacts{Name: "tart", MaxPerOS: map[api.OS]int{api.MacOS: int(h.limit.Load())}}, nil
}

func TestProbeOnChangeRefreshesFacts(t *testing.T) {
	h := &dynamicLimitHypervisor{}
	h.limit.Store(2)
	m := newMachine(h, func() (hostinfo.Disk, error) { return hostinfo.Disk{Total: 500 << 30, Free: 400 << 30}, nil })
	m.probe(t.Context())
	if got := m.facts.Backends[0].MaxPerOS[api.MacOS]; got != 2 {
		t.Fatalf("initial MaxPerOS = %d, want 2", got)
	}
	// Drain initial wake.
	select {
	case <-m.wake:
	default:
	}
	changed := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go m.probeOnChange(ctx, changed)

	h.limit.Store(1)
	changed <- struct{}{}
	waitUntil(t, "facts updated to MaxPerOS=1", func() bool {
		f, _ := m.currentFacts(ctx)
		return len(f.Backends) == 1 && f.Backends[0].MaxPerOS[api.MacOS] == 1
	})
	select {
	case <-m.wake:
	case <-time.After(time.Second):
		t.Fatal("expected poke after probeOnChange")
	}
}

type blockingLimitHypervisor struct {
	hypervisor
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
	limit   atomic.Int32
}

func (h *blockingLimitHypervisor) Probe(context.Context) (api.BackendFacts, error) {
	n := h.calls.Add(1)
	if n == 1 {
		close(h.entered)
		<-h.release
		// Return stale value captured before probeOnChange fired.
		return api.BackendFacts{Name: "tart", MaxPerOS: map[api.OS]int{api.MacOS: 2}}, nil
	}
	return api.BackendFacts{Name: "tart", MaxPerOS: map[api.OS]int{api.MacOS: int(h.limit.Load())}}, nil
}

func TestProbeSerializedWithProbeOnChange(t *testing.T) {
	h := &blockingLimitHypervisor{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	h.limit.Store(1)
	m := newMachine(h, func() (hostinfo.Disk, error) { return hostinfo.Disk{Total: 500 << 30, Free: 400 << 30}, nil })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		m.probe(ctx)
	}()
	<-h.entered

	changed := make(chan struct{}, 1)
	pocDone := make(chan struct{})
	go func() {
		defer close(pocDone)
		m.probeOnChange(ctx, changed)
	}()
	changed <- struct{}{}
	// Give probeOnChange time to block on probeMu; it must not enter Probe concurrently.
	time.Sleep(30 * time.Millisecond)
	if got := h.calls.Load(); got != 1 {
		t.Fatalf("concurrent Probe entered while first probe was running: calls=%d", got)
	}

	// Release the stale first probe; probeOnChange must run afterwards and win with fresh MaxPerOS=1.
	close(h.release)
	<-watchDone
	waitUntil(t, "fresher MaxPerOS=1 wins after serialized probe", func() bool {
		f, _ := m.currentFacts(ctx)
		return len(f.Backends) == 1 && f.Backends[0].MaxPerOS[api.MacOS] == 1
	})
	if h.calls.Load() != 2 {
		t.Fatalf("Probe calls = %d, want 2", h.calls.Load())
	}

	// Closing changed exits probeOnChange cleanly without looping.
	close(changed)
	select {
	case <-pocDone:
	case <-time.After(time.Second):
		t.Fatal("probeOnChange did not exit when channel closed")
	}
}

type closerHypervisor struct {
	hypervisor
	closed atomic.Int32
	err    error
}

func (h *closerHypervisor) Close() error {
	h.closed.Add(1)
	return h.err
}

func TestCloseBackend(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	// Non-closer and nil are safe no-ops.
	closeBackend(nil, log)
	closeBackend(&hypervisor{}, log)

	// Positive control: closer backend is closed.
	cb := &closerHypervisor{}
	closeBackend(cb, log)
	if got := cb.closed.Load(); got != 1 {
		t.Fatalf("Close() calls = %d, want 1", got)
	}

	// Closer returning an error does not panic.
	cbErr := &closerHypervisor{err: errors.New("close failed")}
	closeBackend(cbErr, log)
	if got := cbErr.closed.Load(); got != 1 {
		t.Fatalf("Close() calls on error = %d, want 1", got)
	}
}
