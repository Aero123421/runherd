//go:build linux

package qemu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/netiso"
	"github.com/Aero123421/runherd/internal/vm"
)

func testLogger() (*slog.Logger, *strings.Builder) {
	buf := &strings.Builder{}
	return slog.New(slog.NewTextHandler(buf, nil)), buf
}

func testOptions(dir string, subnet string, log *slog.Logger) Options {
	return Options{
		Dir:     dir,
		Images:  &images{},
		Network: config.AgentNetwork{Subnet: subnet},
		Log:     log,
	}
}

func writeFakeProcEntry(t *testing.T, procDir string, pid, uid int, state byte, startTime uint64, fds map[string]string) string {
	t.Helper()
	dir := filepath.Join(procDir, strconv.Itoa(pid))
	must(t, os.MkdirAll(filepath.Join(dir, "fd"), 0o700))
	status := fmt.Sprintf("Name:\tqemu-system-x86\nState:\t%c (sleeping)\nPid:\t%d\nUid:\t%d\t%d\t%d\t%d\n", state, pid, uid, uid, uid, uid)
	must(t, os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o600))
	// Fields after ") ": field 0 is state, field 19 is starttime (22nd overall).
	fields := make([]string, 25)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = string(state)
	fields[19] = strconv.FormatUint(startTime, 10)
	stat := fmt.Sprintf("%d (qemu (v1)) %s\n", pid, strings.Join(fields, " "))
	must(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600))
	for fd, target := range fds {
		must(t, os.Symlink(target, filepath.Join(dir, "fd", fd)))
	}
	return dir
}

func startSleep(t *testing.T) *os.Process {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	must(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd.Process
}

func TestValidateSubnetAndOwnerRange(t *testing.T) {
	for _, tc := range []struct {
		subnet string
		max    int
		wantOK bool
	}{
		{"10.0.0.0/8", (1 << 24) - 3, true},
		{"10.213.0.0/16", (1 << 16) - 3, true},
		{"10.214.0.0/24", 253, true},
		{"172.16.0.0/12", (1 << 20) - 3, true},
		{"192.168.0.0/16", (1 << 16) - 3, true},
		// Supernet overlapping public space (B-H23).
		{"10.0.0.0/7", (1 << 25) - 3, false},
		{"172.16.0.0/11", (1 << 21) - 3, false},
		{"192.168.0.0/15", (1 << 17) - 3, false},
		// Non-RFC1918, too small, unmasked, IPv6, empty.
		{"100.64.0.0/10", (1 << 22) - 3, false},
		{"8.8.8.0/24", 253, false},
		{"10.213.0.0/25", 125, false},
		{"10.213.0.1/24", 253, false},
		{"fd00::/64", 10, false},
		{"", 10, false},
		// Exceeds recovery UID range.
		{"10.0.0.0/8", maxVMNumber + 1, false},
		{"10.214.0.0/24", 0, false},
	} {
		err := validateSubnet(tc.subnet, tc.max)
		if (err == nil) != tc.wantOK {
			t.Errorf("validateSubnet(%q, %d) = %v, wantOK=%t", tc.subnet, tc.max, err, tc.wantOK)
		}
	}

	log, _ := testLogger()
	if _, err := New(testOptions(t.TempDir(), "10.0.0.0/7", log)); err == nil {
		t.Fatal("New accepted 10.0.0.0/7")
	}

	procDir := t.TempDir()
	writeFakeProcEntry(t, procDir, 10, 0, 'S', 100, nil)
	writeFakeProcEntry(t, procDir, 11, userBase-1, 'S', 100, nil)
	writeFakeProcEntry(t, procDir, 12, userBase, 'S', 100, nil)
	writeFakeProcEntry(t, procDir, 13, userBase+1, 'S', 100, nil)
	writeFakeProcEntry(t, procDir, 14, userBase+maxVMNumber, 'S', 100, nil)
	writeFakeProcEntry(t, procDir, 15, userBase+maxVMNumber+1, 'S', 100, nil)
	for _, tc := range []struct {
		pid  int
		want int
	}{
		{10, 0},
		{11, 0},
		{12, 0},
		{13, 1},
		{14, maxVMNumber},
		{15, 0},
	} {
		got, err := ownerFromProc(procDir, tc.pid)
		if err != nil || got != tc.want {
			t.Errorf("ownerFromProc(%d) = (%d, %v), want (%d, nil)", tc.pid, got, err, tc.want)
		}
	}
}

func TestConsoleValidation(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(filepath.Dir(dir), "secret.log")
	must(t, os.WriteFile(secret, []byte("top-secret"), 0o600))
	vmDir := filepath.Join(dir, "vm-1")
	must(t, os.MkdirAll(vmDir, 0o700))
	must(t, os.WriteFile(filepath.Join(vmDir, "console.log"), []byte("guest-line\n"), 0o600))
	b := &Backend{dir: dir}
	for _, bad := range []string{"", ".", "..", "../secret", "/etc/passwd", "a/b", ".hidden"} {
		if got := b.Console(bad); got != "" {
			t.Errorf("Console(%q) = %q, want empty", bad, got)
		}
	}
	if got := b.Console("vm-1"); got != "guest-line" {
		t.Errorf("Console(vm-1) = %q, want guest-line", got)
	}
}

func TestFindFirmware(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.fd")
	subdir := filepath.Join(dir, "subdir.fd")
	must(t, os.Mkdir(subdir, 0o755))
	empty := filepath.Join(dir, "empty.fd")
	must(t, os.WriteFile(empty, nil, 0o644))
	good := filepath.Join(dir, "good.fd")
	must(t, os.WriteFile(good, []byte("UEFI"), 0o644))
	link := filepath.Join(dir, "link.fd")
	must(t, os.Symlink(good, link))

	if _, err := findFirmware([]string{missing}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing firmware: %v", err)
	}
	if _, err := findFirmware([]string{subdir, empty}); err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("invalid firmware candidates: %v", err)
	}
	realGood, err := filepath.EvalSymlinks(good)
	must(t, err)
	got, err := findFirmware([]string{missing, subdir, empty, link})
	if err != nil || got != realGood {
		t.Fatalf("findFirmware = (%q, %v), want (%q, nil)", got, err, realGood)
	}

	// Non-world-readable firmware must be rejected even if readable by root/owner.
	secret := filepath.Join(dir, "secret.fd")
	must(t, os.WriteFile(secret, []byte("UEFI"), 0o600))
	if _, err := findFirmware([]string{secret}); err == nil || !strings.Contains(err.Error(), "not readable by QEMU VM users") {
		t.Fatalf("non-world-readable firmware accepted: %v", err)
	}

	// With traversal check enabled, parent dir without other-execute must be rejected.
	if _, err := findFirmwareWith([]string{good}, true); err == nil || !strings.Contains(err.Error(), "not traversable") {
		t.Fatalf("firmware in non-traversable dir accepted: %v", err)
	}
	pubDir, err := os.MkdirTemp("", "fw-pub-*")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(pubDir) })
	must(t, os.Chmod(pubDir, 0o755))
	pubFW := filepath.Join(pubDir, "fw.fd")
	must(t, os.WriteFile(pubFW, []byte("UEFI"), 0o644))
	realPubFW, err := filepath.EvalSymlinks(pubFW)
	must(t, err)
	if got, err := findFirmwareWith([]string{pubFW}, true); err != nil || got != realPubFW {
		t.Fatalf("findFirmwareWith traversable = (%q, %v), want (%q, nil)", got, err, realPubFW)
	}

	// Symlink in non-traversable dir pointing to traversable target resolves and returns realPath.
	privLink := filepath.Join(dir, "priv-link.fd")
	must(t, os.Symlink(pubFW, privLink))
	if got, err := findFirmwareWith([]string{privLink}, true); err != nil || got != realPubFW {
		t.Fatalf("findFirmwareWith privLink->pubFW = (%q, %v), want (%q, nil)", got, err, realPubFW)
	}

	// Symlink chain through non-traversable intermediate dir resolves to traversable realPath.
	pubLink := filepath.Join(pubDir, "pub-link.fd")
	must(t, os.Symlink(privLink, pubLink))
	if got, err := findFirmwareWith([]string{pubLink}, true); err != nil || got != realPubFW {
		t.Fatalf("findFirmwareWith pubLink->privLink->pubFW = (%q, %v), want (%q, nil)", got, err, realPubFW)
	}

	// Symlink in traversable dir pointing to non-traversable target must be rejected.
	badTargetLink := filepath.Join(pubDir, "bad-target-link.fd")
	must(t, os.Symlink(good, badTargetLink))
	if _, err := findFirmwareWith([]string{badTargetLink}, true); err == nil || !strings.Contains(err.Error(), "not traversable") {
		t.Fatalf("symlink to non-traversable firmware accepted: %v", err)
	}
}

func TestPrioritizeAndOOMScoreVerifyIdentity(t *testing.T) {
	procDir := t.TempDir()
	// Valid VM process 100 (UID userBase+5, starttime 777) with two threads.
	p100 := writeFakeProcEntry(t, procDir, 100, userBase+5, 'S', 777, nil)
	must(t, os.MkdirAll(filepath.Join(p100, "task", "100"), 0o700))
	must(t, os.MkdirAll(filepath.Join(p100, "task", "102"), 0o700))
	must(t, os.WriteFile(filepath.Join(p100, "oom_score_adj"), []byte("0"), 0o600))

	// Spoofed userspace vhost-100 (unprivileged, has VmSize).
	pSpoof := writeFakeProcEntry(t, procDir, 200, 1000, 'S', 111, nil)
	must(t, os.WriteFile(filepath.Join(pSpoof, "comm"), []byte("vhost-100\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(pSpoof, "status"), []byte("Name:\tvhost-100\nPPid:\t1\nUid:\t1000\t1000\t1000\t1000\nVmSize:\t4096 kB\n"), 0o600))

	// Spoofed root userspace vhost-100 (UID 0, PPid 2, still has VmSize).
	pRootSpoof := writeFakeProcEntry(t, procDir, 201, 0, 'S', 112, nil)
	must(t, os.WriteFile(filepath.Join(pRootSpoof, "comm"), []byte("vhost-100\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(pRootSpoof, "status"), []byte("Name:\tvhost-100\nPPid:\t2\nUid:\t0\t0\t0\t0\nVmSize:\t4096 kB\n"), 0o600))

	// Real kernel thread vhost-100 (UID 0, PPid 2, no VmSize).
	pKthread := writeFakeProcEntry(t, procDir, 202, 0, 'S', 113, nil)
	must(t, os.WriteFile(filepath.Join(pKthread, "comm"), []byte("vhost-100\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(pKthread, "status"), []byte("Name:\tvhost-100\nPPid:\t2\nUid:\t0\t0\t0\t0\n"), 0o600))

	// PID reused with wrong starttime or UID.
	pReused := writeFakeProcEntry(t, procDir, 300, userBase+6, 'S', 888, nil)
	must(t, os.MkdirAll(filepath.Join(pReused, "task", "300"), 0o700))
	must(t, os.WriteFile(filepath.Join(pReused, "oom_score_adj"), []byte("0"), 0o600))
	pReusedKthread := writeFakeProcEntry(t, procDir, 301, 0, 'S', 114, nil)
	must(t, os.WriteFile(filepath.Join(pReusedKthread, "comm"), []byte("vhost-300\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(pReusedKthread, "status"), []byte("Name:\tvhost-300\nPPid:\t2\nUid:\t0\t0\t0\t0\n"), 0o600))

	seen := map[int]int{}
	must(t, prioritizeIn(procDir, []procIdent{
		{pid: 100, number: 5, startTime: 777},
		{pid: 300, number: 6, startTime: 999}, // wrong starttime
		{pid: 300, number: 5, startTime: 888}, // wrong VM UID
		{pid: 300, number: 6, startTime: 0},   // missing starttime
	}, func(tid int) error {
		seen[tid]++
		return nil
	}))
	for _, want := range []int{100, 102, 202} {
		if seen[want] == 0 {
			t.Errorf("expected thread %d to be prioritized, seen=%v", want, seen)
		}
	}
	for _, forbid := range []int{200, 201, 300, 301} {
		if seen[forbid] != 0 {
			t.Errorf("thread %d must not be prioritized, seen=%v", forbid, seen)
		}
	}

	// writeOOMScoreAdj refuses mismatched identity and writes when matching.
	if err := writeOOMScoreAdj(procDir, procIdent{pid: 300, number: 6, startTime: 999}, "500"); err == nil {
		t.Fatal("expected writeOOMScoreAdj error on wrong starttime")
	}
	if got, _ := os.ReadFile(filepath.Join(pReused, "oom_score_adj")); string(got) != "0" {
		t.Fatalf("oom_score_adj modified despite wrong starttime: %q", got)
	}
	must(t, writeOOMScoreAdj(procDir, procIdent{pid: 100, number: 5, startTime: 777}, "500"))
	if got, _ := os.ReadFile(filepath.Join(p100, "oom_score_adj")); string(got) != "500" {
		t.Fatalf("oom_score_adj not written for verified process: %q", got)
	}
	if _, err := captureProcIdent(procDir, 100, 9); err == nil {
		t.Fatal("captureProcIdent accepted mismatched VM number")
	}
	if ident, err := captureProcIdent(procDir, 100, 5); err != nil || ident.startTime != 777 {
		t.Fatalf("captureProcIdent = (%+v, %v), want starttime 777", ident, err)
	}
}

func TestRelativeAndSymlinkVMDirNormalized(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real-vms")
	vmDir := filepath.Join(realDir, "vm-rel")
	must(t, os.MkdirAll(vmDir, 0o700))
	must(t, os.WriteFile(filepath.Join(vmDir, "disk.qcow2"), []byte("keep"), 0o600))
	linkDir := filepath.Join(base, "link-vms")
	must(t, os.Symlink(realDir, linkDir))

	p := startSleep(t)
	t.Chdir(base)
	log, _ := testLogger()
	for _, input := range []string{"real-vms", "link-vms"} {
		b, err := newBackend(testOptions(input, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{
				2: {ident: procIdent{pid: p.Pid, number: 2}, proc: p, files: []string{filepath.Join(vmDir, "disk.qcow2")}},
			}, nil
		}, nil)
		must(t, err)
		if b.dir != realDir {
			t.Fatalf("input %q normalized to %q, want %q", input, b.dir, realDir)
		}
		if b.guests["vm-rel"] == nil || b.guests["vm-rel"].qemu != p {
			t.Fatalf("input %q failed to recover vm-rel from absolute /proc fd path: %+v", input, b.guests["vm-rel"])
		}
	}
}

func TestCheckPidfd(t *testing.T) {
	must(t, checkPidfd())
}

func TestObserveProcFSAndPollProcess(t *testing.T) {
	// Real child with pidfd handle.
	p := startSleep(t)
	state, err := pollProcess(p)
	if err != nil || state != processRunning {
		t.Fatalf("running sleep: state=%v err=%v", state, err)
	}

	// Simulate os.ErrNoHandle fallback via /proc.
	procDir := t.TempDir()
	writeFakeProcEntry(t, procDir, 42, userBase+7, 'S', 12345, nil)
	if s, err := observeProcFS(procDir, procIdent{pid: 42, number: 7, startTime: 12345}); err != nil || s != processRunning {
		t.Fatalf("running fake proc: state=%v err=%v", s, err)
	}
	// PID reused with different starttime.
	if s, err := observeProcFS(procDir, procIdent{pid: 42, number: 7, startTime: 99999}); err != nil || s != processGone {
		t.Fatalf("reused starttime: state=%v err=%v", s, err)
	}
	// PID reused with different UID.
	if s, err := observeProcFS(procDir, procIdent{pid: 42, number: 8, startTime: 12345}); err != nil || s != processGone {
		t.Fatalf("reused uid: state=%v err=%v", s, err)
	}
	// Missing PID under existing procDir is gone.
	if s, err := observeProcFS(procDir, procIdent{pid: 99, number: 7, startTime: 12345}); err != nil || s != processGone {
		t.Fatalf("gone pid: state=%v err=%v", s, err)
	}
	// Missing procDir itself is unknown, NOT gone.
	if s, err := observeProcFS(filepath.Join(procDir, "unmounted"), procIdent{pid: 99, number: 7, startTime: 12345}); err == nil || s != processUnknown {
		t.Fatalf("unmounted procDir: state=%v err=%v", s, err)
	}
	// Unreadable status (directory placeholder works even as root) is unknown.
	badDir := filepath.Join(procDir, "43")
	must(t, os.MkdirAll(filepath.Join(badDir, "status"), 0o700))
	must(t, os.WriteFile(filepath.Join(badDir, "stat"), []byte("43 (qemu) S 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 12345\n"), 0o600))
	if s, err := observeProcFS(procDir, procIdent{pid: 43, number: 7, startTime: 12345}); err == nil || s != processUnknown {
		t.Fatalf("unreadable status: state=%v err=%v", s, err)
	}
	// Zombie process is gone.
	writeFakeProcEntry(t, procDir, 44, userBase+7, 'Z', 12345, nil)
	if s, err := observeProcFS(procDir, procIdent{pid: 44, number: 7, startTime: 12345}); err != nil || s != processGone {
		t.Fatalf("zombie pid: state=%v err=%v", s, err)
	}

	// Kill child and verify pollProcess detects exit after waitable state.
	must(t, p.Kill())
	waitFor(t, "child exit via pidfd", 5*time.Second, func() bool {
		s, err := pollProcess(p)
		return err == nil && s == processGone
	})
	_, err = p.Wait()
	must(t, err)
	if s, err := pollProcess(p); err != nil || s != processGone {
		t.Fatalf("waited child: state=%v err=%v", s, err)
	}
}

func TestReapRunsOutsideLockAndStopUnknownRefusesDeletion(t *testing.T) {
	dir := t.TempDir()
	log, _ := testLogger()
	b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, nil)
	must(t, err)

	// Start a live child tracked by reap(). Concurrent List/find/Yield must never block.
	cmd := exec.Command("sleep", "60")
	must(t, cmd.Start())
	g := b.guest("live")
	must(t, os.MkdirAll(g.dir, 0o700))
	must(t, os.WriteFile(g.file("disk.qcow2"), []byte("disk"), 0o600))
	done := make(chan struct{})
	b.mu.Lock()
	g.qemu, g.owned, g.done = cmd.Process, true, done
	b.guests[g.id] = g
	b.mu.Unlock()
	go b.reap(g, cmd.Process, done)

	var wg sync.WaitGroup
	finished := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				_, _ = b.List(context.Background())
				_, _ = b.find("live")
			}
		}()
	}
	go func() {
		wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("List/find deadlocked while owned child was running")
	}
	must(t, b.Destroy(context.Background(), "live"))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reaper goroutine did not complete")
	}

	// Adopted process with unknown observation state must NOT be deleted or treated as gone.
	var calls atomic.Int32
	obsErr := errors.New("poll failed")
	b2, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, func(*os.Process, procIdent) (processState, error) {
		calls.Add(1)
		return processUnknown, obsErr
	})
	must(t, err)
	ga := b2.guest("unknown-proc")
	must(t, os.MkdirAll(ga.dir, 0o700))
	must(t, os.WriteFile(ga.file("disk.qcow2"), []byte("keep"), 0o600))
	must(t, os.WriteFile(ga.file("qmp.sock"), []byte("keep"), 0o600))
	ga.number = 3
	ga.qemu = &os.Process{Pid: 123456}
	b2.guests[ga.id] = ga

	list, err := b2.List(context.Background())
	must(t, err)
	if len(list) != 1 || !list[0].Running {
		t.Fatalf("unknown state must conservatively report running, got %+v", list)
	}
	if _, err := b2.find("unknown-proc"); err == nil {
		t.Fatal("find must fail when process state is unknown")
	}
	if err := b2.Destroy(context.Background(), "unknown-proc"); err == nil || !errors.Is(err, obsErr) {
		t.Fatalf("Destroy should refuse when state is unknown, got %v", err)
	}
	if _, err := os.Stat(ga.file("disk.qcow2")); err != nil {
		t.Fatalf("disk.qcow2 was deleted despite unknown state: %v", err)
	}
	if _, err := os.Stat(ga.file("qmp.sock")); err != nil {
		t.Fatalf("qmp.sock was deleted despite unknown state: %v", err)
	}
	if calls.Load() == 0 {
		t.Fatal("expected observe hook to be called")
	}
}

func TestSurvivorsFromProc(t *testing.T) {
	procDir := t.TempDir()
	vmDir := t.TempDir()
	fakeFind := func(pid int) (*os.Process, error) {
		return &os.Process{Pid: pid}, nil
	}
	// Normal VM with deleted disk suffix.
	writeFakeProcEntry(t, procDir, 100, userBase+5, 'S', 111, map[string]string{
		"3": filepath.Join(vmDir, "vm-a", "disk.qcow2") + " (deleted)",
	})
	// Extra process unexpectedly sharing VM UID 5.
	writeFakeProcEntry(t, procDir, 101, userBase+5, 'S', 222, map[string]string{
		"3": filepath.Join(vmDir, "vm-a", "qemu.log"),
	})
	// Zombie should be ignored.
	writeFakeProcEntry(t, procDir, 102, userBase+6, 'Z', 333, nil)
	// Non-VM process ignored.
	writeFakeProcEntry(t, procDir, 103, 1000, 'S', 444, nil)
	// VM process whose fd directory is unreadable (replace fd dir with a file -> ENOTDIR even as root).
	p104 := writeFakeProcEntry(t, procDir, 104, userBase+7, 'S', 555, nil)
	must(t, os.RemoveAll(filepath.Join(p104, "fd")))
	must(t, os.WriteFile(filepath.Join(p104, "fd"), nil, 0o600))

	found, err := survivorsFrom(procDir, fakeFind)
	must(t, err)
	if len(found) != 2 {
		t.Fatalf("got %d survivors, want 2: %+v", len(found), found)
	}
	s5 := found[5]
	if s5 == nil || !s5.usesDir(filepath.Join(vmDir, "vm-a")) || len(s5.extras) != 1 {
		t.Fatalf("unexpected survivor for VM 5: %+v", s5)
	}
	if got := s5.vmDirID(vmDir); got != "vm-a" {
		t.Fatalf("vmDirID = %q, want vm-a", got)
	}
	s7 := found[7]
	if s7 == nil || !s7.hasUnknownFiles() {
		t.Fatalf("expected fdErr for VM 7: %+v", s7)
	}

	// Unreadable status file fails the entire scan so recovery is never blind.
	bad := filepath.Join(procDir, "200")
	must(t, os.MkdirAll(filepath.Join(bad, "status"), 0o700))
	if _, err := survivorsFrom(procDir, fakeFind); err == nil {
		t.Fatal("expected survivorsFrom to fail on unreadable status")
	}
}

func TestRecoveryConservativeAndSafeOrphanCleanup(t *testing.T) {
	t.Run("scan error aborts New", func(t *testing.T) {
		log, _ := testLogger()
		want := errors.New("proc unavailable")
		_, err := newBackend(testOptions(t.TempDir(), "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return nil, want
		}, nil)
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	})

	t.Run("corrupt and missing vm.json matched by open disk are recovered and not auto-killed", func(t *testing.T) {
		dir := t.TempDir()
		corruptDir := filepath.Join(dir, "corrupt")
		missingDir := filepath.Join(dir, "missing")
		must(t, os.MkdirAll(corruptDir, 0o700))
		must(t, os.MkdirAll(missingDir, 0o700))
		must(t, os.WriteFile(filepath.Join(corruptDir, "vm.json"), []byte("{"), 0o600))
		must(t, os.WriteFile(filepath.Join(corruptDir, "disk.qcow2"), []byte("c"), 0o600))
		must(t, os.WriteFile(filepath.Join(missingDir, "disk.qcow2"), []byte("m"), 0o600))

		cProc := startSleep(t)
		mProc := startSleep(t)
		log, _ := testLogger()
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{
				2: {ident: procIdent{pid: cProc.Pid, number: 2}, proc: cProc, files: []string{filepath.Join(corruptDir, "disk.qcow2")}},
				3: {ident: procIdent{pid: mProc.Pid, number: 3}, proc: mProc, files: []string{filepath.Join(missingDir, "disk.qcow2")}},
			}, nil
		}, nil)
		must(t, err)
		must(t, b.adopt(context.Background()))

		list, err := b.List(context.Background())
		must(t, err)
		running := map[string]bool{}
		for _, s := range list {
			running[s.ID] = s.Running
		}
		if !running["corrupt"] || !running["missing"] {
			t.Fatalf("expected both recovered VMs running after adopt, got %+v", running)
		}
		// Ensure neither was killed by adopt().
		if s, err := pollProcess(cProc); err != nil || s != processRunning {
			t.Fatalf("corrupt VM killed by adopt: state=%v err=%v", s, err)
		}
		if s, err := pollProcess(mProc); err != nil || s != processRunning {
			t.Fatalf("missing VM killed by adopt: state=%v err=%v", s, err)
		}
	})

	t.Run("unverified survivor holds deletion of corrupt and missing vm.json", func(t *testing.T) {
		dir := t.TempDir()
		corruptDir := filepath.Join(dir, "corrupt")
		missingDir := filepath.Join(dir, "missing")
		must(t, os.MkdirAll(corruptDir, 0o700))
		must(t, os.MkdirAll(missingDir, 0o700))
		must(t, os.WriteFile(filepath.Join(corruptDir, "vm.json"), []byte("{"), 0o600))
		must(t, os.WriteFile(filepath.Join(corruptDir, "disk.qcow2"), []byte("keep"), 0o600))
		must(t, os.WriteFile(filepath.Join(corruptDir, "qmp.sock"), []byte("keep"), 0o600))
		must(t, os.WriteFile(filepath.Join(missingDir, "disk.qcow2"), []byte("keep"), 0o600))

		fdErr := errors.New("permission denied")
		scan := func() (map[int]*survivor, error) {
			return map[int]*survivor{
				9: {ident: procIdent{pid: 999999, number: 9}, proc: &os.Process{Pid: 999999}, fdErr: fdErr},
			}, nil
		}
		log, _ := testLogger()
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), scan, nil)
		must(t, err)
		for _, id := range []string{"corrupt", "missing"} {
			if err := b.Destroy(context.Background(), id); err == nil {
				t.Errorf("Destroy(%q) succeeded despite unverified survivor", id)
			}
			if _, err := os.Stat(filepath.Join(dir, id, "disk.qcow2")); err != nil {
				t.Errorf("disk.qcow2 removed for %q: %v", id, err)
			}
		}
		// Once the unverified survivor is gone, genuine orphans clean up safely.
		b.scan = func() (map[int]*survivor, error) { return map[int]*survivor{}, nil }
		for _, id := range []string{"corrupt", "missing"} {
			must(t, b.Destroy(context.Background(), id))
			if _, err := os.Stat(filepath.Join(dir, id)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("orphan %q not removed: %v", id, err)
			}
		}
	})

	t.Run("unreadable vm.json holds deletion even with no survivors", func(t *testing.T) {
		dir := t.TempDir()
		vmDir := filepath.Join(dir, "ioerr")
		// Directory named vm.json causes ReadFile to fail with EISDIR even as root.
		must(t, os.MkdirAll(filepath.Join(vmDir, "vm.json"), 0o700))
		must(t, os.WriteFile(filepath.Join(vmDir, "disk.qcow2"), []byte("keep"), 0o600))
		must(t, os.WriteFile(filepath.Join(vmDir, "qmp.sock"), []byte("keep"), 0o600))
		log, _ := testLogger()
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{}, nil
		}, nil)
		must(t, err)
		list, err := b.List(context.Background())
		must(t, err)
		if len(list) != 1 || !list[0].Running {
			t.Fatalf("expected ioerr VM conservatively marked running, got %+v", list)
		}
		if err := b.Destroy(context.Background(), "ioerr"); err == nil {
			t.Fatal("Destroy should fail when vm.json is unreadable")
		}
		if _, err := os.Stat(filepath.Join(vmDir, "disk.qcow2")); err != nil {
			t.Fatalf("disk.qcow2 was removed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(vmDir, "qmp.sock")); err != nil {
			t.Fatalf("qmp.sock was removed: %v", err)
		}
	})

	t.Run("valid vm.json with conflicting survivor dir does not steal process", func(t *testing.T) {
		dir := t.TempDir()
		vmA := filepath.Join(dir, "vm-a")
		vmB := filepath.Join(dir, "vm-b")
		must(t, os.MkdirAll(vmA, 0o700))
		must(t, os.MkdirAll(vmB, 0o700))
		rec, err := json.Marshal(record{Number: 4, Address: "10.213.0.5/32"})
		must(t, err)
		must(t, os.WriteFile(filepath.Join(vmA, "vm.json"), rec, 0o600))
		must(t, os.WriteFile(filepath.Join(vmB, "disk.qcow2"), []byte("b"), 0o600))

		p := startSleep(t)
		log, _ := testLogger()
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{
				4: {ident: procIdent{pid: p.Pid, number: 4}, proc: p, files: []string{filepath.Join(vmB, "disk.qcow2")}},
			}, nil
		}, nil)
		must(t, err)
		if b.guests["vm-a"].qemu != nil || !b.guests["vm-a"].unverified || b.guests["vm-a"].number != 0 {
			t.Fatalf("vm-a should not steal vm-b process or number: %+v", b.guests["vm-a"])
		}
		if b.guests["vm-b"].qemu != p || !b.guests["vm-b"].unrecoverable {
			t.Fatalf("vm-b should claim its own survivor: %+v", b.guests["vm-b"])
		}
	})

	t.Run("genuine orphan corrupt and empty dirs clean up safely", func(t *testing.T) {
		dir := t.TempDir()
		must(t, os.MkdirAll(filepath.Join(dir, "damaged"), 0o700))
		must(t, os.WriteFile(filepath.Join(dir, "damaged", "vm.json"), []byte("{"), 0o600))
		must(t, os.MkdirAll(filepath.Join(dir, "empty"), 0o700))
		log, buf := testLogger()
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{}, nil
		}, nil)
		must(t, err)
		list, err := b.List(context.Background())
		must(t, err)
		if len(list) != 1 || list[0].ID != "damaged" || list[0].Running {
			t.Fatalf("unexpected list: %+v", list)
		}
		if !strings.Contains(buf.String(), "cannot read what is known about a VM") {
			t.Fatalf("expected warning log, got %s", buf.String())
		}
		must(t, b.Destroy(context.Background(), "damaged"))
		must(t, b.Destroy(context.Background(), "empty"))
		entries, err := os.ReadDir(dir)
		must(t, err)
		if len(entries) != 0 {
			t.Fatalf("leftover entries: %v", entries)
		}
	})

	t.Run("atomic vm.json write in add", func(t *testing.T) {
		dir := t.TempDir()
		log, _ := testLogger()
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{}, nil
		}, nil)
		must(t, err)
		g, err := b.add("atomic-vm", api.Resources{}, api.GPURequest{})
		must(t, err)
		data, err := os.ReadFile(g.file("vm.json"))
		must(t, err)
		var r record
		must(t, json.Unmarshal(data, &r))
		if r.Number != g.number || r.Address == "" {
			t.Fatalf("unexpected vm.json record: %+v", r)
		}
		st, err := os.Stat(g.file("vm.json"))
		must(t, err)
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("vm.json mode = %o, want 0600", st.Mode().Perm())
		}
		entries, err := os.ReadDir(g.dir)
		must(t, err)
		if len(entries) != 1 || entries[0].Name() != "vm.json" {
			t.Fatalf("unexpected files in vm dir: %v", entries)
		}
	})
}

func TestInvalidVMNumberTreatedAsCorrupt(t *testing.T) {
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "neg"), 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "neg", "vm.json"), []byte(`{"number":-1}`), 0o600))
	must(t, os.MkdirAll(filepath.Join(dir, "huge"), 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "huge", "vm.json"), []byte(fmt.Sprintf(`{"number":%d}`, maxVMNumber+1)), 0o600))
	log, buf := testLogger()
	b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, nil)
	must(t, err)
	for _, id := range []string{"neg", "huge"} {
		if b.guests[id] == nil || b.guests[id].number != 0 {
			t.Fatalf("expected invalid VM %q to have number 0, got %+v", id, b.guests[id])
		}
	}
	if !strings.Contains(buf.String(), "invalid VM number") {
		t.Fatalf("expected invalid VM number log, got %s", buf.String())
	}
}

func TestDestroyStopsNewlyMatchedSurvivorAndExtras(t *testing.T) {
	dir := t.TempDir()
	vmDir := filepath.Join(dir, "orphan")
	must(t, os.MkdirAll(vmDir, 0o700))
	must(t, os.WriteFile(filepath.Join(vmDir, "disk.qcow2"), []byte("keep"), 0o600))
	must(t, os.WriteFile(filepath.Join(vmDir, "qmp.sock"), []byte("keep"), 0o600))

	p := startSleep(t)
	extra := startSleep(t)
	pAdopted, err := os.FindProcess(p.Pid)
	must(t, err)
	extraAdopted, err := os.FindProcess(extra.Pid)
	must(t, err)
	log, _ := testLogger()

	// Start with no matched guest; Destroy's safety scan discovers p + extra using vmDir.
	b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, nil)
	must(t, err)

	// Fail scan first -> files must stay intact.
	b.scan = func() (map[int]*survivor, error) { return nil, errors.New("proc io error") }
	if err := b.Destroy(context.Background(), "orphan"); err == nil {
		t.Fatal("Destroy should fail when safety scan fails")
	}
	if _, err := os.Stat(filepath.Join(vmDir, "disk.qcow2")); err != nil {
		t.Fatalf("disk.qcow2 deleted when scan failed: %v", err)
	}

	// Now scan finds pAdopted + extraAdopted holding vmDir/disk.qcow2 -> Destroy must stop both before deleting.
	b.scan = func() (map[int]*survivor, error) {
		return map[int]*survivor{
			6: {
				ident: procIdent{pid: pAdopted.Pid, number: 6},
				proc:  pAdopted,
				files: []string{filepath.Join(vmDir, "disk.qcow2")},
				extras: []*survivor{
					{ident: procIdent{pid: extraAdopted.Pid, number: 6}, proc: extraAdopted},
				},
			},
		}, nil
	}
	// b.net.Close(6) may fail without netns privileges; verify both processes stopped and handles released.
	_ = b.Destroy(context.Background(), "orphan")
	if b.guests["orphan"] != nil && (b.guests["orphan"].qemu != nil || len(b.guests["orphan"].extras) != 0) {
		t.Fatalf("orphan guest still holds live process references: %+v", b.guests["orphan"])
	}
	if s, err := pollProcess(p); err != nil || s != processGone {
		t.Fatalf("primary process still alive after Destroy: state=%v err=%v", s, err)
	}
	if s, err := pollProcess(extra); err != nil || s != processGone {
		t.Fatalf("extra process still alive after Destroy: state=%v err=%v", s, err)
	}
}

func TestConflictingStaleVMJSONDoesNotCloseLiveVMTAP(t *testing.T) {
	recordClose := func(b *Backend) *[]int {
		var mu sync.Mutex
		var closed []int
		b.closeNet = func(number int) error {
			mu.Lock()
			closed = append(closed, number)
			mu.Unlock()
			return nil
		}
		return &closed
	}

	t.Run("stale vm-a before unrecoverable vm-b leaves vm-b network intact", func(t *testing.T) {
		dir := t.TempDir()
		vmA := filepath.Join(dir, "vm-a")
		vmB := filepath.Join(dir, "vm-b")
		must(t, os.MkdirAll(vmA, 0o700))
		must(t, os.MkdirAll(vmB, 0o700))
		rec, err := json.Marshal(record{Number: 4, Address: "10.213.0.5/32"})
		must(t, err)
		must(t, os.WriteFile(filepath.Join(vmA, "vm.json"), rec, 0o600))
		must(t, os.WriteFile(filepath.Join(vmA, "disk.qcow2"), []byte("stale"), 0o600))
		must(t, os.WriteFile(filepath.Join(vmB, "disk.qcow2"), []byte("live"), 0o600))

		p := startSleep(t)
		pAdopted, err := os.FindProcess(p.Pid)
		must(t, err)
		log, _ := testLogger()
		scan := func() (map[int]*survivor, error) {
			proc, err := os.FindProcess(p.Pid)
			if err != nil {
				return nil, err
			}
			return map[int]*survivor{
				4: {ident: procIdent{pid: p.Pid, number: 4}, proc: proc, files: []string{filepath.Join(vmB, "disk.qcow2")}},
			}, nil
		}
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{
				4: {ident: procIdent{pid: pAdopted.Pid, number: 4}, proc: pAdopted, files: []string{filepath.Join(vmB, "disk.qcow2")}},
			}, nil
		}, nil)
		must(t, err)
		b.scan = scan
		closed := recordClose(b)

		ga := b.guests["vm-a"]
		gb := b.guests["vm-b"]
		if ga == nil || ga.number != 0 || ga.qemu != nil || !ga.unverified {
			t.Fatalf("expected vm-a unverified with number 0, got %+v", ga)
		}
		if gb == nil || gb.number != 4 || gb.qemu != pAdopted || !gb.unrecoverable {
			t.Fatalf("expected vm-b to own number 4 and survivor, got %+v", gb)
		}

		// Destroy(vm-a) must not close number 4 or disturb vm-b.
		must(t, b.Destroy(context.Background(), "vm-a"))
		if len(*closed) != 0 {
			t.Fatalf("Destroy(vm-a) closed network numbers %v, want none", *closed)
		}
		if _, err := os.Stat(vmA); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("vm-a directory still exists: %v", err)
		}
		if s, err := pollProcess(p); err != nil || s != processRunning {
			t.Fatalf("vm-b process should still be running: state=%v err=%v", s, err)
		}
		if b.guests["vm-b"].number != 4 {
			t.Fatalf("vm-b number changed to %d", b.guests["vm-b"].number)
		}

		// Destroy(vm-b) must stop vm-b and release network number 4 without leaking it.
		must(t, b.Destroy(context.Background(), "vm-b"))
		if len(*closed) != 1 || (*closed)[0] != 4 {
			t.Fatalf("Destroy(vm-b) closed %v, want [4]", *closed)
		}
		if s, err := pollProcess(p); err != nil || s != processGone {
			t.Fatalf("vm-b process still alive after Destroy: state=%v err=%v", s, err)
		}
	})

	t.Run("live a-vm before stale b-vm leaves a-vm network intact", func(t *testing.T) {
		dir := t.TempDir()
		liveDir := filepath.Join(dir, "a-vm")
		staleDir := filepath.Join(dir, "b-vm")
		must(t, os.MkdirAll(liveDir, 0o700))
		must(t, os.MkdirAll(staleDir, 0o700))
		rec, err := json.Marshal(record{Number: 4, Address: "10.213.0.5/32"})
		must(t, err)
		must(t, os.WriteFile(filepath.Join(liveDir, "vm.json"), rec, 0o600))
		must(t, os.WriteFile(filepath.Join(staleDir, "vm.json"), rec, 0o600))
		must(t, os.WriteFile(filepath.Join(liveDir, "disk.qcow2"), []byte("live"), 0o600))

		p := startSleep(t)
		pAdopted, err := os.FindProcess(p.Pid)
		must(t, err)
		log, _ := testLogger()
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{
				4: {ident: procIdent{pid: pAdopted.Pid, number: 4}, proc: pAdopted, files: []string{filepath.Join(liveDir, "disk.qcow2")}},
			}, nil
		}, nil)
		must(t, err)
		b.scan = func() (map[int]*survivor, error) {
			proc, err := os.FindProcess(p.Pid)
			if err != nil {
				return nil, err
			}
			return map[int]*survivor{
				4: {ident: procIdent{pid: p.Pid, number: 4}, proc: proc, files: []string{filepath.Join(liveDir, "disk.qcow2")}},
			}, nil
		}
		closed := recordClose(b)

		ga := b.guests["a-vm"]
		gb := b.guests["b-vm"]
		if ga == nil || ga.number != 4 || ga.qemu != pAdopted {
			t.Fatalf("expected a-vm to own number 4 and survivor, got %+v", ga)
		}
		if gb == nil || gb.number != 0 || gb.qemu != nil || !gb.unverified {
			t.Fatalf("expected b-vm unverified with number 0, got %+v", gb)
		}

		must(t, b.Destroy(context.Background(), "b-vm"))
		if len(*closed) != 0 {
			t.Fatalf("Destroy(b-vm) closed network numbers %v, want none", *closed)
		}
		if s, err := pollProcess(p); err != nil || s != processRunning {
			t.Fatalf("a-vm process should still be running: state=%v err=%v", s, err)
		}

		must(t, b.Destroy(context.Background(), "a-vm"))
		if len(*closed) != 1 || (*closed)[0] != 4 {
			t.Fatalf("Destroy(a-vm) closed %v, want [4]", *closed)
		}
	})

	t.Run("stale vm-a with unverified survivor holds deletion and never closes number", func(t *testing.T) {
		dir := t.TempDir()
		vmA := filepath.Join(dir, "vm-a")
		vmB := filepath.Join(dir, "vm-b")
		must(t, os.MkdirAll(vmA, 0o700))
		must(t, os.MkdirAll(vmB, 0o700))
		rec, err := json.Marshal(record{Number: 4, Address: "10.213.0.5/32"})
		must(t, err)
		must(t, os.WriteFile(filepath.Join(vmA, "vm.json"), rec, 0o600))
		must(t, os.WriteFile(filepath.Join(vmA, "disk.qcow2"), []byte("keep"), 0o600))
		must(t, os.WriteFile(filepath.Join(vmB, "disk.qcow2"), []byte("live"), 0o600))

		p := startSleep(t)
		pAdopted, err := os.FindProcess(p.Pid)
		must(t, err)
		log, _ := testLogger()
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{
				4: {
					ident: procIdent{pid: pAdopted.Pid, number: 4},
					proc:  pAdopted,
					files: []string{filepath.Join(vmB, "disk.qcow2")},
					fdErr: errors.New("permission denied"),
				},
			}, nil
		}, nil)
		must(t, err)
		b.scan = func() (map[int]*survivor, error) {
			proc, err := os.FindProcess(p.Pid)
			if err != nil {
				return nil, err
			}
			return map[int]*survivor{
				4: {
					ident: procIdent{pid: p.Pid, number: 4},
					proc:  proc,
					files: []string{filepath.Join(vmB, "disk.qcow2")},
					fdErr: errors.New("permission denied"),
				},
			}, nil
		}
		closed := recordClose(b)

		if b.guests["vm-a"].number != 0 || !b.guests["vm-a"].unverified {
			t.Fatalf("expected vm-a unverified with number 0, got %+v", b.guests["vm-a"])
		}
		if err := b.Destroy(context.Background(), "vm-a"); err == nil {
			t.Fatal("Destroy(vm-a) should refuse deletion while survivor fd inspection fails")
		}
		if len(*closed) != 0 {
			t.Fatalf("Destroy(vm-a) closed network numbers %v, want none", *closed)
		}
		if _, err := os.Stat(filepath.Join(vmA, "disk.qcow2")); err != nil {
			t.Fatalf("vm-a disk.qcow2 removed: %v", err)
		}
		if s, err := pollProcess(p); err != nil || s != processRunning {
			t.Fatalf("vm-b process should still be running: state=%v err=%v", s, err)
		}
		must(t, b.Destroy(context.Background(), "vm-b"))
	})

	t.Run("readable vm.json after read error does not steal allocated number or leak orphan number", func(t *testing.T) {
		dir := t.TempDir()
		vmA := filepath.Join(dir, "vm-a")
		vmD := filepath.Join(dir, "vm-d")
		must(t, os.MkdirAll(filepath.Join(vmA, "vm.json"), 0o700))
		must(t, os.MkdirAll(filepath.Join(vmD, "vm.json"), 0o700))
		log, _ := testLogger()
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{}, nil
		}, nil)
		must(t, err)
		closed := recordClose(b)

		// vm-c legitimately holds number 4 while vm-a/vm.json was unreadable.
		gc := b.guest("vm-c")
		gc.number = 4
		b.guests[gc.id] = gc

		// vm-a/vm.json becomes readable with stale number 4 -> must not claim or close 4.
		must(t, os.Remove(filepath.Join(vmA, "vm.json")))
		rec4, err := json.Marshal(record{Number: 4, Address: "10.213.0.5/32"})
		must(t, err)
		must(t, os.WriteFile(filepath.Join(vmA, "vm.json"), rec4, 0o600))
		must(t, b.Destroy(context.Background(), "vm-a"))
		if len(*closed) != 0 {
			t.Fatalf("Destroy(vm-a) closed %v, want none", *closed)
		}
		if b.guests["vm-c"].number != 4 {
			t.Fatalf("vm-c number changed to %d", b.guests["vm-c"].number)
		}

		// vm-d/vm.json becomes readable with unowned number 5 -> must close 5 so it is not leaked.
		must(t, os.Remove(filepath.Join(vmD, "vm.json")))
		rec5, err := json.Marshal(record{Number: 5, Address: "10.213.0.6/32"})
		must(t, err)
		must(t, os.WriteFile(filepath.Join(vmD, "vm.json"), rec5, 0o600))
		must(t, b.Destroy(context.Background(), "vm-d"))
		if len(*closed) != 1 || (*closed)[0] != 5 {
			t.Fatalf("Destroy(vm-d) closed %v, want [5]", *closed)
		}
	})

	t.Run("matchByDir restores network lease for in-range number and marks out-of-range lost", func(t *testing.T) {
		origRestore := restoreNetwork
		var restored []int
		restoreNetwork = func(n *netiso.Network, number int) {
			restored = append(restored, number)
			n.Restore(number)
		}
		t.Cleanup(func() { restoreNetwork = origRestore })

		dir := t.TempDir()
		corruptDir := filepath.Join(dir, "corrupt")
		zeroDir := filepath.Join(dir, "zero")
		emptyObjDir := filepath.Join(dir, "empty-obj")
		oorDir := filepath.Join(dir, "oor-run")
		oorStoppedDir := filepath.Join(dir, "oor-stop")
		for _, d := range []string{corruptDir, zeroDir, emptyObjDir, oorDir, oorStoppedDir} {
			must(t, os.MkdirAll(d, 0o700))
		}
		must(t, os.WriteFile(filepath.Join(corruptDir, "vm.json"), []byte("{"), 0o600))
		must(t, os.WriteFile(filepath.Join(zeroDir, "vm.json"), []byte(`{"number":0}`), 0o600))
		must(t, os.WriteFile(filepath.Join(emptyObjDir, "vm.json"), []byte(`{}`), 0o600))
		must(t, os.WriteFile(filepath.Join(oorDir, "vm.json"), []byte("{"), 0o600))
		must(t, os.WriteFile(filepath.Join(oorStoppedDir, "vm.json"), []byte(`{"number":301,"address":"10.213.1.46/32"}`), 0o600))

		p2, p3, p4, p300 := startSleep(t), startSleep(t), startSleep(t), startSleep(t)
		log, _ := testLogger()
		b, err := newBackend(testOptions(dir, "10.214.0.0/24", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{
				2:   {ident: procIdent{pid: p2.Pid, number: 2}, proc: p2, files: []string{filepath.Join(corruptDir, "disk.qcow2")}},
				3:   {ident: procIdent{pid: p3.Pid, number: 3}, proc: p3, files: []string{filepath.Join(zeroDir, "disk.qcow2")}},
				4:   {ident: procIdent{pid: p4.Pid, number: 4}, proc: p4, files: []string{filepath.Join(emptyObjDir, "disk.qcow2")}},
				300: {ident: procIdent{pid: p300.Pid, number: 300}, proc: p300, files: []string{filepath.Join(oorDir, "disk.qcow2")}},
			}, nil
		}, nil)
		must(t, err)
		for _, id := range []string{"corrupt", "zero", "empty-obj"} {
			if b.guests[id] == nil || b.guests[id].qemu == nil || b.guests[id].lost {
				t.Fatalf("expected %s recovered and not lost, got %+v", id, b.guests[id])
			}
		}
		if b.guests["oor-run"] == nil || !b.guests["oor-run"].lost {
			t.Fatalf("expected oor-run marked lost, got %+v", b.guests["oor-run"])
		}
		if b.guests["oor-stop"] == nil || b.guests["oor-stop"].number != 0 || !b.guests["oor-stop"].lost {
			t.Fatalf("expected oor-stop number cleared and marked lost, got %+v", b.guests["oor-stop"])
		}
		wantRestored := map[int]bool{2: true, 3: true, 4: true}
		gotRestored := map[int]bool{}
		for _, n := range restored {
			gotRestored[n] = true
		}
		if len(gotRestored) != len(wantRestored) || !gotRestored[2] || !gotRestored[3] || !gotRestored[4] || gotRestored[300] {
			t.Fatalf("restored numbers = %v, want {2,3,4} without 300", restored)
		}
		closed := recordClose(b)
		must(t, b.Destroy(context.Background(), "oor-stop"))
		if len(*closed) != 0 {
			t.Fatalf("Destroy(oor-stop) closed out-of-range numbers %v", *closed)
		}
	})

	t.Run("concurrent Destroy and confirmNoSurvivor synchronize g.number", func(t *testing.T) {
		dir := t.TempDir()
		vmDir := filepath.Join(dir, "race-vm")
		must(t, os.MkdirAll(vmDir, 0o700))
		must(t, os.WriteFile(filepath.Join(vmDir, "disk.qcow2"), []byte("keep"), 0o600))

		p := startSleep(t)
		log, _ := testLogger()
		b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
			return map[int]*survivor{}, nil
		}, nil)
		must(t, err)
		g := b.guest("race-vm")
		g.unverified = true
		b.guests[g.id] = g
		closed := recordClose(b)

		var calls atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		b.scan = func() (map[int]*survivor, error) {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
				proc, err := os.FindProcess(p.Pid)
				if err != nil {
					return nil, err
				}
				return map[int]*survivor{
					8: {ident: procIdent{pid: p.Pid, number: 8}, proc: proc, files: []string{filepath.Join(vmDir, "disk.qcow2")}},
				}, nil
			}
			return map[int]*survivor{}, nil
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = b.Destroy(context.Background(), "race-vm")
		}()
		<-entered
		go func() {
			defer wg.Done()
			_ = b.Destroy(context.Background(), "race-vm")
		}()
		time.Sleep(10 * time.Millisecond)
		close(release)
		wg.Wait()

		var saw8 bool
		for _, n := range *closed {
			if n == 8 {
				saw8 = true
			}
		}
		if !saw8 {
			t.Fatalf("expected network number 8 to be closed, got %v", *closed)
		}
		if s, err := pollProcess(p); err != nil || s != processGone {
			t.Fatalf("race-vm process still alive: state=%v err=%v", s, err)
		}
	})
}

func TestReserveNiceAndPrioritizeTargetsIn(t *testing.T) {
	procDir := t.TempDir()
	// VM 100 (legacy, nice=0)
	p100 := writeFakeProcEntry(t, procDir, 100, userBase+5, 'S', 777, nil)
	must(t, os.MkdirAll(filepath.Join(p100, "task", "100"), 0o700))
	must(t, os.MkdirAll(filepath.Join(p100, "task", "101"), 0o700))
	// VM 200 (cpu=4, reserve=1000 -> nice=6) + matching vhost kernel thread 202.
	p200 := writeFakeProcEntry(t, procDir, 200, userBase+6, 'S', 888, nil)
	must(t, os.MkdirAll(filepath.Join(p200, "task", "200"), 0o700))
	must(t, os.MkdirAll(filepath.Join(p200, "task", "201"), 0o700))
	k202 := writeFakeProcEntry(t, procDir, 202, 0, 'S', 113, nil)
	must(t, os.WriteFile(filepath.Join(k202, "comm"), []byte("vhost-200\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(k202, "status"), []byte("Name:\tvhost-200\nPPid:\t2\nUid:\t0\t0\t0\t0\n"), 0o600))
	// Spoofed userspace thread claiming vhost-200.
	s203 := writeFakeProcEntry(t, procDir, 203, 1000, 'S', 114, nil)
	must(t, os.WriteFile(filepath.Join(s203, "comm"), []byte("vhost-200\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(s203, "status"), []byte("Name:\tvhost-200\nPPid:\t1\nUid:\t1000\t1000\t1000\t1000\nVmSize:\t4096 kB\n"), 0o600))

	got := map[int]int{}
	must(t, prioritizeTargetsIn(procDir, []priorityTarget{
		{ident: procIdent{pid: 100, number: 5, startTime: 777}, nice: vm.ReserveNice(4, 0)},
		{ident: procIdent{pid: 200, number: 6, startTime: 888}, nice: vm.ReserveNice(4, 1000)},
		{ident: procIdent{pid: 200, number: 6, startTime: 999}, nice: 12}, // wrong starttime
	}, func(tid, nice int) error {
		got[tid] = nice
		return nil
	}))
	for _, want := range []struct {
		tid, nice int
	}{
		{100, 0}, {101, 0},
		{200, 6}, {201, 6}, {202, 6},
	} {
		if n, ok := got[want.tid]; !ok || n != want.nice {
			t.Errorf("tid %d got nice=%d (ok=%v), want %d", want.tid, n, ok, want.nice)
		}
	}
	if _, spoofed := got[203]; spoofed {
		t.Errorf("spoofed thread 203 must not be prioritized: %v", got)
	}
}

func TestReservePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	log, _ := testLogger()
	b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, nil)
	must(t, err)

	gLegacy, err := b.add("legacy", api.Resources{CPU: 4, CPUReserveMilli: 0}, api.GPURequest{})
	must(t, err)
	gFull, err := b.add("full", api.Resources{CPU: 4, CPUReserveMilli: 4000}, api.GPURequest{})
	must(t, err)
	gLight, err := b.add("light", api.Resources{CPU: 4, CPUReserveMilli: 1000}, api.GPURequest{})
	must(t, err)

	legacyData, err := os.ReadFile(gLegacy.file("vm.json"))
	must(t, err)
	if strings.Contains(string(legacyData), "cpu_reserve_milli") {
		t.Errorf("legacy vm.json unexpectedly contains cpu_reserve_milli: %s", legacyData)
	}
	for _, g := range []*guest{gFull, gLight} {
		data, err := os.ReadFile(g.file("vm.json"))
		must(t, err)
		if !strings.Contains(string(data), "cpu_reserve_milli") {
			t.Errorf("%s vm.json missing cpu_reserve_milli: %s", g.id, data)
		}
	}

	b2, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, nil)
	must(t, err)
	for id, want := range map[string]struct{ cpu, milli, nice int }{
		"legacy": {0, 0, 0},
		"full":   {4, 4000, 0},
		"light":  {4, 1000, 6},
	} {
		g := b2.guests[id]
		if g == nil || g.cpu != want.cpu || g.cpuReserveMilli != want.milli {
			t.Fatalf("after restart %s = %+v, want cpu=%d milli=%d", id, g, want.cpu, want.milli)
		}
		if got := vm.ReserveNice(g.cpu, g.cpuReserveMilli); got != want.nice {
			t.Errorf("after restart %s ReserveNice = %d, want %d", id, got, want.nice)
		}
	}
}

func TestDuplicateVMJSONWithUnreadableFDsDoesNotClaimSurvivor(t *testing.T) {
	dir := t.TempDir()
	vmA := filepath.Join(dir, "vm-a")
	vmB := filepath.Join(dir, "vm-b")
	must(t, os.MkdirAll(vmA, 0o700))
	must(t, os.MkdirAll(vmB, 0o700))
	rec, err := json.Marshal(record{Number: 5, Address: "10.213.0.6/32"})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(vmA, "vm.json"), rec, 0o600))
	must(t, os.WriteFile(filepath.Join(vmB, "vm.json"), rec, 0o600))
	must(t, os.WriteFile(filepath.Join(vmA, "disk.qcow2"), []byte("keep-a"), 0o600))
	must(t, os.WriteFile(filepath.Join(vmB, "disk.qcow2"), []byte("keep-b"), 0o600))

	p := startSleep(t)
	pAdopted, err := os.FindProcess(p.Pid)
	must(t, err)
	fdErr := errors.New("permission denied")
	log, _ := testLogger()
	b, err := newBackend(testOptions(dir, "10.213.0.0/16", log), func() (map[int]*survivor, error) {
		return map[int]*survivor{
			5: {
				ident: procIdent{pid: pAdopted.Pid, number: 5},
				proc:  pAdopted,
				fdErr: fdErr,
			},
		}, nil
	}, nil)
	must(t, err)
	b.scan = func() (map[int]*survivor, error) {
		proc, err := os.FindProcess(p.Pid)
		if err != nil {
			return nil, err
		}
		return map[int]*survivor{
			5: {
				ident: procIdent{pid: p.Pid, number: 5},
				proc:  proc,
				fdErr: fdErr,
			},
		}, nil
	}
	var closed []int
	b.closeNet = func(num int) error {
		closed = append(closed, num)
		return nil
	}

	for _, id := range []string{"vm-a", "vm-b"} {
		g := b.guests[id]
		if g == nil || g.number != 0 || !g.unverified || g.qemu != nil {
			t.Fatalf("%s should be unverified with number 0 and nil qemu, got %+v", id, g)
		}
		if err := b.Destroy(context.Background(), id); err == nil {
			t.Fatalf("Destroy(%s) should fail while survivor open files are unreadable", id)
		}
	}
	if len(closed) != 0 {
		t.Fatalf("closed network numbers %v, want none", closed)
	}
	if s, err := pollProcess(p); err != nil || s != processRunning {
		t.Fatalf("survivor process should still be running: state=%v err=%v", s, err)
	}
}
