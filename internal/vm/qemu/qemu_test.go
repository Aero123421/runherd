//go:build linux

package qemu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/netiso/netisotest"
	"github.com/Aero123421/runherd/internal/vm"
)

// bootSector is a guest system: it writes its own sector to the next one, prints a
// line, and then turns the VM off or stays.
func bootSector(turnOff bool) []byte {
	const message = "hello from the guest\r\n\x00"
	code := []byte{
		0x31, 0xc0, 0x8e, 0xd8, 0x8e, 0xc0, // xor ax, ax; mov ds, ax; mov es, ax
		0xb8, 0x01, 0x03, 0xb9, 0x02, 0x00, 0xb6, 0x00, // mov ax, 0x0301; mov cx, 2; mov dh, 0
		0xbb, 0x00, 0x7c, 0xcd, 0x13, // mov bx, 0x7c00; int 0x13 (write)
		0xbe, 0x40, 0x7c, 0xba, 0xf8, 0x03, // mov si, message; mov dx, 0x3f8
		0xac, 0x84, 0xc0, 0x74, 0x03, 0xee, 0xeb, 0xf8, // next: lodsb; test al, al; jz end; out dx, al; jmp next
	}
	if turnOff {
		code = append(code, 0xba, 0x04, 0x06, 0xb8, 0x00, 0x20, 0xef) // mov dx, 0x604; mov ax, 0x2000; out dx, ax
	}
	code = append(code, 0xf4, 0xeb, 0xfd) // stay: hlt; jmp stay
	sector := make([]byte, 512)
	copy(sector, code)
	copy(sector[0x40:], message)
	sector[510], sector[511] = 0x55, 0xaa
	return sector
}

// image makes a QCOW2 file with a boot sector.
func image(t *testing.T, sector []byte) string {
	if runtime.GOARCH != "amd64" {
		t.Skip("the guest in this test is a program for x86-64")
	}
	raw := filepath.Join(t.TempDir(), "raw")
	must(t, os.WriteFile(raw, sector, 0o600))
	must(t, os.Truncate(raw, 1<<20))
	must(t, disk.Convert(t.Context(), raw+".qcow2", disk.QCOW2, raw))
	return raw + ".qcow2"
}

type images struct {
	path string
	used atomic.Int32
}

func (i *images) Want(api.AgentSettings)   {}
func (i *images) States() []api.ImageState { return nil }
func (i *images) File(name string) (string, func(), error) {
	if name != "linux" {
		return "", nil, errors.New("this machine does not have the image " + name)
	}
	i.used.Add(1)
	return i.path, func() { i.used.Add(-1) }, nil
}

// lab has a backend whose VMs run without KVM.
type lab struct {
	t *testing.T
	*Backend
	options Options
	images  *images
	log     *strings.Builder
}

func newLab(t *testing.T) *lab {
	if why := netisotest.Root(); why != "" && os.Getenv("RUNHERD_TEST_VM") == "" {
		t.Skip(why)
	}
	l := &lab{t: t, images: &images{}, log: &strings.Builder{}}
	l.options = Options{
		Dir: filepath.Join(t.TempDir(), "vm"), Images: l.images,
		Network: config.AgentNetwork{Subnet: "10.213.0.0/16"}, Log: slog.New(slog.NewTextHandler(l.log, nil)),
	}
	l.restart()
	t.Cleanup(func() {
		vms, err := l.List(context.Background())
		must(t, err)
		for _, v := range vms {
			if err := l.Destroy(context.Background(), v.ID); err != nil {
				t.Error(err)
			}
		}
		if t.Failed() {
			t.Log(l.log)
		}
	})
	return l
}

// restart is a new process of the agent.
func (l *lab) restart() {
	b, err := New(l.options)
	must(l.t, err)
	b.emulate = true
	must(l.t, b.adopt(l.t.Context()))
	l.Backend = b
}

// useKVM makes VMs fast where that is possible.
func (l *lab) useKVM() {
	_, err := kvm()
	l.emulate = err != nil || checkVhost() != nil
}

func (l *lab) spec(id string) vm.Spec {
	helper := filepath.Join(l.t.TempDir(), "helper")
	must(l.t, os.WriteFile(helper, []byte("the helper"), 0o755))
	return vm.Spec{
		ID: id, Platform: api.HostPlatform(), Resources: api.Resources{CPU: 2, MemoryMiB: 256, DiskGiB: 10}, Image: "linux",
		Bootstrap: api.Bootstrap{Version: 1, Instance: id, Token: "secret"}, GuestBinary: helper,
	}
}

func (l *lab) states() string {
	l.t.Helper()
	list, err := l.List(l.t.Context())
	must(l.t, err)
	var out []string
	for _, s := range list {
		out = append(out, fmt.Sprintf("%s:%t", s.ID, s.Running))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// waitFor waits until f holds.
func waitFor(t *testing.T, what string, patience time.Duration, f func() bool) {
	t.Helper()
	for start := time.Now(); !f(); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > patience {
			t.Fatalf("waited %s for %s", patience, what)
		}
	}
}

func contains(file, text string) func() bool {
	return func() bool {
		b, _ := os.ReadFile(file)
		return strings.Contains(string(b), text)
	}
}

// nothingLeft checks that a VM is gone without a trace.
func (l *lab) nothingLeft(id string, number int) {
	l.t.Helper()
	if _, err := os.Stat(filepath.Join(l.dir, id)); !errors.Is(err, os.ErrNotExist) {
		l.t.Errorf("the directory of %s: %v", id, err)
	}
	if l.net.InUse(number) {
		l.t.Errorf("the network interface of %s is still there", id)
	}
	if left, err := survivors(); err != nil || left[number] != nil {
		l.t.Errorf("QEMU still runs for %s: %v, %v", id, left, err)
	}
}

func TestLifecycle(t *testing.T) {
	l := newLab(t)
	l.images.path = image(t, bootSector(false))
	ctx := t.Context()
	listener, address, err := l.Listen(ctx, 7470)
	must(t, err)
	defer listener.Close()
	if address != "http://10.213.0.1:7470" {
		t.Error(address)
	}
	start := time.Now()
	must(t, l.Start(ctx, l.spec("a")))
	t.Logf("the first VM has started after %s", time.Since(start))
	start = time.Now()
	must(t, l.Start(ctx, l.spec("b")))
	t.Logf("the second VM has started after %s", time.Since(start))
	if err := l.Start(ctx, l.spec("a")); err == nil {
		t.Error("there are two VMs with the same name")
	}
	if got := l.states(); got != "a:true b:true" {
		t.Error(got)
	}
	waitFor(t, "the guest", 20*time.Second, contains(filepath.Join(l.dir, "a", "console.log"), "hello from the guest"))
	if !contains(filepath.Join(l.dir, "a", "medium.iso"), `"gateway":"10.213.0.1"`)() {
		t.Error("the guest does not get to know its network")
	}
	a, b := l.guests["a"], l.guests["b"]
	isolated(t, a, b)

	// Disks can be added, also by the next process of the agent.
	file := filepath.Join(t.TempDir(), "disk")
	must(t, os.WriteFile(file, make([]byte, 1<<20), 0o600))
	attach := func(i int) error {
		return l.Attach(ctx, "a", vm.Disk{Serial: fmt.Sprintf("serial%d", i), Path: file})
	}
	must(t, attach(0))
	must(t, attach(0))
	l.restart()
	if got := l.states(); got != "a:true b:true" {
		t.Errorf("after a restart of the agent: %s", got)
	}
	for i := range ports {
		must(t, attach(i))
	}
	if err := attach(ports); !errors.Is(err, vm.ErrUnsupported) {
		t.Errorf("one disk too many: %v", err)
	}
	if err := l.Attach(ctx, "a", vm.Disk{Serial: "x", Path: file + "x"}); !errors.Is(err, os.ErrNotExist) {
		t.Error(err)
	}

	// A VM can end without us.
	must(t, l.guests["b"].qemu.Kill())
	waitFor(t, "the end of QEMU", 5*time.Second, func() bool { return l.states() == "a:true b:false" })
	if err := l.Attach(ctx, "b", vm.Disk{Serial: "x", Path: file}); err == nil {
		t.Error("a VM that is off got a disk")
	}
	if _, err := l.Dial(ctx, "b", 22); err == nil {
		t.Error("a VM that is off can be reached")
	}

	// It counts what their disks take from this machine, not how large the files are.
	must(t, os.Truncate(filepath.Join(l.dir, "b", "disk.qcow2"), 1<<40))
	list, err := l.List(ctx)
	must(t, err)
	for _, s := range list {
		if s.Written == 0 || s.Written > 1<<20 {
			t.Errorf("%s has written %d bytes already", s.ID, s.Written)
		}
	}
	for _, id := range []string{"a", "b", "b", "c"} {
		must(t, l.Destroy(ctx, id))
	}
	l.nothingLeft("a", a.number)
	l.nothingLeft("b", b.number)
	if got := l.states(); got != "" {
		t.Error(got)
	}
}

// isolated looks at what a QEMU process could do if its guest took it over.
func isolated(t *testing.T, g, other *guest) {
	t.Helper()
	proc := fmt.Sprintf("/proc/%d/", g.qemu.Pid)
	status, err := os.ReadFile(proc + "status")
	must(t, err)
	user := userBase + g.number
	ids := fmt.Sprintf(":\t%d\t%d\t%d\t%d\n", user, user, user, user)
	for _, want := range []string{"Uid" + ids, "Gid" + ids, "\nGroups:\t \n", "CapPrm:\t0000000000000000\n", "CapEff:\t0000000000000000\n", "NoNewPrivs:\t1\n", "Seccomp:\t2\n"} {
		if !strings.Contains(string(status), want) {
			t.Errorf("%q is missing in\n%s", want, status)
		}
	}
	if g.number == other.number {
		t.Error("both VMs have the same user")
	}
	if environment, err := os.ReadFile(proc + "environ"); err != nil || len(environment) > 0 {
		t.Errorf("the environment is %q, %v", environment, err)
	}
	if score, err := os.ReadFile(proc + "oom_score_adj"); err != nil || string(score) != "500\n" {
		t.Errorf("when memory runs out, others end before it: %q, %v", score, err)
	}
	if session, err := unix.Getsid(g.qemu.Pid); err != nil || session != g.qemu.Pid {
		t.Errorf("session %d, %v", session, err)
	}
	mine, _ := os.Readlink("/proc/self/ns/net")
	if its, err := os.Readlink(proc + "ns/net"); err != nil || its == mine {
		t.Errorf("it is in the network of the machine: %s, %v", its, err)
	}
	descriptors, err := os.ReadDir(proc + "fd")
	must(t, err)
	count := map[string]int{}
	for _, d := range descriptors {
		target, _ := os.Readlink(proc + "fd/" + d.Name())
		name, _, _ := strings.Cut(filepath.Base(target), ":")
		count[name]++
	}
	delete(count, "anon_inode") // events, timers and the like
	for name, most := range map[string]int{"null": 1, "qemu.log": 2, "socket": 2, "tun": 2, "console.log": 2, "disk.qcow2": 2, "raw.qcow2": 2, "medium.iso": 2} {
		if count[name] < 1 || count[name] > most {
			t.Errorf("%d descriptors for %s", count[name], name)
		}
		delete(count, name)
	}
	if len(count) > 0 {
		t.Errorf("it has inherited %v", count)
	}
}

func TestFailedStarts(t *testing.T) {
	l := newLab(t)
	good := image(t, bootSector(false))
	ctx := t.Context()
	overlay := filepath.Join(t.TempDir(), "overlay")
	must(t, disk.CreateOverlay(overlay, good, 1<<20))
	for name, c := range map[string]struct {
		change func(*vm.Spec)
		want   string
	}{
		"unknown image":           {func(s *vm.Spec) { s.Image = "other" }, "image other"},
		"image that is not whole": {func(*vm.Spec) { l.images.path = overlay }, "not a complete QCOW2 image"},
		"no helper":               {func(s *vm.Spec) { s.GuestBinary += "x" }, "no such file"},
		"QEMU refuses":            {func(s *vm.Spec) { s.Resources.CPU = 5000 }, "5000"},
		"invalid name":            {func(s *vm.Spec) { s.ID = "../a" }, "name"},
	} {
		l.images.path = good
		s := l.spec("a")
		c.change(&s)
		if err := l.Start(ctx, s); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		if n := l.images.used.Load(); n != 0 {
			t.Errorf("%s: %d users of the image", name, n)
		}
		l.nothingLeft("a", l.last)
		if got := l.states(); got != "" {
			t.Errorf("%s: %s", name, got)
		}
	}
	l.images.path = good
	must(t, l.Start(ctx, l.spec("a")))
	if n := l.images.used.Load(); n != 1 {
		t.Errorf("%d users of the image", n)
	}
	must(t, l.Destroy(ctx, "a"))
	if n := l.images.used.Load(); n != 0 {
		t.Errorf("%d users of the image", n)
	}
}

// TestLeftovers has directories of VMs that were not started or not destroyed to
// the end.
func TestLeftovers(t *testing.T) {
	l := newLab(t)
	l.images.path = image(t, bootSector(false))
	leave := func(id, name, text string) {
		must(t, os.MkdirAll(filepath.Join(l.dir, id), 0o700))
		if name != "" {
			must(t, os.WriteFile(filepath.Join(l.dir, id, name), []byte(text), 0o600))
		}
	}
	must(t, l.Start(t.Context(), l.spec("runs")))
	number := l.guests["runs"].number
	leave("empty", "", "")
	leave("damaged", "vm.json", "{")
	leave("prepared", "vm.json", fmt.Sprintf(`{"number": %d}`, number+1))
	must(t, os.WriteFile(filepath.Join(l.dir, "runs.json"), []byte("{}"), 0o600)) // the agent's
	l.restart()
	if got := l.states(); got != "damaged:false prepared:false runs:true" {
		t.Error(got)
	}
	for i, id := range []string{"runs", "prepared", "damaged", "empty"} {
		must(t, l.Destroy(t.Context(), id))
		l.nothingLeft(id, number+i)
	}
	if left, err := os.ReadDir(l.dir); err != nil || len(left) != 1 {
		t.Errorf("%v, %v", left, err)
	}
	if !strings.Contains(l.log.String(), "cannot read what is known about a VM") {
		t.Error(l.log)
	}

	// Without its directory, a VM is nobody's. It is not touched, only reported.
	must(t, l.Start(t.Context(), l.spec("lost")))
	lost := l.guests["lost"]
	elsewhere := filepath.Join(t.TempDir(), "lost")
	must(t, os.Rename(lost.dir, elsewhere))
	l.restart()
	if got := l.states(); got != "" || !strings.Contains(l.log.String(), "does not belong to vm_dir") {
		t.Error(got, l.log)
	}
	must(t, os.Rename(elsewhere, lost.dir))

	// A VM keeps its address, so it cannot follow to another network.
	l.options.Network.Subnet = "10.214.0.0/24"
	doctor, err := New(l.options)
	must(t, err)
	time.Sleep(50 * time.Millisecond)
	if list, err := doctor.List(t.Context()); err != nil || len(list) != 1 || !list[0].Running {
		t.Errorf("just looking at the machine has ended a VM: %v, %v", list, err)
	}
	l.restart()
	waitFor(t, "the end of a VM without a network", 5*time.Second, func() bool { return l.states() == "lost:false" })
}

func TestYield(t *testing.T) {
	l := newLab(t)
	l.images.path = image(t, bootSector(false))
	ctx := t.Context()
	must(t, l.Start(ctx, l.spec("a")))
	check := func(id string, want uint32) {
		t.Helper()
		pid := l.guests[id].qemu.Pid
		threads, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
		must(t, err)
		if len(threads) < 3 {
			t.Errorf("%d threads", len(threads))
		}
		for _, thread := range threads {
			var tid int
			fmt.Sscan(thread.Name(), &tid)
			a, err := unix.SchedGetAttr(tid, 0)
			if errors.Is(err, unix.ESRCH) {
				continue
			}
			must(t, err)
			io, _, _ := unix.Syscall(unix.SYS_IOPRIO_GET, 1, uintptr(tid), 0)
			if a.Policy != want || (io>>13 == 3) != (want == unix.SCHED_IDLE) {
				t.Errorf("a thread of %s has policy %d and I/O priority %#x", id, a.Policy, io)
			}
		}
	}
	check("a", unix.SCHED_NORMAL)
	must(t, l.Yield(ctx, true))
	must(t, l.Start(ctx, l.spec("b")))
	check("a", unix.SCHED_IDLE)
	check("b", unix.SCHED_IDLE)
	must(t, l.Yield(ctx, false))
	check("a", unix.SCHED_NORMAL)
	check("b", unix.SCHED_NORMAL)
	must(t, l.Yield(ctx, true))
	_, err := New(l.options) // as `runherd doctor` does
	must(t, err)
	check("a", unix.SCHED_IDLE)
	l.restart()
	check("a", unix.SCHED_NORMAL)
}

func TestBuild(t *testing.T) {
	l := newLab(t)
	seed, console := filepath.Join(t.TempDir(), "seed"), filepath.Join(t.TempDir(), "console")
	must(t, os.WriteFile(seed, make([]byte, 4096), 0o600))
	sector := bootSector(true)
	b := vm.Build{ID: "build-1.0", Resources: api.Resources{CPU: 1, MemoryMiB: 128}, Disk: image(t, sector), Seed: seed, Console: console}
	must(t, l.Build(t.Context(), b))
	if !contains(console, "hello from the guest")() {
		t.Error("the console is empty")
	}
	raw := filepath.Join(t.TempDir(), "raw")
	must(t, disk.Convert(t.Context(), raw, disk.Raw, b.Disk))
	f, err := os.Open(raw)
	must(t, err)
	defer f.Close()
	written := make([]byte, 512)
	_, err = f.ReadAt(written, 512)
	must(t, err)
	if string(written) != string(sector) {
		t.Errorf("the guest has written %x", written)
	}
	l.nothingLeft(b.ID, l.last)

	// A guest that never ends is ended.
	b.Disk = image(t, bootSector(false))
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	if err := l.Build(ctx, b); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	l.nothingLeft(b.ID, l.last)
	if got := l.states(); got != "" {
		t.Error(got)
	}

	// Somebody else ends it, politely.
	b.Console += "2"
	ended := make(chan error)
	go func() { ended <- l.Build(t.Context(), b) }()
	waitFor(t, "the guest", 20*time.Second, contains(b.Console, "hello from the guest"))
	l.mu.Lock()
	err = l.guests[b.ID].qemu.Signal(unix.SIGTERM)
	l.mu.Unlock()
	must(t, err)
	if err := <-ended; err == nil || !strings.Contains(err.Error(), "terminating on signal 15") {
		t.Errorf("a VM that was stopped has built an image: %v", err)
	}

	overlay := filepath.Join(t.TempDir(), "overlay")
	must(t, disk.CreateOverlay(overlay, b.Disk, 1<<20))
	b.Disk = overlay
	if err := l.Build(t.Context(), b); err == nil || !strings.Contains(err.Error(), "not a complete QCOW2 image") {
		t.Error(err)
	}
}

func TestProbe(t *testing.T) {
	l := newLab(t)
	facts, err := l.Probe(t.Context())
	must(t, err)
	want := api.BackendFacts{Name: "qemu", Guests: []api.Platform{api.HostPlatform()}, AttachDisk: true}
	if got, _ := json.Marshal(facts); string(got) != mustJSON(want) {
		t.Errorf("%s", got)
	}
	l.emulate = false
	if _, err := os.Stat("/dev/kvm"); err == nil {
		t.Skip("this machine can run VMs")
	}
	if _, err := l.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "/dev/kvm is missing") || !strings.Contains(err.Error(), "modprobe vhost_net") {
		t.Error(err)
	}
	t.Setenv("PATH", "")
	if _, err := l.Probe(t.Context()); err == nil || !strings.Contains(err.Error(), "QEMU is missing") {
		t.Error(err)
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
