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
	stdpath "path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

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
	// back of the next agent. It may return a terminator for the worker's process tree.
	bind(p *os.Process) (func() error, error)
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

	mu                sync.Mutex
	vms               map[string]record
	broken            map[string]error     // VM IDs whose vm.json is unreadable or invalid
	staleClosed       map[string]string    // out-of-subnet VM ID -> host MAC already given fail-closed ACLs
	staleClosedAt     map[string]time.Time // out-of-subnet VM ID -> last fail-closed protect time
	next              uint32               // which address a guest gets, see nth
	port              int                  // the guest port
	dnsPort           int                  // defaults to 53; tests may override
	reach             api.Reach
	enforcedLocal     *policy   // rules for VMs using the host DNS proxy (nil while any record is broken)
	enforcedDirect    *policy   // rules for legacy VMs using direct upstream DNS (nil while any record is broken)
	protectedLocal    *policy   // last policy applied to all healthy in-subnet local-DNS VMs
	protectedDirect   *policy   // last policy applied to all healthy in-subnet direct-DNS VMs
	protectedLocalAt  time.Time // last time all healthy in-subnet local-DNS VMs were protected
	protectedDirectAt time.Time // last time all healthy in-subnet direct-DNS VMs were protected
	noNAT             error
	listener          *listener
	dns               *dnsForwarder
	reopenListener    bool
	reopenDNS         bool
	yielding          bool
}

// record is what has to be known about a VM after a restart of the agent. It is on
// the disk before anything else of the VM exists.
type record struct {
	Address  netip.Addr `json:"address"`
	Base     string     `json:"base,omitempty"` // file that the disk is based on
	Build    bool       `json:"build,omitempty"`
	VMID     string     `json:"vm_id,omitempty"`     // authoritative Hyper-V VM GUID
	Owner    string     `json:"owner,omitempty"`     // random token written to VM Notes
	LocalDNS bool       `json:"local_dns,omitempty"` // guest uses the agent's DNS proxy on host:53
	Weight   int        `json:"weight,omitempty"`    // baseline RelativeWeight from cpu_reserve; 0 means legacy 100
}

const maxVHDXBytes = 64 << 40 // 64 TiB VHDX limit

// vmTarget identifies one VM for authoritative ownership checks in script.ps1.
type vmTarget struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Directory string `json:"directory"`
	Disk      string `json:"disk"`
	Notes     string `json:"notes,omitempty"`
	Legacy    bool   `json:"legacy,omitempty"`
}

func parseGUID(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	g, err := uuid.Parse(s)
	if err != nil || g == uuid.Nil {
		return "", false
	}
	return g.String(), true
}

func sameGUID(a, b string) bool {
	ga, oka := parseGUID(a)
	gb, okb := parseGUID(b)
	return oka && okb && ga == gb
}

func ownerNote(id, owner string) string {
	if owner == "" {
		return ""
	}
	return "runherd:v1:id=" + id + ":owner=" + owner
}

func normPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	lower := strings.ToLower(p)
	if strings.HasPrefix(lower, `\\?\unc\`) {
		p = `\\` + p[8:]
	} else if strings.HasPrefix(lower, `\\?\`) {
		p = p[4:]
	}
	p = strings.ReplaceAll(p, `\`, "/")
	// Preserve UNC prefix (//server/share/...) across stdpath.Clean.
	if strings.HasPrefix(p, "//") {
		p = "//" + strings.TrimLeft(stdpath.Clean("/"+strings.TrimLeft(p, "/")), "/")
	} else {
		p = stdpath.Clean(p)
	}
	if p == "." {
		return ""
	}
	return strings.ToLower(strings.TrimRight(p, "/"))
}

func isOwnedPath(vmPath, dir, vmName string) bool {
	p, d := normPath(vmPath), normPath(dir)
	if p == "" || d == "" {
		return false
	}
	if p == d {
		return true
	}
	if vmName != "" {
		return p == d+"/"+strings.ToLower(vmName)
	}
	return false
}

func isPathWithin(path, dir string) bool {
	p, d := normPath(path), normPath(dir)
	if p == "" || d == "" {
		return false
	}
	return p == d || strings.HasPrefix(p, d+"/")
}

func vmReferencesDir(v listedVM, dir string) bool {
	if isPathWithin(v.Path, dir) {
		return true
	}
	for _, d := range v.Disks {
		if isPathWithin(d, dir) {
			return true
		}
	}
	return false
}

func hasOwnedDisk(disks []string, want string) bool {
	w := normPath(want)
	if w == "" {
		return false
	}
	for _, d := range disks {
		if normPath(d) == w {
			return true
		}
	}
	return false
}

func hasNoteLine(notes, want string) bool {
	if notes == "" || want == "" {
		return false
	}
	for line := range strings.SplitSeq(strings.ReplaceAll(notes, "\r\n", "\n"), "\n") {
		if line == want {
			return true
		}
	}
	return false
}

func hasRunherdNote(notes string) bool {
	if notes == "" {
		return false
	}
	for line := range strings.SplitSeq(strings.ReplaceAll(notes, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "runherd:v1:") {
			return true
		}
	}
	return false
}

func hasVMIdNote(notes, id string) bool {
	if notes == "" || id == "" {
		return false
	}
	pfx := "runherd:v1:id=" + id + ":"
	for line := range strings.SplitSeq(strings.ReplaceAll(notes, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, pfx) {
			return true
		}
	}
	return false
}

type listedVM struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	State int      `json:"state"`
	Path  string   `json:"path"`
	Notes string   `json:"notes"`
	Disks []string `json:"disks"`
}

func verifyListedOwnership(v listedVM, t vmTarget) bool {
	if _, ok := parseGUID(v.ID); !ok {
		return false
	}
	if !isOwnedPath(v.Path, t.Directory, t.Name) {
		return false
	}
	if t.Notes != "" {
		if hasNoteLine(v.Notes, t.Notes) {
			return true
		}
		// Narrow fallback if worker exited between New-VM and Set-VM -Notes.
		return v.Notes == "" && hasOwnedDisk(v.Disks, t.Disk)
	}
	// Legacy record or leftover directory without notes: require exact disk path and no Runherd v1 note.
	return hasOwnedDisk(v.Disks, t.Disk) && !hasRunherdNote(v.Notes)
}

func (b *Backend) targetFor(id string, r record, hasRecord bool) vmTarget {
	dir := b.path("vms", id)
	t := vmTarget{
		Name:      prefix + id,
		Directory: dir,
		Disk:      filepath.Join(dir, "disk.vhdx"),
	}
	if hasRecord {
		t.ID = r.VMID
		t.Notes = ownerNote(id, r.Owner)
		t.Legacy = r.VMID == "" && r.Owner == ""
	}
	return t
}

// prefix and the ID are the name of a VM in Hyper-V.
const prefix = "runherd-"

// validName is for IDs of VMs and names of images, which become file names.
var validName = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,62}[a-z0-9])?$`)

// validBase restricts record.Base to a single safe filename inside hyperv/images.
var validBase = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,190}[A-Za-z0-9]$`)

func validBaseName(name string) bool {
	return validBase.MatchString(name) && !strings.Contains(name, "..")
}

// subnetContainsGuest reports whether addr is a usable guest IPv4 address within
// the backend's current subnet (excluding network, host, and broadcast addresses).
func (b *Backend) subnetContainsGuest(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.Is4() || !b.subnet.Contains(addr) {
		return false
	}
	if addr == b.subnet.Addr() || addr == b.host {
		return false
	}
	if b.subnet.Bits() <= 30 {
		netBytes := b.subnet.Addr().As4()
		addrBytes := addr.As4()
		first := binary.BigEndian.Uint32(netBytes[:])
		last := first | (^uint32(0) >> b.subnet.Bits())
		if binary.BigEndian.Uint32(addrBytes[:]) == last {
			return false
		}
	}
	return true
}

type vmPower uint8

const (
	powerOff vmPower = iota
	powerRunning
	powerSaved
)

// The template says whose signature secure boot accepts: Microsoft's own for Windows,
// and the one that Microsoft gives to the boot loaders of others.
var templates = map[api.Platform]string{
	{OS: api.Windows, Arch: api.X64}: "MicrosoftWindows",
	{OS: api.Linux, Arch: api.X64}:   "MicrosoftUEFICertificateAuthority",
}

// newBackend changes nothing on this machine, see Listen.
func newBackend(o Options, sys system) (*Backend, error) {
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return nil, fmt.Errorf("dir: %w", err)
	}
	o.Dir = dir
	subnet, err := netip.ParsePrefix(o.Network.Subnet)
	if err != nil {
		return nil, fmt.Errorf("network.subnet: %w", err)
	}
	b := &Backend{
		Options: o, sys: sys, shell: newShell(sys.powershell, sys.bind, o.Log),
		subnet: subnet.Masked(), host: subnet.Masked().Addr().Next(), port: api.GuestPort,
		vms: map[string]record{}, broken: map[string]error{}, staleClosed: map[string]string{}, staleClosedAt: map[string]time.Time{}, next: rand.Uint32(),
	}
	b.images = &images{b: b, poke: make(chan struct{}, 1), bases: map[string]base{}, failures: map[string]failure{}}
	entries, err := vm.ReadStateDir(b.path("vms"))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || !validName.MatchString(e.Name()) {
			continue
		}
		r, exists, err := b.readRecordFile(e.Name())
		if err != nil {
			b.broken[e.Name()] = err
			if r.Address.Is4() {
				b.vms[e.Name()] = r // keep address reserved and prevent unverified mutations
			}
			continue
		}
		if exists {
			b.vms[e.Name()] = r
			if !b.subnetContainsGuest(r.Address) && b.Log != nil {
				b.Log.Warn("VM belongs to a different subnet and will be treated as stopped", "vm", e.Name(), "address", r.Address, "subnet", b.subnet)
			}
		}
	}
	return b, nil
}

// readRecordFile reads and validates vms/<id>/vm.json from disk.
// When the file does not exist, exists is false and err is nil.
// On an invalid VMID with a valid IPv4 address, the partially parsed record is
// returned alongside the error so callers can keep its address reserved.
func (b *Backend) readRecordFile(id string) (record, bool, error) {
	recordPath := b.path("vms", id, "vm.json")
	text, err := os.ReadFile(recordPath)
	if errors.Is(err, os.ErrNotExist) {
		return record{}, false, nil
	}
	if err != nil {
		return record{}, true, fmt.Errorf("cannot read %s: %w", recordPath, err)
	}
	var r record
	if err := json.Unmarshal(text, &r); err != nil {
		return record{}, true, fmt.Errorf("cannot parse %s: %w", recordPath, err)
	}
	if !r.Address.Is4() {
		return record{}, true, fmt.Errorf("record %s has invalid IPv4 address %q", recordPath, r.Address)
	}
	if r.VMID != "" {
		g, ok := parseGUID(r.VMID)
		if !ok {
			return r, true, fmt.Errorf("record %s has invalid VM GUID %q", recordPath, r.VMID)
		}
		r.VMID = g
	}
	if r.Base != "" && !validBaseName(r.Base) {
		return r, true, fmt.Errorf("record %s has invalid base image name %q", recordPath, r.Base)
	}
	return r, true, nil
}

// reloadBroken re-reads vm.json for any VM currently marked broken so transient
// startup or runtime read errors recover without requiring Destroy.
// A broken record whose vm.json disappeared stays protected in b.broken.
func (b *Backend) reloadBroken() {
	b.mu.Lock()
	if len(b.broken) == 0 {
		b.mu.Unlock()
		return
	}
	ids := slices.Sorted(maps.Keys(b.broken))
	b.mu.Unlock()

	for _, id := range ids {
		diskRec, exists, err := b.readRecordFile(id)
		b.mu.Lock()
		if _, stillBroken := b.broken[id]; !stillBroken {
			b.mu.Unlock()
			continue
		}
		if err != nil {
			b.broken[id] = err
			if diskRec.Address.Is4() {
				if _, ok := b.vms[id]; !ok {
					b.vms[id] = diskRec
				}
			}
			b.mu.Unlock()
			continue
		}
		if !exists {
			b.mu.Unlock()
			continue
		}
		if cur, ok := b.vms[id]; ok && diskRec.VMID == "" {
			if g, ok := parseGUID(cur.VMID); ok {
				diskRec.VMID = g
			}
		}
		b.vms[id] = diskRec
		delete(b.broken, id)
		delete(b.staleClosed, id)
		delete(b.staleClosedAt, id)
		if diskRec.LocalDNS {
			b.enforcedLocal = nil
			b.protectedLocal = nil
			b.protectedLocalAt = time.Time{}
		} else {
			b.enforcedDirect = nil
			b.protectedDirect = nil
			b.protectedDirectAt = time.Time{}
		}
		b.mu.Unlock()
	}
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

// Close releases host resources owned by the backend, such as idle PowerShell
// workers and the Windows job object handle. It is safe to call more than once.
func (b *Backend) Close() error {
	if b.shell != nil {
		b.shell.close()
	}
	if c, ok := b.sys.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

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
	Yielding   bool   `json:"yielding"`
	Nested     bool   `json:"nested"`
	Template   string `json:"template"`
	Notes      string `json:"notes,omitempty"`   // ownership marker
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
	if s.GPU.Count > 0 {
		return fmt.Errorf("%w: GPU passthrough", vm.ErrUnsupported)
	}
	if templates[s.Platform] == "" {
		return fmt.Errorf("Hyper-V cannot run %s/%s guests on this machine", s.Platform.OS, s.Platform.Arch)
	}
	if err := b.connect(ctx); err != nil {
		return err
	}
	r, err := b.createWithWeight(s.ID, s.Image, vm.HyperVWeight(s.Resources.CPUReserveMilli))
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
	if s.Resources.DiskGiB < 0 || s.Resources.DiskGiB > maxVHDXBytes>>30 {
		return fmt.Errorf("disk size %d GiB is out of range for VHDX", s.Resources.DiskGiB)
	}
	if !validBaseName(r.Base) {
		return fmt.Errorf("invalid base image name %q", r.Base)
	}
	m.Parent = b.path("images", r.Base)
	parent, err := disk.Stat(m.Parent)
	if err != nil {
		return err
	}
	m.DiskBytes = max(parent.Size, s.Resources.DiskGiB<<30)
	if m.DiskBytes > maxVHDXBytes {
		return fmt.Errorf("disk size %d bytes exceeds the 64 TiB VHDX limit", m.DiskBytes)
	}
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
	return b.launch(ctx, s.ID, m)
}

func (b *Backend) launch(ctx context.Context, id string, m machine) error {
	var out struct {
		ID string `json:"id"`
	}
	if err := b.shell.call(ctx, 2*time.Minute, "start", m, &out); err != nil {
		return err
	}
	guid, ok := parseGUID(out.ID)
	if !ok {
		return fmt.Errorf("start did not return a valid VM GUID (%q)", out.ID)
	}
	return b.saveVMID(id, guid)
}

func (b *Backend) saveVMID(id, guid string) error {
	b.mu.Lock()
	r, ok := b.vms[id]
	if !ok {
		b.mu.Unlock()
		return fmt.Errorf("VM %s record disappeared while starting", id)
	}
	r.VMID = guid
	b.vms[id] = r
	b.mu.Unlock()
	text, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return private.Write(filepath.Join(b.path("vms", id), "vm.json"), text)
}

func (b *Backend) backfillVMID(id string, expected record, guid string) {
	b.mu.Lock()
	cur, ok := b.vms[id]
	if !ok || cur.VMID != "" || cur != expected {
		b.mu.Unlock()
		return
	}
	cur.VMID = guid
	b.vms[id] = cur
	b.mu.Unlock()
	if text, err := json.Marshal(cur); err == nil {
		_ = private.Write(filepath.Join(b.path("vms", id), "vm.json"), text)
	}
}

// create makes the directory and the record of a new VM. A build has no image.
func (b *Backend) create(id, image string) (record, error) {
	return b.createWithWeight(id, image, 0)
}

func (b *Backend) createWithWeight(id, image string, weight int) (r record, err error) {
	if !validName.MatchString(id) {
		return r, fmt.Errorf("%q cannot be the ID of a VM", id)
	}
	b.reloadBroken()
	b.mu.Lock()
	defer b.mu.Unlock()
	used := map[netip.Addr]bool{}
	for _, other := range b.vms {
		if b.subnetContainsGuest(other.Address) {
			used[other.Address] = true
		}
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
		if !validBaseName(base.file) {
			return r, fmt.Errorf("invalid base image name %q", base.file)
		}
		r.Base = base.file
	}
	r.Owner = uuid.NewString()
	r.LocalDNS = b.dns != nil
	r.Weight = weight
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
	if p, err = b.policyFor(s, r.LocalDNS); err != nil {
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
	weight, yielding := b.weightFor(r)
	m = machine{
		Name: prefix + id, Directory: dir, Disk: filepath.Join(dir, "disk.vhdx"), Medium: filepath.Join(dir, "medium.iso"),
		Memory:     size.MemoryMiB / 2 * 2 << 20, // Hyper-V only takes even numbers
		Processors: size.CPU, Weight: weight, Yielding: yielding, Nested: b.Nested, Template: templates[platform],
		Notes:  ownerNote(id, r.Owner),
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
	entries, err := vm.ReadStateDir(b.path("vms"))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || !validName.MatchString(e.Name()) {
			continue
		}
		if _, ok := states[e.Name()]; !ok {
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

// states returns only Hyper-V VMs verified to belong to this backend, and whether they run.
// Unrelated VMs that merely share the runherd- name prefix are never adopted.
// VMs from a previous subnet are reported as stopped so the agent replaces them instead
// of keeping an unreachable VM occupying a slot.
func (b *Backend) states(ctx context.Context) (map[string]bool, error) {
	power, err := b.vmPowerStates(ctx)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	records := maps.Clone(b.vms)
	b.mu.Unlock()
	out := make(map[string]bool, len(power))
	for id, p := range power {
		if r, ok := records[id]; ok && !b.subnetContainsGuest(r.Address) {
			out[id] = false
			continue
		}
		out[id] = p == powerRunning
	}
	return out, nil
}

// vmPowerStates returns the detailed power state (off, running, saved) for each
// ownership-verified VM.
func (b *Backend) vmPowerStates(ctx context.Context) (map[string]vmPower, error) {
	b.reloadBroken()
	b.mu.Lock()
	records := maps.Clone(b.vms)
	brokenIDs := maps.Clone(b.broken)
	b.mu.Unlock()

	localDirs := map[string]bool{}
	entries, err := vm.ReadStateDir(b.path("vms"))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() && validName.MatchString(e.Name()) {
			localDirs[e.Name()] = true
		}
	}

	var ids, names []string
	dirSet := map[string]bool{}
	noteSet := map[string]bool{}
	prefixSet := map[string]bool{}
	for id, r := range records {
		dirSet[b.path("vms", id)] = true
		if r.VMID != "" {
			if g, ok := parseGUID(r.VMID); ok {
				ids = append(ids, g)
			}
		} else {
			names = append(names, prefix+id)
		}
		if r.Owner != "" {
			noteSet[ownerNote(id, r.Owner)] = true
		} else {
			prefixSet["runherd:v1:id="+id+":"] = true
		}
	}
	for id := range localDirs {
		dirSet[b.path("vms", id)] = true
		if _, ok := records[id]; !ok {
			prefixSet["runherd:v1:id="+id+":"] = true
		}
	}
	slices.Sort(ids)
	slices.Sort(names)
	dirs := slices.Sorted(maps.Keys(dirSet))
	notes := slices.Sorted(maps.Keys(noteSet))
	notePrefixes := slices.Sorted(maps.Keys(prefixSet))
	var in any
	if len(ids) > 0 || len(names) > 0 || len(dirs) > 0 || len(notes) > 0 || len(notePrefixes) > 0 {
		in = struct {
			IDs          []string `json:"ids,omitempty"`
			Names        []string `json:"names,omitempty"`
			Dirs         []string `json:"dirs,omitempty"`
			Notes        []string `json:"notes,omitempty"`
			NotePrefixes []string `json:"notePrefixes,omitempty"`
		}{IDs: ids, Names: names, Dirs: dirs, Notes: notes, NotePrefixes: notePrefixes}
	}
	var out struct {
		VMs []*listedVM `json:"vms"`
	}
	if err := b.shell.call(ctx, 30*time.Second, "list", in, &out); err != nil {
		return nil, fmt.Errorf("cannot list the VMs: %w", err)
	}
	if out.VMs == nil {
		return nil, errors.New("cannot list the VMs: incomplete response from Hyper-V")
	}
	vms := make([]listedVM, 0, len(out.VMs))
	for _, v := range out.VMs {
		if v == nil {
			return nil, errors.New("cannot list the VMs: incomplete VM entry from Hyper-V")
		}
		if _, ok := parseGUID(v.ID); !ok {
			return nil, fmt.Errorf("cannot list the VMs: invalid VM GUID %q from Hyper-V", v.ID)
		}
		vms = append(vms, *v)
	}

	// Msvm_ComputerSystem.EnabledState: 3 is off, 6 saved. All others take up
	// memory, also a VM that Hyper-V paused because the disk is full.
	powerOf := func(state int) vmPower {
		switch state {
		case 3:
			return powerOff
		case 6:
			return powerSaved
		default:
			return powerRunning
		}
	}

	states := map[string]vmPower{}
	consumed := map[string]bool{}

	// First pass: authoritative GUID records (even if ElementName was renamed).
	for _, id := range slices.Sorted(maps.Keys(records)) {
		r := records[id]
		if r.VMID == "" {
			continue
		}
		if _, ok := parseGUID(r.VMID); !ok {
			continue
		}
		t := b.targetFor(id, r, true)
		for _, v := range vms {
			g, ok := parseGUID(v.ID)
			if !ok || consumed[g] || !sameGUID(v.ID, r.VMID) {
				continue
			}
			if normPath(v.Path) == "" {
				return nil, fmt.Errorf("cannot list the VMs: VM %s (%s) is missing path metadata", id, g)
			}
			if verifyListedOwnership(v, t) {
				states[id] = powerOf(v.State)
				consumed[g] = true
			}
			break
		}
	}

	// Second pass: records without a GUID yet (interrupted start or legacy record).
	// Require a unique ownership-verified match by path + notes (or path + disk for legacy).
	for _, id := range slices.Sorted(maps.Keys(records)) {
		r := records[id]
		if r.VMID != "" {
			continue
		}
		t := b.targetFor(id, r, true)
		var matches []listedVM
		for _, v := range vms {
			g, ok := parseGUID(v.ID)
			if !ok || consumed[g] || v.Name != t.Name {
				continue
			}
			if normPath(v.Path) == "" {
				return nil, fmt.Errorf("cannot list the VMs: VM %s (%s) is missing path metadata", id, g)
			}
			if verifyListedOwnership(v, t) {
				matches = append(matches, v)
			}
		}
		if len(matches) == 1 {
			g, _ := parseGUID(matches[0].ID)
			states[id] = powerOf(matches[0].State)
			consumed[g] = true
			b.backfillVMID(id, r, g)
		}
	}

	// If a record was not fully verified (for example after Move-VMStorage moved
	// its files or a re-import changed its GUID), never adopt or backfill it, and
	// do not misreport a running VM carrying its directory, disk, ownership note,
	// or recorded GUID as stopped.
	for _, id := range slices.Sorted(maps.Keys(records)) {
		if _, matched := states[id]; matched {
			continue
		}
		r := records[id]
		dir := b.path("vms", id)
		wantNote := ownerNote(id, r.Owner)
		for _, v := range vms {
			match := vmReferencesDir(v, dir) ||
				(wantNote != "" && hasNoteLine(v.Notes, wantNote)) ||
				(wantNote == "" && hasVMIdNote(v.Notes, id)) ||
				(r.VMID != "" && sameGUID(v.ID, r.VMID))
			if !match {
				continue
			}
			if normPath(v.Path) == "" {
				return nil, fmt.Errorf("cannot list the VMs: VM %s referencing %s is missing path metadata", v.ID, id)
			}
			if powerOf(v.State) == powerRunning {
				states[id] = powerRunning
				break
			}
		}
	}

	// Third pass: local VM directories without vm.json (for example interrupted Destroy).
	// Directories with corrupt or unreadable vm.json are never adopted as unowned;
	// only surface whether any listed VM still references their path, disk, or ID note.
	for _, id := range slices.Sorted(maps.Keys(localDirs)) {
		if _, ok := records[id]; ok {
			continue
		}
		if _, ok := brokenIDs[id]; ok {
			dir := b.path("vms", id)
			for _, v := range vms {
				g, ok := parseGUID(v.ID)
				if ok && !consumed[g] && v.Name == prefix+id && normPath(v.Path) == "" {
					return nil, fmt.Errorf("cannot list the VMs: VM %s (%s) is missing path metadata", id, g)
				}
				if vmReferencesDir(v, dir) || hasVMIdNote(v.Notes, id) {
					if normPath(v.Path) == "" {
						return nil, fmt.Errorf("cannot list the VMs: VM %s referencing %s is missing path metadata", v.ID, id)
					}
					if powerOf(v.State) == powerRunning {
						states[id] = powerRunning
						break
					}
					if _, seen := states[id]; !seen {
						states[id] = powerOff
					}
				}
			}
			continue
		}
		t := b.targetFor(id, record{}, false)
		var matches []listedVM
		for _, v := range vms {
			g, ok := parseGUID(v.ID)
			if !ok || consumed[g] || v.Name != t.Name {
				continue
			}
			if normPath(v.Path) == "" {
				return nil, fmt.Errorf("cannot list the VMs: VM %s (%s) is missing path metadata", id, g)
			}
			if verifyListedOwnership(v, t) {
				matches = append(matches, v)
			}
		}
		var matchedGUID string
		if len(matches) == 1 {
			matchedGUID, _ = parseGUID(matches[0].ID)
			states[id] = powerOf(matches[0].State)
			consumed[matchedGUID] = true
		}
		if states[id] != powerRunning {
			dir := b.path("vms", id)
			for _, v := range vms {
				if vg, ok := parseGUID(v.ID); ok && vg == matchedGUID {
					continue
				}
				if vmReferencesDir(v, dir) || hasVMIdNote(v.Notes, id) {
					if normPath(v.Path) == "" {
						return nil, fmt.Errorf("cannot list the VMs: VM %s referencing %s is missing path metadata", v.ID, id)
					}
					states[id] = powerRunning
					break
				}
			}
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
	delete(b.broken, id)
	delete(b.staleClosed, id)
	delete(b.staleClosedAt, id)
	return nil
}

type destroyRequest struct {
	vmTarget
	Address   string `json:"address,omitempty"`
	MAC       string `json:"mac,omitempty"`
	Switch    string `json:"switch,omitempty"`
	Interface int    `json:"interface,omitempty"`
}

type destroyResult struct {
	Status string `json:"status"`
}

func (b *Backend) recordError(id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.broken[id]
}

// remove takes a verified VM out of Hyper-V, whatever it is doing. Its disk stays.
func (b *Backend) remove(ctx context.Context, id string) error {
	prevBroken := b.recordError(id)
	r, hasRecord := b.record(id)
	if !hasRecord && prevBroken == nil {
		_, err := os.Stat(b.path("vms", id))
		if errors.Is(err, os.ErrNotExist) {
			return nil // no record and no local directory; never touch unrelated Hyper-V VMs
		}
		if err != nil {
			return err
		}
	}
	diskRec, exists, readErr := b.readRecordFile(id)
	if readErr != nil {
		b.mu.Lock()
		b.broken[id] = readErr
		b.mu.Unlock()
		return fmt.Errorf("cannot remove VM %s: %w", id, readErr)
	}
	if prevBroken != nil {
		// Only recover from b.broken when a valid vm.json is actually read back;
		// a previously broken record whose file vanished must stay protected.
		if !exists {
			return fmt.Errorf("cannot remove VM %s: %w", id, prevBroken)
		}
		b.mu.Lock()
		if cur, ok := b.vms[id]; ok && diskRec.VMID == "" {
			if g, ok := parseGUID(cur.VMID); ok {
				diskRec.VMID = g
			}
		}
		b.vms[id] = diskRec
		delete(b.broken, id)
		delete(b.staleClosed, id)
		delete(b.staleClosedAt, id)
		if diskRec.LocalDNS {
			b.enforcedLocal = nil
			b.protectedLocal = nil
			b.protectedLocalAt = time.Time{}
		} else {
			b.enforcedDirect = nil
			b.protectedDirect = nil
			b.protectedDirectAt = time.Time{}
		}
		b.mu.Unlock()
		r, hasRecord = diskRec, true
	} else if !hasRecord && exists {
		r, hasRecord = diskRec, true
	} else if hasRecord && exists {
		if diskRec.VMID == "" {
			if g, ok := parseGUID(r.VMID); ok {
				diskRec.VMID = g
			}
		}
		r = diskRec
	}
	t := b.targetFor(id, r, hasRecord)
	if hasRecord && r.VMID != "" {
		g, ok := parseGUID(r.VMID)
		if !ok {
			return fmt.Errorf("cannot remove VM %s: recorded VM GUID %q is invalid", id, r.VMID)
		}
		t.ID = g
	}
	in := destroyRequest{vmTarget: t}
	if hasRecord && r.Address.Is4() {
		in.Address = r.Address.String()
		in.MAC = windowsMAC(hardware(r.Address))
		in.Switch = network
		if s, err := b.look(); err == nil && s.link != nil {
			in.Interface = s.link.Index
		}
	}
	var out destroyResult
	if err := b.shell.call(ctx, 2*time.Minute, "destroy", in, &out); err != nil {
		return fmt.Errorf("cannot remove VM %s: %w", id, err)
	}
	switch out.Status {
	case "removed", "absent":
		return nil
	case "":
		return fmt.Errorf("cannot remove VM %s: Hyper-V did not confirm removal or absence", id)
	default:
		return fmt.Errorf("cannot remove VM %s: unexpected Hyper-V destroy status %q", id, out.Status)
	}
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
	b.reloadBroken()
	b.mu.Lock()
	brokenErr := b.broken[id]
	r, ok := b.vms[id]
	b.mu.Unlock()
	if brokenErr != nil {
		return nil, fmt.Errorf("cannot dial VM %s: %w", id, brokenErr)
	}
	if !ok {
		return nil, fmt.Errorf("there is no VM %s", id)
	}
	if !b.subnetContainsGuest(r.Address) {
		return nil, fmt.Errorf("VM %s belongs to a different subnet (%s, current %s)", id, r.Address, b.subnet)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp4", netip.AddrPortFrom(r.Address, uint16(port)).String())
}

type yieldTarget struct {
	vmTarget
	Weight int `json:"weight"`
}

// Yield implements vm.Backend.
func (b *Backend) Yield(ctx context.Context, yield bool) error {
	b.reloadBroken()
	b.starting.Lock()
	defer b.starting.Unlock()
	b.mu.Lock()
	b.yielding = yield
	fallback := vm.HyperVDefaultWeight
	if yield {
		fallback = 1
	}
	var targets []yieldTarget
	for id, r := range b.vms {
		if _, broken := b.broken[id]; broken {
			continue
		}
		tw := 1
		if !yield {
			tw = effectiveWeight(r.Weight)
		}
		targets = append(targets, yieldTarget{vmTarget: b.targetFor(id, r, true), Weight: tw})
	}
	b.mu.Unlock()
	slices.SortFunc(targets, func(a, b yieldTarget) int { return strings.Compare(a.Name, b.Name) })
	if len(targets) == 0 {
		return nil
	}
	if !yield {
		uniform := targets[0].Weight
		for _, t := range targets[1:] {
			if t.Weight != uniform {
				uniform = vm.HyperVDefaultWeight
				break
			}
		}
		fallback = uniform
	}
	if err := b.shell.call(ctx, time.Minute, "yield", map[string]any{"weight": fallback, "yielding": yield, "targets": targets}, nil); err != nil {
		return fmt.Errorf("cannot change the priority of the VMs: %w", err)
	}
	return nil
}

// effectiveWeight resolves a persisted baseline weight, falling back to
// Hyper-V's default (100) for legacy VMs without cpu_reserve.
func effectiveWeight(raw int) int {
	if raw <= 0 {
		return vm.HyperVDefaultWeight
	}
	return min(max(raw, vm.HyperVMinReserveWeight), vm.HyperVMaxWeight)
}

// weightFor returns the relative share of a VM and whether the host is yielding.
// 100 is Hyper-V's default, 1 the least.
func (b *Backend) weightFor(r record) (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.yielding {
		return 1, true
	}
	return effectiveWeight(r.Weight), false
}
