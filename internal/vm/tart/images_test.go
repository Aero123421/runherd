//go:build unix

package tart

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/Aero123421/runherd/images/macos"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

const base = "ghcr.io/cirruslabs/macos-tahoe-base:latest"

// roomy is what VMs may use on the Mac of the tests.
var roomy = api.Resources{CPU: 3, MemoryMiB: 6 << 10, DiskGiB: 500}

// prepare runs the preparation of images until the test ends or stop is called.
func prepare(t *testing.T, b *Backend) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx, func() api.Resources { return roomy }) }()
	stop = func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		done <- nil // for the second time
	}
	t.Cleanup(stop)
	return stop
}

func state(t *testing.T, b *Backend, name string) api.ImageState {
	t.Helper()
	for _, s := range b.Images().States() {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no state for %s", name)
	return api.ImageState{}
}

func reaches(t *testing.T, b *Backend, name, phase, message string) {
	t.Helper()
	var s api.ImageState
	defer func() {
		if t.Failed() {
			t.Logf("the last state: %+v", s)
		}
	}()
	eventually(t, name+" is "+phase+": "+message, func() bool {
		s = state(t, b, name)
		return s.Phase == phase && strings.Contains(s.Message, message)
	})
}

func room(t *testing.T, b *Backend) int {
	t.Helper()
	f, err := b.Probe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return f.MaxPerOS[api.MacOS]
}

func want(b *Backend, specs ...api.ImageSpec) {
	b.Images().Want(api.AgentSettings{Images: specs})
}

func TestPrepareAnImage(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	prepare(t, b)
	linux := api.ImageSpec{Name: "linux-arm64", Platform: api.Platform{OS: api.Linux, Arch: api.ARM64}}
	mac := wanted("macos-arm64", "bld_1", base, "echo mine")
	mac.Build.Proxy = &api.Proxy{URL: "http://10.0.0.9:3128"}
	want(b, linux, mac)
	reaches(t, b, "macos-arm64", "ready", "")
	if s := state(t, b, "linux-arm64"); s.Phase != "ready" {
		t.Errorf("the other image: %+v", s)
	}
	select {
	case <-b.Changed():
	case <-time.After(5 * time.Second):
		t.Error("nobody heard of it")
	}
	var short []string
	for _, c := range b.calls(t) {
		c, _, _ = strings.Cut(c, "|--no-graphics")
		c, _, _ = strings.Cut(c, "|/bin/sh")
		short = append(short, c)
	}
	script := "tart|exec|-i|runherd-work-macos|sudo|-n|/usr/bin/env|" + strings.Join(mac.Build.Proxy.Environment(), "|")
	if d := cmp.Diff([]string{
		"pull|pull|--|" + base,
		"tart|clone|--|" + base + "|runherd-work-macos",
		"tart|get|--format=json|--|runherd-work-macos",
		"tart|set|--random-mac|--cpu=3|--memory=6144|--disk-size=108|--|runherd-work-macos",
		"tart|run",
		"tart|exec|runherd-work-macos|true",
		script, script,
		"tart|exec|runherd-work-macos|sudo|-n|shutdown|-h|now",
		"tart|rename|--|runherd-work-macos|runherd-macos-macos-arm64,bld_1",
	}, short); d != "" {
		t.Error(d)
	}
	if scripts, err := os.ReadFile(filepath.Join(b.path("fake"), "scripts")); err != nil || string(scripts) != macos.Provision+"echo mine" {
		t.Errorf("other scripts ran: %v, %s", err, scripts)
	}
	eventually(t, "nothing is left of the work", func() bool {
		pid, err := b.holder("runherd-work-macos")
		return err == nil && pid == 0 && room(t, b) == 2 && b.Building() == (api.Resources{})
	})
	b.empty(t)
}

func TestNewBuildOfAnImage(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())
	b.images.settle = 300 * time.Millisecond
	b.image(t, "macos-arm64", "bld_1")
	b.image(t, "dropped", "bld_0")
	b.tell(t, "pull-hangs", "yes")
	prepare(t, b)
	want(b, wanted("macos-arm64", "bld_2", base, ""))
	reaches(t, b, "macos-arm64", "ready", "the image before is in use; downloading "+base+": 43% of 24.9 GB")
	if b.exists("runherd-macos-dropped,bld_0") {
		t.Error("an image is still there that nobody wants")
	}
	for _, id := range []string{"ins_1", "ins_2"} {
		if err := b.Start(ctx, guest(t, id, api.MacOS, "macos-arm64")); err != nil {
			t.Fatal(err)
		}
	}
	if room(t, b) != 2 || b.Building() != (api.Resources{}) {
		t.Error("guests have to wait for a download")
	}
	b.tell(t, "pull-hangs", "")
	// Both macOS VMs run jobs. The new image waits until one is done.
	eventually(t, "the server hears that there is less room", func() bool {
		return room(t, b) == 1 && b.Building() == api.Resources{CPU: 3, MemoryMiB: 6 << 10, DiskGiB: 100}
	})
	reaches(t, b, "macos-arm64", "ready", "waiting for room")
	if err := b.Destroy(ctx, "ins_1"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new image is there, and the old one is gone", func() bool {
		return b.exists("runherd-macos-macos-arm64,bld_2") && !b.exists("runherd-macos-macos-arm64,bld_1")
	})
	if s := state(t, b, "macos-arm64"); s.Phase != "ready" || s.Message != "" {
		t.Errorf("got %+v", s)
	}
	if got := list(t, b); !got["ins_2"] {
		t.Error("the guest on the old image is gone")
	}
}

func TestPreparationFails(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	b.images.pause = 100 * time.Millisecond
	prepare(t, b)
	b.tell(t, "pull-fails", "Error: The Internet connection appears to be offline.")
	want(b, wanted("macos-arm64", "bld_1", base, "# this fails"))
	reaches(t, b, "macos-arm64", "failed", "could not download "+base+": pulling")
	reaches(t, b, "macos-arm64", "failed", "offline")
	b.tell(t, "pull-fails", "")
	log := filepath.Join(b.path("logs"), "macos-arm64.log")
	reaches(t, b, "macos-arm64", "failed", "the provision script of the image failed, and "+log+" has all of its output: exit status 1: installing things\nno such package")
	if got, _ := os.ReadFile(log); !strings.Contains(string(got), "installing things\nno such package") {
		t.Errorf("the log has %q", got)
	}
	want(b, wanted("macos-arm64", "bld_2", base, "")) // the owner has repaired it
	reaches(t, b, "macos-arm64", "ready", "")
}

func TestSmallMac(t *testing.T) {
	for _, room := range []api.Resources{{CPU: 1, MemoryMiB: 64 << 10}, {CPU: 8, MemoryMiB: 3 << 10}} {
		if size, err := builderSize(room); err == nil || !strings.Contains(err.Error(), "at least 2 CPUs and 4GiB") {
			t.Errorf("in %+v the VM has %+v, %v", room, size, err)
		}
	}
}

func TestPausesGrow(t *testing.T) {
	i := newImages(nil)
	i.pause = time.Minute
	var got []time.Duration
	i.fail("bld_1", os.ErrInvalid, false)
	for range 9 {
		i.fail("bld_1", os.ErrInvalid, true)
		got = append(got, time.Until(i.progress["bld_1"].retry).Round(time.Minute))
	}
	m := time.Minute
	if d := cmp.Diff([]time.Duration{2 * m, 4 * m, 8 * m, 16 * m, 32 * m, 60 * m, 60 * m, 60 * m, 60 * m}, got); d != "" {
		t.Error(d)
	}
}

func TestNotEnoughSpace(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	b.o.Space = func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 4e11, Free: 8e10}, nil }
	prepare(t, b)
	want(b, wanted("macos-arm64", "bld_1", base, ""))
	// 2 × 24.9 GB for the download, 20 GB for the VM, and 5% of the disk stay free.
	reaches(t, b, "macos-arm64", "failed", "10 GB more of free disk space are needed for "+b.o.Dir)
	eventually(t, "it tries again, and Tart does not get to the end", func() bool {
		calls := strings.Join(b.calls(t), "\n")
		return strings.Count(calls, "pull|pull|--|") > 3 && !strings.Contains(calls, "clone")
	})
}

func TestUsedSpace(t *testing.T) {
	dir := t.TempDir()
	disk := filepath.Join(dir, "0123456789abcdef0123456789abcdef", "disk.img")
	err := os.Mkdir(filepath.Dir(disk), 0o700)
	if err = errors.Join(err, os.WriteFile(disk, make([]byte, 1<<20), 0o600), os.Truncate(disk, 1<<40)); err != nil {
		t.Fatal(err)
	}
	if got := usedSpace(dir); got < 1<<20 || got > 2<<20 {
		t.Errorf("%d bytes", got)
	}
	if got := usedSpace(filepath.Join(dir, "nothing")); got != 0 {
		t.Errorf("nothing takes %d bytes", got)
	}
}

func TestMacWithAProblem(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	b.look = func(context.Context) facts { return facts{appleSilicon: true, macOS: "26.0"} }
	prepare(t, b)
	want(b, wanted("macos-arm64", "bld_1", base, ""))
	reaches(t, b, "macos-arm64", "failed", "brew install openai/tools/tart")
	if _, err := b.Probe(context.Background()); err == nil {
		t.Error("Probe finds nothing wrong")
	}
}

// The download goes on where it stopped, whatever else happens to Tart's files.
func TestRestartDuringADownload(t *testing.T) {
	ctx := context.Background()
	b := fakeMac(t, t.TempDir())
	b.image(t, "other", "bld_9")
	b.tell(t, "pull-hangs", "yes")
	stop := prepare(t, b)
	other := wanted("other", "bld_9", "example.com/other@sha256:abc", "")
	want(b, wanted("macos-arm64", "bld_1", base, ""), other)
	reaches(t, b, "macos-arm64", "fetching", "43%")
	stop()
	if err := b.Start(ctx, guest(t, "ins_1", api.MacOS, "other")); err != nil {
		t.Fatal(err)
	}
	// Without these, Tart would delete what the image consists of.
	if _, err := os.Stat(filepath.Join(b.pullHome(), "vms", "runherd-macos-other,bld_9", "config.json")); err != nil {
		t.Errorf("the download cannot see which images are in use: %v", err)
	}
	if left, _ := names(filepath.Join(b.pullHome(), "tmp"), ""); len(left) != 1 {
		t.Errorf("the unfinished download: %q", left)
	}

	next := fakeMac(t, b.o.Dir)
	prepare(t, next)
	want(next, wanted("macos-arm64", "bld_1", base, ""), other)
	reaches(t, next, "macos-arm64", "fetching", "43%")

	// Another source: the old download goes.
	want(next, wanted("macos-arm64", "bld_2", "example.com/xcode", ""), other)
	eventually(t, "only the new source is known", func() bool { return slices.Equal(next.sources(), []string{"example.com/xcode:latest"}) })
	if calls := strings.Join(next.calls(t), "\n"); !strings.Contains(calls, "tart|delete|--|"+base) {
		t.Errorf("Tart was asked:\n%s", calls)
	}
}

// Whatever had been begun when the agent ended is worthless.
func TestUnfinishedImagesGo(t *testing.T) {
	b := fakeMac(t, t.TempDir())
	if err := newVM(b.vmDir("runherd-work-macos"), []byte(`{"os":"darwin"}`), nil); err != nil {
		t.Fatal(err)
	}
	running := b.command(context.Background(), b.home(), "run", "runherd-work-macos")
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = running.Wait() }()
	eventually(t, "it runs", func() bool {
		pid, err := b.holder("runherd-work-macos")
		return err == nil && pid != 0
	})
	prepare(t, b)
	eventually(t, "it is gone", func() bool { left, _ := b.vms(""); return len(left) == 0 })
}

func TestRunInput(t *testing.T) {
	const script = "#!/usr/bin/env perl\nprint \"I am $0\\n\"; exit 3;\n"
	cmd := exec.Command("/bin/sh", "-c", runInput(len(script)))
	cmd.Stdin = strings.NewReader(script + "and what does not belong to it")
	cmd.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() != 3 || !strings.HasPrefix(string(out), "I am /") {
		t.Errorf("%v: %s", err, out)
	}
	if left, _ := os.ReadDir(strings.TrimPrefix(cmd.Env[len(cmd.Env)-1], "TMPDIR=")); len(left) > 0 {
		t.Errorf("left: %v", left)
	}
}

func TestSmallParts(t *testing.T) {
	for source, want := range map[string]string{
		"ghcr.io/a/b": "ghcr.io/a/b:latest", "ghcr.io/a/b:15": "ghcr.io/a/b:15", "ghcr.io/a/b@sha256:ab": "ghcr.io/a/b@sha256:ab",
		"localhost:5000/a": "localhost:5000/a:latest",
	} {
		if got := reference(source); got != want {
			t.Errorf("reference(%q) = %q", source, got)
		}
	}
	for line, want := range map[string]int64{
		"pulling disk (24.9 GB compressed)...": 24_900_000_000, "pulling disk (812,3\u00a0MB compressed)...": 812_300_000, "pulling disk (zero)": 0,
		"pulling disk (1,234.5 GB compressed)...": 1_234_500_000_000,
		"pulling disk (1.234,5 GB compressed)...": 1_234_500_000_000,
		"pulling disk (500 B compressed)...":      500,
	} {
		var got int64
		if m := pullSize.FindStringSubmatch(line); m != nil {
			var err error
			got, err = size64(m[1], m[2])
			if err != nil {
				t.Errorf("%q: unexpected error %v", line, err)
			}
		}
		if got != want {
			t.Errorf("%q: %d, want %d", line, got, want)
		}
	}
	for _, bad := range [][2]string{
		{"", "GB"},
		{"abc", "GB"},
		{"-1", "GB"},
		{"24.9", "XB"},
		{"999999999999999", "TB"},
	} {
		if got, err := size64(bad[0], bad[1]); err == nil {
			t.Errorf("size64(%q, %q) = %d, want error", bad[0], bad[1], got)
		}
	}

	var out bytes.Buffer
	c := capped{w: &out, left: 5}
	for _, s := range []string{"abc", "def", "ghi"} {
		if n, err := c.Write([]byte(s)); n != 3 || err != nil {
			t.Errorf("Write: %d, %v", n, err)
		}
	}
	if out.String() != "abcde" {
		t.Errorf("capped: %q", &out)
	}
	var end tail
	for range 3000 {
		_, _ = end.Write([]byte("abc"))
	}
	if len(end.b) != 4096 || !strings.HasSuffix(string(end.b), "abcabc") {
		t.Errorf("tail: %d bytes", len(end.b))
	}
	lines := make(chan string, 9)
	w := lineWriter{to: lines}
	for _, s := range []string{"pul", "ling x...\n0%\n1", "0%\n"} {
		_, _ = w.Write([]byte(s))
	}
	close(lines)
	var got []string
	for l := range lines {
		got = append(got, l)
	}
	if !slices.Equal(got, []string{"pulling x...", "0%", "10%"}) {
		t.Errorf("lines: %q", got)
	}
	if got := lastLines(strings.Repeat("a line\n", 9)); strings.Count(got, "a line") != 5 {
		t.Errorf("lastLines: %q", got)
	}
}

func TestSizeSpaceAndDiskOverflow(t *testing.T) {
	// size64 near int64 max must reject overflow rather than wrapping.
	for _, tc := range [][2]string{
		{"9223372036854775807", "B"},
		{"9223372.036855", "TB"},
		{"1e500", "GB"},
		{"+1", "GB"},
	} {
		got, err := size64(tc[0], tc[1])
		if tc[0] == "+1" {
			if err != nil || got != 1e9 {
				t.Errorf("size64(%q, %q) = (%d, %v), want (1e9, nil)", tc[0], tc[1], got, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("size64(%q, %q) = %d, want overflow error", tc[0], tc[1], got)
		}
	}

	// downloadNeed must reject 2*parsed overflow and rem+workSpace overflow.
	if _, err := downloadNeed(math.MaxInt64/2, 0, workSpace); err == nil {
		t.Fatal("downloadNeed accepted 2*(MaxInt64/2)+workSpace overflow")
	}
	if _, err := downloadNeed(math.MaxInt64/2+1, 0, workSpace); err == nil {
		t.Fatal("downloadNeed accepted parsed > MaxInt64/2")
	}
	if _, err := downloadNeed(-1, 0, workSpace); err == nil {
		t.Fatal("downloadNeed accepted negative parsed")
	}
	got, err := downloadNeed(math.MaxInt64/2, 100e9, 20e9)
	if err != nil || got != (2*(math.MaxInt64/2)-100e9)+20e9 {
		t.Fatalf("downloadNeed with large usedSpace = (%d, %v)", got, err)
	}
	if got, err := downloadNeed(10e9, 50e9, 20e9); err != nil || got != 20e9 {
		t.Fatalf("downloadNeed clamped rem = (%d, %v), want (20e9, nil)", got, err)
	}

	// Backend.space must never wrap on huge need, huge missing, or negative disk.Free.
	b := fakeMac(t, t.TempDir())
	b.o.Space = func(string) (hostinfo.Disk, error) {
		return hostinfo.Disk{Total: 100e9, Free: 10e9}, nil
	}
	if err := b.space(math.MaxInt64 - 10); err == nil {
		t.Fatal("space(MaxInt64-10) returned nil (overflowed)")
	}
	if err := b.space(-1); err == nil {
		t.Fatal("space(-1) returned nil")
	}
	b.o.Space = func(string) (hostinfo.Disk, error) {
		return hostinfo.Disk{Total: 0, Free: 0}, nil
	}
	if err := b.space(math.MaxInt64); err == nil || !strings.Contains(err.Error(), "9223372037 GB more") {
		t.Fatalf("space(MaxInt64) on empty disk = %v, want 9223372037 GB more", err)
	}
	if err := b.space(1e9); err == nil || !strings.Contains(err.Error(), "1 GB more") {
		t.Fatalf("space(1e9) on empty disk = %v, want 1 GB more", err)
	}
	if err := b.space(1e9 + 1); err == nil || !strings.Contains(err.Error(), "2 GB more") {
		t.Fatalf("space(1e9+1) on empty disk = %v, want 2 GB more", err)
	}
	b.o.Space = func(string) (hostinfo.Disk, error) {
		return hostinfo.Disk{Total: 0, Free: -50}, nil
	}
	if err := b.space(1); err == nil || !strings.Contains(err.Error(), "1 GB more") {
		t.Fatalf("space(1) with negative Free = %v, want 1 GB more", err)
	}

	// diskGiBToGB ceiling and overflow checks.
	for _, tc := range []struct {
		gib     int64
		want    int64
		wantErr bool
	}{
		{-1, 0, true},
		{0, 0, false},
		{1, 2, false},
		{100, 108, false},
		{math.MaxInt64 >> 30, 9_223_372_036, false},
		{(math.MaxInt64 >> 30) + 1, 0, true},
	} {
		got, err := diskGiBToGB(tc.gib)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("diskGiBToGB(%d) = (%d, %v), want (%d, err=%v)", tc.gib, got, err, tc.want, tc.wantErr)
		}
	}
}
