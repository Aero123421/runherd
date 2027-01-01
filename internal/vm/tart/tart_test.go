//go:build unix

package tart

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/vm"
)

func (b *Backend) empty(t *testing.T) {
	t.Helper()
	guests, _ := names(b.path("guests"), "")
	work, _ := b.vms(workPrefix)
	vms, _ := b.vms(guestPrefix)
	if left := slices.Concat(guests, work, vms); len(left) > 0 {
		t.Errorf("this is left: %q", left)
	}
}

func list(t *testing.T, b *Backend) map[string]bool {
	t.Helper()
	all, err := b.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	running := map[string]bool{}
	for _, s := range all {
		running[s.ID] = s.Running
	}
	return running
}

func TestMacOSGuest(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, filepath.Join(t.TempDir(), "with a space"))
	b.image(t, "macos-arm64", "bld_1")
	if err := os.WriteFile(filepath.Join(b.vmDir("runherd-macos-macos-arm64,bld_1"), "disk.img"), make([]byte, 100_000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx, guest(t, "ins_1", api.MacOS, "macos-arm64")); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff([]string{
		"tart|clone|--|runherd-macos-macos-arm64,bld_1|runherd-vm-ins_1",
		"tart|get|--format=json|--|runherd-vm-ins_1",
		"tart|set|--random-mac|--cpu=3|--memory=6144|--disk-size=108|--|runherd-vm-ins_1",
		strings.Join(append(append([]string{
			"tart|run|--no-graphics|--no-audio|--no-clipboard",
			"--dir=runherd:DIR/guests/runherd-vm-ins_1/medium:ro",
			"--root-disk-opts=caching=cached,sync=none",
		}, currentPolicy(t, b).flags(3)...), "--", "runherd-vm-ins_1"), "|"),
	}, b.calls(t)); d != "" {
		t.Error(d)
	}
	medium := filepath.Join(b.guestDir("runherd-vm-ins_1"), "medium")
	if boot := parse[api.Bootstrap](t, filepath.Join(medium, "bootstrap.json")); boot.Token != "secret" || boot.Instance != "ins_1" {
		t.Errorf("the guest gets %+v", boot)
	}
	if st, err := os.Stat(filepath.Join(medium, "runherd-guest")); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("the helper cannot be run: %v, %v", st, err)
	}

	// A second Start with the same ID must not touch the VM.
	if err := b.Start(ctx, guest(t, "ins_1", api.MacOS, "macos-arm64")); err == nil {
		t.Error("the same VM started twice")
	}
	// The VM outlives the agent, and the next one finds it.
	next := fakeMac(t, b.o.Dir)
	if got := list(t, next); !got["ins_1"] || len(got) != 1 {
		t.Errorf("after a restart: %v", got)
	}
	// What it writes counts, what it had from its image does not.
	written := func() int64 {
		all, err := next.List(ctx)
		if err != nil || len(all) != 1 {
			t.Fatalf("%v, %v", all, err)
		}
		return all[0].Written
	}
	if n := written(); n != 0 {
		t.Errorf("a new VM has written %d bytes", n)
	}
	disk, err := os.OpenFile(filepath.Join(b.vmDir("runherd-vm-ins_1"), "disk.img"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := disk.WriteAt(make([]byte, 1<<20), 1<<30); err != nil {
		t.Fatal(err)
	}
	if err := disk.Sync(); err != nil { // macOS may count it only then
		t.Fatal(err)
	}
	disk.Close()
	if n := written(); n < 1<<20 || n > 2<<20 {
		t.Errorf("it has written 1 MiB, not %d bytes", n)
	}
	if err := next.Destroy(ctx, "ins_1"); err != nil {
		t.Fatal(err)
	}
	if got := list(t, next); len(got) != 0 {
		t.Errorf("after Destroy: %v", got)
	}
	next.empty(t)
	if err := next.Destroy(ctx, "ins_1"); err != nil {
		t.Errorf("destroying nothing: %v", err)
	}
	if !next.exists("runherd-macos-macos-arm64,bld_1") {
		t.Error("the image is gone")
	}
}

func TestStartFails(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())
	try := func(want string) {
		t.Helper()
		err := b.Start(ctx, guest(t, "ins_1", api.MacOS, "macos-arm64"))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
		b.empty(t)
	}
	try("the image macos-arm64 is not ready on this Mac")
	b.image(t, "macos-arm64", "bld_1")
	b.tell(t, "run-fails", "The number of VMs exceeds the system limit (other running VMs: a, b)")
	try("macOS allows no more")
	b.tell(t, "run-fails", "Failed to create new HostKey: Error Domain=CryptoTokenKit SecKeyCreateRandomKey_ios failed")
	try("security unlock-keychain")
	b.tell(t, "run-fails", "something\nelse")
	if _, err := b.Probe(ctx); !errors.Is(err, errKeychain) {
		t.Errorf("Probe does not know what the VM found out: %v", err)
	}
	b.checked = b.checked.Add(-time.Hour) // the next VM tries again
	try("something\nelse")

	bad := goodMac
	bad.softnetRoot = false
	b.look, b.checked = func(context.Context) facts { return bad }, time.Time{}
	b.tell(t, "run-fails", "")
	try("sudo chmod u+s")
}

func TestWithoutSoftnet(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	b.o.Network = config.AgentNetwork{Unprotected: true}
	b.look = func(context.Context) facts {
		f := goodMac
		f.softnet = ""
		return f
	}
	b.image(t, "macos-arm64", "bld_1")
	if err := b.Start(context.Background(), guest(t, "ins_1", api.MacOS, "macos-arm64")); err != nil {
		t.Fatal(err)
	}
	if calls := b.calls(t); strings.Contains(calls[len(calls)-1], "softnet") {
		t.Errorf("it asks for Softnet: %q", calls)
	}
}

// After a crash in the middle of Start there may be a directory without a VM, or a
// VM that is about to run.
func TestDestroyAfterACrash(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())
	if err := os.Mkdir(b.guestDir(guestPrefix+"ins_1"), 0o700); err != nil {
		t.Fatal(err)
	}
	b.tell(t, "run-hangs", "yes")
	name := guestPrefix + "ins_2"
	if err := errors.Join(newVM(b.vmDir(name), []byte(`{"os":"darwin"}`), nil), os.Mkdir(b.guestDir(name), 0o700)); err != nil {
		t.Fatal(err)
	}
	early := b.command(ctx, b.home(), "run", name, "--no-graphics")
	if err := early.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- early.Wait() }()
	eventually(t, "the process is there", func() bool {
		pids, err := b.processes(ctx, name)
		return err == nil && len(pids) == 1
	})
	other := fakeMac(t, t.TempDir())
	if pids, err := other.processes(ctx, name); err != nil || len(pids) != 0 {
		t.Fatalf("another fake Mac sees the starting VM: %v, %v", pids, err)
	}
	if got := list(t, b); len(got) != 2 || got["ins_1"] || got["ins_2"] {
		t.Errorf("found %v", got)
	}
	for _, id := range []string{"ins_1", "ins_2"} {
		if err := b.Destroy(ctx, id); err != nil {
			t.Error(err)
		}
	}
	b.empty(t)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the process still runs")
	}
}

// qcow2 makes a disk of 64 MiB that begins with a text.
func qcow2(t *testing.T, path, text string) {
	t.Helper()
	raw := filepath.Join(t.TempDir(), "raw")
	err := os.WriteFile(raw, []byte(text), 0o600)
	if err = errors.Join(err, os.Truncate(raw, 64<<20)); err != nil {
		t.Fatal(err)
	}
	convert(t, path, disk.QCOW2, raw)
}

func convert(t *testing.T, dst string, format disk.Format, src string) {
	t.Helper()
	err := disk.Convert(context.Background(), dst, format, src)
	if errors.Is(err, exec.ErrNotFound) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
}

func content(t *testing.T, path string, n int) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	head := make([]byte, n)
	if _, err := io.ReadFull(f, head); err != nil {
		t.Fatal(err)
	}
	return string(head)
}

func TestLinuxGuest(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())
	b.o.Nested = true
	images := b.o.Images.(*files)
	images.path = filepath.Join(t.TempDir(), "first")
	qcow2(t, images.path, "one")
	for _, id := range []string{"ins_1", "ins_2"} {
		if err := b.Start(ctx, guest(t, id, api.Linux, "linux-arm64")); err != nil {
			t.Fatal(err)
		}
	}
	if got := content(t, filepath.Join(b.vmDir("runherd-vm-ins_2"), "disk.img"), 3); got != "one" {
		t.Errorf("the disk begins with %q", got)
	}
	first := linuxName("linux-arm64", images.path)
	calls := b.calls(t)
	if d := cmp.Diff([]string{
		"tart|create|--linux|--disk-size=1|runherd-work-linux",
		"tart|rename|runherd-work-linux|" + first,
		"tart|clone|--|" + first + "|runherd-vm-ins_1",
	}, calls[:3]); d != "" {
		t.Error(d)
	}
	if n := strings.Count(strings.Join(calls, "\n"), "|create|"); n != 1 {
		t.Errorf("the image was converted %d times", n)
	}
	if last := calls[len(calls)-1]; !strings.Contains(last, "|--nested|") || !strings.Contains(last, "|--disk=DIR/guests/runherd-vm-ins_2/medium.iso:ro|") {
		t.Errorf("started with %s", last)
	}
	if medium, err := os.ReadFile(filepath.Join(b.guestDir("runherd-vm-ins_2"), "medium.iso")); err != nil || !strings.Contains(string(medium), "the program") {
		t.Errorf("the medium has no helper: %v", err)
	}

	// The old conversion goes when there is a new version, or when nobody wants the
	// image any more.
	linux := api.ImageSpec{Name: "linux-arm64", Platform: api.Platform{OS: api.Linux, Arch: api.ARM64}}
	b.Images().Want(api.AgentSettings{Images: []api.ImageSpec{linux}})
	b.images.clean(ctx)
	if !b.exists(first) {
		t.Error("the conversion in use is gone")
	}
	images.path = filepath.Join(t.TempDir(), "second")
	qcow2(t, images.path, "two")
	b.images.clean(ctx)
	if b.exists(first) {
		t.Error("the old conversion is still there")
	}
	if err := b.Start(ctx, guest(t, "ins_3", api.Linux, "linux-arm64")); err != nil {
		t.Fatal(err)
	}
	b.Images().Want(api.AgentSettings{})
	b.images.clean(ctx)
	if left, _ := b.vms(linuxPrefix); len(left) > 0 {
		t.Errorf("left: %q", left)
	}
}

func TestBuild(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	serial := filepath.Join(t.TempDir(), "serial")
	b.console = func(out io.Writer) (string, func(), error) {
		return serial, func() {
			text, err := os.ReadFile(serial)
			if _, err2 := out.Write(text); errors.Join(err, err2) != nil {
				t.Error(err, err2)
			}
		}, nil
	}
	dir := t.TempDir()
	job := vm.Build{
		ID: "bld_7", Platform: api.Platform{OS: api.Linux, Arch: api.ARM64}, Resources: api.Resources{CPU: 2, MemoryMiB: 4096, DiskGiB: 64},
		Disk: filepath.Join(dir, "disk.qcow2"), Seed: filepath.Join(dir, "seed.iso"), Console: filepath.Join(dir, "console"),
	}
	qcow2(t, job.Disk, "as it was before")
	b.tell(t, "guest-prints", "all done\n")
	if err := b.Build(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	b.empty(t)
	if got, _ := os.ReadFile(job.Console); string(got) != "all done\n" {
		t.Errorf("the console has %q", got)
	}
	raw := filepath.Join(dir, "raw")
	convert(t, raw, disk.Raw, job.Disk)
	if got := content(t, raw, 16); got != "changedas before" {
		t.Errorf("the disk begins with %q", got)
	}
	if last := b.calls(t)[3]; !strings.Contains(last, "|--serial-path="+serial+"|--disk="+job.Seed+":ro|--net-softnet|") {
		t.Errorf("started with %s", last)
	}

	// When nobody waits any more, the VM goes and the disk stays as it is.
	b.tell(t, "guest-prints", "")
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- b.Build(ctx, job) }()
	eventually(t, "the VM runs", func() bool {
		pid, err := b.holder("runherd-work-build-bld_7")
		return err == nil && pid != 0
	})
	if err := os.WriteFile(serial, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	b.empty(t)

	job.Platform.Arch = api.X64
	if err := b.Build(context.Background(), job); !errors.Is(err, vm.ErrUnsupported) {
		t.Errorf("got %v", err)
	}
}

func TestDial(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	var dialed string
	b.dial = func(_ context.Context, network, addr string) (net.Conn, error) {
		dialed = network + " " + addr
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	c, err := b.Dial(context.Background(), "ins_1", 2222)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if dialed != "tcp4 192.168.64.5:2222" {
		t.Errorf("dialed %q, want tcp4 192.168.64.5:2222", dialed)
	}
	if calls := b.calls(t); calls[0] != "tart|ip|--|runherd-vm-ins_1" {
		t.Errorf("asked %q", calls)
	}
	for _, okIP := range []string{"192.168.64.5", "10.0.0.5", "172.16.0.5"} {
		if err := os.WriteFile(filepath.Join(b.path("fake"), "ip"), []byte(okIP), 0o600); err != nil {
			t.Fatal(err)
		}
		dialed = ""
		c, err := b.Dial(context.Background(), "ins_1", 2222)
		if err != nil {
			t.Errorf("Dial rejected valid private IP %q: %v", okIP, err)
			continue
		}
		c.Close()
		if dialed != "tcp4 "+okIP+":2222" {
			t.Errorf("dialed %q, want tcp4 %s:2222", dialed, okIP)
		}
	}
	for _, bad := range []string{
		"", "   ", "not-an-ip",
		"0.0.0.0", "0.1.2.3",
		"127.0.0.1",
		"169.254.169.254",
		"100.64.0.1", "100.100.100.200",
		"168.63.129.16",
		"8.8.8.8",
		"224.0.0.1", "240.0.0.1", "255.255.255.255",
		"::1", "::ffff:192.168.64.5",
	} {
		if err := os.WriteFile(filepath.Join(b.path("fake"), "ip"), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		dialed = ""
		if _, err := b.Dial(context.Background(), "ins_1", 2222); err == nil {
			t.Errorf("Dial accepted bad tart ip output %q", bad)
		}
		if dialed != "" {
			t.Errorf("Dial called dialer for bad tart ip output %q: %q", bad, dialed)
		}
	}
}

func TestYield(t *testing.T) {
	ctx := context.Background()
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("lsof is not installed")
	}
	b := fakeMac(t, t.TempDir())
	low := map[int]bool{}
	b.throttle = func(pid int, on bool) error { low[pid] = on; return nil }
	b.image(t, "macos-arm64", "bld_1")
	start := func(id string) int {
		t.Helper()
		if err := b.Start(ctx, guest(t, id, api.MacOS, "macos-arm64")); err != nil {
			t.Fatal(err)
		}
		pid, err := b.holder(guestPrefix + id)
		if err != nil {
			t.Fatal(err)
		}
		return pid
	}
	yield := func(on bool, want map[int]bool) {
		t.Helper()
		if err := b.Yield(ctx, on); err != nil {
			t.Error(err)
		}
		if d := cmp.Diff(want, low); d != "" {
			t.Error(d)
		}
	}
	one := start("ins_1")
	if len(low) > 0 {
		t.Errorf("without a reason: %v", low)
	}
	yield(true, map[int]bool{one: true})
	two := start("ins_2") // while the owner is there
	if !low[two] {
		t.Error("the new VM has the usual priority")
	}
	yield(false, map[int]bool{one: false, two: false})
}

func TestReserveWeightsAndRestart(t *testing.T) {
	ctx := context.Background()
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("lsof is not installed")
	}
	dir := t.TempDir()
	b := fakeMac(t, dir)
	throttled := map[int]bool{}
	niced := map[int]int{}
	b.throttle = func(pid int, on bool) error { throttled[pid] = on; return nil }
	b.setNice = func(pid int, nice int) error { niced[pid] = nice; return nil }
	b.image(t, "macos-arm64", "bld_1")

	legacySpec := guest(t, "legacy", api.MacOS, "macos-arm64")
	legacySpec.Resources.CPU = 4
	legacySpec.Resources.CPUReserveMilli = 0
	if err := b.Start(ctx, legacySpec); err != nil {
		t.Fatal(err)
	}
	legacyPID, err := b.holder(guestPrefix + "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b.reserveFile(guestPrefix + "legacy")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("legacy VM wrote cpu-reserve file: %v", err)
	}
	if len(niced) != 0 || len(throttled) != 0 {
		t.Errorf("legacy VM modified priority on start: throttle=%v nice=%v", throttled, niced)
	}

	reserveSpec := guest(t, "light", api.MacOS, "macos-arm64")
	reserveSpec.Resources.CPU = 4
	reserveSpec.Resources.CPUReserveMilli = 1000 // nice 6
	if err := b.Start(ctx, reserveSpec); err != nil {
		t.Fatal(err)
	}
	lightPID, err := b.holder(guestPrefix + "light")
	if err != nil {
		t.Fatal(err)
	}
	if niced[lightPID] != 6 {
		t.Errorf("reserve VM start nice[%d] = %d, want 6", lightPID, niced[lightPID])
	}
	if len(throttled) != 0 {
		t.Errorf("reserve VM start should not call throttle when not yielding: %v", throttled)
	}

	// Yield(true) throttles both and does not apply nice.
	clear(niced)
	if err := b.Yield(ctx, true); err != nil {
		t.Fatal(err)
	}
	if !throttled[legacyPID] || !throttled[lightPID] {
		t.Errorf("yield(true) throttled = %v, want both true", throttled)
	}
	if len(niced) != 0 {
		t.Errorf("yield(true) should not set nice: %v", niced)
	}

	// Yield(false) clears throttle and restores baseline nice ONLY for reserve VM.
	if err := b.Yield(ctx, false); err != nil {
		t.Fatal(err)
	}
	if throttled[legacyPID] || throttled[lightPID] {
		t.Errorf("yield(false) throttled = %v, want both false", throttled)
	}
	if d := cmp.Diff(map[int]int{lightPID: 6}, niced); d != "" {
		t.Errorf("yield(false) nice mismatch:\n%s", d)
	}

	// Restart agent: Yield(false) restores persisted baseline nice from cpu-reserve.
	b2 := fakeMac(t, dir)
	clear(throttled)
	clear(niced)
	b2.throttle = func(pid int, on bool) error { throttled[pid] = on; return nil }
	b2.setNice = func(pid int, nice int) error { niced[pid] = nice; return nil }
	if err := b2.Yield(ctx, false); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(map[int]int{lightPID: 6}, niced); d != "" {
		t.Errorf("after restart yield(false) nice mismatch:\n%s", d)
	}
}

func TestNewBackendTwice(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vms")
	for i := range 2 {
		b := newBackend(Options{Dir: dir, Log: slog.New(slog.DiscardHandler)})
		if _, err := os.Stat(dir); (err != nil) != (i == 0) {
			t.Errorf("just looking at a Mac has made directories: %v", err)
		}
		if err := b.prepare(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(b.pullHome(), "cache", "x"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(b.home(), "cache", "x")); err != nil {
			t.Errorf("the homes do not share their images: %v", err)
		}
	}
	if json, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(json) > 0 {
		t.Errorf("the agent takes these for its own: %q", json)
	}
}
