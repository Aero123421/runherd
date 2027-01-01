//go:build linux

// Package qemu runs VMs with QEMU and KVM.
//
// Everything about a VM is in a directory of its own, which has its name:
//
//	vm.json      the number and the address of the VM, see below
//	disk.qcow2   what differs from the image
//	medium.iso   what the agent tells the guest
//	console.log  what the guest prints on its serial console
//	qemu.log     what QEMU has to say
//	qmp.sock     for controlling QEMU
//
// VMs have numbers from 1 on. A VM's number decides on its network link, see
// netiso, and on the user that its QEMU runs as. That user has no other processes,
// which is how a restarted agent finds QEMU again.
package qemu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/iso"
	"github.com/Aero123421/runherd/internal/netiso"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/vm"
)

// Options for New.
type Options struct {
	Dir     string        // vm_dir: everything about VMs lives here
	Images  vm.ImageFiles // QCOW2 files
	Network config.AgentNetwork
	Nested  bool         // guests may use virtualization themselves
	GPUs    []config.GPU // preconfigured VFIO GPU groups (opt-in, dedicated Linux only)
	Log     *slog.Logger
}

// Backend implements vm.Backend and vm.Builder.
type Backend struct {
	dir                string
	images             vm.ImageFiles
	nested             bool
	log                *slog.Logger
	net                *netiso.Network
	emulate            bool          // do without KVM, for tests
	gpuFS              gpuFS         // zero uses real Linux sysfs and /dev paths
	reconcileTimeout   time.Duration // bounded QMP reconcile timeout; 0 uses defaultReconcileTimeout
	scan               func() (map[int]*survivor, error)
	observe            func(*os.Process, procIdent) (processState, error)
	closeNet           func(int) error
	mu                 sync.Mutex
	guests             map[string]*guest
	gpuSlots           []*gpuSlot
	gpuRecoveryBlocked bool // true if startup recovery could not rule out live GPU use
	last               int  // the number that was given out last
	yield              bool // see Yield
}

var _ interface {
	vm.Backend
	vm.Builder
	vm.Console
	vm.GPUs
} = (*Backend)(nil)

type adoptedExtra struct {
	proc  *os.Process
	ident procIdent
}

type guest struct {
	id, dir         string
	number          int // 0 when it is not known any more; then there is no QEMU either
	cpu             int
	cpuReserveMilli int
	console         string
	release         func() // lets go of the image

	// Backend.mu guards the rest.
	starting      bool
	lost          bool             // its address is not one of ours any more
	unrecoverable bool             // vm.json is missing/corrupt while a matching QEMU process runs
	unverified    bool             // cannot rule out a running QEMU process using dir
	vmJSONReadErr bool             // vm.json failed with an I/O or permission error during recovery
	recoverErr    error            // error encountered while reading vm.json during recovery
	unwanted      bool             // nobody has to be told when QEMU ends
	owned         bool             // started by this process and reaped by a dedicated goroutine
	done          chan struct{}    // closed by the reaper goroutine after Wait() returns
	ident         procIdent        // identity of an adopted process for non-pidfd fallback
	qemu          *os.Process      // nil when there is none
	extras        []adoptedExtra   // additional adopted processes sharing the same VM UID
	result        *os.ProcessState // how QEMU has ended, if this process had started it
	waitErr       error            // Wait() error for an owned child
	uncertain     map[string]bool  // serials whose last attach or orphan cleanup was uncertain
	gpuSlots      []string         // local GPU slot IDs reserved by this VM
}

func (g *guest) file(name string) string { return filepath.Join(g.dir, name) }

// record is vm.json.
type record struct {
	Number          int      `json:"number"`
	Address         string   `json:"address"`
	CPU             int      `json:"cpu,omitempty"`
	CPUReserveMilli int      `json:"cpu_reserve_milli,omitempty"`
	GPUSlots        []string `json:"gpu_slots,omitempty"`
}

var privateNetworks = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

func validateSubnet(raw string, maxGuests int) error {
	p, err := netip.ParsePrefix(raw)
	if err != nil {
		return fmt.Errorf("network.subnet: %w", err)
	}
	if !p.Addr().Is4() || p != p.Masked() || p.Bits() > 24 || !vm.Within(p, privateNetworks) {
		return fmt.Errorf("network.subnet: %q must be a private IPv4 network within RFC 1918 space of at least /24, such as 10.213.0.0/16", raw)
	}
	if maxGuests < 1 || maxGuests > maxVMNumber {
		return fmt.Errorf("network.subnet: %q allows %d guests, exceeding recovery limit %d", raw, maxGuests, maxVMNumber)
	}
	return nil
}

func (b *Backend) scanSurvivors() (map[int]*survivor, error) {
	if b.scan != nil {
		return b.scan()
	}
	return survivors()
}

func (b *Backend) observeProc(p *os.Process, ident procIdent) (processState, error) {
	if b.observe != nil {
		return b.observe(p, ident)
	}
	return observeProcess(p, ident, "/proc")
}

var restoreNetwork = func(n *netiso.Network, number int) { n.Restore(number) }

func (b *Backend) closeNetwork(number int) error {
	if b.closeNet != nil {
		return b.closeNet(number)
	}
	return b.net.Close(number)
}

// numberOwnerLocked returns another guest in b.guests that currently holds number.
// The caller holds b.mu.
func (b *Backend) numberOwnerLocked(self *guest, number int) *guest {
	if number <= 0 {
		return nil
	}
	for _, other := range b.guests {
		if other != self && other.number == number {
			return other
		}
	}
	return nil
}

// New finds the VMs that an earlier process of the agent has started. It changes
// nothing, because the agent may still be running, or somebody only wants to know
// about this machine. The machine need not be ready for VMs, see Probe.
func New(o Options) (*Backend, error) {
	return newBackend(o, nil, nil)
}

func newBackend(o Options, scan func() (map[int]*survivor, error), observe func(*os.Process, procIdent) (processState, error)) (*Backend, error) {
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	network, err := netiso.New(o.Network, filepath.Join(dir, "reach.json"), o.Log)
	if err != nil {
		return nil, err
	}
	if err := validateSubnet(o.Network.Subnet, network.Max()); err != nil {
		return nil, err
	}
	// Starting anywhere keeps numbers from being used again soon after a restart.
	b := &Backend{
		dir: dir, images: o.Images, nested: o.Nested, log: o.Log, net: network,
		guests: map[string]*guest{}, gpuSlots: newGPUSlots(o.GPUs), last: rand.IntN(network.Max()),
		scan: scan, observe: observe,
	}

	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	running, err := b.scanSurvivors()
	if err != nil {
		return nil, err
	}
	type badEntry struct {
		g       *guest
		err     error
		readErr bool // true for I/O or permission errors reading vm.json
	}
	var bad []badEntry
	var missing []*guest
	claimed := map[int]*guest{}
	for _, e := range entries {
		g := b.guest(e.Name())
		if valid(g.id) != nil {
			continue
		}
		text, err := os.ReadFile(g.file("vm.json"))
		if errors.Is(err, syscall.ENOTDIR) {
			continue // regular file in vm_dir
		}
		if errors.Is(err, os.ErrNotExist) {
			if e.IsDir() {
				missing = append(missing, g)
			}
			continue
		}
		if err != nil {
			bad = append(bad, badEntry{g: g, err: err, readErr: true})
			continue
		}
		var r record
		if err := json.Unmarshal(text, &r); err != nil {
			bad = append(bad, badEntry{g: g, err: err})
			continue
		}
		if r.Number < 1 || r.Number > maxVMNumber {
			bad = append(bad, badEntry{g: g, err: fmt.Errorf("invalid VM number %d", r.Number)})
			continue
		}
		if r.CPUReserveMilli > 0 {
			g.cpu = r.CPU
			g.cpuReserveMilli = r.CPUReserveMilli
		}
		if len(r.GPUSlots) > 0 {
			g.gpuSlots = slices.Clone(r.GPUSlots)
			for _, slotID := range g.gpuSlots {
				if slot := b.gpuSlotByIDLocked(slotID); slot != nil {
					if slot.inUseBy == "" {
						slot.inUseBy = g.id
					} else if slot.inUseBy != g.id && len(b.gpuSlots) > 0 {
						b.gpuRecoveryBlocked = true
					}
				} else if len(b.gpuSlots) > 0 {
					b.gpuRecoveryBlocked = true
				}
			}
		}
		if s := running[r.Number]; s != nil {
			if dirID := s.vmDirID(dir); dirID != "" && dirID != g.id {
				// Another directory owns the open files of this survivor.
				// Keep g.number at 0 so Destroy cannot close the live VM's TAP.
				g.unverified = true
				g.recoverErr = fmt.Errorf("process %d for VM number %d uses directory %s instead of %s", s.ident.pid, r.Number, dirID, g.id)
				if len(b.gpuSlots) > 0 {
					b.gpuRecoveryBlocked = true
				}
				o.Log.Error("cannot match a running VM to its directory", "vm", g.id, "pid", s.ident.pid, "dir", dirID)
			} else if dirID == "" && s.hasUnknownFiles() {
				// Open files could not be inspected, so a duplicate vm.json
				// must not claim this survivor by number alone. Keep g.number
				// at 0 so Destroy cannot close the live VM's TAP.
				g.unverified = true
				if s.fdErr != nil {
					g.recoverErr = fmt.Errorf("cannot inspect open files of process %d for VM number %d: %w", s.ident.pid, r.Number, s.fdErr)
				} else {
					g.recoverErr = fmt.Errorf("cannot inspect open files of process %d for VM number %d", s.ident.pid, r.Number)
				}
				if len(b.gpuSlots) > 0 {
					b.gpuRecoveryBlocked = true
				}
				o.Log.Warn("could not inspect open files of a running VM", "vm", g.id, "pid", s.ident.pid, "error", s.fdErr)
			} else {
				delete(running, r.Number)
				claimed[r.Number] = g
				g.number = r.Number
				g.qemu, g.ident, g.extras = s.proc, s.ident, s.extraProcs()
				if s.fdErr != nil {
					o.Log.Warn("could not inspect open files of a running VM", "vm", g.id, "pid", s.ident.pid, "error", s.fdErr)
				}
				if g.lost = r.Number > network.Max() || r.Address != network.Guest(r.Number).Address; !g.lost {
					restoreNetwork(network, g.number)
				}
			}
		} else if owner := claimed[r.Number]; owner != nil {
			// Another VM already claimed the running process for this number.
			// Keep g.number at 0 so Destroy cannot close the live VM's TAP.
			g.unverified = true
			g.recoverErr = fmt.Errorf("process %d for VM number %d is already matched to directory %s instead of %s", owner.ident.pid, r.Number, owner.id, g.id)
			if len(b.gpuSlots) > 0 {
				b.gpuRecoveryBlocked = true
			}
			o.Log.Error("cannot match a running VM to its directory", "vm", g.id, "pid", owner.ident.pid, "dir", owner.id)
		} else if r.Number <= network.Max() {
			g.number = r.Number
		} else {
			g.lost = true
			o.Log.Warn("ignoring out-of-range VM number for stopped VM", "vm", g.id, "number", r.Number, "max", network.Max())
		}
		b.guests[g.id] = g
	}

	matchByDir := func(g *guest) bool {
		for number, s := range running {
			if !s.usesDir(g.dir) {
				continue
			}
			delete(running, number)
			g.number = number
			g.qemu, g.ident, g.extras = s.proc, s.ident, s.extraProcs()
			g.unrecoverable = true
			if g.lost = number < 1 || number > network.Max(); !g.lost {
				restoreNetwork(network, number)
			}
			return true
		}
		return false
	}

	var unmatchedBad []badEntry
	for _, item := range bad {
		if matchByDir(item.g) {
			if len(b.gpuSlots) > 0 {
				b.gpuRecoveryBlocked = true
			}
			o.Log.Error("cannot read what is known about a VM, but a QEMU process still uses its directory", "vm", item.g.id, "pid", item.g.qemu.Pid, "error", item.err)
			b.guests[item.g.id] = item.g
			continue
		}
		unmatchedBad = append(unmatchedBad, item)
	}

	var unmatchedMissing []*guest
	for _, g := range missing {
		if matchByDir(g) {
			if len(b.gpuSlots) > 0 {
				b.gpuRecoveryBlocked = true
			}
			o.Log.Error("a VM directory has no vm.json, but a QEMU process still uses it", "vm", g.id, "pid", g.qemu.Pid)
			b.guests[g.id] = g
			continue
		}
		unmatchedMissing = append(unmatchedMissing, g)
	}

	hasUnverifiedSurvivor := false
	hasForeignSurvivor := len(running) > 0
	for number, s := range running {
		if s.hasUnknownFiles() {
			hasUnverifiedSurvivor = true
		}
		o.Log.Warn("there is a VM that does not belong to vm_dir; stop its process if vm_dir has changed", "pid", s.proc.Pid, "interface", netiso.LinkName(number))
		s.release()
	}
	if (hasUnverifiedSurvivor || hasForeignSurvivor) && len(b.gpuSlots) > 0 {
		b.gpuRecoveryBlocked = true
	}

	for _, item := range unmatchedBad {
		if item.readErr {
			item.g.unverified = true
			item.g.vmJSONReadErr = true
			item.g.recoverErr = item.err
			if len(b.gpuSlots) > 0 {
				b.gpuRecoveryBlocked = true
			}
			o.Log.Warn("cannot read what is known about a VM, holding recovery and deletion until confirmed", "vm", item.g.id, "error", item.err)
		} else if hasUnverifiedSurvivor {
			item.g.unverified = true
			item.g.recoverErr = item.err
			if len(b.gpuSlots) > 0 {
				b.gpuRecoveryBlocked = true
			}
			o.Log.Warn("cannot read what is known about a VM, and cannot rule out a running QEMU process", "vm", item.g.id, "error", item.err)
		} else {
			if len(b.gpuSlots) > 0 {
				b.gpuRecoveryBlocked = true
			}
			o.Log.Warn("cannot read what is known about a VM, so it counts as stopped", "vm", item.g.id, "error", item.err)
		}
		b.guests[item.g.id] = item.g
	}
	for _, g := range unmatchedMissing {
		if hasUnverifiedSurvivor {
			g.unverified = true
			g.recoverErr = errors.New("vm.json is missing while a QEMU process could not be verified")
			o.Log.Warn("a VM directory has no vm.json, and cannot rule out a running QEMU process", "vm", g.id)
			b.guests[g.id] = g
		}
	}
	return b, nil
}

// adopt takes over vm_dir and the VMs that New has found there.
func (b *Backend) adopt(ctx context.Context) error {
	if err := private.Dir(b.dir); err != nil {
		return err
	}
	b.mu.Lock()
	for _, g := range b.guests {
		if g.lost && !g.unrecoverable && b.running(g) && g.qemu != nil {
			b.log.Error("stopping a VM that has lost its network, because network.subnet has changed", "vm", g.id)
			g.unwanted = true
			_ = g.qemu.Kill()
			for _, extra := range g.extras {
				_ = extra.proc.Kill()
			}
		}
	}
	b.mu.Unlock()
	// Whatever the earlier process has told Yield, nobody remembers it.
	if err := b.Yield(ctx, false); err != nil {
		b.log.Warn("VMs that run already may stay slow", "error", err)
	}
	return nil
}

func (b *Backend) guest(id string) *guest {
	dir := filepath.Join(b.dir, id)
	return &guest{id: id, dir: dir, console: filepath.Join(dir, "console.log")}
}

// Name implements vm.Backend.
func (b *Backend) Name() string { return "qemu" }

// Images implements vm.Backend.
func (b *Backend) Images() vm.Images { return b.images }

// Listen implements vm.Backend. Until ctx ends, it also keeps the logs of VMs
// small and guards their network.
func (b *Backend) Listen(ctx context.Context, port int) (net.Listener, string, error) {
	if err := b.adopt(ctx); err != nil {
		return nil, "", err
	}
	l, err := b.net.Listen(ctx, port)
	if err != nil {
		return nil, "", err
	}
	go func() {
		for tick := time.NewTicker(10 * time.Second); ; {
			select {
			case <-ctx.Done():
				tick.Stop()
				return
			case <-tick.C:
				b.trimLogs()
			}
		}
	}()
	return l, "http://" + l.Addr().String(), nil
}

func (b *Backend) trimLogs() {
	b.mu.Lock()
	var logs []string
	for _, g := range b.guests {
		logs = append(logs, g.console, g.file("qemu.log"))
	}
	b.mu.Unlock()
	for _, file := range logs {
		if err := trim(file); err != nil {
			b.log.Warn("could not shorten a log", "file", file, "error", err)
		}
	}
}

// Leave takes back what guests needed on this machine, once there are none.
func (b *Backend) Leave(context.Context) error { return b.net.Leave() }

// Configure implements vm.Backend.
func (b *Backend) Configure(_ context.Context, r api.Reach) error { return b.net.Set(r) }

// List implements vm.Backend.
func (b *Backend) List(context.Context) ([]vm.State, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []vm.State
	for id, g := range b.guests {
		s := vm.State{ID: id, Running: b.running(g)}
		var disk unix.Stat_t
		if unix.Stat(g.file("disk.qcow2"), &disk) == nil {
			s.Written = disk.Blocks * 512 // without the holes that the guest left when it deleted files
		}
		out = append(out, s)
	}
	return out, nil
}

// observeLocked checks the live state of g without calling Wait or blocking.
// The caller holds b.mu.
func (b *Backend) observeLocked(g *guest) processState {
	if g.qemu == nil {
		if g.unverified {
			return processUnknown
		}
		if g.starting {
			return processRunning
		}
		return processGone
	}
	if g.owned {
		return processRunning
	}
	state, err := b.observeProc(g.qemu, g.ident)
	for _, extra := range g.extras {
		es, eerr := b.observeProc(extra.proc, extra.ident)
		if es == processUnknown {
			state, err = processUnknown, eerr
		} else if es == processRunning && state == processGone {
			state, err = processRunning, nil
		}
	}
	if state == processUnknown {
		b.log.Warn("cannot determine whether a VM process is still running", "vm", g.id, "pid", g.qemu.Pid, "error", err)
		return processUnknown
	}
	if state == processRunning {
		return processRunning
	}
	_ = g.qemu.Release()
	for _, extra := range g.extras {
		_ = extra.proc.Release()
	}
	g.qemu, g.extras, g.starting = nil, nil, false
	if g.unwanted {
		return processGone
	}
	b.log.Log(context.Background(), slog.LevelInfo, "a VM has ended by itself", "vm", g.id, "qemu", "unknown", "log", tail(g.file("qemu.log")))
	return processGone
}

// running reports whether a VM is running or in an unknown state (conservatively
// treated as running). It never calls Wait while holding b.mu.
// The caller holds b.mu.
func (b *Backend) running(g *guest) bool {
	return b.observeLocked(g) != processGone
}

// Console implements vm.Console.
func (b *Backend) Console(id string) string {
	if err := valid(id); err != nil {
		return ""
	}
	return tail(b.guest(id).console)
}

// find returns a VM that runs.
func (b *Backend) find(id string) (*guest, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if g := b.guests[id]; g != nil && b.observeLocked(g) == processRunning {
		return g, nil
	}
	return nil, fmt.Errorf("the VM %s does not run", id)
}

// Attach implements vm.Backend. Attaching a disk again does nothing.
func (b *Backend) Attach(ctx context.Context, id string, d vm.Disk) error {
	if err := validSerial(d.Serial); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	g, err := b.find(id)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	wasUncertain := b.isAttachUncertain(g, d.Serial)
	if err := ctx.Err(); err != nil {
		if wasUncertain {
			return uncertainError(err, nil)
		}
		return err
	}
	socket := g.file("qmp.sock")
	m, err := connect(ctx, socket, 10*time.Second)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if wasUncertain {
				return uncertainError(err, nil)
			}
			return err
		}
		err = fmt.Errorf("cannot reach QEMU: %w", err)
		if wasUncertain {
			return uncertainError(err, nil)
		}
		return err
	}
	if err := m.greet(); err != nil {
		m.close()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if wasUncertain {
				return uncertainError(err, nil)
			}
			return err
		}
		err = fmt.Errorf("QEMU does not answer: %w", err)
		if wasUncertain {
			return uncertainError(err, nil)
		}
		return err
	}

	attempt := &attachAttempt{
		opaque:       newFDOpaque(d.Serial),
		cleanOrphans: wasUncertain,
	}
	err = m.attachAttempt(d, attempt)
	// QEMU serves one QMP connection at a time; always close the primary
	// monitor before opening an independent reconcile connection.
	m.close()

	if attempt.attached {
		needCleanup := (attempt.cleanOrphans && !attempt.orphansCleaned) ||
			(attempt.nodeSent && attempt.nodeName != "" && attempt.nodeName != attempt.attachedName && !attempt.nodeDefiniteFail && !attempt.nodeCleaned) ||
			(attempt.fdKnown && !attempt.fdRemoved && attempt.nodeName != "" && attempt.nodeName != attempt.attachedName)
		if needCleanup {
			err = b.reconcileAttach(socket, d, attempt, err)
		}
		if errors.Is(err, vm.ErrAttachUncertain) {
			b.setAttachUncertain(g, d.Serial, true)
			if !errors.Is(err, vm.ErrAttached) {
				return errors.Join(err, vm.ErrAttached)
			}
			return err
		}
		b.setAttachUncertain(g, d.Serial, false)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return errors.Join(err, vm.ErrAttached)
		}
		return nil
	}
	if err == nil {
		b.setAttachUncertain(g, d.Serial, false)
		return nil
	}
	if attempt.needReconcile() {
		err = b.reconcileAttach(socket, d, attempt, err)
		if err == nil && attempt.attached {
			err = ctx.Err()
		}
	} else if wasUncertain && !attempt.orphansCleaned {
		err = uncertainError(err, nil)
	}
	switch {
	case errors.Is(err, vm.ErrAttachUncertain):
		b.setAttachUncertain(g, d.Serial, true)
	case errors.Is(err, vm.ErrAttached):
		b.setAttachUncertain(g, d.Serial, false)
	default:
		if attempt.attached && err != nil {
			b.setAttachUncertain(g, d.Serial, false)
			return errors.Join(err, vm.ErrAttached)
		}
		b.setAttachUncertain(g, d.Serial, false)
	}
	return err
}

func (b *Backend) isAttachUncertain(g *guest, serial string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return g.uncertain[serial]
}

func (b *Backend) setAttachUncertain(g *guest, serial string, uncertain bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if uncertain {
		if g.uncertain == nil {
			g.uncertain = map[string]bool{}
		}
		g.uncertain[serial] = true
		return
	}
	delete(g.uncertain, serial)
}

// Dial implements vm.Backend.
func (b *Backend) Dial(ctx context.Context, id string, port int) (net.Conn, error) {
	g, err := b.find(id)
	if err != nil {
		return nil, err
	}
	return b.net.Dial(ctx, g.number, port)
}

// Yield implements vm.Backend. It also applies to VMs that start later.
func (b *Backend) Yield(_ context.Context, yield bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.yield = yield
	var targets []priorityTarget
	for _, g := range b.guests {
		if g.qemu != nil && b.observeLocked(g) == processRunning {
			nice := 0
			if !yield {
				nice = vm.ReserveNice(g.cpu, g.cpuReserveMilli)
			}
			if g.ident.pid > 0 && g.ident.startTime > 0 {
				targets = append(targets, priorityTarget{ident: g.ident, nice: nice})
			}
			for _, extra := range g.extras {
				if extra.ident.pid > 0 && extra.ident.startTime > 0 {
					targets = append(targets, priorityTarget{ident: extra.ident, nice: nice})
				}
			}
		}
	}
	return prioritizeTargets(targets, yield)
}

// valid keeps names of VMs from meaning another directory.
func valid(id string) error {
	const allowed = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_."
	if id == "" || id[0] == '.' || strings.Trim(id, allowed) != "" {
		return fmt.Errorf("a VM cannot have the name %q", id)
	}
	return nil
}

// add makes the directory of a new VM and gives it a number.
func (b *Backend) add(id string, res api.Resources, gpu api.GPURequest) (*guest, error) {
	if err := valid(id); err != nil {
		return nil, err
	}
	g := b.guest(id)
	b.mu.Lock()
	defer b.mu.Unlock()
	if gpu.Count > 0 {
		slot, err := b.reserveGPUSlotLocked(id, gpu)
		if err != nil {
			return nil, err
		}
		g.gpuSlots = []string{slot.id}
	}
	taken := map[int]bool{}
	for _, other := range b.guests {
		taken[other.number] = true
	}
	for range b.net.Max() {
		b.last = b.last%b.net.Max() + 1
		if !taken[b.last] && !b.net.InUse(b.last) {
			g.number = b.last
			break
		}
	}
	if g.number == 0 {
		b.releaseGPUSlotsLocked(id, g.gpuSlots, nil)
		return nil, errors.New("there are no addresses left for more VMs; set a larger network.subnet in agent.yaml")
	}
	if err := os.Mkdir(g.dir, 0o700); err != nil {
		b.releaseGPUSlotsLocked(id, g.gpuSlots, nil)
		return nil, err
	}
	r := record{Number: g.number, GPUSlots: g.gpuSlots, Address: b.net.Guest(g.number).Address}
	if res.CPUReserveMilli > 0 {
		r.CPU, r.CPUReserveMilli = res.CPU, res.CPUReserveMilli
		g.cpu, g.cpuReserveMilli = res.CPU, res.CPUReserveMilli
	}
	text, err := json.Marshal(r)
	if err == nil {
		err = private.Write(g.file("vm.json"), text)
	}
	if err != nil {
		b.releaseGPUSlotsLocked(id, g.gpuSlots, nil)
		return nil, errors.Join(err, os.RemoveAll(g.dir))
	}
	g.starting = true
	b.guests[id] = g
	return g, nil
}

// Start implements vm.Backend.
func (b *Backend) Start(ctx context.Context, s vm.Spec) error {
	g, err := b.add(s.ID, s.Resources, s.GPU)
	if err != nil {
		return err
	}
	if err := b.start(g, s); err != nil {
		return errors.Join(err, b.Destroy(ctx, s.ID))
	}
	return nil
}

func (b *Backend) start(g *guest, s vm.Spec) error {
	image, release, err := b.images.File(s.Image)
	if err != nil {
		return err
	}
	g.release = release
	m := &machine{name: g.id, resources: s.Resources}
	defer m.close()
	// Each of these takes a few milliseconds, and somebody is waiting for the VM.
	var tasks errgroup.Group
	tasks.Go(func() error { return b.plug(g, m) })
	tasks.Go(func() error {
		size, err := imageSize(image)
		if err != nil {
			return err
		}
		if err := disk.CreateOverlay(g.file("disk.qcow2"), image, max(size, s.Resources.DiskGiB<<30)); err != nil {
			return err
		}
		if m.base, err = os.Open(image); err != nil {
			return err
		}
		m.disk, err = os.OpenFile(g.file("disk.qcow2"), os.O_RDWR, 0)
		return err
	})
	tasks.Go(func() error {
		network := b.net.Guest(g.number)
		s.Bootstrap.Network = &network
		bootstrap, err := json.Marshal(s.Bootstrap)
		if err != nil {
			return err
		}
		helper, err := iso.Copy("runherd-guest", s.GuestBinary)
		if err != nil {
			return err
		}
		if err := iso.Write(g.file("medium.iso"), "RUNHERD", iso.Bytes("bootstrap.json", bootstrap), helper); err != nil {
			return err
		}
		m.medium, err = os.Open(g.file("medium.iso"))
		return err
	})
	if err := tasks.Wait(); err != nil {
		return err
	}
	if len(g.gpuSlots) > 0 {
		b.mu.Lock()
		slot := b.gpuSlotByIDLocked(g.gpuSlots[0])
		b.mu.Unlock()
		if slot == nil {
			return fmt.Errorf("GPU slot %s is not configured", g.gpuSlots[0])
		}
		if !b.emulate {
			if err := checkMemlock(s.Resources.MemoryMiB); err != nil {
				return err
			}
		}
		att, err := openGPUAttach(b.gpuFSOrDefault(), api.HostPlatform().Arch, g.dir, slot)
		if err != nil {
			return err
		}
		m.gpu = att
	}
	return b.boot(g, m)
}

// imageSize returns the size of the disk in an image. It refuses files that lead to
// others, which would be read on behalf of the guest.
func imageSize(path string) (int64, error) {
	i, err := disk.Stat(path)
	if err == nil && (i.Format != disk.QCOW2 || i.Backing != "") {
		err = fmt.Errorf("%s is not a complete QCOW2 image", path)
	}
	return i.Size, err
}

// plug sets up the network of a VM.
func (b *Backend) plug(g *guest, m *machine) (err error) {
	m.mac = b.net.Guest(g.number).MAC
	if m.queues, err = b.net.Open(g.number, userBase+g.number, min(m.resources.CPU, 4)); err != nil || b.emulate {
		return err
	}
	for range m.queues {
		f, err := os.OpenFile("/dev/vhost-net", os.O_RDWR, 0)
		if err != nil {
			return err
		}
		m.vhost = append(m.vhost, f)
	}
	return nil
}

// boot starts QEMU and returns when the VM runs.
func (b *Backend) boot(g *guest, m *machine) error {
	socket, err := net.ListenUnix("unix", &net.UnixAddr{Name: g.file("qmp.sock"), Net: "unix"})
	if err != nil {
		return fmt.Errorf("cannot make a socket for QEMU; vm_dir must not be longer than about 60 characters: %w", err)
	}
	socket.SetUnlinkOnClose(false)
	defer socket.Close()
	if m.control, err = socket.File(); err != nil {
		return err
	}
	if m.console, err = os.OpenFile(g.console, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
		return err
	}
	log, err := os.OpenFile(g.file("qemu.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()

	binary, err := program()
	if err != nil {
		return err
	}
	h := host{arch: api.HostPlatform().Arch, nested: b.nested, emulate: b.emulate}
	if h.arch == api.ARM64 {
		if h.firmware, err = firmware(); err != nil {
			return err
		}
	}
	var groups []uint32
	if !b.emulate {
		if groups, err = kvm(); err != nil {
			return err
		}
	}
	// The connection waits in the socket until QEMU comes for it, and breaks when
	// QEMU ends instead. It does not matter how long QEMU takes.
	control, err := connect(context.Background(), g.file("qmp.sock"), 30*time.Second)
	if err != nil {
		return err
	}
	defer control.close()

	command := h.command(m)
	user := uint32(userBase + g.number)
	cmd := exec.Command(binary, command.args...)
	cmd.Env, cmd.Dir, cmd.ExtraFiles = []string{}, "/", command.files
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:     true,
		Credential: &syscall.Credential{Uid: user, Gid: user, Groups: groups},
		// Its only way to a network is the interface of the guest.
		Cloneflags: syscall.CLONE_NEWNET,
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("cannot start QEMU: %w", err)
	}
	ident, identErr := captureProcIdent("/proc", cmd.Process.Pid, g.number)
	b.mu.Lock()
	done := make(chan struct{})
	g.qemu, g.owned, g.done = cmd.Process, true, done
	if identErr == nil {
		g.ident = ident
	}
	b.mu.Unlock()
	go b.reap(g, cmd.Process, done)
	// The agent is protected from being ended when memory runs out, and QEMU has
	// inherited that. A VM should go before anything else on this machine.
	if identErr != nil {
		b.log.Warn("other programs may be ended before a new VM when memory runs out", "vm", g.id, "error", identErr)
	} else if err := writeOOMScoreAdj("/proc", ident, "500"); err != nil {
		b.log.Warn("other programs may be ended before a new VM when memory runs out", "vm", g.id, "error", err)
	}
	socket.Close()
	m.close()
	if err := control.greet(); err != nil {
		return fmt.Errorf("QEMU could not start the VM: %w: %s", err, tail(g.file("qemu.log")))
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	g.starting = false
	nice := vm.ReserveNice(g.cpu, g.cpuReserveMilli)
	if b.yield {
		if identErr != nil {
			b.log.Warn("a new VM gets in the way of the owner of this machine", "vm", g.id, "error", identErr)
		} else if err := prioritizeTargets([]priorityTarget{{ident: ident, nice: 0}}, true); err != nil {
			b.log.Warn("a new VM gets in the way of the owner of this machine", "vm", g.id, "error", err)
		}
	} else if nice > 0 {
		if identErr != nil {
			b.log.Warn("could not set relative CPU priority for a new VM", "vm", g.id, "error", identErr)
		} else if err := prioritizeTargets([]priorityTarget{{ident: ident, nice: nice}}, false); err != nil {
			b.log.Warn("could not set relative CPU priority for a new VM", "vm", g.id, "error", err)
		}
	}
	return nil
}

// Destroy implements vm.Backend.
func (b *Backend) Destroy(_ context.Context, id string) error {
	if err := valid(id); err != nil {
		return err
	}
	b.mu.Lock()
	g := b.guests[id]
	b.mu.Unlock()
	if g == nil {
		g = b.guest(id) // it may have got no further than having a directory
	}
	if err := b.stop(g); err != nil {
		return err
	}
	b.mu.Lock()
	number := g.number
	b.mu.Unlock()
	if number > 0 && (b.net == nil || number <= b.net.Max()) {
		if err := b.closeNetwork(number); err != nil {
			return err
		}
	}
	if g.release != nil {
		g.release()
		g.release = nil
	}
	// vm.json goes last. Until then, the VM is not forgotten.
	files, err := os.ReadDir(g.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, f := range files {
		if f.Name() != "vm.json" {
			if err := os.Remove(g.file(f.Name())); err != nil {
				return err
			}
		}
	}
	if err := os.RemoveAll(g.dir); err != nil {
		return err
	}
	b.mu.Lock()
	gpuSlots := slices.Clone(g.gpuSlots)
	var verifySlot *gpuSlot
	if len(gpuSlots) > 0 {
		if s := b.gpuSlotByIDLocked(gpuSlots[0]); s != nil && s.inUseBy == id {
			verifySlot = s
		}
	}
	b.mu.Unlock()
	var qErr error
	if verifySlot != nil && (!b.emulate || b.gpuFS.sysfsPCI != "") {
		qErr = verifyGPUHealthy(b.gpuFSOrDefault(), verifySlot)
		if qErr != nil {
			b.log.Error("quarantining GPU slot after VM teardown", "vm", id, "slot", verifySlot.id, "error", qErr)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(gpuSlots) > 0 {
		b.releaseGPUSlotsLocked(id, gpuSlots, qErr)
	}
	delete(b.guests, id)
	return nil
}

func (b *Backend) reap(g *guest, p *os.Process, done chan struct{}) {
	state, err := p.Wait()
	b.mu.Lock()
	if g.qemu == p {
		g.qemu, g.result, g.waitErr, g.starting = nil, state, err, false
	}
	unwanted := g.unwanted
	close(done)
	b.mu.Unlock()
	if unwanted {
		return
	}
	level, status := slog.LevelInfo, "unknown"
	if err == nil {
		status = state.String()
		if !state.Success() {
			level = slog.LevelError
		}
	}
	b.log.Log(context.Background(), level, "a VM has ended by itself", "vm", g.id, "qemu", status, "log", tail(g.file("qemu.log")))
}

// stop ends QEMU without asking the guest and confirms it is gone before
// Destroy removes any files.
func (b *Backend) stop(g *guest) error {
	b.mu.Lock()
	g.unwanted, g.starting = true, false
	p, owned, done := g.qemu, g.owned, g.done
	b.mu.Unlock()
	if p == nil {
		matched, err := b.confirmNoSurvivor(g)
		if err != nil {
			return err
		}
		if !matched {
			return nil
		}
		return b.stopAdopted(g)
	}
	if owned && done != nil {
		pid := p.Pid
		if err := p.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("cannot end QEMU, process %d: %w", pid, err)
		}
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
			return nil
		case <-timer.C:
			return fmt.Errorf("QEMU does not end; process %d probably waits for a disk that does not answer", pid)
		}
	}
	return b.stopAdopted(g)
}

func (b *Backend) stopAdopted(g *guest) error {
	for start := time.Now(); ; time.Sleep(2 * time.Millisecond) {
		b.mu.Lock()
		p, ident, extras := g.qemu, g.ident, slices.Clone(g.extras)
		b.mu.Unlock()
		if p == nil {
			return nil
		}
		state, obsErr := b.observeProc(p, ident)
		var runningProcs []*os.Process
		if state == processRunning {
			runningProcs = append(runningProcs, p)
		}
		for _, extra := range extras {
			es, eerr := b.observeProc(extra.proc, extra.ident)
			if es == processUnknown {
				state, obsErr = processUnknown, eerr
			} else if es == processRunning {
				runningProcs = append(runningProcs, extra.proc)
				if state == processGone {
					state, obsErr = processRunning, nil
				}
			}
		}
		if state == processUnknown {
			return fmt.Errorf("cannot confirm QEMU process %d has ended: %w", p.Pid, obsErr)
		}
		if state == processGone {
			b.mu.Lock()
			if g.qemu == p {
				_ = p.Release()
				for _, extra := range extras {
					_ = extra.proc.Release()
				}
				g.qemu, g.extras, g.starting = nil, nil, false
			}
			b.mu.Unlock()
			return nil
		}
		for _, rp := range runningProcs {
			if err := rp.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, unix.ESRCH) {
				return fmt.Errorf("cannot end QEMU, process %d: %w", rp.Pid, err)
			}
		}
		if time.Since(start) > 10*time.Second {
			return fmt.Errorf("QEMU does not end; process %d probably waits for a disk that does not answer", p.Pid)
		}
	}
}

// confirmNoSurvivor re-scans running VM processes before deleting a directory
// whose state is unverified or unknown to this Backend. It returns matched=true
// if a live QEMU process was found using g.dir and attached to g for stopping.
func (b *Backend) confirmNoSurvivor(g *guest) (matched bool, err error) {
	b.mu.Lock()
	unverified, vmJSONReadErr, recoverErr, number := g.unverified, g.vmJSONReadErr, g.recoverErr, g.number
	b.mu.Unlock()
	needScan := unverified || vmJSONReadErr || recoverErr != nil
	if !needScan && number == 0 {
		entries, err := os.ReadDir(g.dir)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		needScan = len(entries) > 0
	}
	if !needScan {
		return false, nil
	}
	found, err := b.scanSurvivors()
	if err != nil {
		return false, fmt.Errorf("cannot verify VM %s before deletion: %w", g.id, err)
	}
	defer releaseAll(found)
	var unknownPID int
	for num, s := range found {
		if s.usesDir(g.dir) {
			delete(found, num)
			lost := b.net != nil && (num < 1 || num > b.net.Max())
			b.mu.Lock()
			g.number = num
			g.qemu, g.ident, g.extras = s.proc, s.ident, s.extraProcs()
			g.unrecoverable = true
			g.unverified = false
			g.vmJSONReadErr = false
			g.recoverErr = nil
			g.lost = lost
			b.guests[g.id] = g
			b.mu.Unlock()
			if b.net != nil && !lost {
				restoreNetwork(b.net, num)
			}
			return true, nil
		}
		if s.hasUnknownFiles() && unknownPID == 0 {
			unknownPID = s.ident.pid
		}
	}
	if unknownPID != 0 {
		return false, fmt.Errorf("cannot verify VM %s before deletion: open files of process %d could not be inspected", g.id, unknownPID)
	}
	if vmJSONReadErr {
		text, err := os.ReadFile(g.file("vm.json"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("cannot verify VM %s before deletion: %w", g.id, err)
		}
		if err == nil {
			var r record
			if err := json.Unmarshal(text, &r); err == nil && r.Number > 0 && r.Number <= maxVMNumber {
				if s := found[r.Number]; s != nil {
					dirID := s.vmDirID(b.dir)
					if dirID != "" && dirID != g.id {
						return false, fmt.Errorf("cannot verify VM %s before deletion: process %d for VM number %d uses directory %s", g.id, s.ident.pid, r.Number, dirID)
					}
					if dirID == "" && s.hasUnknownFiles() {
						return false, fmt.Errorf("cannot verify VM %s before deletion: open files of process %d for VM number %d could not be inspected", g.id, s.ident.pid, r.Number)
					}
					b.mu.Lock()
					if owner := b.numberOwnerLocked(g, r.Number); owner != nil {
						b.mu.Unlock()
						return false, fmt.Errorf("cannot verify VM %s before deletion: VM number %d is already assigned to %s", g.id, r.Number, owner.id)
					}
					delete(found, r.Number)
					lost := b.net != nil && r.Number > b.net.Max()
					g.number = r.Number
					g.qemu, g.ident, g.extras = s.proc, s.ident, s.extraProcs()
					g.unrecoverable = true
					g.unverified = false
					g.vmJSONReadErr = false
					g.recoverErr = nil
					g.lost = lost
					b.guests[g.id] = g
					b.mu.Unlock()
					if b.net != nil && !lost {
						restoreNetwork(b.net, r.Number)
					}
					return true, nil
				}
				b.mu.Lock()
				if b.numberOwnerLocked(g, r.Number) == nil && (b.net == nil || r.Number <= b.net.Max()) {
					g.number = r.Number
					if r.CPUReserveMilli > 0 {
						g.cpu, g.cpuReserveMilli = r.CPU, r.CPUReserveMilli
					}
				}
				b.mu.Unlock()
			}
		}
	}
	b.mu.Lock()
	g.unverified = false
	g.vmJSONReadErr = false
	g.recoverErr = nil
	b.mu.Unlock()
	return false, nil
}

// Build implements vm.Builder.
func (b *Backend) Build(ctx context.Context, build vm.Build) (err error) {
	g, err := b.add(build.ID, api.Resources{}, api.GPURequest{})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, b.Destroy(ctx, build.ID)) }()
	b.mu.Lock()
	g.console = build.Console
	b.mu.Unlock()
	m := &machine{name: g.id, resources: build.Resources, lasting: true}
	defer m.close()
	if _, err := imageSize(build.Disk); err != nil {
		return err
	}
	if m.disk, err = os.OpenFile(build.Disk, os.O_RDWR, 0); err != nil {
		return err
	}
	if m.medium, err = os.Open(build.Seed); err != nil {
		return err
	}
	if err := b.plug(g, m); err != nil {
		return err
	}

	tasks, ctx := errgroup.WithContext(ctx)
	off := errors.New("the VM is off")
	tasks.Go(func() error { return b.net.ServeDHCP(ctx, g.number) })
	tasks.Go(func() error {
		if err := b.boot(g, m); err != nil {
			return err
		}
		for {
			b.mu.Lock()
			running := b.running(g)
			b.mu.Unlock()
			if !running {
				return off
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	})
	if err := tasks.Wait(); err != off {
		return err
	}
	// A signal ends QEMU as if the guest had wanted it. Only its log tells the
	// difference to an image that is ready.
	log := tail(g.file("qemu.log"))
	b.mu.Lock()
	result := g.result
	b.mu.Unlock()
	if result == nil || !result.Success() || strings.Contains(log, "terminating on signal") {
		return fmt.Errorf("QEMU has ended before its guest was done: %s: %s", result, log)
	}
	f, err := os.Open(build.Disk)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
