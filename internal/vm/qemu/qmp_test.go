//go:build linux

package qemu

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/vm"
)

func startFakeQMP(t *testing.T, handler func(conn *net.UnixConn)) string {
	t.Helper()
	// Keep the socket path short for sun_path limits.
	dir, err := os.MkdirTemp("", "qmp-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "qmp.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		conn, err := l.AcceptUnix()
		if err != nil {
			return
		}
		defer conn.Close()
		handler(conn)
	}()
	t.Cleanup(func() {
		_ = l.Close()
		wg.Wait()
	})
	return sock
}

func readQMPCommand(t *testing.T, conn *net.UnixConn) (name string, receivedFD bool, ok bool) {
	t.Helper()
	buf := make([]byte, 8192)
	oob := make([]byte, 1024)
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return "", false, false
	}
	if oobn > 0 {
		msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
		if err == nil {
			for _, msg := range msgs {
				if fds, err := unix.ParseUnixRights(&msg); err == nil {
					for _, fd := range fds {
						receivedFD = true
						_ = unix.Close(fd)
					}
				}
			}
		}
	}
	var cmd struct {
		Execute string `json:"execute"`
	}
	if err := json.Unmarshal(buf[:n], &cmd); err != nil {
		return "", receivedFD, false
	}
	return cmd.Execute, receivedFD, true
}

func writeQMP(conn *net.UnixConn, s string) {
	_, _ = conn.Write([]byte(s + "\n"))
}

func TestQMPCancellation(t *testing.T) {
	diskPath := filepath.Join(t.TempDir(), "vol.raw")
	if err := os.WriteFile(diskPath, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("already canceled context fails before connecting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := connect(ctx, "/nonexistent-qmp.sock", time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("connect err = %v, want context.Canceled", err)
		}
	})

	t.Run("cancel during greet unblocks promptly", func(t *testing.T) {
		accepted := make(chan struct{})
		release := make(chan struct{})
		sock := startFakeQMP(t, func(conn *net.UnixConn) {
			close(accepted)
			<-release
		})
		t.Cleanup(func() { close(release) })

		ctx, cancel := context.WithCancel(t.Context())
		m, err := connect(ctx, sock, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer m.close()
		<-accepted

		errCh := make(chan error, 1)
		go func() { errCh <- m.greet() }()
		time.Sleep(10 * time.Millisecond)
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("greet err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("greet did not abort on context cancellation")
		}
	})

	t.Run("deadline earlier than patience cancels qom-list", func(t *testing.T) {
		release := make(chan struct{})
		sock := startFakeQMP(t, func(conn *net.UnixConn) {
			writeQMP(conn, `{"QMP":{"version":{}}}`)
			if cmd, _, ok := readQMPCommand(t, conn); ok && cmd == "qmp_capabilities" {
				writeQMP(conn, `{"return":{}}`)
			}
			_, _, _ = readQMPCommand(t, conn) // qom-list; hang
			<-release
		})
		t.Cleanup(func() { close(release) })

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		m, err := connect(ctx, sock, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer m.close()
		if err := m.greet(); err != nil {
			t.Fatalf("greet err = %v", err)
		}
		if err := m.attach(vm.Disk{Serial: "s1", Path: diskPath}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("attach err = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("cancel during device_add returns canceled without false success", func(t *testing.T) {
		inDeviceAdd := make(chan struct{})
		release := make(chan struct{})
		var mu sync.Mutex
		var cmds []string
		sock := startFakeQMP(t, func(conn *net.UnixConn) {
			writeQMP(conn, `{"QMP":{"version":{}}}`)
			for {
				cmd, _, ok := readQMPCommand(t, conn)
				if !ok {
					return
				}
				mu.Lock()
				cmds = append(cmds, cmd)
				mu.Unlock()
				switch cmd {
				case "qmp_capabilities":
					writeQMP(conn, `{"return":{}}`)
				case "qom-list":
					writeQMP(conn, `{"return":[]}`)
				case "add-fd":
					writeQMP(conn, `{"return":{"fdset-id":7}}`)
				case "blockdev-add":
					writeQMP(conn, `{"return":{}}`)
				case "device_add":
					close(inDeviceAdd)
					<-release
					return
				}
			}
		})
		t.Cleanup(func() { close(release) })

		ctx, cancel := context.WithCancel(t.Context())
		m, err := connect(ctx, sock, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer m.close()
		if err := m.greet(); err != nil {
			t.Fatal(err)
		}

		errCh := make(chan error, 1)
		go func() { errCh <- m.attach(vm.Disk{Serial: "s1", Path: diskPath}) }()
		<-inDeviceAdd
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("attach err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("device_add did not abort on context cancellation")
		}
		mu.Lock()
		got := slices.Clone(cmds)
		mu.Unlock()
		if slices.Contains(got, "blockdev-del") {
			t.Fatalf("did not expect blockdev-del after context cancellation, cmds=%v", got)
		}
	})
}

func TestQMPValidationAndRollback(t *testing.T) {
	diskPath := filepath.Join(t.TempDir(), "vol.raw")
	if err := os.WriteFile(diskPath, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("invalid greeting rejected", func(t *testing.T) {
		sock := startFakeQMP(t, func(conn *net.UnixConn) {
			writeQMP(conn, `{"not_qmp":{}}`)
		})
		m, err := connect(t.Context(), sock, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer m.close()
		if err := m.greet(); err == nil || !strings.Contains(err.Error(), "QMP greeting") {
			t.Fatalf("greet err = %v, want greeting error", err)
		}
	})

	t.Run("device_add refusal rolls back blockdev-add", func(t *testing.T) {
		var mu sync.Mutex
		var cmds []string
		var gotFD bool
		sock := startFakeQMP(t, func(conn *net.UnixConn) {
			writeQMP(conn, `{"QMP":{"version":{}}}`)
			for {
				cmd, fd, ok := readQMPCommand(t, conn)
				if !ok {
					return
				}
				mu.Lock()
				cmds = append(cmds, cmd)
				if cmd == "add-fd" {
					gotFD = fd
				}
				mu.Unlock()
				switch cmd {
				case "qmp_capabilities", "blockdev-add", "blockdev-del", "remove-fd":
					writeQMP(conn, `{"return":{}}`)
				case "qom-list":
					writeQMP(conn, `{"return":[]}`)
				case "add-fd":
					writeQMP(conn, `{"return":{"fdset-id":3}}`)
				case "device_add":
					writeQMP(conn, `{"error":{"desc":"device busy"}}`)
				}
			}
		})
		m, err := connect(t.Context(), sock, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer m.close()
		if err := m.greet(); err != nil {
			t.Fatal(err)
		}
		err = m.attach(vm.Disk{Serial: "s1", Path: diskPath})
		if err == nil || !strings.Contains(err.Error(), "device busy") {
			t.Fatalf("attach err = %v, want device busy", err)
		}
		mu.Lock()
		got := slices.Clone(cmds)
		fd := gotFD
		mu.Unlock()
		if !fd {
			t.Fatal("expected add-fd to pass file descriptor via SCM_RIGHTS")
		}
		want := []string{"qmp_capabilities", "qom-list", "add-fd", "blockdev-add", "device_add", "blockdev-del", "remove-fd"}
		if !slices.Equal(got, want) {
			t.Fatalf("cmds = %v, want %v", got, want)
		}
	})
}
