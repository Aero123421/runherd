package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/hostinfo"
)

func run(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// newDisk makes a file with an empty file system.
func newDisk(t *testing.T, dir string, size int64, mkfs ...string) (disk string) {
	t.Helper()
	if os.Getenv("RUNHERD_TEST_ROOT") == "" {
		t.Skip("set RUNHERD_TEST_ROOT=1 to test with real file systems, as root")
	}
	disk = filepath.Join(dir, "disk")
	check(t, os.WriteFile(disk, nil, 0o600))
	check(t, os.Truncate(disk, size))
	run(t, append(mkfs, disk)...)
	return disk
}

// mount returns where the file system in a file is mounted until the test ends.
func mount(t *testing.T, disk string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	run(t, "mount", "-o", "loop", disk, dir)
	t.Cleanup(func() {
		// Another program may have got a mount namespace meanwhile, and with it a copy
		// of all mounts that keeps the disk busy. That should not matter here.
		if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil {
			t.Errorf("unmount %s: %v", dir, err)
		}
	})
	return dir
}

// mountDirect mounts a file system image through a loop device with direct I/O.
// On Linux 6.8, buffered loop reads past a truncated backing file are zero-filled
// instead of failing with EIO.
func mountDirect(t *testing.T, disk string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	f, err := os.OpenFile(disk, os.O_RDONLY|unix.O_DIRECT, 0)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
		t.Skip("the temporary file system does not support direct I/O")
	}
	check(t, err)
	check(t, f.Close())
	out, err := exec.Command("losetup", "--find", "--show", "--direct-io=on", disk).Output()
	if err != nil {
		t.Fatalf("set up a direct I/O loop device for %s: %v", disk, err)
	}
	loop := strings.TrimSpace(string(out))
	mountOut, mountErr := exec.CommandContext(t.Context(), "mount", loop, dir).CombinedOutput()
	// Autoclear releases the loop device when the last mount detaches, including
	// when mounting fails or another mount namespace holds a copy.
	if detachOut, detachErr := exec.Command("losetup", "-d", loop).CombinedOutput(); detachErr != nil {
		t.Errorf("losetup -d %s: %v\n%s", loop, detachErr, detachOut)
	}
	if mountErr != nil {
		t.Fatalf("mount %s %s: %v\n%s", loop, dir, mountErr, mountOut)
	}
	t.Cleanup(func() {
		if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil {
			t.Errorf("unmount %s: %v", dir, err)
		}
	})
	return dir
}

var ext4 = []string{"mkfs.ext4", "-q", "-m", "0", "-e", "remount-ro"}

func TestFullDisk(t *testing.T) {
	dir := mount(t, newDisk(t, t.TempDir(), 100*mib, ext4...))
	s, stop := open(t, func(s *Store) { s.o.Space = hostinfo.Space }, ssd(dir, 1000*mib))
	defer stop()
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			// Half of them do not say how large they get.
			b := content(uint64(i), 5*mib)
			w, err := s.Create(int64(i%2) * 5 * mib)
			if err == nil {
				defer w.Abort()
				if _, err = w.Write(b); err == nil {
					_, err = w.Commit(5 * mib)
				}
			}
			if err != nil && !errors.Is(err, ErrFull) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	// An evicted file still occupies disk space while the background sync
	// has it open. Measure the reserve after those handles have closed.
	s.work.Wait()
	d, err := hostinfo.Space(dir)
	check(t, err)
	if d.Free < spare(d.Total) {
		t.Errorf("%d of %d bytes are free", d.Free, d.Total)
	}
	n := s.Tiers()[0].Blobs
	if n < 10 {
		t.Errorf("only %d blobs of 5 MiB are on a disk of 100 MiB", n)
	}

	// When something else takes the room, blobs have to go.
	other, err := os.Create(filepath.Join(dir, "vm.img"))
	check(t, err)
	defer other.Close()
	check(t, unix.Fallocate(int(other.Fd()), 0, 0, d.Free-mib))
	s.yield(s.tiers[0])
	if d, err = hostinfo.Space(dir); err != nil || d.Free < spare(d.Total) {
		t.Errorf("%d bytes are free, %v", d.Free, err)
	}
	if got := s.Idle(filepath.Dir(other.Name())); got != s.Tiers()[0].Used || got == 0 {
		t.Errorf("%d of %d bytes could go", got, s.Tiers()[0].Used)
	}
	if got := s.Idle(t.TempDir()); got != 0 {
		t.Errorf("%d bytes could go from another disk", got)
	}
	if left := s.Tiers()[0].Blobs; left >= n || left == 0 {
		t.Errorf("%d of %d blobs are left", left, n)
	}
}

func TestReadOnlyDisk(t *testing.T) {
	bad := mount(t, newDisk(t, t.TempDir(), 64*mib, ext4...))
	var log bytes.Buffer
	s, stop := open(t, logTo(&log), ssd(bad, 100*mib), ssd(t.TempDir(), 100*mib))
	defer stop()
	d := add(t, s, content(1, mib))
	s.work.Wait() // Finish the initial flush and recipe scan before injecting the error.
	log.Reset()
	// The file system gives up, as it does after errors of the disk.
	check(t, unix.Mount("", bad, "", unix.MS_REMOUNT, "abort"))
	for i := range 5 {
		add(t, s, content(uint64(2+i), mib))
	}
	s.work.Wait()
	if n := strings.Count(log.String(), "a disk does not work any more"); n != 1 {
		t.Errorf("logged %d times: %s", n, &log)
	}
	if _, err := s.Open(d); !errors.Is(err, ErrNotFound) {
		t.Errorf("a blob on the disk that failed: %v", err)
	}
	if got := s.Tiers(); got[0].Blobs != 0 || got[1].Blobs != 5 {
		t.Errorf("%+v", got)
	}
}

func TestReadErrors(t *testing.T) {
	for _, sendfile := range []bool{false, true} {
		disk := newDisk(t, t.TempDir(), 64*mib, ext4...)
		dir := mountDirect(t, disk)
		var log bytes.Buffer
		s, stop := open(t, logTo(&log), ssd(dir, 100*mib))
		b := content(1, 10*mib)
		d := add(t, s, b)
		s.work.Wait() // until it is synced
		f, err := s.Open(d)
		check(t, err)
		// Forget what is in memory and take the end of the disk away.
		check(t, unix.Fadvise(int(f.f.Fd()), 0, 0, unix.FADV_DONTNEED))
		check(t, os.Truncate(disk, 2*mib))
		if sendfile {
			// net does not say what is wrong, so Close has to find out.
			l, err := net.Listen("tcp", "127.0.0.1:0")
			check(t, err)
			go func() {
				if c, err := l.Accept(); err == nil {
					_, _ = io.Copy(io.Discard, c)
					c.Close()
				}
				l.Close()
			}()
			c, err := net.Dial("tcp", l.Addr().String())
			check(t, err)
			if n, err := io.Copy(c, f); err == nil {
				t.Errorf("sent %d bytes from a broken disk", n)
			}
			c.Close()
			if !f.sent.Load() {
				t.Error("this did not test what it should")
			}
		} else if n, err := io.Copy(io.Discard, f); !errors.Is(err, unix.EIO) {
			t.Errorf("read %d bytes, %v", n, err)
		}
		f.Close()
		if _, err := s.Open(d); !errors.Is(err, ErrNotFound) || strings.Count(log.String(), "a disk does not work any more") != 1 {
			t.Errorf("Open: %v, logged: %s", err, &log)
		}
		stop()
		check(t, os.Truncate(disk, 64*mib))
	}
}

// TestPowerFailure looks at copies of a disk that were taken in one moment while
// blobs were written to it. That is what a power failure leaves. Whatever a store
// offers after it has to be right.
func TestPowerFailure(t *testing.T) {
	// XFS can copy a file in one moment, so the disk is a file there.
	outer := mount(t, newDisk(t, t.TempDir(), 2<<30, "mkfs.xfs", "-q"))
	disk, err := os.Open(newDisk(t, outer, 300*mib, ext4...))
	check(t, err)
	defer disk.Close()
	s, stop := open(t, nil, ssd(mount(t, disk.Name()), 100*mib))
	defer stop()
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	for i := range uint64(3) {
		wg.Go(func() {
			for n := i; ctx.Err() == nil; n += 3 {
				if err := save(s, content(n, rand.IntN(3*mib))); err != nil {
					t.Error(err)
				}
				time.Sleep(rand.N(20 * time.Millisecond))
			}
		})
	}
	offered, unsynced := 0, 0
	for range 10 {
		time.Sleep(rand.N(300 * time.Millisecond))
		t.Run("", func(t *testing.T) {
			dead, err := os.CreateTemp(outer, "copy-*")
			check(t, err)
			defer dead.Close()
			defer os.Remove(dead.Name())
			check(t, unix.IoctlFileClone(int(dead.Fd()), int(disk.Fd())))
			dir := mount(t, dead.Name())
			for _, f := range files(t, dir) {
				if strings.HasSuffix(f, ".new") {
					unsynced++
				}
			}
			var log bytes.Buffer
			s, stop := open(t, logTo(&log), ssd(dir, 100*mib))
			defer stop()
			s.work.Wait()
			for d := range where(s) {
				if got, err := read(s, d); err != nil || digestOf(got) != d {
					t.Errorf("%s has wrong content: %d bytes, %v", d, len(got), err)
				}
				offered++
			}
			if strings.Contains(log.String(), "level=ERROR") {
				t.Errorf("logged: %s", &log)
			}
		})
	}
	t.Logf("%d blobs were offered, %d had not been synced", offered, unsynced)
	if offered == 0 || unsynced == 0 {
		t.Error("this did not test what it should")
	}
}
