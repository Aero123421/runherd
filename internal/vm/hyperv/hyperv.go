// Package hyperv runs VMs with Hyper-V on Windows 11 and Windows Server.
//
// Hyper-V owns the VMs, so they outlive the agent. Everything about them lies in
// the directory hyperv below Options.Dir: vms has a directory for each VM and images
// what their disks are based on.
//
// Guests are on an internal switch with a NAT. What they may reach is decided by
// rules on the switch ports of the VMs themselves, see policy.
package hyperv

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/iso"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/vm"
)

// Options are what a Backend needs.
type Options struct {
	Dir     string        // for everything about VMs
	Images  vm.ImageFiles // QCOW2 files of Linux images, VHDX files of Windows images
	Network config.AgentNetwork
	Nested  bool // guests may run VMs of their own
	Log     *slog.Logger
}

// system is what only Windows can answer or do.
type system interface {
	powershell() *exec.Cmd
	// bind makes a process end with this one, however that ends. Otherwise one
	// that hangs would stay after a crash, or one that works would go on behind the
	// back of the next agent.
	bind(p *os.Process) error
	// adapters lists the network adapters that are up. uplink is the index of the
	// one that leads to the internet, or 0.
	adapters() (list []adapter, uplink int, err error)
	// share lets the processes behind all VMs read a file that only administrators
	// can change.
	share(path string) error
	// pipe opens a named pipe. Reading ends when its other side closes it.
	pipe(path string) (io.ReadCloser, error)
}

// Backend implements vm.Backend and vm.Builder.
type Backend struct {
	Options
	sys    system
	shell  *shell
	subnet netip.Prefix
	host   netip.Addr // our address in the network of the guests
	images *images

	// starting is held for reading while a VM comes into being, and for writing to
	// change something about all VMs without missing one.
	starting sync.RWMutex

	setup     sync.Mutex // held while the network is set up
	connected time.Time  // when it was last complete

	probing sync.Mutex
	probed  time.Time
	facts   facts

	mu       sync.Mutex
	vms      map[string]record
	next     uint32 // which address a guest gets, see nth
	port     int    // the guest port
	reach    api.Reach
	enforced *policy // what all VMs have, nil when that is unknown
	noNAT    error
	listener *listener
	yielding bool
}

// record is what has to be known about a VM after a restart of the agent. It is on
// the disk before anything else of the VM exists.
type record struct {
	Address netip.Addr `json:"address"`
	Base    string     `json:"base,omitempty"` // file that the disk is based on
	Build   bool       `json:"build,omitempty"`
}

// prefix and the ID are the name of a VM in Hyper-V.
const prefix = "runherd-"

// validName is for IDs of VMs and names of images, which become file names.
var validName = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,62}[a-z0-9])?$`)

// The template says whose signature secure boot accepts: Microsoft's own for Windows,
// and the one that Microsoft gives to the boot loaders of others.
var templates = map[api.Platform]string{
	{OS: api.Windows, Arch: api.X64}: "MicrosoftWindows",
	{OS: api.Linux, Arch: api.X64}:   "MicrosoftUEFICertificateAuthority",
}

// newBackend changes nothing on this machine, see Listen.
func newBackend(o Options, sys system) (*Backend, error) {
	subnet, err := netip.ParsePrefix(o.Network.Subnet)
	if err != nil {
		return nil, fmt.Errorf("network.subnet: %w", err)
	}
	b := &Backend{
		Options: o, sys: sys, shell: newShell(sys.powershell, sys.bind, o.Log),
		subnet: subnet.Masked(), host: subnet.Masked().Addr().Next(), port: api.GuestPort,
		vms: map[string]record{}, next: rand.Uint32(),
	}
	b.images = &images{b: b, poke: make(chan struct{}, 1), bases: map[string]base{}, failures: map[string]failure{}}
	entries, err := os.ReadDir(b.path("vms"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		var r record
		text, err := os.ReadFile(b.path("vms", e.Name(), "vm.json"))
		if err == nil {
			err = json.Unmarshal(text, &r)
		}
		if err == nil && r.Address.Is4() {
			b.vms[e.Name()] = r
		}
	}
	return b, nil
}

// prepare makes the directories.
func (b *Backend) prepare() error {
	for _, dir := range []string{b.path(), b.path("vms"), b.path("images")} {
		if err := private.Dir(dir); err != nil {
			return err
		}
	}
	return nil
}

func (b *Backend) path(elem ...string) string {
	return filepath.Join(append([]string{b.Dir, "hyperv"}, elem...)...)
}

// Name implements vm.Backend.
func (b *Backend) Name() string { return "hyperv" }

// Images implements vm.Backend.
func (b *Backend) Images() vm.Images { return b.images }

// Attach implements vm.Backend. Hyper-V cannot use raw files as disks.
func (b *Backend) Attach(context.Context, string, vm.Disk) error { return vm.ErrUnsupported }

// machine is the argument of the function start of the script.
type machine struct {
	Name       string `json:"name"`
	Directory  string `json:"directory"`
	Disk       string `json:"disk"`
	Parent     string `json:"parent,omitempty"` // to make the disk from
	DiskBytes  int64  `json:"diskBytes,omitempty"`
	Medium     string `json:"medium"`
	Memory     int64  `json:"memory"`
	Processors int    `json:"processors"`
	Weight     int    `json:"weight"`
	Nested     bool   `json:"nested"`
	Template   string `json:"template"`
	Console    string `json:"console,omitempty"` // named pipe
	Switch     string `json:"switch"`
	Interface  int    `json:"interface"` // of this machine on the switch
	MAC        string `json:"mac"`
	Address    string `json:"address"`
	// Without protection the rest is empty.
	Unprotected bool   `json:"unprotected"`
	HostMAC     string `json:"hostMac,omitempty"`
	Rules       []rule `json:"rules,omitempty"`
}

// Start implements vm.Backend.
func (b *Backend) Start(ctx context.Context, s vm.Spec) (err error) {
	if templates[s.Platform] == "" {
		return fmt.Errorf("Hyper-V cannot run %s/%s guests on this machine", s.Platform.OS, s.Platform.Arch)
	}
	if err := b.connect(ctx); err != nil {
		return err
	}
	r, err := b.create(s.ID, s.Image)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, b.Destroy(context.WithoutCancel(ctx), s.ID))
		}
	}()
	b.starting.RLock()
	defer b.starting.RUnlock()
	m, p, mtu, err := b.describe(s.ID, r, s.Platform, s.Resources)
	if err != nil {
		return err
	}
	m.Parent = b.path("images", r.Base)
	parent, err := disk.Stat(m.Parent)
	if err != nil {
		return err
	}
	m.DiskBytes = max(parent.Size, s.Resources.DiskGiB<<30)
	if err := b.sys.share(m.Parent); err != nil {
		return err
	}
	n := &api.GuestNetwork{MAC: hardware(r.Address).String(), Address: netip.PrefixFrom(r.Address, b.subnet.Bits()).String(), Gateway: b.host.String(), MTU: mtu}
	for _, a := range p.dns {
		n.DNS = append(n.DNS, a.String())
	}
	s.Bootstrap.Network = n
	boot, err := json.Marshal(s.Bootstrap)
	if err != nil {
		return err
	}
	name := "runherd-guest"
	if s.Platform.OS == api.Windows {
		name += ".exe"
	}
	guest, err := iso.Copy(name, s.GuestBinary)
	if err != nil {
		return err
	}
	if err := iso.Write(m.Medium, "RUNHERD", iso.Bytes("bootstrap.json", boot), guest); err != nil {
		return err
	}
	return b.shell.call(ctx, 2*time.Minute, "start", m, nil)
}

// create makes the directory and the record of a new VM. A build has no image.
func (b *Backend) create(id, image string) (r record, err error) {
	if !validName.MatchString(id) {
		return r, fmt.Errorf("%q cannot be the ID of a VM", id)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	used := map[netip.Addr]bool{}
	for _, other := range b.vms {
		used[other.Address] = true
	}
	for range len(used) + 1 {
		b.next++ // so that an address is not used again soon
		if r.Address = nth(b.subnet, b.next); !used[r.Address] {
			break
		}
	}
	if used[r.Address] {
		return r, fmt.Errorf("network.subnet: all addresses of %s are in use", b.subnet)
	}
	if r.Build = image == ""; !r.Build {
		base, ok := b.images.bases[image]
		if !ok {
			return r, fmt.Errorf("the image %q is not ready", image)
		}
		r.Base = base.file
	}
	dir := b.path("vms", id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return r, fmt.Errorf("cannot create the VM: %w", err)
	}
	text, err := json.Marshal(r)
	if err == nil {
		err = private.Write(filepath.Join(dir, "vm.json"), text)
	}
	if err != nil {
		return r, errors.Join(err, os.RemoveAll(dir))
	}
	b.vms[id] = r
	return r, nil
}

// nth returns an address for a guest. n can be any number.
func nth(guests netip.Prefix, n uint32) netip.Addr {
	first := guests.Addr().As4()
	// Not for guests: the first is that of the network, the second is ours, and the
	// last is for broadcasts.
	a := binary.BigEndian.Uint32(first[:]) + 2 + n%(1<<(32-guests.Bits())-3)
	return netip.AddrFrom4([4]byte(binary.BigEndian.AppendUint32(nil, a)))
}

// describe collects what Start and Build have in common. The caller holds starting.
func (b *Backend) describe(id string, r record, platform api.Platform, size api.Resources) (m machine, p policy, mtu int, err error) {
	s, err := b.look()
	if err != nil {
		return m, p, 0, err
	}
	if s.link == nil {
		return m, p, 0, errors.New("the network of the guests is gone")
	}
	if p, err = b.policy(s); err != nil {
		return m, p, 0, err
	}
	if len(p.dns) == 0 {
		return m, p, 0, errors.New("this machine has no DNS server that guests could ask: set network.dns")
	}
	mtu = 1500
	if s.uplink != nil && s.uplink.MTU > 0 {
		mtu = min(mtu, s.uplink.MTU)
	}
	dir := b.path("vms", id)
	m = machine{
		Name: prefix + id, Directory: dir, Disk: filepath.Join(dir, "disk.vhdx"), Medium: filepath.Join(dir, "medium.iso"),
		Memory:     size.MemoryMiB / 2 * 2 << 20, // Hyper-V only takes even numbers
		Processors: size.CPU, Weight: b.weight(), Nested: b.Nested, Template: templates[platform],
		Switch: network, Interface: s.link.Index, MAC: windowsMAC(hardware(r.Address)), Address: r.Address.String(), Unprotected: b.Network.Unprotected,
	}
	if !m.Unprotected {
		m.HostMAC, m.Rules = windowsMAC(s.link.MAC), p.rules(r.Address, r.Build)
	}
	return m, p, mtu, nil
}

// windowsMAC writes an address like the cmdlets do.
func windowsMAC(a net.HardwareAddr) string {
	return strings.ToUpper(strings.ReplaceAll(a.String(), ":", "-"))
}

// List implements vm.Backend.
func (b *Backend) List(ctx context.Context) ([]vm.State, error) {
	states, err := b.states(ctx)
	if err != nil {
		return nil, b.explain(ctx, err)
	}
	// A directory is all that is left when Start or Destroy did not get to its end.
	entries, err := os.ReadDir(b.path("vms"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		if _, ok := states[e.Name()]; !ok && validName.MatchString(e.Name()) {
			states[e.Name()] = false
		}
	}
	var out []vm.State
	for _, id := range slices.Sorted(maps.Keys(states)) {
		s := vm.State{ID: id, Running: states[id]}
		if info, err := os.Stat(b.path("vms", id, "disk.vhdx")); err == nil {
			s.Written = info.Size() // the file holds only what differs from the image
		}
		out = append(out, s)
	}
	return out, nil
}

// states returns the VMs that Hyper-V has, and whether they run.
func (b *Backend) states(ctx context.Context) (map[string]bool, error) {
	var out struct {
		VMs []struct {
			Name  string `json:"name"`
			State int    `json:"state"`
		} `json:"vms"`
	}
	if err := b.shell.call(ctx, 30*time.Second, "list", nil, &out); err != nil {
		return nil, fmt.Errorf("cannot list the VMs: %w", err)
	}
	states := map[string]bool{}
	for _, v := range out.VMs {
		if id, ok := strings.CutPrefix(v.Name, prefix); ok && validName.MatchString(id) {
			// Msvm_ComputerSystem.EnabledState: 3 is off, 6 saved. All others take up
			// memory, also a VM that Hyper-V paused because the disk is full.
			states[id] = v.State != 3 && v.State != 6
		}
	}
	return states, nil
}

// Destroy implements vm.Backend.
func (b *Backend) Destroy(ctx context.Context, id string) error {
	if !validName.MatchString(id) {
		return nil // there cannot be one
	}
	if err := b.remove(ctx, id); err != nil {
		return err
	}
	if err := retry(ctx, func() error { return os.RemoveAll(b.path("vms", id)) }); err != nil {
		return fmt.Errorf("cannot delete the files of VM %s: %w", id, err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.vms, id)
	return nil
}

// remove takes a VM out of Hyper-V, whatever it is doing. Its disk stays.
func (b *Backend) remove(ctx context.Context, id string) error {
	in := map[string]any{"name": prefix + id}
	if r, ok := b.record(id); ok {
		in["address"] = r.Address
	}
	if err := b.shell.call(ctx, 2*time.Minute, "destroy", in, nil); err != nil {
		return fmt.Errorf("cannot remove VM %s: %w", id, err)
	}
	return nil
}

// retry repeats f for the time that Windows may need to let go of a file, a port or
// an address.
func retry(ctx context.Context, f func() error) error {
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if err := f(); err == nil || ctx.Err() != nil || time.Now().After(deadline) {
			return err
		}
	}
}

func (b *Backend) record(id string) (record, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.vms[id]
	return r, ok
}

// Dial implements vm.Backend.
func (b *Backend) Dial(ctx context.Context, id string, port int) (net.Conn, error) {
	r, ok := b.record(id)
	if !ok {
		return nil, fmt.Errorf("there is no VM %s", id)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp4", netip.AddrPortFrom(r.Address, uint16(port)).String())
}

// Yield implements vm.Backend.
func (b *Backend) Yield(ctx context.Context, yield bool) error {
	b.starting.Lock()
	defer b.starting.Unlock()
	b.mu.Lock()
	b.yielding = yield
	b.mu.Unlock()
	if err := b.shell.call(ctx, time.Minute, "yield", map[string]any{"weight": b.weight()}, nil); err != nil {
		return fmt.Errorf("cannot change the priority of the VMs: %w", err)
	}
	return nil
}

// weight is the share of a VM when there is not enough processor time for all. 100
// is Hyper-V's default, 1 the least.
func (b *Backend) weight() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.yielding {
		return 1
	}
	return 100
}
