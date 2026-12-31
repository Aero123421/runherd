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
	shared  []string
	console string
}

const testSubnet = "127.77.0.0/16"

var (
	lan   = adapter{Index: 7, Name: "Ethernet", MTU: 1400, Addresses: []netip.Prefix{netip.MustParsePrefix("192.168.1.20/24")}, DNS: []netip.Addr{netip.MustParseAddr("192.168.1.1")}}
	inner = adapter{Index: 12, Name: "vEthernet (runherd)", MTU: 1500, MAC: net.HardwareAddr{0, 0x15, 0x5d, 1, 2, 3}, Addresses: []netip.Prefix{netip.MustParsePrefix("127.77.0.1/16")}}
)

func (m *machineForTest) powershell() *exec.Cmd { return standInCommand(m.dir) }

func (m *machineForTest) bind(*os.Process) error { return nil }

func (m *machineForTest) adapters() ([]adapter, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.list), 7, nil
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
	m := &machineForTest{dir: t.TempDir(), list: []adapter{lan, inner}}
	o := Options{Dir: t.TempDir(), Images: &files{dir: t.TempDir()}, Network: config.AgentNetwork{Subnet: testSubnet}, Log: slog.New(slog.DiscardHandler)}
	for _, c := range change {
		c(&o)
	}
	return openBackend(t, o, m), m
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
	t.Cleanup(func() {
		for _, p := range b.shell.idle {
			p.kill()
		}
	})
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
	want.Address, want.HostMAC = r.Address.String(), "00-15-5D-01-02-03"
	want.MAC = windowsMAC(hardware(r.Address))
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

func TestList(t *testing.T) {
	b, m := testBackend(t)
	m.answer(t, "list", `{"vms":[{"name":"runherd-a","state":2},{"name":"runherd-b","state":3},{"name":"runherd-c","state":32768},{"name":"runherd-Mine","state":2}]}`)
	for _, id := range []string{"b", "half"} { // half was interrupted
		if err := os.Mkdir(b.path("vms", id), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(b.path("vms", "b", "disk.vhdx"), make([]byte, 5000), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := b.List(t.Context())
	if want := []vm.State{{ID: "a", Running: true}, {ID: "b", Written: 5000}, {ID: "c", Running: true}, {ID: "half"}}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%v, %v", got, err)
	}
	// Nobody may take a VM for gone because Hyper-V does not answer.
	m.answer(t, "list", "!Get-CimInstance: the service does not run")
	m.answer(t, "probe", `{"administrator":true,"service":"Stopped","module":true,"hypervisor":true}`)
	if got, err := b.List(t.Context()); err == nil || !strings.Contains(err.Error(), "Start-Service vmms") {
		t.Errorf("%v, %v", got, err)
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
	m.answer(t, "destroy", "{}")
	for range 2 {
		if err := b.Destroy(t.Context(), "vm-1"); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := b.List(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("%v, %v", got, err)
	}
	if first := string(m.requests(t, "destroy")[0]); first != `{"address":"`+r.Address.String()+`","name":"runherd-vm-1"}` {
		t.Error(first)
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
	if err := errors.Join(b.Yield(t.Context(), true), b.Start(t.Context(), testSpec(t, "vm-1")), b.Yield(t.Context(), false)); err != nil {
		t.Fatal(err)
	}
	if got := m.requests(t, "yield"); string(got[0]) != `{"weight":1}` || string(got[1]) != `{"weight":100}` {
		t.Errorf("%s", got)
	}
	var started machine
	if err := json.Unmarshal(m.requests(t, "start")[0], &started); err != nil || started.Weight != 1 {
		t.Errorf("a VM that starts while the owner is there gets the weight %d", started.Weight)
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
