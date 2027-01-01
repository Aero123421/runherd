package hyperv

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/vm"
)

// machineForTest answers for Windows. Its network of guests lies in 127.0.0.0/8,
// where every address exists.
type machineForTest struct {
	dir string // of the stand-in, see standIn

	mu      sync.Mutex
	list    []adapter
	uplink  int
	shared  []string
	console string
}

const (
	testSubnet = "127.77.0.0/16"
	testGUID1  = "11111111-2222-3333-4444-555555555555"
	testGUID2  = "22222222-3333-4444-5555-666666666666"
)

var (
	lan   = adapter{Index: 7, Name: "Ethernet", MTU: 1400, Addresses: []netip.Prefix{netip.MustParsePrefix("192.168.1.20/24")}, DNS: []netip.Addr{netip.MustParseAddr("192.168.1.1")}}
	inner = adapter{Index: 12, Name: "vEthernet (runherd)", MTU: 1500, MAC: net.HardwareAddr{0, 0x15, 0x5d, 1, 2, 3}, Addresses: []netip.Prefix{netip.MustParsePrefix("127.77.0.1/16")}}
)

func (m *machineForTest) powershell() *exec.Cmd { return standInCommand(m.dir) }

func (m *machineForTest) bind(*os.Process) (func() error, error) { return nil, nil }

func (m *machineForTest) adapters() ([]adapter, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.list), m.uplink, nil
}

func (m *machineForTest) share(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.shared = append(m.shared, path)
	return nil
}

func (m *machineForTest) pipe(string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	text := m.console
	m.console = ""
	return io.NopCloser(strings.NewReader(text)), nil
}

func (m *machineForTest) setAdapters(list ...adapter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.list = list
}

func (m *machineForTest) setUplink(index int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.uplink = index
}

// answer sets what a function of the script returns from now on.
func (m *machineForTest) answer(t *testing.T, function, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.dir, function), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// requests returns the arguments of all calls of a function so far.
func (m *machineForTest) requests(t *testing.T, function string) (out []json.RawMessage) {
	t.Helper()
	f, err := os.Open(filepath.Join(m.dir, "requests"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for lines := bufio.NewScanner(f); lines.Scan(); {
		var r struct {
			Function string          `json:"function"`
			Argument json.RawMessage `json:"argument"`
		}
		if err := json.Unmarshal(lines.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if r.Function == function {
			out = append(out, r.Argument)
		}
	}
	return out
}

// files are images without a manager.
type files struct {
	dir string

	mu     sync.Mutex
	states []api.ImageState
}

func (f *files) Want(api.AgentSettings) {}

func (f *files) States() []api.ImageState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.states)
}

func (f *files) File(name string) (string, func(), error) {
	for _, s := range f.States() {
		if s.Name == name {
			return filepath.Join(f.dir, s.Digest), func() {}, nil
		}
	}
	return "", nil, errors.New("no such image")
}

func (f *files) set(states ...api.ImageState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states = states
}

func testBackend(t *testing.T, change ...func(*Options)) (*Backend, *machineForTest) {
	t.Helper()
	m := &machineForTest{dir: t.TempDir(), list: []adapter{lan, inner}, uplink: 7}
	m.answer(t, "list", `{"vms":[]}`)
	m.answer(t, "start", `{"id":"`+testGUID1+`"}`)
	m.answer(t, "destroy", `{"status":"absent"}`)
	o := Options{Dir: t.TempDir(), Images: &files{dir: t.TempDir()}, Network: config.AgentNetwork{Subnet: testSubnet}, Log: slog.New(slog.DiscardHandler)}
	for _, c := range change {
		c(&o)
	}
	return openBackend(t, o, m), m
}

func killIdle(s *shell) {
	if s == nil {
		return
	}
	s.mu.Lock()
	idle := s.idle
	s.idle = nil
	s.mu.Unlock()
	for _, p := range idle {
		p.kill()
	}
}

func openBackend(t *testing.T, o Options, m *machineForTest) *Backend {
	t.Helper()
	b, err := newBackend(o, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.prepare(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killIdle(b.shell) })
	return b
}

// blank writes an empty disk.
func blank(t *testing.T, path string, format disk.Format, size int64) {
	t.Helper()
	raw := filepath.Join(t.TempDir(), "raw")
	if err := os.WriteFile(raw, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Truncate(raw, size), disk.Convert(t.Context(), path, format, raw)); err != nil {
		t.Fatal(err)
	}
}

var linux = api.Platform{OS: api.Linux, Arch: api.X64}

// withBase makes the image linux-x64 ready.
func withBase(t *testing.T, b *Backend) {
	t.Helper()
	const file = "linux-x64@aa.vhdx"
	blank(t, b.path("images", file), disk.VHDX, 1<<30)
	b.images.bases["linux-x64"] = base{file: file, digest: "aa"}
}

func testSpec(t *testing.T, id string) vm.Spec {
	t.Helper()
	guest := filepath.Join(t.TempDir(), "guest")
	if err := os.WriteFile(guest, []byte("the helper itself"), 0o600); err != nil {
		t.Fatal(err)
	}
	return vm.Spec{
		ID: id, Platform: linux, Image: "linux-x64", GuestBinary: guest,
		Resources: api.Resources{CPU: 4, MemoryMiB: 4097, DiskGiB: 20},
		Bootstrap: api.Bootstrap{Version: 1, Instance: id, AgentURL: "http://127.77.0.1:7470", Token: "secret token"},
	}
}

func TestStart(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	if err := b.Configure(t.Context(), api.Reach{Allow: prefixes("10.1.0.0/16")}); err != nil {
		t.Fatal(err)
	}
	if err := b.Start(t.Context(), testSpec(t, "vm-1")); err != nil {
		t.Fatal(err)
	}
	var got machine
	if err := json.Unmarshal(m.requests(t, "start")[0], &got); err != nil {
		t.Fatal(err)
	}
	r, _ := b.record("vm-1")
	want := got
	want.Name, want.Switch, want.Interface = "runherd-vm-1", "runherd", 12
	want.Parent, want.DiskBytes = b.path("images", "linux-x64@aa.vhdx"), 20<<30
	want.Memory, want.Processors, want.Weight = 4096<<20, 4, 100
	want.Nested, want.Unprotected, want.Template = false, false, "MicrosoftUEFICertificateAuthority"
	want.Notes = ownerNote("vm-1", r.Owner)
	want.Address, want.HostMAC = r.Address.String(), "00-15-5D-01-02-03"
	want.MAC = windowsMAC(hardware(r.Address))
	if r.Owner == "" || !sameGUID(r.VMID, testGUID1) {
		t.Errorf("record missing authoritative ownership: %+v", r)
	}
	if a, b := asJSON(t, got), asJSON(t, want); a != b {
		t.Errorf("start got\n%s\ninstead of\n%s", a, b)
	}
	// The rules themselves have a test of their own. These are for this machine.
	for _, c := range []struct {
		remote string
		port   int
		want   bool
	}{{"192.168.1.1", 53, true}, {"192.168.1.1", 80, false}, {"10.1.2.3", 80, true}, {"10.2.2.3", 80, false}, {"127.77.0.1", 7470, true}} {
		if verdict(t, got.Rules, packet{outbound, "TCP", got.Address, c.remote, 50000, c.port}) != c.want {
			t.Errorf("access to %s:%d is wrong", c.remote, c.port)
		}
	}
	if !slices.Equal(m.shared, []string{got.Parent}) {
		t.Errorf("shared with VMs: %v", m.shared)
	}
	medium, err := os.ReadFile(got.Medium)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"the helper itself", "secret token", `"address":"` + got.Address + `/16"`, `"gateway":"127.77.0.1"`,
		`"dns":["192.168.1.1"]`, `"mtu":1400`, `"mac":"` + hardware(r.Address).String() + `"`} {
		if !bytes.Contains(medium, []byte(part)) {
			t.Errorf("the medium has no %s", part)
		}
	}

	// The same again must not touch the VM that runs.
	if err := b.Start(t.Context(), testSpec(t, "vm-1")); err == nil {
		t.Error("the same VM started twice")
	}
	if len(m.requests(t, "destroy")) != 0 {
		t.Error("the second start destroyed the first VM")
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestStartFails(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	m.answer(t, "destroy", `{"status":"absent"}`)
	m.answer(t, "start", "!New-VM: there is not enough memory")
	if err := b.Start(t.Context(), testSpec(t, "vm-1")); err == nil || err.Error() != "New-VM: there is not enough memory" {
		t.Errorf("error is %v", err)
	}
	if n := len(m.requests(t, "destroy")); n != 1 {
		t.Errorf("destroy was called %d times", n)
	}
	if left, _ := os.ReadDir(b.path("vms")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if _, ok := b.record("vm-1"); ok {
		t.Error("the VM is still known")
	}
	if err := b.Start(t.Context(), vm.Spec{ID: "../x", Platform: linux, Image: "linux-x64"}); err == nil {
		t.Error("an ID left the directory")
	}
	s := testSpec(t, "vm-2")
	s.Image = "other"
	if err := b.Start(t.Context(), s); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Errorf("error for an unknown image: %v", err)
	}
	s = testSpec(t, "vm-3")
	s.Platform = api.Platform{OS: api.Linux, Arch: api.ARM64}
	if err := b.Start(t.Context(), s); err == nil {
		t.Error("an ARM guest started")
	}

	// Missing or invalid GUID from start must fail and clean up safely using owner note/path.
	m.answer(t, "start", `{"id":"not-a-guid"}`)
	before := len(m.requests(t, "destroy"))
	if err := b.Start(t.Context(), testSpec(t, "vm-4")); err == nil || !strings.Contains(err.Error(), "valid VM GUID") {
		t.Errorf("error for invalid GUID: %v", err)
	}
	reqs := m.requests(t, "destroy")
	if len(reqs) != before+1 {
		t.Fatalf("destroy called %d times instead of %d", len(reqs), before+1)
	}
	var dr destroyRequest
	if err := json.Unmarshal(reqs[len(reqs)-1], &dr); err != nil {
		t.Fatal(err)
	}
	if dr.ID != "" || dr.Notes == "" || dr.Directory != b.path("vms", "vm-4") || dr.Disk != b.path("vms", "vm-4", "disk.vhdx") {
		t.Errorf("unexpected cleanup destroy request: %+v", dr)
	}
}

func TestStartDiskSizeValidation(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	for _, gib := range []int64{-1, maxVHDXBytes>>30 + 1} {
		s := testSpec(t, "bad-size")
		s.Resources.DiskGiB = gib
		if err := b.Start(t.Context(), s); err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Errorf("DiskGiB=%d: got %v", gib, err)
		}
	}
	if n := len(m.requests(t, "start")); n != 0 {
		t.Errorf("start was called %d times for invalid disk sizes", n)
	}
	s := testSpec(t, "base-size")
	s.Resources.DiskGiB = 0
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	var got machine
	if err := json.Unmarshal(m.requests(t, "start")[0], &got); err != nil {
		t.Fatal(err)
	}
	if got.DiskBytes != 1<<30 {
		t.Errorf("DiskBytes=%d, want parent size %d", got.DiskBytes, 1<<30)
	}
}

func TestUnprotected(t *testing.T) {
	b, m := testBackend(t, func(o *Options) { o.Network.Unprotected, o.Nested = true, true })
	withBase(t, b)
	if err := errors.Join(b.Configure(t.Context(), api.Reach{Allow: prefixes("10.0.0.0/8")}), b.Start(t.Context(), testSpec(t, "vm-1"))); err != nil {
		t.Fatal(err)
	}
	var got machine
	if err := json.Unmarshal(m.requests(t, "start")[0], &got); err != nil {
		t.Fatal(err)
	}
	if !got.Unprotected || !got.Nested || got.HostMAC != "" || len(got.Rules) != 0 {
		t.Errorf("%+v", got)
	}
	if len(m.requests(t, "protect")) != 0 {
		t.Error("an unprotected VM got rules")
	}
}

func writeRecord(t *testing.T, b *Backend, id string, r record) {
	t.Helper()
	dir := b.path("vms", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vm.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.vms[id] = r
	b.mu.Unlock()
}

func TestList(t *testing.T) {
	b, m := testBackend(t)
	// Owned VM with GUID + owner note (even if ElementName was renamed in Hyper-V).
	writeRecord(t, b, "a", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok-a"})
	// Legacy VM (no VMID, no Owner) matched by exact path + disk and no Runherd v1 note.
	writeRecord(t, b, "legacy", record{Address: netip.MustParseAddr("127.77.0.11")})
	// Local VM record whose same-named Hyper-V VM belongs to someone else (wrong path/disk).
	writeRecord(t, b, "b", record{Address: netip.MustParseAddr("127.77.0.12")})
	if err := os.WriteFile(b.path("vms", "b", "disk.vhdx"), make([]byte, 5000), 0o600); err != nil {
		t.Fatal(err)
	}
	// Interrupted local directory without vm.json.
	if err := os.Mkdir(b.path("vms", "half"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Stray non-directory file inside vms should be ignored.
	if err := os.WriteFile(b.path("vms", "stray"), []byte("ignore"), 0o600); err != nil {
		t.Fatal(err)
	}

	legacyGUID := "33333333-4444-5555-6666-777777777777"
	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{
			{
				ID: testGUID1, Name: "renamed-in-hyperv", State: 2,
				Path:  filepath.Join(b.path("vms", "a"), "runherd-a"),
				Notes: ownerNote("a", "tok-a"),
			},
			{
				ID: legacyGUID, Name: "runherd-legacy", State: 32768,
				Path:  filepath.Join(b.path("vms", "legacy"), "runherd-legacy"),
				Disks: []string{b.path("vms", "legacy", "disk.vhdx")},
			},
			{
				// Unrelated VM sharing name runherd-b, stored elsewhere.
				ID: "44444444-5555-6666-7777-888888888888", Name: "runherd-b", State: 2,
				Path:  `/other/hyperv/runherd-b`,
				Disks: []string{`/other/hyperv/runherd-b/disk.vhdx`},
			},
			{
				// Unrelated VM merely sharing the runherd- prefix.
				ID: "55555555-6666-7777-8888-999999999999", Name: "runherd-unrelated", State: 2,
				Path: `/other/hyperv/runherd-unrelated`,
			},
			{
				ID: "66666666-7777-8888-9999-000000000000", Name: "runherd-Mine", State: 2,
			},
		},
	}))

	got, err := b.List(t.Context())
	want := []vm.State{
		{ID: "a", Running: true},
		{ID: "b", Running: false, Written: 5000},
		{ID: "half", Running: false},
		{ID: "legacy", Running: true},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v (err=%v), want %v", got, err, want)
	}
	// Legacy VM verified by path + disk gets its authoritative GUID pinned.
	if rec, ok := b.record("legacy"); !ok || rec.VMID != legacyGUID {
		t.Errorf("legacy record VMID was not backfilled: %+v", rec)
	}
	// Nobody may take a VM for gone because Hyper-V does not answer.
	m.answer(t, "list", "!Get-CimInstance: the service does not run")
	m.answer(t, "probe", `{"administrator":true,"service":"Stopped","module":true,"hypervisor":true}`)
	if got, err := b.List(t.Context()); err == nil || !strings.Contains(err.Error(), "Start-Service vmms") {
		t.Errorf("%v, %v", got, err)
	}
}

func TestOwnershipChecksAndDestroySafety(t *testing.T) {
	b, m := testBackend(t)
	// No record and no local directory: must never call destroy (cannot delete unrelated runherd-* VMs).
	if err := b.Destroy(t.Context(), "foreign"); err != nil {
		t.Fatal(err)
	}
	if len(m.requests(t, "destroy")) != 0 {
		t.Fatalf("destroy was called for unknown VM: %s", m.requests(t, "destroy"))
	}

	// Corrupt recorded GUID must refuse to call destroy and preserve vm.json.
	writeRecord(t, b, "corrupt", record{Address: netip.MustParseAddr("127.77.0.20"), VMID: "not-a-guid", Owner: "tok"})
	if err := b.Destroy(t.Context(), "corrupt"); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Errorf("expected invalid GUID error, got %v", err)
	}
	if len(m.requests(t, "destroy")) != 0 {
		t.Fatalf("destroy was called with invalid GUID: %s", m.requests(t, "destroy"))
	}
	if _, err := os.Stat(b.path("vms", "corrupt", "vm.json")); err != nil {
		t.Errorf("vm.json was removed despite invalid GUID: %v", err)
	}

	// Legacy record sends legacy=true with exact path and disk (no GUID/notes).
	m.answer(t, "destroy", `{"status":"removed"}`)
	writeRecord(t, b, "old", record{Address: netip.MustParseAddr("127.77.0.21")})
	if err := b.Destroy(t.Context(), "old"); err != nil {
		t.Fatal(err)
	}
	var dr destroyRequest
	if err := json.Unmarshal(m.requests(t, "destroy")[0], &dr); err != nil {
		t.Fatal(err)
	}
	if !dr.Legacy || dr.ID != "" || dr.Notes != "" || dr.Name != "runherd-old" ||
		dr.Directory != b.path("vms", "old") || dr.Disk != b.path("vms", "old", "disk.vhdx") ||
		dr.Address != "127.77.0.21" || dr.Interface != 12 || dr.Switch != network {
		t.Errorf("unexpected legacy destroy request: %+v", dr)
	}

	// Verify ownership helper edge cases (Windows path normalization, sibling prefix, notes).
	if !isOwnedPath(`\\?\C:\Data\hyperv\vms\vm-1\runherd-vm-1\`, `c:/data/hyperv/vms/vm-1`, `runherd-vm-1`) {
		t.Error("expected Windows extended path to match")
	}
	if !isOwnedPath(`\\?\UNC\server\share\vms\vm-1\runherd-vm-1`, `\\server\share\vms\vm-1`, `runherd-vm-1`) {
		t.Error("expected UNC extended path to match")
	}
	if isOwnedPath(`C:\Data\hyperv\vms\vm-10\runherd-vm-10`, `C:\Data\hyperv\vms\vm-1`, `runherd-vm-1`) {
		t.Error("sibling directory prefix matched erroneously")
	}
	target := vmTarget{Name: "runherd-vm-1", Directory: `/data/vms/vm-1`, Disk: `/data/vms/vm-1/disk.vhdx`, Notes: ownerNote("vm-1", "tok-1")}
	if !verifyListedOwnership(listedVM{ID: testGUID1, Path: `/data/vms/vm-1/runherd-vm-1`, Notes: "extra\n" + target.Notes}, target) {
		t.Error("expected matching multi-line owner note to verify")
	}
	if verifyListedOwnership(listedVM{ID: testGUID1, Path: `/data/vms/vm-1/runherd-vm-1`, Notes: target.Notes + "0"}, target) {
		t.Error("prefix substring of owner note matched erroneously")
	}
	if !verifyListedOwnership(listedVM{ID: testGUID1, Path: `/data/vms/vm-1/runherd-vm-1`, Disks: []string{target.Disk}}, target) {
		t.Error("expected empty-notes crash window with matching path and disk to verify")
	}
	if verifyListedOwnership(listedVM{ID: testGUID1, Path: `/data/vms/vm-1/runherd-vm-1`, Notes: "user note", Disks: []string{target.Disk}}, target) {
		t.Error("non-empty foreign note verified erroneously")
	}
	legacyTarget := vmTarget{Name: "runherd-old", Directory: `/data/vms/old`, Disk: `/data/vms/old/disk.vhdx`, Legacy: true}
	if !verifyListedOwnership(listedVM{ID: testGUID2, Path: `/data/vms/old/runherd-old`, Disks: []string{legacyTarget.Disk}}, legacyTarget) {
		t.Error("expected legacy path+disk VM to verify")
	}
	if verifyListedOwnership(listedVM{ID: testGUID2, Path: `/data/vms/old/runherd-old`, Disks: []string{`/other/disk.vhdx`}}, legacyTarget) {
		t.Error("legacy VM with wrong disk verified erroneously")
	}
	if verifyListedOwnership(listedVM{ID: testGUID2, Path: `/data/vms/old/runherd-old`, Notes: ownerNote("old", "other"), Disks: []string{legacyTarget.Disk}}, legacyTarget) {
		t.Error("legacy target matched VM carrying a Runherd v1 owner note")
	}
}

func TestScriptSafetyContracts(t *testing.T) {
	// P0-HV-1: New-VHD -Differencing must not pass -SizeBytes; Resize-VHD grows only when larger.
	if strings.Contains(script, "New-VHD -Differencing -Path $a.disk -ParentPath $a.parent -SizeBytes") {
		t.Error("script.ps1 still passes unsupported -SizeBytes to New-VHD -Differencing")
	}
	for _, want := range []string{
		"$vhd = New-VHD -Differencing -Path $a.disk -ParentPath $a.parent",
		"Resize-VHD -Path $a.disk -SizeBytes $targetSize",
		"Remove-Item -LiteralPath $a.disk -Force",
		// P0-HV-2: mutations go through Select-OwnedVM, never Get-OurVM, and yield never uses -VMName.
		"$found = Select-OwnedVM $a",
		"$tw = if ($null -ne $target.weight) { [int]$target.weight } else { [int]$a.weight }",
		"Get-VM -Id $found.id | Set-VMProcessor -RelativeWeight $tw",
		"Get-NetNeighbor -InterfaceIndex $ifIndex -IPAddress $a.address -State Permanent",
		// NET-3: narrow inbound Windows Firewall rules scoped to switch IP, port 53, guest subnet, and adapter.
		`Name = "$($a.name)-dns-udp"`,
		`Name = "$($a.name)-dns-tcp"`,
		"LocalAddress = $a.address; LocalPort = 53; RemoteAddress = $a.subnet; InterfaceAlias = $adapter.Name",
		`"$($a.name)-dns-udp", "$($a.name)-dns-tcp"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script.ps1 missing expected safeguard: %s", want)
		}
	}
	if strings.Contains(script, "Get-OurVM") {
		t.Error("script.ps1 still contains prefix-based Get-OurVM helper")
	}
	if strings.Contains(script, "-VMName $vm.ElementName") {
		t.Error("script.ps1 still targets VMs by ElementName instead of GUID")
	}
}

func TestDestroy(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	if err := b.Start(t.Context(), testSpec(t, "vm-1")); err != nil {
		t.Fatal(err)
	}
	r, _ := b.record("vm-1")
	m.answer(t, "destroy", "!Stop-VM: the VM is busy")
	if err := b.Destroy(t.Context(), "vm-1"); err == nil {
		t.Fatal("no error")
	}
	if got, err := b.List(t.Context()); err != nil || !slices.Equal(got, []vm.State{{ID: "vm-1"}}) {
		t.Errorf("a VM that could not be destroyed is not listed: %v, %v", got, err)
	}
	m.answer(t, "destroy", `{"status":"removed"}`)
	for range 2 {
		if err := b.Destroy(t.Context(), "vm-1"); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := b.List(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("%v, %v", got, err)
	}
	var first destroyRequest
	if err := json.Unmarshal(m.requests(t, "destroy")[0], &first); err != nil {
		t.Fatal(err)
	}
	if first.ID != testGUID1 || first.Name != "runherd-vm-1" || first.Address != r.Address.String() ||
		first.Directory != b.path("vms", "vm-1") || first.Disk != b.path("vms", "vm-1", "disk.vhdx") ||
		first.Notes != ownerNote("vm-1", r.Owner) || first.MAC != windowsMAC(hardware(r.Address)) ||
		first.Interface != 12 || first.Switch != network || first.Legacy {
		t.Errorf("unexpected destroy request: %+v", first)
	}
	if len(m.requests(t, "destroy")) != 2 {
		t.Errorf("Destroy called PowerShell %d times instead of 2 (1 failed + 1 succeeded, repeated skipped)", len(m.requests(t, "destroy")))
	}
	if err := b.Start(t.Context(), testSpec(t, "vm-2")); err != nil {
		t.Fatal(err)
	}
	if next, _ := b.record("vm-2"); next.Address == r.Address {
		t.Error("the address was used again at once")
	}
}

// VMs outlive the agent.
func TestRestart(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	if err := errors.Join(b.Configure(t.Context(), api.Reach{}), b.Start(t.Context(), testSpec(t, "vm-1"))); err != nil {
		t.Fatal(err)
	}
	r, _ := b.record("vm-1")

	b = openBackend(t, b.Options, m)
	guest, err := net.Listen("tcp4", netip.AddrPortFrom(r.Address, 0).String())
	if err != nil {
		t.Skip(err) // Macs only have 127.0.0.1
	}
	defer guest.Close()
	c, err := b.Dial(t.Context(), "vm-1", guest.Addr().(*net.TCPAddr).Port)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if _, err := b.Dial(t.Context(), "vm-2", 22); err == nil {
		t.Error("connected to a VM that does not exist")
	}

	// The list of networks may have changed in the meantime.
	if err := b.Configure(t.Context(), api.Reach{}); err != nil {
		t.Fatal(err)
	}
	if n := len(m.requests(t, "protect")); n != 1 {
		t.Errorf("rules were set %d times after the restart", n)
	}
}

func TestConfigure(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	if err := errors.Join(b.Configure(t.Context(), api.Reach{}), b.Start(t.Context(), testSpec(t, "vm-1"))); err != nil {
		t.Fatal(err)
	}
	rules := func() []rule {
		t.Helper()
		all := m.requests(t, "protect")
		var in struct {
			Name  string `json:"name"`
			Rules []rule `json:"rules"`
		}
		if err := json.Unmarshal(all[len(all)-1], &in); err != nil || in.Name != "runherd-vm-1" {
			t.Fatal(in.Name, err)
		}
		return in.Rules
	}
	r, _ := b.record("vm-1")
	database := packet{outbound, "TCP", r.Address.String(), "10.9.8.7", 50000, 5432}

	for range 3 {
		if err := b.Configure(t.Context(), api.Reach{Allow: prefixes("10.9.8.7/32")}); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(m.requests(t, "protect")); n != 1 || !verdict(t, rules(), database) {
		t.Errorf("the VM that runs cannot reach a new network after %d changes", n)
	}

	// What is not allowed any more must go, however often it takes.
	m.answer(t, "protect", "!Hyper-V refused the rules")
	for range 2 {
		if err := b.Configure(t.Context(), api.Reach{}); err == nil || !strings.Contains(err.Error(), "vm-1") {
			t.Errorf("error is %v", err)
		}
	}
	m.answer(t, "protect", "{}")
	if err := b.Configure(t.Context(), api.Reach{}); err != nil || verdict(t, rules(), database) {
		t.Errorf("the VM keeps its access: %v", err)
	}
	n := len(m.requests(t, "protect"))

	// Another network has other DNS servers, and none while there is no connection.
	m.setAdapters(inner)
	if err := b.Configure(t.Context(), api.Reach{}); err != nil || len(m.requests(t, "protect")) != n {
		t.Errorf("rules changed without a connection: %v", err)
	}
	wifi := lan
	wifi.DNS = []netip.Addr{netip.MustParseAddr("172.20.0.1")}
	m.setAdapters(wifi, inner)
	if err := b.Configure(t.Context(), api.Reach{}); err != nil || !verdict(t, rules(), packet{outbound, "UDP", r.Address.String(), "172.20.0.1", 50000, 53}) {
		t.Errorf("the new DNS server is out of reach: %v", err)
	}
}

// Without the rules that do not fit, a VM would reach what it must not.
func TestTooManyNetworks(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	var many api.Reach
	for i := range 201 {
		many.Block = append(many.Block, netip.PrefixFrom(netip.AddrFrom4([4]byte{130, 92, byte(i), 0}), 24))
	}
	for what, err := range map[string]error{
		"Configure": b.Configure(t.Context(), many), "Start": b.Start(t.Context(), testSpec(t, "vm-1")),
	} {
		if err == nil || !strings.Contains(err.Error(), "200 networks") {
			t.Errorf("%s: %v", what, err)
		}
	}
	if len(m.requests(t, "start")) != 0 {
		t.Error("the VM was started")
	}
}

func TestYield(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	// With no owned VMs, Yield must not call PowerShell (never affects unrelated runherd-* VMs).
	if err := b.Yield(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if got := m.requests(t, "yield"); len(got) != 0 {
		t.Fatalf("yield called with no owned VMs: %s", got)
	}
	if err := errors.Join(b.Start(t.Context(), testSpec(t, "vm-1")), b.Yield(t.Context(), false)); err != nil {
		t.Fatal(err)
	}
	r, _ := b.record("vm-1")
	var yr struct {
		Weight  int        `json:"weight"`
		Targets []vmTarget `json:"targets"`
	}
	if err := json.Unmarshal(m.requests(t, "yield")[0], &yr); err != nil {
		t.Fatal(err)
	}
	if yr.Weight != 100 || len(yr.Targets) != 1 || yr.Targets[0].ID != testGUID1 || yr.Targets[0].Notes != ownerNote("vm-1", r.Owner) {
		t.Errorf("unexpected yield request: %+v", yr)
	}
	var started machine
	if err := json.Unmarshal(m.requests(t, "start")[0], &started); err != nil || started.Weight != 1 {
		t.Errorf("a VM that starts while the owner is there gets the weight %d", started.Weight)
	}
}

func TestCPUReserveWeightsAndYield(t *testing.T) {
	b, m := testBackend(t)
	withBase(t, b)
	ctx := t.Context()

	legacy := testSpec(t, "legacy")
	build := testSpec(t, "build")
	build.Resources.CPUReserveMilli = 4000 // weight 400
	light := testSpec(t, "light")
	light.Resources.CPUReserveMilli = 500 // weight 50 (< 100, must NOT set Yielding=true)

	for _, s := range []vm.Spec{legacy, build, light} {
		if err := b.Start(ctx, s); err != nil {
			t.Fatal(err)
		}
	}

	starts := m.requests(t, "start")
	if len(starts) != 3 {
		t.Fatalf("expected 3 start requests, got %d", len(starts))
	}
	wantWeights := map[string]int{
		"runherd-legacy": 100,
		"runherd-build":  400,
		"runherd-light":  50,
	}
	for _, raw := range starts {
		var sm machine
		if err := json.Unmarshal(raw, &sm); err != nil {
			t.Fatal(err)
		}
		if sm.Name == "runherd-light" && !bytes.Contains(raw, []byte(`"yielding":false`)) {
			t.Error("PowerShell needs explicit yielding=false for fractional CPU reservations")
		}
		if sm.Weight != wantWeights[sm.Name] || sm.Yielding {
			t.Errorf("start %s got weight=%d yielding=%v, want weight=%d yielding=false", sm.Name, sm.Weight, sm.Yielding, wantWeights[sm.Name])
		}
	}

	// Legacy vm.json omits weight; reserve VMs persist baseline weights.
	legacyJSON, err := os.ReadFile(b.path("vms", "legacy", "vm.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacyJSON), `"weight"`) {
		t.Errorf("legacy vm.json unexpectedly contains weight: %s", legacyJSON)
	}
	for id, want := range map[string]int{"build": 400, "light": 50} {
		r, ok := b.record(id)
		if !ok || r.Weight != want {
			t.Errorf("record %s weight = %d (ok=%v), want %d", id, r.Weight, ok, want)
		}
	}

	// Yield(true) lowers every VM to weight 1 with yielding=true.
	if err := b.Yield(ctx, true); err != nil {
		t.Fatal(err)
	}
	// Starting a VM while yielding uses weight 1 and yielding=true.
	during := testSpec(t, "during")
	during.Resources.CPUReserveMilli = 2000 // baseline weight 200
	if err := b.Start(ctx, during); err != nil {
		t.Fatal(err)
	}
	var startedDuring machine
	if err := json.Unmarshal(m.requests(t, "start")[3], &startedDuring); err != nil {
		t.Fatal(err)
	}
	if startedDuring.Weight != 1 || !startedDuring.Yielding {
		t.Errorf("VM started during yield got weight=%d yielding=%v, want weight=1 yielding=true", startedDuring.Weight, startedDuring.Yielding)
	}
	wantWeights["runherd-during"] = 200

	// Yield(false) restores each VM's individual baseline weight with yielding=false.
	if err := b.Yield(ctx, false); err != nil {
		t.Fatal(err)
	}
	type yieldReq struct {
		Weight   int           `json:"weight"`
		Yielding bool          `json:"yielding"`
		Targets  []yieldTarget `json:"targets"`
	}
	yReqs := m.requests(t, "yield")
	if len(yReqs) != 2 {
		t.Fatalf("expected 2 yield requests, got %d", len(yReqs))
	}
	var yOn, yOff yieldReq
	if err := json.Unmarshal(yReqs[0], &yOn); err != nil {
		t.Fatal(err)
	}
	if !yOn.Yielding || yOn.Weight != 1 || len(yOn.Targets) != 3 {
		t.Fatalf("unexpected yield(true) request: %+v", yOn)
	}
	for _, tgt := range yOn.Targets {
		if tgt.Weight != 1 {
			t.Errorf("yield(true) target %s weight=%d, want 1", tgt.Name, tgt.Weight)
		}
	}
	if err := json.Unmarshal(yReqs[1], &yOff); err != nil {
		t.Fatal(err)
	}
	if yOff.Yielding || len(yOff.Targets) != 4 {
		t.Fatalf("unexpected yield(false) request: %+v", yOff)
	}
	for _, tgt := range yOff.Targets {
		if tgt.Weight != wantWeights[tgt.Name] {
			t.Errorf("yield(false) target %s weight=%d, want %d", tgt.Name, tgt.Weight, wantWeights[tgt.Name])
		}
	}

	// Simulate agent restart and ensure Yield(false) restores baseline weights from vm.json.
	m2 := &machineForTest{dir: t.TempDir(), list: []adapter{lan, inner}, uplink: 7}
	b2, err := newBackend(b.Options, m2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b2.Close() })
	if err := b2.Yield(ctx, false); err != nil {
		t.Fatal(err)
	}
	yRestart := m2.requests(t, "yield")
	if len(yRestart) != 1 {
		t.Fatalf("expected 1 yield request after restart, got %d", len(yRestart))
	}
	var yr yieldReq
	if err := json.Unmarshal(yRestart[0], &yr); err != nil {
		t.Fatal(err)
	}
	if yr.Yielding || len(yr.Targets) != 4 {
		t.Fatalf("unexpected restart yield(false): %+v", yr)
	}
	for _, tgt := range yr.Targets {
		if tgt.Weight != wantWeights[tgt.Name] {
			t.Errorf("after restart target %s weight=%d, want %d", tgt.Name, tgt.Weight, wantWeights[tgt.Name])
		}
	}
}

func TestAddresses(t *testing.T) {
	for _, s := range []string{"10.213.0.0/16", "192.168.77.0/24"} {
		guests := netip.MustParsePrefix(s)
		size := uint32(1) << (32 - guests.Bits())
		seen := map[netip.Addr]bool{}
		for n := range size - 3 {
			a := nth(guests, n+12345)
			if seen[a] || !guests.Contains(a) || a == guests.Addr() || a == guests.Addr().Next() || !guests.Contains(a.Next()) {
				t.Fatalf("%s: %s", s, a)
			}
			seen[a] = true
		}
	}

	b, _ := testBackend(t, func(o *Options) { o.Network.Subnet = "127.77.0.0/29" })
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		if _, err := b.create(id, ""); err != nil {
			t.Fatal(id, err)
		}
	}
	if _, err := b.create("f", ""); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("a sixth guest in a network for five: %v", err)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited in vain until %s", what)
		}
	}
}
