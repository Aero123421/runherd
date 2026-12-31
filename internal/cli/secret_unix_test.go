//go:build linux

package cli

import (
	"context"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	mfd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("open /dev/ptmx: %v", err)
	}
	master = os.NewFile(uintptr(mfd), "pty-master")
	t.Cleanup(func() { _ = master.Close() })

	var unlock int32
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(mfd), unix.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		t.Fatalf("TIOCSPTLCK: %v", errno)
	}
	var ptn uint32
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(mfd), unix.TIOCGPTN, uintptr(unsafe.Pointer(&ptn))); errno != 0 {
		t.Fatalf("TIOCGPTN: %v", errno)
	}
	slave, err = os.OpenFile("/dev/pts/"+strconv.FormatUint(uint64(ptn), 10), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pty slave: %v", err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}

func getTermios(t *testing.T, f *os.File) *unix.Termios {
	t.Helper()
	var ti *unix.Termios
	var getErr error
	rc, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Control(func(fd uintptr) {
		ti, getErr = unix.IoctlGetTermios(int(fd), unix.TCGETS)
	}); err != nil {
		t.Fatal(err)
	}
	if getErr != nil {
		t.Fatal(getErr)
	}
	return ti
}

func TestSecretDisablesEchoOnPTY(t *testing.T) {
	t.Run("reads secret without echoing and restores ECHO", func(t *testing.T) {
		master, slave := openPTY(t)
		before := getTermios(t, slave)
		if before.Lflag&unix.ECHO == 0 {
			next := *before
			next.Lflag |= unix.ECHO
			if err := unix.IoctlSetTermios(int(slave.Fd()), unix.TCSETS, &next); err != nil {
				t.Fatal(err)
			}
		}

		const tok = "rht1.never-echo-on-pty"
		var noteBuf strings.Builder
		done := make(chan struct {
			text string
			err  error
		}, 1)
		go func() {
			text, err := (&cli{in: slave, out: &noteBuf}).secret(t.Context(), "-")
			done <- struct {
				text string
				err  error
			}{text, err}
		}()

		// Wait until secret() has turned ECHO off.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if getTermios(t, slave).Lflag&unix.ECHO == 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if getTermios(t, slave).Lflag&unix.ECHO != 0 {
			t.Fatal("secret() did not disable ECHO on PTY")
		}

		if _, err := io.WriteString(master, tok+"\n"); err != nil {
			t.Fatal(err)
		}
		res := <-done
		if res.err != nil || res.text != tok {
			t.Fatalf("secret() = (%q, %v), want (%q, nil)", res.text, res.err, tok)
		}
		if getTermios(t, slave).Lflag&unix.ECHO == 0 {
			t.Fatal("secret() did not restore ECHO after reading")
		}

		// Ensure nothing was echoed back to the PTY master.
		ready, err := unix.Poll([]unix.PollFd{{Fd: int32(master.Fd()), Events: unix.POLLIN}}, 100)
		if err != nil {
			t.Fatal(err)
		}
		if ready != 0 {
			buf := make([]byte, 256)
			n, err := master.Read(buf)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(buf[:n]), tok) {
				t.Fatal("secret echoed back to PTY master")
			}
		}
	})

	t.Run("context cancel restores ECHO", func(t *testing.T) {
		_, slave := openPTY(t)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := (&cli{in: slave, out: io.Discard}).secret(ctx, "-")
			done <- err
		}()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if getTermios(t, slave).Lflag&unix.ECHO == 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		if err := <-done; err != context.Canceled {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if getTermios(t, slave).Lflag&unix.ECHO == 0 {
			t.Fatal("ECHO was not restored after context cancel")
		}
	})

	t.Run("pipe input still works", func(t *testing.T) {
		r, w := io.Pipe()
		go func() {
			_, _ = io.WriteString(w, "  rhj1.piped-secret  \n")
			_ = w.Close()
		}()
		got, err := (&cli{in: r}).secret(t.Context(), "-")
		if err != nil || got != "rhj1.piped-secret" {
			t.Fatalf("secret(pipe) = (%q, %v)", got, err)
		}
	})
}
