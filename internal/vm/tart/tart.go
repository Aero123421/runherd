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
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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

var (
	validIDPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	validImagePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	validVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	validSourcePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,511}$`)
)

func validID(id string) bool           { return validIDPattern.MatchString(id) }
func validImage(name string) bool      { return validImagePattern.MatchString(name) }
func validVersion(version string) bool { return validVersionPattern.MatchString(version) }

func validateSource(source string) error {
	if !validSourcePattern.MatchString(source) ||
		strings.Contains(source, "..") ||
		strings.Contains(source, "//") ||
		strings.Contains(source, "::") ||
		strings.Contains(source, "@@") ||
		strings.HasSuffix(source, "/") ||
		strings.HasSuffix(source, ":") ||
		strings.HasSuffix(source, "@") {
		return fmt.Errorf("invalid image source %q", source)
	}
	return nil
}

func validVMName(name string) bool {
	switch {
	case strings.HasPrefix(name, guestPrefix):
		return validID(strings.TrimPrefix(name, guestPrefix))
	case strings.HasPrefix(name, workPrefix):
		return validID(strings.TrimPrefix(name, workPrefix))
	case strings.HasPrefix(name, macosPrefix), strings.HasPrefix(name, linuxPrefix):
		rest := strings.TrimPrefix(strings.TrimPrefix(name, macosPrefix), linuxPrefix)
		image, version, ok := strings.Cut(rest, ",")
		return ok && validImage(image) && validVersion(version)
	default:
		return false
	}
}

func validWorkName(name string) bool {
	return strings.HasPrefix(name, workPrefix) && validID(strings.TrimPrefix(name, workPrefix))
}

// withinDir reports an error unless target is a direct child of base.
func withinDir(base, target string) error {
	absBase, err := filepath.Abs(base)
	if err != nil {
		return err
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return err
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.ContainsRune(rel, filepath.Separator) {
		return fmt.Errorf("path %q escapes directory %q", target, base)
	}
	return nil
}

// Backend implements vm.Backend and vm.Builder.
type Backend struct {
	o       Options
	images  *images
	program string // executable name shared by command and process discovery

	// What only macOS can do; New sets it.
	look     func(context.Context) facts
	console  func(out io.Writer) (path string, finish func(), err error)
	throttle func(pid int, on bool) error
	setNice  func(pid int, nice int) error

	tidyOnce sync.Once
	convert  sync.Mutex   // held while a Linux image is converted
	bases    sync.RWMutex // read-locked while an image is cloned, so that nobody removes it

	checking sync.Mutex
	checked  time.Time
	softnet  bool
	problem  error

	configMu configLock // serializes Configure with VM control creation, registration, and post-boot sync

	slotMu        sync.Mutex      // serializes macOS 2-VM slot checks and reservations
	macOSStarting map[string]bool // guest names reserving a macOS slot before config.json exists
	macOSBuilding bool            // true while the macOS image builder holds a VM slot

	mu          sync.Mutex
	port        int // of the agent's listener for guests
	reach       api.Reach
	configGen   uint64              // incremented on every Configure call
	controls    map[string]*control // by name of the VM
	yielding    bool
	listOwn     func() ([]netip.Prefix, error)                          // nil uses ownAddresses; overridden in tests
	listBridges func() ([]netip.Prefix, error)                          // nil uses bridgePrefixes; overridden in tests
	dial        func(context.Context, string, string) (net.Conn, error) // nil uses net.Dialer.DialContext; overridden in tests
}

var _ interface {
	vm.Backend
	vm.Builder
} = (*Backend)(nil)

// newBackend changes nothing on this Mac, see Listen.
func newBackend(o Options) *Backend {
	b := &Backend{o: o, program: "tart", port: api.GuestPort, controls: map[string]*control{}, macOSStarting: map[string]bool{}}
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

// Preparing reports whether a macOS image download or build is currently in progress.
func (b *Backend) Preparing() bool {
	b.images.mu.Lock()
	defer b.images.mu.Unlock()
	return b.images.building != "" || b.images.reserved != (api.Resources{})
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
	cmd := exec.CommandContext(ctx, b.program, args...)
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

var errMacOSLimit = errors.New("two macOS VMs run on this Mac already, and macOS allows no more; VMs that somebody started by hand count as well")

// macOSUsedLocked counts macOS guest VMs, in-flight reservations, and any active
// or leftover macOS build VM. Caller must hold b.slotMu.
func (b *Backend) macOSUsedLocked(exclude string) (int, error) {
	all, err := b.vms(guestPrefix)
	if err != nil {
		return 0, err
	}
	seen := make(map[string]bool, len(all)+len(b.macOSStarting))
	var n int
	for _, name := range all {
		if name == exclude {
			continue
		}
		data, err := os.ReadFile(filepath.Join(b.vmDir(name), "config.json"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("could not inspect VM %s: %w", name, err)
		}
		seen[name] = true
		var is struct{ OS string }
		if err := json.Unmarshal(data, &is); err != nil {
			n++ // conservative when OS cannot be parsed
			continue
		}
		if is.OS != "linux" {
			n++
		}
	}
	for name := range b.macOSStarting {
		if name != exclude && !seen[name] {
			n++
		}
	}
	if b.macOSBuilding {
		n++
	} else if b.macOSWorkExists() {
		n++
	}
	return n, nil
}

func (b *Backend) macOSWorkExists() bool {
	_, err := os.Lstat(filepath.Join(b.vmDir(workPrefix+"macos"), "config.json"))
	return !errors.Is(err, os.ErrNotExist)
}

func (b *Backend) macOSBuildSlotUsed() bool {
	b.slotMu.Lock()
	defer b.slotMu.Unlock()
	return b.macOSBuilding || b.macOSWorkExists()
}

// cleanStaleMacOSWork removes a leftover runherd-work-macos VM when no macOS
// image build holds the builder slot. It reports whether anything was removed.
func (b *Backend) cleanStaleMacOSWork(ctx context.Context) (bool, error) {
	b.slotMu.Lock()
	busy := b.macOSBuilding
	b.slotMu.Unlock()
	if busy {
		return false, nil
	}
	const name = workPrefix + "macos"
	_, vmErr := os.Lstat(b.vmDir(name))
	_, guestErr := os.Lstat(b.guestDir(name))
	if errors.Is(vmErr, os.ErrNotExist) && errors.Is(guestErr, os.ErrNotExist) {
		return false, nil
	}
	cleanCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := b.remove(cleanCtx, name); err != nil {
		return false, err
	}
	return true, nil
}

func (b *Backend) acquireMacOSSlot(name string) (func(), error) {
	b.slotMu.Lock()
	defer b.slotMu.Unlock()
	if b.macOSStarting == nil {
		b.macOSStarting = map[string]bool{}
	}
	used, err := b.macOSUsedLocked(name)
	if err != nil {
		return nil, err
	}
	if used >= maxMacOS {
		return nil, errMacOSLimit
	}
	b.macOSStarting[name] = true
	var once sync.Once
	return func() {
		once.Do(func() {
			b.slotMu.Lock()
			delete(b.macOSStarting, name)
			b.slotMu.Unlock()
		})
	}, nil
}

func (b *Backend) tryAcquireMacOSBuild() (bool, error) {
	b.slotMu.Lock()
	defer b.slotMu.Unlock()
	if b.macOSBuilding {
		return true, nil
	}
	used, err := b.macOSUsedLocked("")
	if err != nil {
		return false, err
	}
	if used >= maxMacOS {
		return false, nil
	}
	b.macOSBuilding = true
	return true, nil
}

func (b *Backend) releaseMacOSBuild() bool {
	b.slotMu.Lock()
	was := b.macOSBuilding
	b.macOSBuilding = false
	b.slotMu.Unlock()
	return was
}

// Start boots a clone of an image.
func (b *Backend) Start(ctx context.Context, s vm.Spec) error {
	if s.GPU.Count > 0 {
		return fmt.Errorf("%w: GPU passthrough", vm.ErrUnsupported)
	}
	if s.Platform != (api.Platform{OS: api.MacOS, Arch: api.ARM64}) && s.Platform != (api.Platform{OS: api.Linux, Arch: api.ARM64}) {
		return fmt.Errorf("%w: platform %s/%s", vm.ErrUnsupported, s.Platform.OS, s.Platform.Arch)
	}
	if !validID(s.ID) {
		return fmt.Errorf("invalid VM ID %q", s.ID)
	}
	if !validImage(s.Image) {
		return fmt.Errorf("invalid image name %q", s.Image)
	}
	name := guestPrefix + s.ID
	if err := withinDir(b.path("guests"), b.guestDir(name)); err != nil {
		return err
	}
	if err := withinDir(b.vmDir(""), b.vmDir(name)); err != nil {
		return err
	}
	// The directory comes first and goes last: whatever else of the VM is there
	// after a crash, List shows it.
	if err := os.Mkdir(b.guestDir(name), 0o700); err != nil {
		return err
	}
	var releaseSlot func()
	if s.Platform.OS == api.MacOS {
		var err error
		releaseSlot, err = b.acquireMacOSSlot(name)
		if err != nil {
			_ = os.Remove(b.guestDir(name))
			return err
		}
		defer releaseSlot()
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
	if err := b.writeReserve(name, s.Resources); err != nil {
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
		if !validVMName(base) || !validVMName(name) {
			return fmt.Errorf("invalid VM name %q or %q", base, name)
		}
		_, err = b.tart(ctx, "clone", "--", base, name)
	}
	return err
}

func diskGiBToGB(gib int64) (int64, error) {
	if gib < 0 {
		return 0, fmt.Errorf("invalid disk size %dGiB", gib)
	}
	if gib == 0 {
		return 0, nil
	}
	if gib > math.MaxInt64>>30 {
		return 0, fmt.Errorf("disk size %dGiB overflows", gib)
	}
	bytes := gib << 30
	return (bytes-1)/1e9 + 1, nil
}

// configure gives a stopped VM its share of the Mac and a network address of its
// own. A disk can only grow; guests grow their file systems themselves.
func (b *Backend) configure(ctx context.Context, name string, r api.Resources) error {
	if !validVMName(name) {
		return fmt.Errorf("invalid VM name %q", name)
	}
	out, err := b.tart(ctx, "get", "--format=json", "--", name)
	if err != nil {
		return err
	}
	var is struct{ Disk *int64 } // in units of 10^9 bytes
	if err := json.Unmarshal([]byte(out), &is); err != nil {
		return fmt.Errorf("tart get: %w", err)
	}
	args := []string{"set", "--random-mac", fmt.Sprintf("--cpu=%d", r.CPU), fmt.Sprintf("--memory=%d", r.MemoryMiB)}
	if is.Disk != nil {
		gb, err := diskGiBToGB(r.DiskGiB)
		if err != nil {
			return err
		}
		if gb > *is.Disk {
			args = append(args, fmt.Sprintf("--disk-size=%d", gb))
		}
	}
	args = append(args, "--", name)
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
	if !validVMName(name) {
		return nil, fmt.Errorf("invalid VM name %q", name)
	}
	softnet, err := b.check(ctx)
	if err != nil {
		return nil, err
	}
	args = append([]string{"run", "--no-graphics", "--no-audio", "--no-clipboard"}, args...)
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
		cmd.Args = append(cmd.Args, control.sent.flags(3)...)
		cmd.Args = append(cmd.Args, "--", name)
		cmd.ExtraFiles = []*os.File{theirs} // number 3 in the new process
		if err := cmd.Start(); err != nil {
			_ = theirs.Close()
			b.configMu.Unlock()
			control.conn.Close()
			return nil, err
		}
		_ = theirs.Close() // child inherited its own dup; close ours so EOF is observed immediately
		ctrl = control
		b.mu.Lock()
		b.controls[name] = control
		b.mu.Unlock()
		b.configMu.Unlock()
	} else {
		cmd.Args = append(cmd.Args, "--", name)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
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
	} else if nice := vm.ReserveNice(b.readReserve(name)); nice > 0 {
		if err := b.applyNice(ctx, name, nice); err != nil {
			b.o.Log.Warn("could not set relative CPU priority for a VM", "vm", name, "error", err)
		}
	}
	return nil
}

// List returns all VMs that run jobs. The agent calls it every other second.
func (b *Backend) List(context.Context) ([]vm.State, error) {
	started, err1 := names(b.path("guests"), guestPrefix)
	cloned, err2 := b.vms(guestPrefix)
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	running := map[string]bool{}
	var ignored map[string]bool
	var errs []error
	for _, name := range slices.Concat(started, cloned) {
		if _, seen := running[name]; seen {
			continue
		}
		id := strings.TrimPrefix(name, guestPrefix)
		if !validID(id) {
			if ignored == nil {
				ignored = map[string]bool{}
			}
			if !ignored[name] {
				ignored[name] = true
				if b.o.Log != nil {
					b.o.Log.Warn("ignoring invalid guest VM name", "name", name)
				}
			}
			continue
		}
		pid, err := b.holder(name)
		if err != nil {
			errs = append(errs, fmt.Errorf("could not inspect VM %s: %w", name, err))
			continue
		}
		running[name] = pid != 0
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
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
	return list, nil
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
func (b *Backend) reserveFile(name string) string {
	return filepath.Join(b.guestDir(name), "cpu-reserve")
}

type reserveRecord struct {
	CPU             int `json:"cpu"`
	CPUReserveMilli int `json:"cpu_reserve_milli"`
}

func (b *Backend) writeReserve(name string, r api.Resources) error {
	if r.CPUReserveMilli <= 0 {
		return nil // legacy: write nothing when cpu_reserve is unset
	}
	data, err := json.Marshal(reserveRecord{CPU: r.CPU, CPUReserveMilli: r.CPUReserveMilli})
	if err != nil {
		return err
	}
	return private.Write(b.reserveFile(name), data)
}

func (b *Backend) readReserve(name string) (cpu, reserveMilli int) {
	data, err := os.ReadFile(b.reserveFile(name))
	if err != nil {
		return 0, 0
	}
	var r reserveRecord
	if json.Unmarshal(data, &r) != nil || r.CPU <= 0 || r.CPUReserveMilli <= 0 {
		return 0, 0
	}
	return r.CPU, r.CPUReserveMilli
}

// holder returns the process that runs a VM, 0 if it is not running, or an error
// if the lock state cannot be observed.
func (b *Backend) holder(name string) (int, error) {
	return lockHolder(filepath.Join(b.vmDir(name), "config.json"))
}

// Destroy ends a VM and deletes it.
func (b *Backend) Destroy(ctx context.Context, id string) error {
	if !validID(id) {
		return fmt.Errorf("invalid VM ID %q", id)
	}
	return b.remove(ctx, guestPrefix+id)
}

// remove ends a VM and deletes everything about it.
func (b *Backend) remove(ctx context.Context, name string) error {
	if !validVMName(name) {
		return fmt.Errorf("invalid VM name %q", name)
	}
	vmPath := b.vmDir(name)
	guestPath := b.guestDir(name)
	if err := errors.Join(withinDir(b.vmDir(""), vmPath), withinDir(b.path("guests"), guestPath)); err != nil {
		return err
	}
	if err := b.stop(ctx, name); err != nil {
		return err
	}
	b.dropControl(name)
	if err := os.RemoveAll(vmPath); err != nil {
		return err
	}
	return os.RemoveAll(guestPath)
}

// stop ends a VM, and every other command of Tart for it that is still at work
// after a crash of the agent. It never reports success while observation fails.
func (b *Backend) stop(ctx context.Context, name string) error {
	if !validVMName(name) {
		return fmt.Errorf("invalid VM name %q", name)
	}
	const kill, giveUp = 5 * time.Second, 30 * time.Second
	begin := time.Now()
	for signal := os.Signal(os.Interrupt); ; {
		pids, err := b.processes(ctx, name)
		if len(pids) == 0 && err == nil {
			return nil
		}
		if time.Since(begin) > giveUp {
			if err != nil {
				return fmt.Errorf("could not verify whether the VM %s stopped: %w", name, err)
			}
			return fmt.Errorf("the process %d of the VM %s does not end", pids[0], name)
		}
		if signal != nil && len(pids) > 0 {
			for _, pid := range pids {
				if pid == os.Getpid() {
					continue
				}
				if p, findErr := os.FindProcess(pid); findErr == nil {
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
func (b *Backend) processes(ctx context.Context, name string) ([]int, error) {
	if !validVMName(name) {
		return nil, fmt.Errorf("invalid VM name %q", name)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pattern := regexp.QuoteMeta(b.program) + " (.* )?" + regexp.QuoteMeta(name) + "( |$)"
	out, err := exec.CommandContext(ctx, "pgrep", "-f", "--", pattern).Output()
	var pgrepErr error
	if err != nil {
		var exitErr *exec.ExitError
		// pgrep exits with status 1 when no processes match.
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			pgrepErr = fmt.Errorf("pgrep %s: %w", name, err)
		}
	}
	pids := numbers(string(out))
	pid, holdErr := b.holder(name)
	if pid > 0 && !slices.Contains(pids, pid) {
		pids = append(pids, pid)
	}
	return pids, errors.Join(pgrepErr, holdErr)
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

// Clean stops and removes unfinished image-build VMs (runherd-work-*) left behind
// after a crash. It returns how many were running and any errors encountered.
func (b *Backend) Clean(ctx context.Context) (int, error) {
	left, err := b.vms(workPrefix)
	dirs, err2 := names(b.path("guests"), workPrefix)
	err = errors.Join(err, err2)
	seen := make(map[string]bool, len(left)+len(dirs))
	var ran int
	for _, name := range slices.Concat(left, dirs) {
		if seen[name] {
			continue
		}
		seen[name] = true
		if !validWorkName(name) {
			err = errors.Join(err, fmt.Errorf("invalid work VM name %q", name))
			continue
		}
		pid, holdErr := b.holder(name)
		if holdErr != nil {
			err = errors.Join(err, fmt.Errorf("could not inspect work VM %s: %w", name, holdErr))
			continue
		}
		if pid != 0 {
			ran++
		}
		err = errors.Join(err, b.remove(ctx, name))
	}
	return ran, err
}

// tidy removes the VMs that were to become images when an earlier agent ended.
func (b *Backend) tidy(ctx context.Context) {
	b.tidyOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if _, err := b.Clean(ctx); err != nil {
			b.o.Log.Warn("could not remove unfinished images", "error", err)
		}
	})
}

// Attach is not possible: Tart adds disks only when a VM starts.
func (b *Backend) Attach(context.Context, string, vm.Disk) error { return vm.ErrUnsupported }

// Dial connects to a guest.
func (b *Backend) Dial(ctx context.Context, id string, port int) (net.Conn, error) {
	if !validID(id) {
		return nil, fmt.Errorf("invalid VM ID %q", id)
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid guest port %d", port)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// This looks into the files of macOS's DHCP server. Softnet writes there, too.
	address, err := b.tart(ctx, "ip", "--", guestPrefix+id)
	if err != nil {
		return nil, err
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(address))
	if err != nil || !addr.Is4() || !addr.IsPrivate() {
		return nil, fmt.Errorf("tart ip: invalid guest IPv4 address %q", address)
	}
	dial := b.dial
	if dial == nil {
		dial = new(net.Dialer).DialContext
	}
	c, err := dial(ctx, "tcp4", net.JoinHostPort(addr.String(), strconv.Itoa(port)))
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
		pid, holdErr := b.holder(name)
		if holdErr != nil {
			err = errors.Join(err, holdErr)
			continue
		}
		if pid != 0 {
			err = errors.Join(err, b.setPriority(ctx, name, yield))
		}
	}
	return err
}

func (b *Backend) vmPIDs(ctx context.Context, name string) ([]int, error) {
	if !validVMName(name) {
		return nil, fmt.Errorf("invalid VM name %q", name)
	}
	dir := b.vmDir(name)
	if err := withinDir(b.vmDir(""), dir); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-t", "+d", dir).Output()
	pids := numbers(string(out))
	if len(pids) == 0 {
		return nil, fmt.Errorf("lsof does not find the processes of %s: %w", name, cmp.Or(err, os.ErrNotExist))
	}
	return pids, nil
}

// setPriority applies to Tart and to the process of macOS that runs the VM. That
// one is not a child of Tart, but both have files of the VM open.
func (b *Backend) setPriority(ctx context.Context, name string, low bool) error {
	pids, err := b.vmPIDs(ctx, name)
	if err != nil {
		return err
	}
	nice := 0
	if !low {
		nice = vm.ReserveNice(b.readReserve(name))
	}
	err = nil
	for _, pid := range pids {
		if pid != os.Getpid() { // List may be looking at the VM just now
			err = errors.Join(err, b.throttle(pid, low))
			if nice > 0 && b.setNice != nil {
				err = errors.Join(err, b.setNice(pid, nice))
			}
		}
	}
	return err
}

// applyNice sets only the relative nice value for a VM with cpu_reserve without
// touching PRIO_DARWIN_BG.
func (b *Backend) applyNice(ctx context.Context, name string, nice int) error {
	if nice <= 0 || b.setNice == nil {
		return nil
	}
	pids, err := b.vmPIDs(ctx, name)
	if err != nil {
		return err
	}
	err = nil
	for _, pid := range pids {
		if pid != os.Getpid() {
			err = errors.Join(err, b.setNice(pid, nice))
		}
	}
	return err
}
