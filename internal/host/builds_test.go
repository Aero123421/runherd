package host

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/vm"
)

type fakeBuildBackend struct {
	vm.Backend
	name       string
	buildFn    func(context.Context, vm.Build) error
	destroyFn  func(context.Context, string) error
	buildCalls atomic.Int32
	destroys   atomic.Int32
}

func (f *fakeBuildBackend) Name() string {
	if f.name != "" {
		return f.name
	}
	return "fake"
}

func (f *fakeBuildBackend) Build(ctx context.Context, b vm.Build) error {
	f.buildCalls.Add(1)
	if f.buildFn != nil {
		return f.buildFn(ctx, b)
	}
	return nil
}

func (f *fakeBuildBackend) Destroy(ctx context.Context, id string) error {
	f.destroys.Add(1)
	if f.destroyFn != nil {
		return f.destroyFn(ctx, id)
	}
	return nil
}

type fakeCleanBuildBackend struct {
	fakeBuildBackend
	destroyBuildFn func(context.Context, string) error
	buildDestroys  atomic.Int32
}

func (f *fakeCleanBuildBackend) DestroyBuild(ctx context.Context, id string) error {
	f.buildDestroys.Add(1)
	if f.destroyBuildFn != nil {
		return f.destroyBuildFn(ctx, id)
	}
	return nil
}

type fakePreparer struct {
	mu       sync.Mutex
	building api.Resources
	runFn    func(context.Context, func() api.Resources) error
	runs     atomic.Int32
	active   atomic.Int32
}

func (p *fakePreparer) Run(ctx context.Context, room func() api.Resources) error {
	p.runs.Add(1)
	p.active.Add(1)
	defer p.active.Add(-1)
	if p.runFn != nil {
		return p.runFn(ctx, room)
	}
	<-ctx.Done()
	return nil
}

func (p *fakePreparer) Changed() <-chan struct{} { return nil }

func (p *fakePreparer) Building() api.Resources {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.building
}

func (p *fakePreparer) setBuilding(r api.Resources) {
	p.mu.Lock()
	p.building = r
	p.mu.Unlock()
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func roomyDisk() (hostinfo.Disk, error) {
	return hostinfo.Disk{Total: 500 << 30, Free: 200 << 30}, nil
}

func TestBuildCoordinatorRespectsGuestUsageAndMaxVMs(t *testing.T) {
	var (
		state = api.AgentState{
			Accepting: true,
			Room:      api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200},
			CPURatio:  2,
			MaxVMs:    2,
		}
		used  api.Resources
		count int
	)
	b := &fakeBuildBackend{}
	c := newBuildCoordinator(buildOptions{
		backend: b,
		state:   func() api.AgentState { return state },
		usage:   func() (api.Resources, int) { return used, count },
		vmDir:   "/vms",
		vmSpace: roomyDisk,
	})

	// Guest uses 10 legacy virtual CPUs (5.0 real cores at CPURatio 2) and 13 GiB memory.
	used = api.Resources{CPU: 10, MemoryMiB: 13 << 10, DiskGiB: 64}
	count = 1
	if got := c.linuxRoom(); got != (api.Resources{CPU: 3, MemoryMiB: 3 << 10, DiskGiB: 136}) {
		t.Fatalf("linuxRoom() = %+v, want {CPU:3 MemoryMiB:3072 DiskGiB:136}", got)
	}
	if got := c.macOSRoom(); got != (api.Resources{CPU: 3, MemoryMiB: 3 << 10, DiskGiB: 136}) {
		t.Fatalf("macOSRoom() = %+v, want {CPU:3 MemoryMiB:3072 DiskGiB:136}", got)
	}
	if c.canStartMacOS() {
		t.Fatal("canStartMacOS() = true with only 3 GiB memory free, want false")
	}

	// Explicit cpu_reserve usage: 4 test VMs (16 vCPUs, 4000m) leave 4 real cores for builds.
	used = api.Resources{CPU: 16, CPUReserveMilli: 4000, MemoryMiB: 4 << 10, DiskGiB: 64}
	if got := c.linuxRoom(); got.CPU != 4 {
		t.Fatalf("linuxRoom().CPU with 4000m reserved = %d, want 4", got.CPU)
	}
	// Two 4-core build VMs (8 vCPUs, 8000m) leave 0 real cores for builds.
	used = api.Resources{CPU: 8, CPUReserveMilli: 8000, MemoryMiB: 4 << 10, DiskGiB: 64}
	if got := c.linuxRoom(); got.CPU != 0 {
		t.Fatalf("linuxRoom().CPU with 8000m reserved = %d, want 0", got.CPU)
	}
	// Hard limits.cpu / MaxVCPUs guard caps free build CPUs too.
	state.MaxVCPUs = 8
	used = api.Resources{CPU: 6, CPUReserveMilli: 2000, MemoryMiB: 4 << 10, DiskGiB: 64}
	if got := c.linuxRoom(); got.CPU != 2 {
		t.Fatalf("linuxRoom().CPU with MaxVCPUs=8 used=6 = %d, want 2", got.CPU)
	}
	state.MaxVCPUs = 0

	// Linux build requesting 4 GiB must be rejected against the 3 GiB remaining.
	used = api.Resources{CPU: 10, MemoryMiB: 13 << 10, DiskGiB: 64}
	err := c.Build(t.Context(), vm.Build{ID: "bld_mem", Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 64}})
	if err == nil || !strings.Contains(err.Error(), "memory") {
		t.Fatalf("Build() err = %v, want insufficient memory error", err)
	}
	if b.buildCalls.Load() != 0 {
		t.Fatal("backend.Build should not run when memory is insufficient")
	}

	// CPU cap never exceeds Room.CPU even when CPURatio > 1 and host is idle.
	used, count = api.Resources{}, 0
	if got := c.linuxRoom(); got.CPU != 8 {
		t.Fatalf("linuxRoom().CPU = %d, want 8 (capped at Room.CPU)", got.CPU)
	}

	// Reaching MaxVMs blocks both Linux and macOS builds.
	count = 2
	if got := c.linuxRoom(); got != (api.Resources{}) {
		t.Fatalf("linuxRoom() at MaxVMs = %+v, want zero", got)
	}
	if got := c.macOSRoom(); got != (api.Resources{}) {
		t.Fatalf("macOSRoom() at MaxVMs = %+v, want zero", got)
	}
	err = c.Build(t.Context(), vm.Build{ID: "bld_max", Resources: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}})
	if err == nil || !strings.Contains(err.Error(), "limit is 2") {
		t.Fatalf("Build() at MaxVMs err = %v, want MaxVMs error", err)
	}
}

func TestBuildCoordinatorSerializesLinuxAndMacOS(t *testing.T) {
	var (
		mu       sync.Mutex
		imgBuild api.Resources
	)
	getImgBuild := func() api.Resources {
		mu.Lock()
		defer mu.Unlock()
		return imgBuild
	}
	setImgBuild := func(r api.Resources) {
		mu.Lock()
		imgBuild = r
		mu.Unlock()
	}

	state := api.AgentState{
		Accepting: true,
		Room:      api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200},
		CPURatio:  1,
	}
	prep := &fakePreparer{}
	b := &fakeBuildBackend{}
	c := newBuildCoordinator(buildOptions{
		backend:        b,
		own:            prep,
		state:          func() api.AgentState { return state },
		vmDir:          "/vms",
		vmSpace:        roomyDisk,
		imagesBuilding: getImgBuild,
		pollEvery:      10 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prepDone := make(chan error, 1)
	go func() { prepDone <- c.runPreparer(ctx) }()

	waitUntil(t, "preparer running", func() bool { return prep.active.Load() == 1 })

	// While macOS build VM holds its reservation, Linux build is blocked and preparer keeps running.
	macSize := api.Resources{CPU: 4, MemoryMiB: 8 << 10, DiskGiB: 100}
	prep.setBuilding(macSize)
	if got := c.linuxRoom(); got != (api.Resources{}) {
		t.Fatalf("linuxRoom() during macOS build = %+v, want zero", got)
	}
	err := c.Build(ctx, vm.Build{ID: "bld_lin", Resources: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}})
	if err == nil || !strings.Contains(err.Error(), "macOS image build") {
		t.Fatalf("Build() during macOS build err = %v, want conflict", err)
	}
	if b.buildCalls.Load() != 0 || prep.active.Load() != 1 {
		t.Fatalf("expected Linux build blocked and macOS preparer untouched: calls=%d active=%d", b.buildCalls.Load(), prep.active.Load())
	}

	// Once macOS build VM finishes (preparer idle/fetching), Linux build pauses preparer before running.
	prep.setBuilding(api.Resources{})
	linSize := api.Resources{CPU: 4, MemoryMiB: 4 << 10, DiskGiB: 64}
	setImgBuild(linSize)
	b.buildFn = func(context.Context, vm.Build) error {
		if prep.active.Load() != 0 {
			t.Error("macOS preparer was still running during Linux build")
		}
		// reported() must not double-count active Build and imagesBuilding.
		if got := c.reported(linSize, api.Resources{}); got != linSize {
			t.Errorf("reported() = %+v, want %+v (no double count)", got, linSize)
		}
		return nil
	}
	if err := c.Build(ctx, vm.Build{ID: "bld_lin2", Resources: linSize}); err != nil {
		t.Fatalf("Build() = %v, want nil", err)
	}
	setImgBuild(api.Resources{})

	// After Linux build finishes, preparer starts again.
	waitUntil(t, "preparer restarted", func() bool { return prep.runs.Load() >= 2 && prep.active.Load() == 1 })
	cancel()
	if err := <-prepDone; err != nil {
		t.Fatalf("runPreparer() = %v, want nil", err)
	}
}

func TestBuildCoordinatorRetainsLeakedReservation(t *testing.T) {
	destroyErr := errors.New("QEMU does not end")
	var poked atomic.Int32
	b := &fakeBuildBackend{
		buildFn: func(context.Context, vm.Build) error {
			return errors.New("guest failed")
		},
		destroyFn: func(context.Context, string) error {
			return destroyErr
		},
	}
	c := newBuildCoordinator(buildOptions{
		backend: b,
		state: func() api.AgentState {
			return api.AgentState{
				Accepting: true,
				Room:      api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200},
				CPURatio:  1,
			}
		},
		vmDir:   "/vms",
		vmSpace: roomyDisk,
		poke:    func() { poked.Add(1) },
	})

	size := api.Resources{CPU: 4, MemoryMiB: 4 << 10, DiskGiB: 64}
	err := c.Build(t.Context(), vm.Build{ID: "bld_stuck", Resources: size})
	if err == nil || !strings.Contains(err.Error(), "could not be removed") {
		t.Fatalf("Build() err = %v, want cleanup retention error", err)
	}
	if got := c.reported(api.Resources{}, api.Resources{}); got != size {
		t.Fatalf("reported() after failed destroy = %+v, want %+v", got, size)
	}
	if got := c.linuxRoom(); got != (api.Resources{}) {
		t.Fatalf("linuxRoom() with leaked build = %+v, want zero", got)
	}
	if got := c.macOSRoom(); got != (api.Resources{}) {
		t.Fatalf("macOSRoom() with leaked build = %+v, want zero", got)
	}

	// Next build retries cleanup and stays blocked while Destroy keeps failing.
	if err := c.Build(t.Context(), vm.Build{ID: "bld_next", Resources: size}); err == nil {
		t.Fatal("Build() should remain blocked while previous build VM cannot be removed")
	}
	if b.buildCalls.Load() != 1 || b.destroys.Load() < 2 {
		t.Fatalf("expected retry without starting new build: builds=%d destroys=%d", b.buildCalls.Load(), b.destroys.Load())
	}

	// Once Destroy succeeds, reapNow releases the reservation and notifies the server.
	destroyErr = nil
	poked.Store(0)
	if err := c.reapNow(t.Context(), true); err != nil {
		t.Fatalf("reapNow() = %v, want nil", err)
	}
	if got := c.reported(api.Resources{}, api.Resources{}); got != (api.Resources{}) {
		t.Fatalf("reported() after reap = %+v, want zero", got)
	}
	if poked.Load() == 0 {
		t.Fatal("expected poke after releasing leaked build reservation")
	}
	if got := c.linuxRoom(); got.CPU != 8 {
		t.Fatalf("linuxRoom() after reap = %+v, want CPU 8", got)
	}
}

func TestBuildCoordinatorUsesBuildCleanerAndSkipsTartGuestDestroy(t *testing.T) {
	// Backend implementing DestroyBuild must use it instead of Destroy.
	bc := &fakeCleanBuildBackend{}
	bc.buildFn = func(context.Context, vm.Build) error { return errors.New("boom") }
	bc.destroyBuildFn = func(context.Context, string) error { return errors.New("still running") }
	c := newBuildCoordinator(buildOptions{
		backend: bc,
		state: func() api.AgentState {
			return api.AgentState{Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200}}
		},
		vmDir:   "/vms",
		vmSpace: roomyDisk,
	})
	size := api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}
	if err := c.Build(t.Context(), vm.Build{ID: "bld_1", Resources: size}); err == nil {
		t.Fatal("expected error")
	}
	if bc.buildDestroys.Load() != 1 || bc.destroys.Load() != 0 {
		t.Fatalf("DestroyBuild=%d Destroy=%d, want 1 and 0", bc.buildDestroys.Load(), bc.destroys.Load())
	}
	if got := c.reported(api.Resources{}, api.Resources{}); got != size {
		t.Fatalf("reported() = %+v, want %+v", got, size)
	}

	// Plain tart backend without DestroyBuild must not call guest Destroy on build IDs.
	tb := &fakeBuildBackend{
		name:    "tart",
		buildFn: func(context.Context, vm.Build) error { return errors.New("boom") },
	}
	tc := newBuildCoordinator(buildOptions{
		backend: tb,
		state: func() api.AgentState {
			return api.AgentState{Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200}}
		},
		vmDir:   "/vms",
		vmSpace: roomyDisk,
	})
	if err := tc.Build(t.Context(), vm.Build{ID: "bld_2", Resources: size}); err == nil {
		t.Fatal("expected error")
	}
	if tb.destroys.Load() != 0 {
		t.Fatalf("tart guest Destroy called %d times for build ID, want 0", tb.destroys.Load())
	}
}

func TestBuildCoordinatorChecksVMSpace(t *testing.T) {
	disk := hostinfo.Disk{Total: 100 << 30, Free: 15 << 30} // reserve = 5 GiB, free above reserve = 10 GiB (< 20 GiB)
	b := &fakeBuildBackend{}
	c := newBuildCoordinator(buildOptions{
		backend: b,
		state: func() api.AgentState {
			return api.AgentState{Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200}}
		},
		vmDir:            "/separate-vms",
		vmSpace:          func() (hostinfo.Disk, error) { return disk, nil },
		buildDiskInVMDir: true,
	})

	if got := c.linuxRoom(); got != (api.Resources{}) {
		t.Fatalf("linuxRoom() with insufficient vm_dir space = %+v, want zero", got)
	}
	if got := c.macOSRoom(); got != (api.Resources{}) {
		t.Fatalf("macOSRoom() with insufficient vm_dir space = %+v, want zero", got)
	}
	err := c.Build(t.Context(), vm.Build{ID: "bld_space", Resources: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}})
	if err == nil || !strings.Contains(err.Error(), "/separate-vms") {
		t.Fatalf("Build() err = %v, want vm_dir space error", err)
	}

	// On Linux QEMU (buildDiskInVMDir=false), 10 GiB above reserve is allowed,
	// while LowDisk (< reserve + 5 GiB) still blocks.
	c.buildDiskInVMDir = false
	if got := c.linuxRoom(); got.CPU != 8 {
		t.Fatalf("linuxRoom() with buildDiskInVMDir=false = %+v, want CPU 8", got)
	}
	disk.Free = 8 << 30 // < 5 GiB reserve + 5 GiB LowDisk margin
	if got := c.linuxRoom(); got != (api.Resources{}) {
		t.Fatalf("linuxRoom() at LowDisk = %+v, want zero", got)
	}
	if err := c.Build(t.Context(), vm.Build{ID: "bld_low", Resources: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}}); err == nil || !strings.Contains(err.Error(), "/separate-vms") {
		t.Fatalf("Build() at LowDisk err = %v, want vm_dir low disk error", err)
	}
}

func TestRunPreparerRespectsAccepting(t *testing.T) {
	var accepting atomic.Bool
	prep := &fakePreparer{}
	c := newBuildCoordinator(buildOptions{
		backend: &fakeBuildBackend{name: "tart"},
		own:     prep,
		state: func() api.AgentState {
			return api.AgentState{
				Accepting: accepting.Load(),
				Room:      api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200},
				CPURatio:  1,
			}
		},
		vmDir:     "/vms",
		vmSpace:   roomyDisk,
		pollEvery: 10 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.runPreparer(ctx) }()

	// Must not start while Accepting is false.
	time.Sleep(50 * time.Millisecond)
	if prep.runs.Load() != 0 {
		t.Fatalf("preparer started %d times while Accepting=false", prep.runs.Load())
	}

	// Starts once Accepting becomes true.
	accepting.Store(true)
	waitUntil(t, "preparer started", func() bool { return prep.active.Load() == 1 })

	// While idle/downloading (Building is zero), Accepting=false pauses preparer.
	accepting.Store(false)
	waitUntil(t, "preparer paused", func() bool { return prep.active.Load() == 0 })

	// Restarts when Accepting becomes true again.
	accepting.Store(true)
	waitUntil(t, "preparer resumed", func() bool { return prep.runs.Load() >= 2 && prep.active.Load() == 1 })

	// Once a macOS build VM is reserved/running, Accepting=false lets it finish.
	prep.setBuilding(api.Resources{CPU: 4, MemoryMiB: 8 << 10, DiskGiB: 100})
	accepting.Store(false)
	time.Sleep(50 * time.Millisecond)
	if prep.active.Load() != 1 {
		t.Fatal("preparer was canceled even though a macOS build VM was already running")
	}

	prep.setBuilding(api.Resources{})
	waitUntil(t, "preparer paused after build VM ended", func() bool { return prep.active.Load() == 0 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runPreparer() = %v, want nil", err)
	}
}

func TestBuildCoordinatorGatesMacOSOnLimitsAndDoesNotSelfCancel(t *testing.T) {
	synctest.Test(t, testMacOSBuildLimits)
}

func testMacOSBuildLimits(t *testing.T) {
	var (
		mu    sync.Mutex
		state = api.AgentState{
			Accepting: true,
			Room:      api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200},
			CPURatio:  1,
			MaxVMs:    2,
		}
		used  api.Resources
		count int
	)
	prep := &fakePreparer{}
	c := newBuildCoordinator(buildOptions{
		backend: &fakeBuildBackend{name: "tart"},
		own:     prep,
		state: func() api.AgentState {
			mu.Lock()
			defer mu.Unlock()
			return state
		},
		usage: func() (api.Resources, int) {
			mu.Lock()
			defer mu.Unlock()
			return used, count
		},
		vmDir:     "/vms",
		vmSpace:   roomyDisk,
		pollEvery: 10 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)

	// Blocked when CPU < 2, memory < 4 GiB, or MaxVMs reached.
	for i, tc := range []struct {
		used  api.Resources
		count int
	}{
		{api.Resources{CPU: 7, MemoryMiB: 0}, 1},
		{api.Resources{CPU: 0, MemoryMiB: 13 << 10}, 1},
		{api.Resources{}, 2},
	} {
		mu.Lock()
		used, count = tc.used, tc.count
		mu.Unlock()
		// Install the initial limit before the first admission check.
		if i == 0 {
			go func() { done <- c.runPreparer(ctx) }()
		}
		time.Sleep(2 * c.pollEvery)
		synctest.Wait()
		if prep.runs.Load() != 0 {
			t.Fatalf("preparer started under limit %+v count=%d", tc.used, tc.count)
		}
	}

	// Starts once limits allow.
	mu.Lock()
	used, count = api.Resources{CPU: 2, MemoryMiB: 4 << 10}, 1
	mu.Unlock()
	waitUntil(t, "preparer started", func() bool { return prep.active.Load() == 1 })

	// Once a macOS build VM is reserved/running, macOSRoom does not self-zero on
	// own.Building() and runPreparer does not cancel it when limits tighten.
	prep.setBuilding(api.Resources{CPU: 4, MemoryMiB: 8 << 10, DiskGiB: 100})
	if got := c.macOSRoom(); got != (api.Resources{CPU: 6, MemoryMiB: 12 << 10, DiskGiB: 200}) {
		t.Fatalf("macOSRoom() with own building = %+v, want {CPU:6 MemoryMiB:12288 DiskGiB:200}", got)
	}
	mu.Lock()
	count = 2
	used = api.Resources{CPU: 8, MemoryMiB: 16 << 10}
	state.Accepting = false
	mu.Unlock()
	time.Sleep(2 * c.pollEvery)
	synctest.Wait()
	if prep.active.Load() != 1 {
		t.Fatal("existing macOS build was canceled when guest usage/Accepting changed")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runPreparer() = %v, want nil", err)
	}
}

type preparingFakePreparer struct {
	fakePreparer
	preparing atomic.Bool
}

func (p *preparingFakePreparer) Preparing() bool { return p.preparing.Load() }

func TestBuildCoordinatorChecksDiskGiB(t *testing.T) {
	b := &fakeBuildBackend{}
	state := api.AgentState{
		Accepting: true,
		Room:      api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 128},
		CPURatio:  1,
	}
	used := api.Resources{DiskGiB: 80} // 48 GiB remaining
	c := newBuildCoordinator(buildOptions{
		backend: b,
		state:   func() api.AgentState { return state },
		usage:   func() (api.Resources, int) { return used, 1 },
		vmDir:   "/vms",
		vmSpace: roomyDisk,
	})

	if c.canStartMacOS() {
		t.Fatal("canStartMacOS() = true with only 48 GiB disk remaining, want false")
	}
	err := c.Build(t.Context(), vm.Build{ID: "bld_disk", Resources: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}})
	if err == nil || !strings.Contains(err.Error(), "disk") {
		t.Fatalf("Build() err = %v, want insufficient disk error", err)
	}
	if b.buildCalls.Load() != 0 {
		t.Fatal("backend.Build should not run when DiskGiB is insufficient")
	}

	used.DiskGiB = 28 // 100 GiB remaining
	if !c.canStartMacOS() {
		t.Fatal("canStartMacOS() = false with 100 GiB disk remaining, want true")
	}
}

func TestBuildCoordinatorMacOSRequiresPhysicalDiskSpace(t *testing.T) {
	disk := hostinfo.Disk{Total: 500 << 30, Free: 119 << 30} // reserve=20GiB, usable=99GiB (< 100GiB)
	c := newBuildCoordinator(buildOptions{
		backend: &fakeBuildBackend{name: "tart"},
		state: func() api.AgentState {
			// Logical Room.DiskGiB overcommits via peak free * 2.
			return api.AgentState{Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200}, CPURatio: 1}
		},
		vmDir:   "/vms",
		vmSpace: func() (hostinfo.Disk, error) { return disk, nil },
	})

	if got := c.macOSRoom(); got != (api.Resources{}) {
		t.Fatalf("macOSRoom() with 99GiB physical usable = %+v, want zero", got)
	}
	if c.canStartMacOS() {
		t.Fatal("canStartMacOS() = true with 99GiB physical usable, want false")
	}

	// Positive control: 100GiB physical usable (Free=120GiB, reserve=20GiB) is allowed.
	disk.Free = 120 << 30
	if got := c.macOSRoom(); got != (api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200}) {
		t.Fatalf("macOSRoom() with 100GiB physical usable = %+v, want full room", got)
	}
	if !c.canStartMacOS() {
		t.Fatal("canStartMacOS() = false with 100GiB physical usable, want true")
	}
}

func TestBuildCoordinatorRejectsBeforePausingMacOS(t *testing.T) {
	var (
		mu    sync.Mutex
		state = api.AgentState{
			Accepting: true,
			Room:      api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200},
			CPURatio:  1,
			MaxVMs:    2,
		}
		used  api.Resources
		count int
		disk  = hostinfo.Disk{Total: 500 << 30, Free: 200 << 30}
	)
	prep := &fakePreparer{}
	b := &fakeBuildBackend{}
	c := newBuildCoordinator(buildOptions{
		backend: b,
		own:     prep,
		state: func() api.AgentState {
			mu.Lock()
			defer mu.Unlock()
			return state
		},
		usage: func() (api.Resources, int) {
			mu.Lock()
			defer mu.Unlock()
			return used, count
		},
		vmDir: "/vms",
		vmSpace: func() (hostinfo.Disk, error) {
			mu.Lock()
			defer mu.Unlock()
			return disk, nil
		},
		buildDiskInVMDir: true,
		pollEvery:        10 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.runPreparer(ctx) }()
	waitUntil(t, "preparer running", func() bool { return prep.active.Load() == 1 })

	// Rejected for insufficient vm_dir space: preparer must keep running.
	mu.Lock()
	disk.Free = 35 << 30 // reserve=20GiB, usable=15GiB (< 20GiB buildWorkSpace)
	mu.Unlock()
	if err := c.Build(ctx, vm.Build{ID: "bld_space", Resources: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}}); err == nil {
		t.Fatal("expected space error")
	}
	if prep.active.Load() != 1 || prep.runs.Load() != 1 {
		t.Fatalf("preparer interrupted on space rejection: active=%d runs=%d", prep.active.Load(), prep.runs.Load())
	}

	// Rejected for MaxVMs: preparer must keep running.
	mu.Lock()
	disk.Free = 200 << 30
	count = 2
	mu.Unlock()
	if err := c.Build(ctx, vm.Build{ID: "bld_max", Resources: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}}); err == nil {
		t.Fatal("expected MaxVMs error")
	}
	if prep.active.Load() != 1 || prep.runs.Load() != 1 {
		t.Fatalf("preparer interrupted on MaxVMs rejection: active=%d runs=%d", prep.active.Load(), prep.runs.Load())
	}

	// Rejected for insufficient memory: preparer must keep running.
	mu.Lock()
	count = 1
	used = api.Resources{MemoryMiB: 15 << 10}
	mu.Unlock()
	if err := c.Build(ctx, vm.Build{ID: "bld_mem", Resources: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}}); err == nil {
		t.Fatal("expected memory error")
	}
	if prep.active.Load() != 1 || prep.runs.Load() != 1 {
		t.Fatalf("preparer interrupted on memory rejection: active=%d runs=%d", prep.active.Load(), prep.runs.Load())
	}
	if b.buildCalls.Load() != 0 {
		t.Fatalf("backend.Build called %d times, want 0", b.buildCalls.Load())
	}

	// Positive control: once room is available, Linux build pauses preparer and runs.
	mu.Lock()
	used = api.Resources{}
	count = 0
	mu.Unlock()
	b.buildFn = func(context.Context, vm.Build) error {
		if prep.active.Load() != 0 {
			t.Error("macOS preparer still active during valid Linux build")
		}
		return nil
	}
	if err := c.Build(ctx, vm.Build{ID: "bld_ok", Resources: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}}); err != nil {
		t.Fatalf("valid Build() err = %v", err)
	}
	waitUntil(t, "preparer restarted", func() bool { return prep.runs.Load() >= 2 && prep.active.Load() == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runPreparer() = %v", err)
	}
}

func TestBuildCoordinatorIsBuildingIncludesPreparing(t *testing.T) {
	prep := &preparingFakePreparer{}
	var imgBuild atomic.Bool
	c := newBuildCoordinator(buildOptions{
		backend: &fakeBuildBackend{name: "tart"},
		own:     prep,
		imagesBuilding: func() api.Resources {
			if imgBuild.Load() {
				return api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}
			}
			return api.Resources{}
		},
	})
	if c.isBuilding() {
		t.Fatal("isBuilding() = true when idle")
	}
	prep.preparing.Store(true)
	if !c.isBuilding() {
		t.Fatal("isBuilding() = false while preparer is downloading/preparing")
	}
	prep.preparing.Store(false)
	imgBuild.Store(true)
	if !c.isBuilding() {
		t.Fatal("isBuilding() = false while Linux image build is active")
	}
	imgBuild.Store(false)
	prep.setBuilding(api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 100})
	if !c.isBuilding() {
		t.Fatal("isBuilding() = false while macOS build VM is reserved")
	}
}

func TestBuildCoordinatorReapIsNonBlocking(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	var calls atomic.Int32
	b := &fakeBuildBackend{
		destroyFn: func(context.Context, string) error {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return nil
		},
	}
	c := newBuildCoordinator(buildOptions{
		backend: b,
		vmDir:   "/vms",
		vmSpace: roomyDisk,
	})
	c.mu.Lock()
	c.leaked = &leakedBuild{id: "bld_slow", size: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}}
	c.nextReap = time.Now().Add(-time.Second)
	c.mu.Unlock()

	done := make(chan struct{})
	go func() {
		c.reap(t.Context())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reap() blocked waiting for slow cleanup")
	}
	<-started
	// Repeated ticks while reap is in flight must not start duplicate cleanups.
	c.reap(t.Context())
	if calls.Load() != 1 {
		t.Fatalf("duplicate reap started while first was in flight: calls=%d", calls.Load())
	}
	close(release)
	waitUntil(t, "leaked build cleared", func() bool { return !c.hasLeaked() })
}

func TestBuildCoordinatorWaitReapAndCanceledReapNow(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	var calls atomic.Int32
	b := &fakeBuildBackend{
		destroyFn: func(context.Context, string) error {
			calls.Add(1)
			close(started)
			<-release
			return nil
		},
	}
	c := newBuildCoordinator(buildOptions{
		backend: b,
		vmDir:   "/vms",
		vmSpace: roomyDisk,
	})
	c.mu.Lock()
	c.leaked = &leakedBuild{id: "bld_wait", size: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}}
	c.nextReap = time.Now().Add(-time.Second)
	c.mu.Unlock()

	c.reap(t.Context())
	<-started

	waited := make(chan struct{})
	go func() {
		c.waitReap()
		close(waited)
	}()
	select {
	case <-waited:
		t.Fatal("waitReap() returned while reap goroutine was still running")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	select {
	case <-waited:
	case <-time.After(time.Second):
		t.Fatal("waitReap() did not return after reap goroutine finished")
	}
	if c.reaping.Load() {
		t.Fatal("reaping flag still true after waitReap()")
	}

	// Non-forced reapNow with an already-canceled context must not start cleanup.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	c.mu.Lock()
	c.leaked = &leakedBuild{id: "bld_canceled", size: api.Resources{CPU: 2, MemoryMiB: 2 << 10, DiskGiB: 64}}
	c.nextReap = time.Now().Add(-time.Second)
	c.mu.Unlock()
	if err := c.reapNow(canceled, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("reapNow(canceled, false) = %v, want context.Canceled", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("canceled reapNow started backend cleanup: calls=%d", calls.Load())
	}
}
