//go:build unix

package tart

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm"
)

// B-H9: lockHolder/List/processes/stop/remove must surface observation errors
// instead of treating unknown lock or pgrep states as stopped.
func TestLockHolderAndListErrors(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())
	name := guestPrefix + "ins_err"
	if err := os.MkdirAll(b.vmDir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	// Missing config.json is not an error and reports not running.
	if pid, err := b.holder(name); err != nil || pid != 0 {
		t.Fatalf("missing config.json: pid=%d err=%v, want 0, nil", pid, err)
	}
	// Self-referencing symlink fails open with ELOOP even as root.
	cfg := filepath.Join(b.vmDir(name), "config.json")
	if err := os.Symlink(cfg, cfg); err != nil {
		t.Fatal(err)
	}
	if pid, err := b.holder(name); err == nil || pid != 0 {
		t.Fatalf("ELOOP config.json: pid=%d err=%v, want 0, error", pid, err)
	}
	if list, err := b.List(ctx); err == nil || list != nil {
		t.Fatalf("List on unreadable config.json: list=%v err=%v, want nil, error", list, err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if err := b.remove(shortCtx, name); err == nil {
		t.Fatal("remove succeeded despite unreadable config.json")
	}
	if _, err := os.Lstat(b.vmDir(name)); err != nil {
		t.Fatalf("VM directory was deleted despite observation error: %v", err)
	}
	// Remove the broken symlink so fakeMac's cleanup can remove the test VM dir.
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestProcessesAndStopRejectPgrepError(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())
	bin := t.TempDir()
	fakePgrep := filepath.Join(bin, "pgrep")
	if err := os.WriteFile(fakePgrep, []byte("#!/bin/sh\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
	name := guestPrefix + "ins_pgrep"
	if err := newVM(b.vmDir(name), []byte(`{"os":"darwin"}`), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.processes(ctx, name); err == nil {
		t.Fatal("processes ignored pgrep exit code 2")
	}
	shortCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if err := b.remove(shortCtx, name); err == nil {
		t.Fatal("remove succeeded despite pgrep failure")
	}
	if !b.exists(name) {
		t.Fatal("VM directory was deleted despite pgrep failure")
	}
}

// B-M70: temporary probe/keychain failures must not GC finished images or OCI sources.
func TestCleanSkipsOnProbeFailure(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())
	b.image(t, "macos-arm64", "bld_1")
	if err := b.writeSources([]string{base}); err != nil {
		t.Fatal(err)
	}
	want(b) // empty want, as the server sends when Probe temporarily fails
	b.checking.Lock()
	b.checked, b.problem = time.Now(), errKeychain
	b.checking.Unlock()

	b.images.clean(ctx)
	if !b.exists("runherd-macos-macos-arm64,bld_1") {
		t.Fatal("finished macOS image was deleted while keychain probe failed")
	}
	if got := b.sources(); !slices.Equal(got, []string{base}) {
		t.Fatalf("OCI sources were modified while keychain probe failed: %v", got)
	}

	// Once the probe succeeds again, genuinely unwanted images are removed.
	b.checking.Lock()
	b.checked, b.problem = time.Time{}, nil
	b.checking.Unlock()
	b.images.clean(ctx)
	if b.exists("runherd-macos-macos-arm64,bld_1") {
		t.Fatal("unwanted macOS image remained after healthy probe")
	}
}

// B-M71: macOS 2-VM slot reservation is atomic across concurrent Starts and image builds.
func TestMacOSSlotReservationAtomic(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())
	b.image(t, "macos-arm64", "bld_1")

	const n = 4
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			errs <- b.Start(ctx, guest(t, id, api.MacOS, "macos-arm64"))
		}(guestID(i))
	}
	wg.Wait()
	close(errs)

	var okCount, limitCount int
	for err := range errs {
		if err == nil {
			okCount++
		} else if errors.Is(err, errMacOSLimit) {
			limitCount++
		} else {
			t.Errorf("unexpected error: %v", err)
		}
	}
	if okCount != maxMacOS || limitCount != n-maxMacOS {
		t.Fatalf("started=%d limit=%d, want %d and %d", okCount, limitCount, maxMacOS, n-maxMacOS)
	}

	// Clean up and verify reservation blocks tryAcquireMacOSBuild while Start is pre-clone.
	for i := range n {
		_ = b.Destroy(ctx, guestID(i))
	}
	r1, err := b.acquireMacOSSlot(guestPrefix + "ins_a")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := b.acquireMacOSSlot(guestPrefix + "ins_b")
	if err != nil {
		r1()
		t.Fatal(err)
	}
	if ok, err := b.tryAcquireMacOSBuild(); err != nil || ok {
		t.Fatalf("builder acquired slot during two in-flight starts: ok=%v err=%v", ok, err)
	}
	r2()
	ok, err := b.tryAcquireMacOSBuild()
	if err != nil || !ok {
		t.Fatalf("builder failed to acquire freed slot: ok=%v err=%v", ok, err)
	}
	// With one guest reservation + active builder, a second guest must be rejected.
	if _, err := b.acquireMacOSSlot(guestPrefix + "ins_c"); !errors.Is(err, errMacOSLimit) {
		t.Fatalf("second guest allowed while builder holds slot: %v", err)
	}
	b.releaseMacOSBuild()
	r1()
}

func guestID(i int) string {
	return "ins_" + string(rune('a'+i))
}

// B-M72: Clean stops and removes leftover runherd-work-* VMs without touching job VMs or images.
func TestCleanReclaimsWorkVMs(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())
	b.image(t, "macos-arm64", "bld_1")
	if err := b.Start(ctx, guest(t, "ins_live", api.MacOS, "macos-arm64")); err != nil {
		t.Fatal(err)
	}
	// Stopped work VM (vmDir + guestDir) and running work VM.
	stoppedWork := workPrefix + "build-stopped"
	if err := errors.Join(
		newVM(b.vmDir(stoppedWork), []byte(`{"os":"linux"}`), nil),
		os.Mkdir(b.guestDir(stoppedWork), 0o700),
	); err != nil {
		t.Fatal(err)
	}
	runningWork := workPrefix + "macos"
	if err := newVM(b.vmDir(runningWork), []byte(`{"os":"darwin"}`), nil); err != nil {
		t.Fatal(err)
	}
	cmd := b.command(ctx, b.home(), "run", "--no-graphics", "--", runningWork)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	eventually(t, "running work VM holds lock", func() bool {
		pid, err := b.holder(runningWork)
		return err == nil && pid != 0
	})

	ran, err := b.Clean(ctx)
	if err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if ran != 1 {
		t.Fatalf("Clean ran=%d, want 1", ran)
	}
	if left, _ := b.vms(workPrefix); len(left) != 0 {
		t.Fatalf("work VMs left: %v", left)
	}
	if left, _ := names(b.path("guests"), workPrefix); len(left) != 0 {
		t.Fatalf("work guest dirs left: %v", left)
	}
	if !b.exists(guestPrefix + "ins_live") {
		t.Fatal("Clean removed a running job VM")
	}
	if !b.exists("runherd-macos-macos-arm64,bld_1") {
		t.Fatal("Clean removed a finished macOS image")
	}
}

// B-M27: ImageBuild.CA is mounted read-only as ca.pem and passed to provisioning scripts.
func TestPreparePassesCA(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	prepare(t, b)
	spec := wanted("macos-arm64", "bld_ca", base, "echo user")
	spec.Build.CA = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	want(b, spec)
	reaches(t, b, "macos-arm64", "ready", "")

	calls := strings.Join(b.calls(t), "\n")
	if !strings.Contains(calls, "--dir=runherd-build:DIR/guests/runherd-work-macos/build:ro") {
		t.Fatalf("build VM did not mount CA dir:\n%s", calls)
	}
	if !strings.Contains(calls, "RUNHERD_CA_FILE=/Volumes/My Shared Files/runherd-build/ca.pem") {
		t.Fatalf("setup script did not receive RUNHERD_CA_FILE:\n%s", calls)
	}
	if !strings.Contains(calls, "NODE_EXTRA_CA_CERTS=/etc/ssl/runherd.pem") {
		t.Fatalf("user provision script did not receive NODE_EXTRA_CA_CERTS:\n%s", calls)
	}
}

// S-M17: strict validation of IDs, image names, sources, and path containment.
func TestValidationAndContainment(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())

	for _, badID := range []string{"", "../evil", "-flag", ":colon", "a/b", "a,b", "a b", ".hidden", strings.Repeat("a", 129)} {
		s := guest(t, badID, api.MacOS, "macos-arm64")
		if err := b.Start(ctx, s); err == nil {
			t.Errorf("Start accepted bad ID %q", badID)
		}
		if err := b.Destroy(ctx, badID); err == nil {
			t.Errorf("Destroy accepted bad ID %q", badID)
		}
		if _, err := b.Dial(ctx, badID, 22); err == nil {
			t.Errorf("Dial accepted bad ID %q", badID)
		}
	}
	for _, badImg := range []string{"", "../evil", "-flag", "a/b", "a,b", "a b", ".hidden"} {
		s := guest(t, "ins_ok", api.MacOS, badImg)
		if err := b.Start(ctx, s); err == nil {
			t.Errorf("Start accepted bad image %q", badImg)
		}
	}
	for _, badSrc := range []string{"", "-flag", "--option", ":latest", "a/../b", "https://example.com/x", "foo bar", "foo\nbar", "a/", "a:", "a@", "a::b", "a@@b"} {
		if err := validateSource(badSrc); err == nil {
			t.Errorf("validateSource accepted %q", badSrc)
		}
		if err := b.images.fetch(ctx, "bld_1", badSrc); err == nil {
			t.Errorf("fetch accepted %q", badSrc)
		}
	}
	for _, okSrc := range []string{"ghcr.io/cirruslabs/macos-tahoe-base:latest", "localhost:5000/a", "example.com/other@sha256:abc", "example.com/xcode"} {
		if err := validateSource(okSrc); err != nil {
			t.Errorf("validateSource rejected valid %q: %v", okSrc, err)
		}
	}
	if _, err := b.Dial(ctx, "ins_ok", 0); err == nil {
		t.Error("Dial accepted port 0")
	}
	if err := b.remove(ctx, guestPrefix+"../escape"); err == nil {
		t.Error("remove accepted traversal name")
	}
	baseDir := t.TempDir()
	for _, bad := range []string{baseDir, filepath.Join(baseDir, ".."), filepath.Join(baseDir, "a", "b")} {
		if err := withinDir(baseDir, bad); err == nil {
			t.Errorf("withinDir accepted %q under %q", bad, baseDir)
		}
	}
	if err := withinDir(baseDir, filepath.Join(baseDir, "child")); err != nil {
		t.Errorf("withinDir rejected direct child: %v", err)
	}
}

// Non-RFC1918 inbound blocks cover own LAN, CGNAT, and explicit blocks while
// sparing prefixes that overlap Allow or contain AllowProxy.
func TestPolicyInboundNonRFC1918(t *testing.T) {
	p := newPolicy(7470, api.Reach{Block: prefixes("130.92.0.0/16", "0.0.0.0/0")}, prefixes("17.0.0.1/24"))
	for _, want := range []string{
		"in proto tcp 100.64.0.0/10", "in proto udp 100.64.0.0/10",
		"in proto tcp 17.0.0.0/24", "in proto udp 17.0.0.0/24",
		"in proto tcp 130.92.0.0/16", "in proto udp 130.92.0.0/16",
	} {
		if !slices.Contains(p.Block, want) {
			t.Errorf("missing %q in %v", want, p.Block)
		}
	}
	if slices.Contains(p.Block, "in proto tcp 0.0.0.0/0") {
		t.Errorf("must not block inbound from 0.0.0.0/0: %v", p.Block)
	}

	ap := netip.MustParseAddrPort("17.0.0.20:3128")
	p2 := newPolicy(7470, api.Reach{Allow: prefixes("130.92.7.0/24"), Block: prefixes("130.92.0.0/16"), AllowProxy: &ap}, prefixes("17.0.0.1/24"))
	for _, unwant := range []string{
		"in proto tcp 17.0.0.0/24", "in proto udp 17.0.0.0/24",
		"in proto tcp 130.92.0.0/16", "in proto udp 130.92.0.0/16",
	} {
		if slices.Contains(p2.Block, unwant) {
			t.Errorf("unexpected %q in %v", unwant, p2.Block)
		}
	}
}

func TestDestroyBuild(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())

	// Invalid and overlong IDs (exceeding 128 chars with "build-" prefix) are rejected.
	for _, badID := range []string{"", "../evil", "-flag", "a/b", "a,b", strings.Repeat("a", 123)} {
		if err := b.DestroyBuild(ctx, badID); err == nil {
			t.Errorf("DestroyBuild accepted bad ID %q", badID)
		}
		if err := b.Build(ctx, vm.Build{ID: badID, Platform: api.Platform{OS: api.Linux, Arch: api.ARM64}}); err == nil {
			t.Errorf("Build accepted bad ID %q", badID)
		}
	}

	// Create a guest VM with the same ID and unrelated work VMs that must remain untouched.
	id := "bld_1"
	guestName := guestPrefix + id
	otherWork := workPrefix + "build-bld_2"
	macosWork := workPrefix + "macos"
	buildName := workPrefix + "build-" + id
	for _, n := range []string{guestName, otherWork, macosWork, buildName} {
		if err := errors.Join(newVM(b.vmDir(n), []byte(`{"os":"linux"}`), nil), os.Mkdir(b.guestDir(n), 0o700)); err != nil {
			t.Fatal(err)
		}
	}

	// Start the build VM so DestroyBuild must stop it before removal.
	cmd := b.command(ctx, b.home(), "run", "--no-graphics", "--", buildName)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	eventually(t, "running build VM holds lock", func() bool {
		pid, err := b.holder(buildName)
		return err == nil && pid != 0
	})

	if err := b.DestroyBuild(ctx, id); err != nil {
		t.Fatalf("DestroyBuild: %v", err)
	}
	if _, err := os.Lstat(b.vmDir(buildName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("build VM dir still exists: %v", err)
	}
	if _, err := os.Lstat(b.guestDir(buildName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("build guest dir still exists: %v", err)
	}
	for _, keep := range []string{guestName, otherWork, macosWork} {
		if !b.exists(keep) {
			t.Errorf("DestroyBuild removed unrelated VM %s", keep)
		}
	}

	// Idempotent when already removed.
	if err := b.DestroyBuild(ctx, id); err != nil {
		t.Fatalf("second DestroyBuild failed: %v", err)
	}

	// Observation failure (ELOOP on config.json) fails without deleting the VM directory.
	errID := "bld_err"
	errName := workPrefix + "build-" + errID
	if err := os.MkdirAll(b.vmDir(errName), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(b.vmDir(errName), "config.json")
	if err := os.Symlink(cfg, cfg); err != nil {
		t.Fatal(err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if err := b.DestroyBuild(shortCtx, errID); err == nil {
		t.Fatal("DestroyBuild succeeded despite unreadable config.json")
	}
	if _, err := os.Lstat(b.vmDir(errName)); err != nil {
		t.Fatalf("build VM dir was deleted despite observation error: %v", err)
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestMacOSUsedLockedStartingWithoutConfig(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	nameA := guestPrefix + "ins_a"
	nameB := guestPrefix + "ins_b"

	// VM dir created before config.json exists must still count while in macOSStarting.
	if err := os.MkdirAll(b.vmDir(nameA), 0o700); err != nil {
		t.Fatal(err)
	}
	releaseA, err := b.acquireMacOSSlot(nameA)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseA()

	b.slotMu.Lock()
	used, err := b.macOSUsedLocked("")
	usedExcl, errExcl := b.macOSUsedLocked(nameA)
	b.slotMu.Unlock()
	if err != nil || errExcl != nil {
		t.Fatalf("macOSUsedLocked errors: %v, %v", err, errExcl)
	}
	if used != 1 || usedExcl != 0 {
		t.Fatalf("without config.json: used=%d excluded=%d, want 1 and 0", used, usedExcl)
	}

	// Second reservation fills maxMacOS even though nameA has no config.json yet.
	releaseB, err := b.acquireMacOSSlot(nameB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.acquireMacOSSlot(guestPrefix + "ins_c"); !errors.Is(err, errMacOSLimit) {
		t.Fatalf("3rd macOS guest allowed while dir existed without config.json: %v", err)
	}
	if ok, err := b.tryAcquireMacOSBuild(); err != nil || ok {
		t.Fatalf("builder acquired slot while 2 starting guests reserved slots: ok=%v err=%v", ok, err)
	}
	releaseB()

	// Once config.json exists while still in macOSStarting, it must not be double-counted.
	for _, cfg := range []string{`{"os":"darwin"}`, `{corrupt`} {
		if err := os.WriteFile(filepath.Join(b.vmDir(nameA), "config.json"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		b.slotMu.Lock()
		used, err = b.macOSUsedLocked("")
		b.slotMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if used != 1 {
			t.Fatalf("with config.json=%q and macOSStarting: used=%d, want 1 (no double-count)", cfg, used)
		}
	}
	releaseB2, err := b.acquireMacOSSlot(nameB)
	if err != nil {
		t.Fatalf("2nd macOS guest rejected after config.json appeared (double-count?): %v", err)
	}
	releaseB2()
}

func TestPreparePostponesWithoutBackoffAndRechecksAfterFetch(t *testing.T) {
	t.Run("insufficient room before fetch postpones cleanly", func(t *testing.T) {
		b := fakeMac(t, t.TempDir())
		b.images.settle = 30 * time.Millisecond
		var (
			rmu sync.Mutex
			cur = api.Resources{CPU: 1, MemoryMiB: 2 << 10}
		)
		getRoom := func() api.Resources {
			rmu.Lock()
			defer rmu.Unlock()
			return cur
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- b.Run(ctx, getRoom) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})

		want(b, wanted("macos-arm64", "bld_wait", base, ""))
		reaches(t, b, "macos-arm64", "missing", "waiting for room")
		b.images.mu.Lock()
		p := b.images.progress["bld_wait"]
		if p == nil || p.pause != 0 || !p.retry.IsZero() {
			b.images.mu.Unlock()
			t.Fatalf("postponed build entered failure backoff: %+v", p)
		}
		b.images.mu.Unlock()
		if calls := strings.Join(b.calls(t), "\n"); strings.Contains(calls, "pull|") || strings.Contains(calls, "clone|") {
			t.Fatalf("started pull/clone without room:\n%s", calls)
		}

		// Once room becomes available, the build proceeds promptly without 1m backoff.
		rmu.Lock()
		cur = api.Resources{CPU: 4, MemoryMiB: 8 << 10, DiskGiB: 500}
		rmu.Unlock()
		reaches(t, b, "macos-arm64", "ready", "")
	})

	t.Run("room drops during fetch postpones then sizes to reduced room", func(t *testing.T) {
		b := fakeMac(t, t.TempDir())
		b.images.settle = 30 * time.Millisecond
		b.images.pause = time.Hour // if it mistakenly enters failure backoff, the test times out
		b.tell(t, "pull-hangs", "yes")
		var (
			rmu sync.Mutex
			cur = api.Resources{CPU: 4, MemoryMiB: 8 << 10, DiskGiB: 500}
		)
		getRoom := func() api.Resources {
			rmu.Lock()
			defer rmu.Unlock()
			return cur
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- b.Run(ctx, getRoom) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})

		want(b, wanted("macos-arm64", "bld_fetch", base, ""))
		reaches(t, b, "macos-arm64", "fetching", "43%")

		// Drop room below minimum before fetch ends.
		rmu.Lock()
		cur = api.Resources{}
		rmu.Unlock()
		b.tell(t, "pull-hangs", "")

		reaches(t, b, "macos-arm64", "missing", "waiting for room")
		b.images.mu.Lock()
		p := b.images.progress["bld_fetch"]
		if p == nil || p.pause != 0 || !p.retry.IsZero() {
			b.images.mu.Unlock()
			t.Fatalf("post-fetch postpone entered failure backoff: %+v", p)
		}
		b.images.mu.Unlock()
		if got := b.Building(); got != (api.Resources{}) {
			t.Fatalf("reserved resources held while postponed: %+v", got)
		}
		if calls := strings.Join(b.calls(t), "\n"); strings.Contains(calls, "clone|") {
			t.Fatalf("cloned build VM without room:\n%s", calls)
		}

		// Restore smaller room (2 CPU / 4 GiB) and verify VM is sized to it, not initial 4/8.
		rmu.Lock()
		cur = api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 500}
		rmu.Unlock()
		reaches(t, b, "macos-arm64", "ready", "")
		calls := strings.Join(b.calls(t), "\n")
		if !strings.Contains(calls, "tart|set|--random-mac|--cpu=2|--memory=4096|") {
			t.Fatalf("build VM did not use rechecked room size:\n%s", calls)
		}
	})

	t.Run("room shrinks during reserve settle wait", func(t *testing.T) {
		b := fakeMac(t, t.TempDir())
		b.images.settle = 250 * time.Millisecond
		b.image(t, "macos-arm64", "bld_old")
		var (
			rmu sync.Mutex
			cur = api.Resources{CPU: 4, MemoryMiB: 8 << 10, DiskGiB: 500}
		)
		getRoom := func() api.Resources {
			rmu.Lock()
			defer rmu.Unlock()
			return cur
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- b.Run(ctx, getRoom) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})

		want(b, wanted("macos-arm64", "bld_new", base, ""))
		eventually(t, "reservation started", func() bool {
			return b.Building() == (api.Resources{CPU: 4, MemoryMiB: 8 << 10, DiskGiB: 100})
		})
		rmu.Lock()
		cur = api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 500}
		rmu.Unlock()
		eventually(t, "new build ready", func() bool {
			return b.exists(imageName(macosPrefix, "macos-arm64", "bld_new"))
		})
		calls := strings.Join(b.calls(t), "\n")
		if !strings.Contains(calls, "tart|set|--random-mac|--cpu=2|--memory=4096|") {
			t.Fatalf("build VM overcommitted past shrunk room:\n%s", calls)
		}
	})
}
