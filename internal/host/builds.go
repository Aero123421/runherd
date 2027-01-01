package host

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/scheduler"
	"github.com/Aero123421/runherd/internal/vm"
)

const (
	// buildWorkSpace matches the working space needed when converting a build disk.
	buildWorkSpace    = 20 << 30
	buildCleanupTime  = 30 * time.Second
	buildReapInterval = 30 * time.Second
	// minMacOSBuildCPU, minMacOSBuildMemMiB, and minMacOSBuildDiskGiB match tart's builderSize minimum.
	minMacOSBuildCPU     = 2
	minMacOSBuildMemMiB  = 4 << 10
	minMacOSBuildDiskGiB = 100
)

// buildCleaner is an optional interface for backends whose build VM IDs differ
// from guest VM IDs (such as tart, which uses runherd-work-build-<id>).
type buildCleaner interface {
	DestroyBuild(ctx context.Context, id string) error
}

type leakedBuild struct {
	id   string
	size api.Resources
}

type buildOptions struct {
	backend          backend
	own              preparer
	state            func() api.AgentState
	usage            func() (api.Resources, int)
	vmDir            string
	vmSpace          func() (hostinfo.Disk, error)
	imagesBuilding   func() api.Resources
	poke             func()
	log              *slog.Logger
	buildDiskInVMDir bool
	pollEvery        time.Duration
}

// buildCoordinator enforces shared resource reservations, vm_dir space checks,
// Accepting gating for macOS image preparation, and single-build serialization
// across Linux (vm.Builder) and macOS (preparer) image builders.
//
// Lock order: reapMu -> mu. External callbacks (own.Building, state, usage,
// vmSpace, imagesBuilding, poke, backend.Build, Destroy) are never called while
// holding mu.
type buildCoordinator struct {
	buildOptions

	reapMu  sync.Mutex
	reaping atomic.Bool
	reapWG  sync.WaitGroup

	mu          sync.Mutex
	usageFn     func() (api.Resources, int)
	active      api.Resources
	linuxWanted bool
	ownRunning  bool
	ownCancel   context.CancelFunc
	ownStopped  chan struct{}
	leaked      *leakedBuild
	nextReap    time.Time
}

func newBuildCoordinator(o buildOptions) *buildCoordinator {
	if o.log == nil {
		o.log = slog.New(slog.DiscardHandler)
	}
	if o.pollEvery <= 0 {
		o.pollEvery = 3 * time.Second
	}
	return &buildCoordinator{buildOptions: o, usageFn: o.usage}
}

func (c *buildCoordinator) setUsage(fn func() (api.Resources, int)) {
	c.mu.Lock()
	c.usageFn = fn
	c.mu.Unlock()
}

func (c *buildCoordinator) currentUsage() (api.Resources, int) {
	c.mu.Lock()
	fn := c.usageFn
	c.mu.Unlock()
	if fn == nil {
		return api.Resources{}, 0
	}
	return fn()
}

func (c *buildCoordinator) pokeNow() {
	if c.poke != nil {
		c.poke()
	}
}

func (c *buildCoordinator) hasLeaked() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leaked != nil
}

func (c *buildCoordinator) ownBuilding() api.Resources {
	if c.own == nil {
		return api.Resources{}
	}
	return c.own.Building()
}

func (c *buildCoordinator) imgBuilding() api.Resources {
	if c.imagesBuilding == nil {
		return api.Resources{}
	}
	return c.imagesBuilding()
}

func (c *buildCoordinator) linuxBusy() bool {
	c.mu.Lock()
	busy := c.leaked != nil || c.active != (api.Resources{}) || c.linuxWanted
	c.mu.Unlock()
	return busy || c.imgBuilding() != (api.Resources{})
}

// reported returns the combined Building resources for AgentState without
// double-counting an active vm.Builder.Build call that images.Building already
// reports. Leaked build reservations stay counted until cleanup succeeds.
func (c *buildCoordinator) reported(imagesBuilding, ownBuilding api.Resources) api.Resources {
	c.mu.Lock()
	active := c.active
	var leaked api.Resources
	if c.leaked != nil {
		leaked = c.leaked.size
	}
	c.mu.Unlock()
	linux := maxResources(imagesBuilding, active)
	return linux.Add(ownBuilding).Add(leaked)
}

func maxResources(a, b api.Resources) api.Resources {
	return api.Resources{
		CPU:       max(a.CPU, b.CPU),
		MemoryMiB: max(a.MemoryMiB, b.MemoryMiB),
		DiskGiB:   max(a.DiskGiB, b.DiskGiB),
	}
}

func remaining(s api.AgentState, used api.Resources, vmCount int) api.Resources {
	if s.MaxVMs > 0 && vmCount >= s.MaxVMs {
		return api.Resources{}
	}
	usedReserve := scheduler.ReserveMilli(used, s.CPURatio)
	freeReserve := max(s.Room.CPU*1000-usedReserve, 0)
	freeCPU := min(s.Room.CPU, freeReserve/1000)
	if maxVCPUs := scheduler.MaxVCPUs(s.Room.CPU, s.CPURatio, s.MaxVCPUs); maxVCPUs > 0 {
		freeCPU = min(freeCPU, max(maxVCPUs-used.CPU, 0))
	}
	return api.Resources{
		CPU:       freeCPU,
		MemoryMiB: max(s.Room.MemoryMiB-used.MemoryMiB, 0),
		DiskGiB:   max(s.Room.DiskGiB-used.DiskGiB, 0),
	}
}

func (c *buildCoordinator) checkVMSpace(requireWork bool) error {
	if requireWork {
		return c.checkVMSpaceBytes(buildWorkSpace)
	}
	return c.checkVMSpaceBytes(0)
}

func (c *buildCoordinator) checkVMSpaceBytes(need int64) error {
	if c.vmSpace == nil {
		return nil
	}
	d, err := c.vmSpace()
	if err != nil {
		return fmt.Errorf("cannot read disk space of %s: %w", c.vmDir, err)
	}
	if hostinfo.LowDisk(d) {
		return fmt.Errorf("the disk of %s is almost full, %s are left", c.vmDir, config.Bytes(d.Free))
	}
	if need > 0 {
		reserve := hostinfo.DiskReserve(d.Total)
		if free := max(d.Free-reserve, 0); free < need {
			return fmt.Errorf("not enough free disk space on the disk of %s for building an image: this takes %s, and %s are left besides a reserve of %s",
				c.vmDir, config.Bytes(need), config.Bytes(free), config.Bytes(reserve))
		}
	}
	return nil
}

func (c *buildCoordinator) checkBuildRoom(job vm.Build) error {
	if err := c.checkVMSpace(c.buildDiskInVMDir); err != nil {
		return err
	}
	state := c.state()
	used, count := c.currentUsage()
	avail := remaining(state, used, count)
	if state.MaxVMs > 0 && count >= state.MaxVMs {
		return fmt.Errorf("cannot start build %s: %d VMs already run, the limit is %d", job.ID, count, state.MaxVMs)
	}
	if job.Resources.CPU > avail.CPU || job.Resources.MemoryMiB > avail.MemoryMiB || job.Resources.DiskGiB > avail.DiskGiB {
		return fmt.Errorf("cannot start build %s: needs %d CPUs, %s of memory, and %dGiB of disk, but only %d CPUs, %s, and %dGiB are free",
			job.ID, job.Resources.CPU, api.GiB(job.Resources.MemoryMiB), job.Resources.DiskGiB,
			avail.CPU, api.GiB(avail.MemoryMiB), avail.DiskGiB)
	}
	if c.ownBuilding() != (api.Resources{}) {
		return fmt.Errorf("cannot start build %s: a macOS image build is already using this machine", job.ID)
	}
	return nil
}

// linuxRoom returns the resources available for starting a Linux image build,
// or zero when another build or leaked build VM holds the slot, vm_dir is low
// on space, or MaxVMs / guest usage leave insufficient room.
func (c *buildCoordinator) linuxRoom() api.Resources {
	c.mu.Lock()
	busy := c.leaked != nil || c.active != (api.Resources{})
	c.mu.Unlock()
	if busy || c.ownBuilding() != (api.Resources{}) {
		return api.Resources{}
	}
	if c.checkVMSpace(c.buildDiskInVMDir) != nil {
		return api.Resources{}
	}
	used, count := c.currentUsage()
	return remaining(c.state(), used, count)
}

// macOSRoom returns the resources available for preparing a macOS image,
// requiring Accepting to be true (presence, battery, hours, disk, hypervisor),
// no active or leaked Linux build, and sufficient vm_dir space.
func (c *buildCoordinator) macOSRoom() api.Resources {
	s := c.state()
	if !s.Accepting || c.linuxBusy() {
		return api.Resources{}
	}
	if c.checkVMSpaceBytes(int64(minMacOSBuildDiskGiB)<<30) != nil {
		return api.Resources{}
	}
	used, count := c.currentUsage()
	return remaining(s, used, count)
}

func (c *buildCoordinator) isBuilding() bool {
	c.mu.Lock()
	busy := c.leaked != nil || c.active != (api.Resources{}) || c.linuxWanted
	c.mu.Unlock()
	if busy || c.imgBuilding() != (api.Resources{}) || c.ownBuilding() != (api.Resources{}) {
		return true
	}
	if p, ok := c.own.(interface{ Preparing() bool }); ok && p.Preparing() {
		return true
	}
	return false
}

func (c *buildCoordinator) canStartMacOS() bool {
	r := c.macOSRoom()
	return r.CPU >= minMacOSBuildCPU && r.MemoryMiB >= minMacOSBuildMemMiB && r.DiskGiB >= minMacOSBuildDiskGiB
}

func (c *buildCoordinator) shouldPauseMacOS() bool {
	// Once a macOS build VM has been reserved or started, let it finish rather
	// than discarding hours of provisioning on a transient presence change.
	if c.ownBuilding() != (api.Resources{}) {
		return false
	}
	if !c.state().Accepting {
		return true
	}
	return c.linuxBusy()
}

// runPreparer supervises the macOS image preparer so it does not download or
// boot build VMs while the machine is not accepting work or a Linux build owns
// the build slot.
func (c *buildCoordinator) runPreparer(ctx context.Context) error {
	if c.own == nil {
		return nil
	}
	t := time.NewTicker(c.pollEvery)
	defer t.Stop()
	for {
		if ctx.Err() != nil {
			return nil
		}
		if !c.canStartMacOS() {
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
				continue
			}
		}
		runCtx, cancel := context.WithCancel(ctx)
		stopped := make(chan struct{})
		c.mu.Lock()
		if c.linuxWanted || c.active != (api.Resources{}) || c.leaked != nil {
			c.mu.Unlock()
			cancel()
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
				continue
			}
		}
		c.ownRunning = true
		c.ownCancel = cancel
		c.ownStopped = stopped
		c.mu.Unlock()

		done := make(chan error, 1)
		go func() {
			done <- c.own.Run(runCtx, c.macOSRoom)
		}()

		running := true
		for running {
			select {
			case err := <-done:
				c.mu.Lock()
				c.ownRunning = false
				c.ownCancel = nil
				c.ownStopped = nil
				close(stopped)
				c.mu.Unlock()
				cancel()
				if ctx.Err() != nil {
					return nil
				}
				if err != nil {
					return err
				}
				running = false
			case <-t.C:
				if c.shouldPauseMacOS() {
					cancel()
				}
			case <-ctx.Done():
				cancel()
				<-done
				c.mu.Lock()
				c.ownRunning = false
				c.ownCancel = nil
				c.ownStopped = nil
				close(stopped)
				c.mu.Unlock()
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (c *buildCoordinator) pauseOwn(ctx context.Context) error {
	if c.own == nil {
		return nil
	}
	if c.own.Building() != (api.Resources{}) {
		return errors.New("a macOS image build is already using this machine")
	}
	c.mu.Lock()
	cancel := c.ownCancel
	stopped := c.ownStopped
	running := c.ownRunning
	c.mu.Unlock()
	if !running || cancel == nil {
		return nil
	}
	cancel()
	waitCtx, stop := context.WithTimeout(ctx, buildCleanupTime)
	defer stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if c.own.Building() != (api.Resources{}) {
			return errors.New("a macOS image build is already using this machine")
		}
		select {
		case <-stopped:
			return nil
		case <-tick.C:
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("timed out waiting for the macOS image preparer to pause")
		}
	}
}

// Build implements vm.Builder with shared reservation tracking, serialization
// against macOS image preparation, vm_dir free-space checks, and retention of
// build reservations if teardown fails.
func (c *buildCoordinator) Build(ctx context.Context, job vm.Build) error {
	if c.hasLeaked() {
		if err := c.reapNow(ctx, true); err != nil {
			return fmt.Errorf("cannot start build %s: previous build VM could not be removed: %w", job.ID, err)
		}
	}
	c.mu.Lock()
	if c.leaked != nil {
		id := c.leaked.id
		c.mu.Unlock()
		return fmt.Errorf("cannot start build %s: previous build VM %s has not been removed", job.ID, id)
	}
	if c.active != (api.Resources{}) || c.linuxWanted {
		c.mu.Unlock()
		return fmt.Errorf("cannot start build %s: another image build is already running", job.ID)
	}
	c.mu.Unlock()

	// Check capacity before setting linuxWanted or pausing the macOS preparer
	// so builds that cannot fit do not interrupt an in-progress preparation.
	if err := c.checkBuildRoom(job); err != nil {
		return err
	}

	c.mu.Lock()
	if c.leaked != nil {
		id := c.leaked.id
		c.mu.Unlock()
		return fmt.Errorf("cannot start build %s: previous build VM %s has not been removed", job.ID, id)
	}
	if c.active != (api.Resources{}) || c.linuxWanted {
		c.mu.Unlock()
		return fmt.Errorf("cannot start build %s: another image build is already running", job.ID)
	}
	c.linuxWanted = true
	c.mu.Unlock()

	reserved := false
	defer func() {
		if !reserved {
			c.mu.Lock()
			c.linuxWanted = false
			c.mu.Unlock()
		}
	}()

	if err := c.pauseOwn(ctx); err != nil {
		return fmt.Errorf("cannot start build %s: %w", job.ID, err)
	}
	if err := c.checkBuildRoom(job); err != nil {
		return err
	}

	c.mu.Lock()
	if c.leaked != nil {
		id := c.leaked.id
		c.mu.Unlock()
		return fmt.Errorf("cannot start build %s: previous build VM %s has not been removed", job.ID, id)
	}
	if c.active != (api.Resources{}) {
		c.mu.Unlock()
		return fmt.Errorf("cannot start build %s: another image build is already running", job.ID)
	}
	c.active = job.Resources
	reserved = true
	c.mu.Unlock()
	c.pokeNow()

	err := c.backend.Build(ctx, job)
	if err != nil {
		c.reapMu.Lock()
		cerr := c.cleanupBuild(ctx, job.ID)
		c.reapMu.Unlock()
		if cerr != nil {
			c.mu.Lock()
			c.leaked = &leakedBuild{id: job.ID, size: job.Resources}
			c.active = api.Resources{}
			c.linuxWanted = false
			c.nextReap = time.Now().Add(buildReapInterval)
			c.mu.Unlock()
			c.log.Error("could not remove failed build VM; keeping its resource reservation until cleanup succeeds", "build", job.ID, "error", cerr)
			c.pokeNow()
			return errors.Join(err, fmt.Errorf("build VM %s could not be removed; keeping its reservation until cleanup succeeds: %w", job.ID, cerr))
		}
	}
	c.mu.Lock()
	c.active = api.Resources{}
	c.linuxWanted = false
	c.mu.Unlock()
	c.pokeNow()
	return err
}

func (c *buildCoordinator) cleanupBuild(ctx context.Context, id string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), buildCleanupTime)
	defer cancel()
	if bc, ok := c.backend.(buildCleaner); ok {
		return bc.DestroyBuild(cleanupCtx, id)
	}
	if c.backend.Name() == "tart" {
		// tart.Backend.Destroy removes runherd-vm-<id>, not runherd-work-build-<id>.
		return nil
	}
	return c.backend.Destroy(cleanupCtx, id)
}

func (c *buildCoordinator) reap(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	due := c.leaked != nil && !time.Now().Before(c.nextReap)
	c.mu.Unlock()
	if !due || !c.reaping.CompareAndSwap(false, true) {
		return
	}
	c.reapWG.Add(1)
	go func() {
		defer c.reapWG.Done()
		defer c.reaping.Store(false)
		_ = c.reapNow(ctx, false)
	}()
}

// waitReap waits for any in-flight asynchronous reap goroutine to finish.
// Callers must stop invoking reap before calling waitReap.
func (c *buildCoordinator) waitReap() {
	c.reapWG.Wait()
}

func (c *buildCoordinator) reapNow(ctx context.Context, force bool) error {
	c.reapMu.Lock()
	defer c.reapMu.Unlock()
	if !force && ctx.Err() != nil {
		return ctx.Err()
	}
	c.mu.Lock()
	l := c.leaked
	if l == nil {
		c.mu.Unlock()
		return nil
	}
	if !force && time.Now().Before(c.nextReap) {
		c.mu.Unlock()
		return fmt.Errorf("previous build VM %s is waiting for cleanup retry", l.id)
	}
	id := l.id
	c.nextReap = time.Now().Add(buildReapInterval)
	c.mu.Unlock()

	if err := c.cleanupBuild(ctx, id); err != nil {
		return err
	}
	c.mu.Lock()
	if c.leaked != nil && c.leaked.id == id {
		c.leaked = nil
	}
	c.mu.Unlock()
	c.log.Info("removed leftover build VM; releasing resource reservation", "build", id)
	c.pokeNow()
	return nil
}
