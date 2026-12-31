//go:build unix

// Package tart runs macOS and Linux guests on Macs with Apple silicon. It drives
// Tart, which the owner of the Mac installs, through its command line.
//
// Everything lies below Options.Dir:
//
//	tart/     Tart's home (TART_HOME): VMs, images, what it downloaded
//	pull/     a second home, only for downloads; see fetch
//	guests/   per VM the medium that its guest starts from, and Tart's output
//	logs/     output of the scripts that prepare macOS images
//	sources   the downloaded images, one per line
//
// A VM is a `tart run` process in a session of its own, so it outlives the agent.
// Tart holds a lock on the VM's config.json for as long as the VM runs, and
// `tart list` looks at nothing else. So a new agent finds everything again
// without having written down anything.
package tart

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/iso"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/vm"
)

// Options say where things live and what guests may do.
type Options struct {
	Dir     string                                  // vm_dir: everything of ours lives below it, also Tart's home (TART_HOME)
	Images  vm.ImageFiles                           // QCOW2 files of Linux images; also gets Want for them
	Space   func(dir string) (hostinfo.Disk, error) // what the cache would give back counts as free
	Network config.AgentNetwork
	Nested  bool
	Log     *slog.Logger
}

// Every VM of ours has one of these prefixes. The rest of the name of an image is
// the name that users gave it, a comma, which is escaped in names, and what tells
// its versions apart.
const (
	guestPrefix = "runherd-vm-"    // runs a job; the rest is its ID
	macosPrefix = "runherd-macos-" // a macOS image, with the ID of its build
	linuxPrefix = "runherd-linux-" // a Linux image, with a hash of its file
	workPrefix  = "runherd-work-"  // becomes an image; worthless after a crash
)

func imageName(prefix, image, version string) string {
	return prefix + url.PathEscape(image) + "," + version
}

// Backend implements vm.Backend and vm.Builder.
type Backend struct {
	o      Options
	images *images

	// What only macOS can do; New sets it.
	look     func(context.Context) facts
	console  func(out io.Writer) (path string, finish func(), err error)
	throttle func(pid int, on bool) error

	tidyOnce sync.Once
	convert  sync.Mutex   // held while a Linux image is converted
	bases    sync.RWMutex // read-locked while an image is cloned, so that nobody removes it

	checking sync.Mutex
	checked  time.Time
	softnet  bool
	problem  error

	configMu configLock // serializes Configure with VM control creation, registration, and post-boot sync

	mu          sync.Mutex
	port        int // of the agent's listener for guests
	reach       api.Reach
	configGen   uint64              // incremented on every Configure call
	controls    map[string]*control // by name of the VM
	yielding    bool
	listOwn     func() ([]netip.Prefix, error) // nil uses ownAddresses; overridden in tests
	listBridges func() ([]netip.Prefix, error) // nil uses bridgePrefixes; overridden in tests
}

var _ interface {
	vm.Backend
	vm.Builder
} = (*Backend)(nil)

// newBackend changes nothing on this Mac, see Listen.
func newBackend(o Options) *Backend {
	b := &Backend{o: o, port: api.GuestPort, controls: map[string]*control{}}
	b.images = newImages(b)
	if n := o.Network; n.Subnet != "" || len(n.DNS) > 0 {
		o.Log.Warn("network.subnet and network.dns have no effect on a Mac: macOS chooses the networks of VMs and answers their DNS requests")
	}
	return b
}

// prepare makes the directories.
func (b *Backend) prepare() error {
	for _, dir := range []string{b.o.Dir, b.home(), filepath.Join(b.home(), "cache"), b.pullHome(), b.path("guests"), b.path("logs")} {
		if err := private.Dir(dir); err != nil {
			return err
		}
	}
	err := os.Symlink(filepath.Join("..", "tart", "cache"), filepath.Join(b.pullHome(), "cache"))
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}

func (b *Backend) Name() string { return "tart" }

// Images returns the images that VMs boot from.
func (b *Backend) Images() vm.Images { return b.images }

// Run prepares macOS images until ctx ends, in a VM that does not use more than
// room.
func (b *Backend) Run(ctx context.Context, room func() api.Resources) error {
	return b.images.run(ctx, room)
}

// Building is what the VM takes that prepares a macOS image, while there is one.
func (b *Backend) Building() api.Resources {
	b.images.mu.Lock()
	defer b.images.mu.Unlock()
	return b.images.reserved
}

// Changed is signalled when a state of a macOS image has changed.
func (b *Backend) Changed() <-chan struct{} { return b.images.changed }

func (b *Backend) path(name string) string     { return filepath.Join(b.o.Dir, name) }
func (b *Backend) home() string                { return b.path("tart") }
func (b *Backend) pullHome() string            { return b.path("pull") }
func (b *Backend) vmDir(name string) string    { return filepath.Join(b.home(), "vms", name) }
func (b *Backend) guestDir(name string) string { return filepath.Join(b.path("guests"), name) }

// vms returns the names of all VMs with a prefix, also of those that a crash left
// incomplete.
func (b *Backend) vms(prefix string) ([]string, error) {
	return names(b.vmDir(""), prefix)
}

func names(dir, prefix string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var found []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			found = append(found, e.Name())
		}
	}
	return found, err
}

func (b *Backend) exists(name string) bool {
	_, err := os.Stat(filepath.Join(b.vmDir(name), "config.json"))
	return err == nil
}

// command prepares a call of Tart. It never sees the VMs that the owner of the Mac
// keeps in ~/.tart. Without TART_NO_AUTO_PRUNE it would make room by deleting
// images.
func (b *Backend) command(ctx context.Context, home string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "tart", args...)
	cmd.Env = append(os.Environ(), "TART_HOME="+home, "TART_NO_AUTO_PRUNE=1")
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// tart runs a command of Tart that ends by itself and returns what it printed.
func (b *Backend) tart(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, 5*time.Minute, errors.New("no answer within five minutes"))
	defer cancel()
	cmd := b.command(ctx, b.home(), args...)
	var out, failure strings.Builder
	cmd.Stdout, cmd.Stderr = &capped{w: &out, left: 1 << 20}, &capped{w: &failure, left: 1 << 20}
	if err := cmd.Run(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			err = cause // and not just that the process was killed
		} else if failure.Len() > 0 {
			err = explain(failure.String())
		}
		return "", fmt.Errorf("tart %s: %w", args[0], err)
	}
	return strings.TrimSpace(out.String()), nil
}

var keychainErrors = regexp.MustCompile(`SecKeyCreateRandomKey_ios|Failed to generate keypair|Interaction is not allowed with the Security Server`)

// explain turns what a command of Tart printed before it failed into an error.
func explain(output string) error {
	switch {
	case strings.Contains(output, "exceeds the system limit"):
		return errors.New("two macOS VMs run on this Mac already, and macOS allows no more; VMs that somebody started by hand count as well")
	case keychainErrors.MatchString(output):
		return errKeychain
	}
	return errors.New(lastLines(output))
}

func lastLines(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	s := strings.Join(lines[max(0, len(lines)-5):], "\n")
	return strings.ToValidUTF8(s[max(0, len(s)-1000):], "")
}

// Start boots a clone of an image.
func (b *Backend) Start(ctx context.Context, s vm.Spec) error {
	name := guestPrefix + s.ID
	// The directory comes first and goes last: whatever else of the VM is there
	// after a crash, List shows it.
	if err := os.Mkdir(b.guestDir(name), 0o700); err != nil {
		return err
	}
	err := b.start(ctx, name, s)
	if err != nil {
		err = errors.Join(err, b.Destroy(context.WithoutCancel(ctx), s.ID))
	}
	return err
}

func (b *Backend) start(ctx context.Context, name string, s vm.Spec) error {
	medium, err := b.medium(b.guestDir(name), s)
	if err != nil {
		return err
	}
	if err := b.clone(ctx, name, s); err != nil {
		return err
	}
	if err := b.configure(ctx, name, s.Resources); err != nil {
		return err
	}
	if err := os.WriteFile(b.sizeFile(name), []byte(strconv.FormatInt(b.diskSize(name), 10)), 0o600); err != nil {
		return err
	}
	// Nobody needs the disk after a crash of the Mac, so it need not wait for the
	// hardware.
	args := []string{medium, "--root-disk-opts=caching=cached,sync=none"}
	if b.o.Nested && s.Platform.OS == api.Linux {
		args = append(args, "--nested")
	}
	_, err = b.boot(ctx, name, args...)
	return err
}

// medium writes what the image looks for when it starts, and returns the flag that
// attaches it. macOS guests mount a shared folder by themselves.
func (b *Backend) medium(dir string, s vm.Spec) (string, error) {
	boot, err := json.Marshal(s.Bootstrap)
	if err != nil {
		return "", err
	}
	if s.Platform.OS != api.MacOS {
		helper, err := iso.Copy("runherd-guest", s.GuestBinary)
		if err != nil {
			return "", err
		}
		path := filepath.Join(dir, "medium.iso")
		return "--disk=" + path + ":ro", iso.Write(path, "RUNHERD", iso.Bytes("bootstrap.json", boot), helper)
	}
	// The user in the guest need not have the number of the one out here. Nobody else
	// on the Mac gets as far as this directory.
	path := filepath.Join(dir, "medium")
	if err := os.Mkdir(path, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(path, "bootstrap.json"), boot, 0o644); err != nil {
		return "", err
	}
	helper, err := os.ReadFile(s.GuestBinary)
	if err != nil {
		return "", err
	}
	return "--dir=runherd:" + path + ":ro", os.WriteFile(filepath.Join(path, "runherd-guest"), helper, 0o755)
}

func (b *Backend) clone(ctx context.Context, name string, s vm.Spec) error {
	b.bases.RLock()
	defer b.bases.RUnlock()
	var base string
	var err error
	if s.Platform.OS == api.MacOS {
		base, err = b.images.ready(s.Image)
	} else {
		base, err = b.linuxImage(ctx, s.Image)
	}
	if err == nil {
		_, err = b.tart(ctx, "clone", base, name)
	}
	return err
}

// configure gives a stopped VM its share of the Mac and a network address of its
// own. A disk can only grow; guests grow their file systems themselves.
func (b *Backend) configure(ctx context.Context, name string, r api.Resources) error {
	out, err := b.tart(ctx, "get", name, "--format=json")
	if err != nil {
		return err
	}
	var is struct{ Disk *int64 } // in units of 10^9 bytes
	if err := json.Unmarshal([]byte(out), &is); err != nil {
		return fmt.Errorf("tart get: %w", err)
	}
	args := []string{"set", name, "--random-mac", fmt.Sprintf("--cpu=%d", r.CPU), fmt.Sprintf("--memory=%d", r.MemoryMiB)}
	if gb := (r.DiskGiB<<30 + 1e9 - 1) / 1e9; is.Disk != nil && gb > *is.Disk {
		args = append(args, fmt.Sprintf("--disk-size=%d", gb))
	}
	_, err = b.tart(ctx, args...)
	return err
}

// machine is a VM that this process started.
type machine struct {
	done chan struct{} // closed when the VM has ended
	log  string        // what Tart printed
	err  error         // how `tart run` ended; valid once done is closed
}

// failure says why a VM ended.
func (m *machine) failure() error {
	out, _ := os.ReadFile(m.log)
	if len(out) == 0 {
		return fmt.Errorf("the VM ended: %w", cmp.Or(m.err, errors.New("its guest switched it off")))
	}
	return explain(string(out))
}

// boot starts a VM and returns once it runs. args are further arguments of `tart
// run`.
func (b *Backend) boot(ctx context.Context, name string, args ...string) (*machine, error) {
	softnet, err := b.check(ctx)
	if err != nil {
		return nil, err
	}
	args = append([]string{"run", name, "--no-graphics", "--no-audio", "--no-clipboard"}, args...)
	// The VM must not end with ctx, which only limits its start.
	cmd := b.command(context.WithoutCancel(ctx), b.home(), args...)
	cmd.SysProcAttr = ownSession()
	if err := private.Dir(b.guestDir(name)); err != nil {
		return nil, err
	}
	m := &machine{done: make(chan struct{}), log: filepath.Join(b.guestDir(name), "tart.log")}
	log, err := os.OpenFile(m.log, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	var ctrl *control
	if softnet {
		// Serialize policy snapshot, process launch, and control registration with
		// Configure so a VM cannot boot with a stale policy missed by Configure.
		b.configMu.Lock()
		control, theirs, err := b.newControl()
		if err != nil {
			b.configMu.Unlock()
			return nil, err
		}
		defer theirs.Close()
		cmd.Args = append(cmd.Args, control.sent.flags(3)...)
		cmd.ExtraFiles = []*os.File{theirs} // number 3 in the new process
		if err := cmd.Start(); err != nil {
			b.configMu.Unlock()
			control.conn.Close()
			return nil, err
		}
		ctrl = control
		b.mu.Lock()
		b.controls[name] = control
		b.mu.Unlock()
		b.configMu.Unlock()
	} else if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		m.err = cmd.Wait()
		close(m.done)
		if ctrl != nil {
			b.dropControlIf(name, ctrl)
		}
	}()
	if err := b.booted(ctx, name, m); err != nil {
		if errors.Is(err, errKeychain) {
			b.checking.Lock()
			b.checked, b.problem = time.Now(), err
			b.checking.Unlock()
		}
		return nil, errors.Join(err, b.stop(context.WithoutCancel(ctx), name))
	}
	if ctrl != nil {
		if err := b.syncBootedControlContext(ctx, name, ctrl); err != nil {
			select {
			case <-m.done:
				// A short-lived guest may have already finished and closed its control.
				if m.err != nil {
					return nil, m.failure()
				}
				return m, nil
			default:
				return nil, errors.Join(err, b.stop(context.WithoutCancel(ctx), name))
			}
		}
	}
	return m, nil
}

// booted waits until a VM runs, which is when Tart opens its control socket.
func (b *Backend) booted(ctx context.Context, name string, m *machine) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		if _, err := os.Lstat(filepath.Join(b.vmDir(name), "control.sock")); err == nil {
			break
		}
		select {
		case <-m.done:
			if m.err == nil {
				return nil // it ran, and its guest was quick
			}
			return m.failure()
		case <-ctx.Done():
			return fmt.Errorf("the VM does not start: %w", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	b.mu.Lock()
	yielding := b.yielding
	b.mu.Unlock()
	if yielding {
		if err := b.setPriority(ctx, name, true); err != nil {
			b.o.Log.Warn("could not lower the priority of a VM", "vm", name, "error", err)
		}
	}
	return nil
}

// List returns all VMs that run jobs. The agent calls it every other second.
func (b *Backend) List(context.Context) ([]vm.State, error) {
	started, err1 := names(b.path("guests"), guestPrefix)
	cloned, err2 := b.vms(guestPrefix)
	running := map[string]bool{}
	for _, name := range append(started, cloned...) {
		running[name] = b.holder(name) != 0
	}
	list := make([]vm.State, 0, len(running))
	for name, r := range running {
		s := vm.State{ID: strings.TrimPrefix(name, guestPrefix), Running: r}
		if begin, err := os.ReadFile(b.sizeFile(name)); err == nil {
			n, _ := strconv.ParseInt(string(begin), 10, 64)
			s.Written = max(0, b.diskSize(name)-n)
		}
		list = append(list, s)
	}
	return list, errors.Join(err1, err2)
}

// diskSize is the space that the disk of a VM takes up. What it shares with its
// image counts as well, so sizeFile keeps the size from before the start.
func (b *Backend) diskSize(name string) int64 {
	info, err := os.Stat(filepath.Join(b.vmDir(name), "disk.img"))
	if err != nil {
		return 0
	}
	return allocated(info)
}

func (b *Backend) sizeFile(name string) string { return filepath.Join(b.guestDir(name), "disk-size") }

// holder returns the process that runs a VM, or 0.
func (b *Backend) holder(name string) int {
	return lockHolder(filepath.Join(b.vmDir(name), "config.json"))
}

// Destroy ends a VM and deletes it.
func (b *Backend) Destroy(ctx context.Context, id string) error {
	return b.remove(ctx, guestPrefix+id)
}

// remove ends a VM and deletes everything about it.
func (b *Backend) remove(ctx context.Context, name string) error {
	if err := b.stop(ctx, name); err != nil {
		return err
	}
	b.dropControl(name)
	if err := os.RemoveAll(b.vmDir(name)); err != nil {
		return err
	}
	return os.RemoveAll(b.guestDir(name))
}

// stop ends a VM, and every other command of Tart for it that is still at work
// after a crash of the agent.
func (b *Backend) stop(ctx context.Context, name string) error {
	const kill, giveUp = 5 * time.Second, 30 * time.Second
	begin := time.Now()
	for signal := os.Signal(os.Interrupt); ; {
		pids := b.processes(ctx, name)
		if len(pids) == 0 {
			return nil
		}
		if time.Since(begin) > giveUp {
			return fmt.Errorf("the process %d of the VM %s does not end", pids[0], name)
		}
		if signal != nil {
			for _, pid := range pids {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Signal(signal) // it may just have ended
				}
			}
			signal = nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if time.Since(begin) > kill {
			signal = os.Kill
		}
	}
}

// processes finds the commands of Tart that work on a VM. One that is about to run
// it does not hold the lock yet.
func (b *Backend) processes(ctx context.Context, name string) []int {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "pgrep", "-f", "tart (.* )?"+regexp.QuoteMeta(name)+"( |$)").Output()
	pids := numbers(string(out))
	if pid := b.holder(name); pid != 0 {
		pids = append(pids, pid)
	}
	return pids
}

func numbers(s string) []int {
	var found []int
	for _, f := range strings.Fields(s) {
		if n, err := strconv.Atoi(f); err == nil && n > 1 {
			found = append(found, n)
		}
	}
	return found
}

// tidy removes the VMs that were to become images when an earlier agent ended.
func (b *Backend) tidy(ctx context.Context) {
	b.tidyOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		left, err := b.vms(workPrefix)
		dirs, err2 := names(b.path("guests"), workPrefix)
		err = errors.Join(err, err2)
		for _, name := range append(left, dirs...) {
			err = errors.Join(err, b.remove(ctx, name))
		}
		if err != nil {
			b.o.Log.Warn("could not remove unfinished images", "error", err)
		}
	})
}

// Attach is not possible: Tart adds disks only when a VM starts.
func (b *Backend) Attach(context.Context, string, vm.Disk) error { return vm.ErrUnsupported }

// Dial connects to a guest.
func (b *Backend) Dial(ctx context.Context, id string, port int) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// This looks into the files of macOS's DHCP server. Softnet writes there, too.
	address, err := b.tart(ctx, "ip", guestPrefix+id)
	if err != nil {
		return nil, err
	}
	c, err := new(net.Dialer).DialContext(ctx, "tcp4", net.JoinHostPort(address, strconv.Itoa(port)))
	if errors.Is(err, syscall.EHOSTUNREACH) {
		err = fmt.Errorf("%w; if it stays like this, allow Runherd to use the local network in System Settings > Privacy & Security > Local Network", err)
	}
	return c, err
}

// Yield lowers the priority of all VMs or restores it.
func (b *Backend) Yield(ctx context.Context, yield bool) error {
	b.mu.Lock()
	b.yielding = yield
	b.mu.Unlock()
	guests, err1 := b.vms(guestPrefix)
	work, err2 := b.vms(workPrefix)
	err := errors.Join(err1, err2)
	for _, name := range append(guests, work...) {
		if b.holder(name) != 0 {
			err = errors.Join(err, b.setPriority(ctx, name, yield))
		}
	}
	return err
}

// setPriority applies to Tart and to the process of macOS that runs the VM. That
// one is not a child of Tart, but both have files of the VM open.
func (b *Backend) setPriority(ctx context.Context, name string, low bool) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-t", "+d", b.vmDir(name)).Output()
	pids := numbers(string(out))
	if len(pids) == 0 {
		return fmt.Errorf("lsof does not find the processes of %s: %w", name, cmp.Or(err, os.ErrNotExist))
	}
	err = nil
	for _, pid := range pids {
		if pid != os.Getpid() { // List may be looking at the VM just now
			err = errors.Join(err, b.throttle(pid, low))
		}
	}
	return err
}
