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
	"os"
	"os/exec"
	"path/filepath"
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
	Nested  bool // guests may use virtualization themselves
	Log     *slog.Logger
}

// Backend implements vm.Backend and vm.Builder.
type Backend struct {
	dir              string
	images           vm.ImageFiles
	nested           bool
	log              *slog.Logger
	net              *netiso.Network
	emulate          bool          // do without KVM, for tests
	reconcileTimeout time.Duration // bounded QMP reconcile timeout; 0 uses defaultReconcileTimeout

	mu     sync.Mutex
	guests map[string]*guest
	last   int  // the number that was given out last
	yield  bool // see Yield
}

var _ interface {
	vm.Backend
	vm.Builder
	vm.Console
} = (*Backend)(nil)

type guest struct {
	id, dir string
	number  int // 0 when it is not known any more; then there is no QEMU either
	console string
	release func() // lets go of the image

	// Backend.mu guards the rest.
	starting  bool
	lost      bool             // its address is not one of ours any more
	unwanted  bool             // nobody has to be told when QEMU ends
	qemu      *os.Process      // nil when there is none
	result    *os.ProcessState // how QEMU has ended, if this process had started it
	uncertain map[string]bool  // serials whose last attach or orphan cleanup was uncertain
}

func (g *guest) file(name string) string { return filepath.Join(g.dir, name) }

// record is vm.json.
type record struct {
	Number  int    `json:"number"`
	Address string `json:"address"`
}

// New finds the VMs that an earlier process of the agent has started. It changes
// nothing, because the agent may still be running, or somebody only wants to know
// about this machine. The machine need not be ready for VMs, see Probe.
func New(o Options) (*Backend, error) {
	network, err := netiso.New(o.Network, filepath.Join(o.Dir, "reach.json"), o.Log)
	if err != nil {
		return nil, err
	}
	// Starting anywhere keeps numbers from being used again soon after a restart.
	b := &Backend{
		dir: o.Dir, images: o.Images, nested: o.Nested, log: o.Log, net: network,
		guests: map[string]*guest{}, last: rand.IntN(network.Max()),
	}

	entries, err := os.ReadDir(o.Dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	running, err := survivors()
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		g := b.guest(e.Name())
		text, err := os.ReadFile(g.file("vm.json"))
		if valid(g.id) != nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue // not a VM
		}
		var r record
		if err == nil {
			err = json.Unmarshal(text, &r)
		}
		if err != nil {
			o.Log.Warn("cannot read what is known about a VM, so it counts as stopped", "vm", g.id, "error", err)
		}
		g.number, g.qemu = r.Number, running[r.Number]
		delete(running, r.Number)
		if g.qemu != nil {
			if g.lost = r.Number > network.Max() || r.Address != network.Guest(r.Number).Address; !g.lost {
				network.Restore(g.number)
			}
		}
		b.guests[g.id] = g
	}
	for number, p := range running {
		o.Log.Warn("there is a VM that does not belong to vm_dir; stop its process if vm_dir has changed", "pid", p.Pid, "interface", netiso.LinkName(number))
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
		if g.lost && b.running(g) {
			b.log.Error("stopping a VM that has lost its network, because network.subnet has changed", "vm", g.id)
			g.unwanted = true
			_ = g.qemu.Kill()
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

// running reports whether a VM is there. When its QEMU has ended, this takes note
// of it. The caller holds the lock.
func (b *Backend) running(g *guest) bool {
	if g.qemu == nil {
		return g.starting
	}
	if !ended(g.qemu) {
		return true
	}
	// This does not wait any more. It fails when an earlier process of the agent
	// had started QEMU.
	state, err := g.qemu.Wait()
	if err != nil {
		_ = g.qemu.Release()
	}
	g.qemu, g.result, g.starting = nil, state, false
	if g.unwanted {
		return false
	}
	level, status := slog.LevelInfo, "unknown"
	if err == nil {
		status = state.String()
		if !state.Success() {
			level = slog.LevelError
		}
	}
	b.log.Log(context.Background(), level, "a VM has ended by itself", "vm", g.id, "qemu", status, "log", tail(g.file("qemu.log")))
	return false
}

// Console implements vm.Console.
func (b *Backend) Console(id string) string { return tail(b.guest(id).console) }

// find returns a VM that runs.
func (b *Backend) find(id string) (*guest, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if g := b.guests[id]; g != nil && b.running(g) {
		return g, nil
	}
	return nil, fmt.Errorf("the VM %s does not run", id)
}

// Attach implements vm.Backend. Attaching a disk again does nothing.
func (b *Backend) Attach(ctx context.Context, id string, d vm.Disk) error {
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
	case errors.Is(err, vm.ErrAttached):
		b.setAttachUncertain(g, d.Serial, false)
	case errors.Is(err, vm.ErrAttachUncertain):
		b.setAttachUncertain(g, d.Serial, true)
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
	var pids []int
	for _, g := range b.guests {
		if g.qemu != nil && b.running(g) {
			pids = append(pids, g.qemu.Pid)
		}
	}
	return prioritize(pids, yield)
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
func (b *Backend) add(id string) (*guest, error) {
	if err := valid(id); err != nil {
		return nil, err
	}
	g := b.guest(id)
	b.mu.Lock()
	defer b.mu.Unlock()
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
		return nil, errors.New("there are no addresses left for more VMs; set a larger network.subnet in agent.yaml")
	}
	if err := os.Mkdir(g.dir, 0o700); err != nil {
		return nil, err
	}
	text, err := json.Marshal(record{Number: g.number, Address: b.net.Guest(g.number).Address})
	if err == nil {
		err = os.WriteFile(g.file("vm.json"), text, 0o600)
	}
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(g.dir))
	}
	g.starting = true
	b.guests[id] = g
	return g, nil
}

// Start implements vm.Backend.
func (b *Backend) Start(ctx context.Context, s vm.Spec) error {
	g, err := b.add(s.ID)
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
	b.mu.Lock()
	g.qemu = cmd.Process
	b.mu.Unlock()
	// The agent is protected from being ended when memory runs out, and QEMU has
	// inherited that. A VM should go before anything else on this machine.
	if err := os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", cmd.Process.Pid), []byte("500"), 0); err != nil {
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
	if b.yield {
		if err := prioritize([]int{cmd.Process.Pid}, true); err != nil {
			b.log.Warn("a new VM gets in the way of the owner of this machine", "vm", g.id, "error", err)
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
	if g.number > 0 {
		if err := b.net.Close(g.number); err != nil {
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
	defer b.mu.Unlock()
	delete(b.guests, id)
	return nil
}

// stop ends QEMU without asking the guest.
func (b *Backend) stop(g *guest) error {
	for start := time.Now(); ; time.Sleep(2 * time.Millisecond) {
		b.mu.Lock()
		g.unwanted, g.starting = true, false
		if !b.running(g) {
			b.mu.Unlock()
			return nil
		}
		pid, err := g.qemu.Pid, g.qemu.Kill()
		b.mu.Unlock()
		if err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("cannot end QEMU, process %d: %w", pid, err)
		}
		if time.Since(start) > 10*time.Second {
			return fmt.Errorf("QEMU does not end; process %d probably waits for a disk that does not answer", pid)
		}
	}
}

// Build implements vm.Builder.
func (b *Backend) Build(ctx context.Context, build vm.Build) (err error) {
	g, err := b.add(build.ID)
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
	if g.result == nil || !g.result.Success() || strings.Contains(log, "terminating on signal") {
		return fmt.Errorf("QEMU has ended before its guest was done: %s: %s", g.result, log)
	}
	f, err := os.Open(build.Disk)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
