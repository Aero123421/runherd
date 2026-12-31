//go:build linux

package qemu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/vm"
)

type qmpCmd struct {
	Execute   string         `json:"execute"`
	Arguments map[string]any `json:"arguments"`
	GotFD     bool
}

type fakeFD struct {
	ID     int
	Opaque string
}

type fakeBlockNode struct {
	NodeName string
	File     string
}

type fakeQMPServer struct {
	sock string

	mu          sync.Mutex
	nextFDSet   int
	fdsets      map[int]fakeFD
	nodes       map[string]fakeBlockNode
	peripherals map[string]bool
	conns       [][]qmpCmd
	handler     func(connIdx int, conn *net.UnixConn, cmd qmpCmd, s *fakeQMPServer) bool
}

func newFakeQMPServer(t *testing.T) (*fakeQMPServer, *Backend, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "qmprec-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "qmp.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}

	s := &fakeQMPServer{
		sock:        sock,
		nextFDSet:   1,
		fdsets:      map[int]fakeFD{},
		nodes:       map[string]fakeBlockNode{},
		peripherals: map[string]bool{},
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Serve one connection at a time, matching real QEMU QMP behavior.
		for connIdx := 0; ; connIdx++ {
			conn, err := l.AcceptUnix()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, nil)
			s.mu.Unlock()
			writeQMP(conn, `{"QMP":{"version":{}}}`)
			for {
				cmd, ok := readFullQMPCommand(conn)
				if !ok {
					break
				}
				s.mu.Lock()
				s.conns[connIdx] = append(s.conns[connIdx], cmd)
				h := s.handler
				s.mu.Unlock()
				if h != nil && h(connIdx, conn, cmd, s) {
					continue
				}
				s.defaultHandle(conn, cmd)
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		wg.Wait()
	})

	diskPath := filepath.Join(t.TempDir(), "vol.raw")
	if err := os.WriteFile(diskPath, []byte("volume-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := &Backend{
		dir:              dir,
		reconcileTimeout: 200 * time.Millisecond,
		guests: map[string]*guest{
			"vm1": {id: "vm1", dir: dir, starting: true},
		},
	}
	return s, b, diskPath
}

func (s *fakeQMPServer) setHandler(fn func(connIdx int, conn *net.UnixConn, cmd qmpCmd, s *fakeQMPServer) bool) {
	s.mu.Lock()
	s.handler = fn
	s.mu.Unlock()
}

func readFullQMPCommand(conn *net.UnixConn) (qmpCmd, bool) {
	buf := make([]byte, 16384)
	oob := make([]byte, 1024)
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return qmpCmd{}, false
	}
	var gotFD bool
	if oobn > 0 {
		if msgs, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil {
			for _, msg := range msgs {
				if fds, err := unix.ParseUnixRights(&msg); err == nil {
					for _, fd := range fds {
						gotFD = true
						_ = unix.Close(fd)
					}
				}
			}
		}
	}
	var cmd qmpCmd
	if err := json.Unmarshal(buf[:n], &cmd); err != nil {
		return qmpCmd{}, false
	}
	cmd.GotFD = gotFD
	return cmd, true
}

func (s *fakeQMPServer) defaultHandle(conn *net.UnixConn, cmd qmpCmd) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch cmd.Execute {
	case "qmp_capabilities":
		writeQMP(conn, `{"return":{}}`)
	case "qom-list":
		var out []map[string]string
		for name := range s.peripherals {
			out = append(out, map[string]string{"name": name, "type": "child<virtio-blk-pci>"})
		}
		b, _ := json.Marshal(map[string]any{"return": out})
		writeQMP(conn, string(b))
	case "add-fd":
		id := s.nextFDSet
		s.nextFDSet++
		opaque, _ := cmd.Arguments["opaque"].(string)
		s.fdsets[id] = fakeFD{ID: id, Opaque: opaque}
		writeQMP(conn, fmt.Sprintf(`{"return":{"fdset-id":%d,"fd":42}}`, id))
	case "remove-fd":
		id := int(cmd.Arguments["fdset-id"].(float64))
		if _, ok := s.fdsets[id]; !ok {
			writeQMP(conn, fmt.Sprintf(`{"error":{"class":"GenericError","desc":"File descriptor named 'fdset-id=%d' has not been found"}}`, id))
			return
		}
		delete(s.fdsets, id)
		writeQMP(conn, `{"return":{}}`)
	case "query-fdsets":
		var out []map[string]any
		for _, fs := range s.fdsets {
			out = append(out, map[string]any{
				"fdset-id": fs.ID,
				"fds":      []map[string]any{{"fd": 42, "opaque": fs.Opaque}},
			})
		}
		b, _ := json.Marshal(map[string]any{"return": out})
		writeQMP(conn, string(b))
	case "query-named-block-nodes":
		var out []map[string]any
		for _, n := range s.nodes {
			out = append(out, map[string]any{
				"node-name": n.NodeName,
				"file":      n.File,
				"image":     map[string]any{"filename": n.File},
			})
		}
		b, _ := json.Marshal(map[string]any{"return": out})
		writeQMP(conn, string(b))
	case "blockdev-add":
		name, _ := cmd.Arguments["node-name"].(string)
		if _, exists := s.nodes[name]; exists {
			writeQMP(conn, fmt.Sprintf(`{"error":{"class":"GenericError","desc":"Duplicate nodes with node-name '%s'"}}`, name))
			return
		}
		fileObj, _ := cmd.Arguments["file"].(map[string]any)
		filename, _ := fileObj["filename"].(string)
		s.nodes[name] = fakeBlockNode{NodeName: name, File: filename}
		writeQMP(conn, `{"return":{}}`)
	case "blockdev-del":
		name, _ := cmd.Arguments["node-name"].(string)
		if _, ok := s.nodes[name]; !ok {
			writeQMP(conn, fmt.Sprintf(`{"error":{"class":"GenericError","desc":"Cannot find device=%s nor node-name=%s"}}`, name, name))
			return
		}
		if s.peripherals[name] {
			writeQMP(conn, fmt.Sprintf(`{"error":{"class":"GenericError","desc":"Node '%s' is busy: node is in use by %s"}}`, name, name))
			return
		}
		delete(s.nodes, name)
		writeQMP(conn, `{"return":{}}`)
	case "device_add":
		id, _ := cmd.Arguments["id"].(string)
		s.peripherals[id] = true
		writeQMP(conn, `{"return":{}}`)
	default:
		writeQMP(conn, fmt.Sprintf(`{"error":{"class":"GenericError","desc":"unknown cmd %s"}}`, cmd.Execute))
	}
}

func (s *fakeQMPServer) connCmds(connIdx int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if connIdx >= len(s.conns) {
		return nil
	}
	var names []string
	for _, c := range s.conns[connIdx] {
		names = append(names, c.Execute)
	}
	return names
}

func (s *fakeQMPServer) state() (periphs, nodes, fdsets int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.peripherals), len(s.nodes), len(s.fdsets)
}

func TestQMPReconcileLateDeviceAddAttached(t *testing.T) {
	s, b, diskPath := newFakeQMPServer(t)
	inDeviceAdd := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s.setHandler(func(connIdx int, conn *net.UnixConn, cmd qmpCmd, s *fakeQMPServer) bool {
		if connIdx == 0 && cmd.Execute == "device_add" {
			// Simulate QEMU completing device_add after the caller cancels.
			close(inDeviceAdd)
			<-ctx.Done()
			id := cmd.Arguments["id"].(string)
			s.mu.Lock()
			s.peripherals[id] = true
			s.mu.Unlock()
			return true // drop without replying
		}
		return false
	})

	errCh := make(chan error, 1)
	go func() { errCh <- b.Attach(ctx, "vm1", vm.Disk{Serial: "s1", Path: diskPath}) }()
	<-inDeviceAdd
	cancel()

	err := <-errCh
	if !errors.Is(err, context.Canceled) || !errors.Is(err, vm.ErrAttached) {
		t.Fatalf("Attach err = %v, want context.Canceled + vm.ErrAttached", err)
	}
	if p, n, f := s.state(); p != 1 || n != 1 || f != 1 {
		t.Fatalf("state after late attach = periphs:%d nodes:%d fdsets:%d, want 1,1,1", p, n, f)
	}
	if got := s.connCmds(1); !slices.Equal(got, []string{"qmp_capabilities", "qom-list"}) {
		t.Fatalf("reconcile cmds = %v, want [qmp_capabilities qom-list]", got)
	}

	// Retry must be idempotent and leave existing device untouched.
	if err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: "s1", Path: diskPath}); err != nil {
		t.Fatalf("retry Attach err = %v", err)
	}
	if p, n, f := s.state(); p != 1 || n != 1 || f != 1 {
		t.Fatalf("state after retry = periphs:%d nodes:%d fdsets:%d, want 1,1,1", p, n, f)
	}
}

func TestQMPReconcileDeviceAddNotAttachedCleansOrphansAndRetries(t *testing.T) {
	s, b, diskPath := newFakeQMPServer(t)
	inDeviceAdd := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s.setHandler(func(connIdx int, conn *net.UnixConn, cmd qmpCmd, s *fakeQMPServer) bool {
		if connIdx == 0 && cmd.Execute == "device_add" {
			close(inDeviceAdd)
			<-ctx.Done()
			// Device was NOT attached; drop without replying.
			return true
		}
		return false
	})

	errCh := make(chan error, 1)
	go func() { errCh <- b.Attach(ctx, "vm1", vm.Disk{Serial: "s1", Path: diskPath}) }()
	<-inDeviceAdd
	cancel()

	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Attach err = %v, want context.Canceled", err)
	}
	if errors.Is(err, vm.ErrAttached) || errors.Is(err, vm.ErrAttachUncertain) {
		t.Fatalf("Attach err = %v, did not expect ErrAttached or ErrAttachUncertain", err)
	}
	if p, n, f := s.state(); p != 0 || n != 0 || f != 0 {
		t.Fatalf("state after cleanup = periphs:%d nodes:%d fdsets:%d, want 0,0,0", p, n, f)
	}
	wantReconcile := []string{"qmp_capabilities", "qom-list", "blockdev-del", "remove-fd"}
	if got := s.connCmds(1); !slices.Equal(got, wantReconcile) {
		t.Fatalf("reconcile cmds = %v, want %v", got, wantReconcile)
	}

	// Retry attaches cleanly.
	if err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: "s1", Path: diskPath}); err != nil {
		t.Fatalf("retry Attach err = %v", err)
	}
	if p, n, f := s.state(); p != 1 || n != 1 || f != 1 {
		t.Fatalf("state after retry = periphs:%d nodes:%d fdsets:%d, want 1,1,1", p, n, f)
	}
}

func TestQMPReconcileBlockdevAddOrphanCleanup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		createNode bool
	}{
		{name: "node created before drop", createNode: true},
		{name: "node not created before drop", createNode: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b, diskPath := newFakeQMPServer(t)
			inBlockdev := make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			s.setHandler(func(connIdx int, conn *net.UnixConn, cmd qmpCmd, s *fakeQMPServer) bool {
				if connIdx == 0 && cmd.Execute == "blockdev-add" {
					if tc.createNode {
						name := cmd.Arguments["node-name"].(string)
						fileObj := cmd.Arguments["file"].(map[string]any)
						s.mu.Lock()
						s.nodes[name] = fakeBlockNode{NodeName: name, File: fileObj["filename"].(string)}
						s.mu.Unlock()
					}
					close(inBlockdev)
					<-ctx.Done()
					return true
				}
				return false
			})

			errCh := make(chan error, 1)
			go func() { errCh <- b.Attach(ctx, "vm1", vm.Disk{Serial: "s1", Path: diskPath}) }()
			<-inBlockdev
			cancel()

			err := <-errCh
			if !errors.Is(err, context.Canceled) || errors.Is(err, vm.ErrAttached) || errors.Is(err, vm.ErrAttachUncertain) {
				t.Fatalf("Attach err = %v, want clean context.Canceled", err)
			}
			if p, n, f := s.state(); p != 0 || n != 0 || f != 0 {
				t.Fatalf("state after cleanup = periphs:%d nodes:%d fdsets:%d, want 0,0,0", p, n, f)
			}
		})
	}
}

func TestQMPReconcileAddFDOrphanCleanupByOpaque(t *testing.T) {
	s, b, diskPath := newFakeQMPServer(t)
	inAddFD := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s.setHandler(func(connIdx int, conn *net.UnixConn, cmd qmpCmd, s *fakeQMPServer) bool {
		if connIdx == 0 && cmd.Execute == "add-fd" {
			opaque, _ := cmd.Arguments["opaque"].(string)
			s.mu.Lock()
			id := s.nextFDSet
			s.nextFDSet++
			s.fdsets[id] = fakeFD{ID: id, Opaque: opaque}
			s.mu.Unlock()
			close(inAddFD)
			<-ctx.Done()
			return true // drop before replying with fdset-id
		}
		return false
	})

	errCh := make(chan error, 1)
	go func() { errCh <- b.Attach(ctx, "vm1", vm.Disk{Serial: "s1", Path: diskPath}) }()
	<-inAddFD
	cancel()

	err := <-errCh
	if !errors.Is(err, context.Canceled) || errors.Is(err, vm.ErrAttached) || errors.Is(err, vm.ErrAttachUncertain) {
		t.Fatalf("Attach err = %v, want clean context.Canceled", err)
	}
	if p, n, f := s.state(); p != 0 || n != 0 || f != 0 {
		t.Fatalf("state after cleanup = periphs:%d nodes:%d fdsets:%d, want 0,0,0", p, n, f)
	}
}

func TestQMPReconcileTimeoutReturnsUncertainThenRetryCleansAndAttaches(t *testing.T) {
	s, b, diskPath := newFakeQMPServer(t)
	inDeviceAdd := make(chan struct{})
	releaseConn2 := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseConn2) }) }
	t.Cleanup(release)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s.setHandler(func(connIdx int, conn *net.UnixConn, cmd qmpCmd, s *fakeQMPServer) bool {
		if connIdx == 0 && cmd.Execute == "device_add" {
			close(inDeviceAdd)
			<-ctx.Done()
			return true
		}
		if connIdx == 1 && cmd.Execute == "qom-list" {
			// Hang reconcile connection beyond bounded reconcileTimeout.
			<-releaseConn2
			return true
		}
		return false
	})

	errCh := make(chan error, 1)
	go func() { errCh <- b.Attach(ctx, "vm1", vm.Disk{Serial: "s1", Path: diskPath}) }()
	<-inDeviceAdd
	cancel()

	err := <-errCh
	if !errors.Is(err, context.Canceled) || !errors.Is(err, vm.ErrAttachUncertain) {
		t.Fatalf("Attach err = %v, want context.Canceled + vm.ErrAttachUncertain", err)
	}
	if !b.isAttachUncertain(b.guests["vm1"], "s1") {
		t.Fatal("expected guest serial to be marked uncertain")
	}

	// While QEMU is still unreachable/canceled on retry, uncertain state must be preserved.
	preCanceled, preCancel := context.WithCancel(t.Context())
	preCancel()
	if err := b.Attach(preCanceled, "vm1", vm.Disk{Serial: "s1", Path: diskPath}); !errors.Is(err, vm.ErrAttachUncertain) {
		t.Fatalf("pre-canceled retry err = %v, want vm.ErrAttachUncertain", err)
	}

	// Release the hung reconcile connection so QEMU serves retry on conn 2.
	release()
	if err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: "s1", Path: diskPath}); err != nil {
		t.Fatalf("retry Attach err = %v", err)
	}
	if b.isAttachUncertain(b.guests["vm1"], "s1") {
		t.Fatal("expected uncertain flag to be cleared after clean retry")
	}
	if p, n, f := s.state(); p != 1 || n != 1 || f != 1 {
		t.Fatalf("state after retry = periphs:%d nodes:%d fdsets:%d, want 1,1,1", p, n, f)
	}
}

func TestQMPReconcileBusyBlockdevDelPreservesFDAndReturnsUncertain(t *testing.T) {
	s, b, diskPath := newFakeQMPServer(t)
	inDeviceAdd := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s.setHandler(func(connIdx int, conn *net.UnixConn, cmd qmpCmd, s *fakeQMPServer) bool {
		if connIdx == 0 && cmd.Execute == "device_add" {
			close(inDeviceAdd)
			<-ctx.Done()
			return true
		}
		if connIdx == 1 && cmd.Execute == "blockdev-del" {
			writeQMP(conn, `{"error":{"class":"GenericError","desc":"Node 'port0-s1' is busy: node is in use"}}`)
			return true
		}
		return false
	})

	errCh := make(chan error, 1)
	go func() { errCh <- b.Attach(ctx, "vm1", vm.Disk{Serial: "s1", Path: diskPath}) }()
	<-inDeviceAdd
	cancel()

	err := <-errCh
	if !errors.Is(err, context.Canceled) || !errors.Is(err, vm.ErrAttachUncertain) {
		t.Fatalf("Attach err = %v, want context.Canceled + vm.ErrAttachUncertain", err)
	}
	if p, n, f := s.state(); p != 0 || n != 1 || f != 1 {
		t.Fatalf("expected node and fdset preserved when blockdev-del is busy, got periphs:%d nodes:%d fdsets:%d", p, n, f)
	}
	if slices.Contains(s.connCmds(1), "remove-fd") {
		t.Fatalf("must not call remove-fd when blockdev-del failed: %v", s.connCmds(1))
	}
}

func TestQMPRetryAfterRestartCleansDuplicateOrphanNodeAndFD(t *testing.T) {
	s, b, diskPath := newFakeQMPServer(t)
	// Simulate an orphan node and fdset left behind before an agent restart.
	s.mu.Lock()
	s.fdsets[9] = fakeFD{ID: 9, Opaque: "runherd:s1:stale"}
	s.nextFDSet = 10
	s.nodes["port0-s1"] = fakeBlockNode{NodeName: "port0-s1", File: "/dev/fdset/9"}
	s.mu.Unlock()

	if err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: "s1", Path: diskPath}); err != nil {
		t.Fatalf("Attach err = %v", err)
	}
	if p, n, f := s.state(); p != 1 || n != 1 || f != 1 {
		t.Fatalf("state = periphs:%d nodes:%d fdsets:%d, want 1,1,1", p, n, f)
	}
	s.mu.Lock()
	_, staleFD := s.fdsets[9]
	_, newFD := s.fdsets[10]
	s.mu.Unlock()
	if staleFD || !newFD {
		t.Fatalf("expected stale fdset 9 removed and new fdset 10 kept: stale=%v new=%v", staleFD, newFD)
	}
}

func TestQMPAlreadyAttachedAndLateTransportDrop(t *testing.T) {
	t.Run("qom-list already attached with live ctx is idempotent", func(t *testing.T) {
		s, b, diskPath := newFakeQMPServer(t)
		s.mu.Lock()
		s.peripherals["port0-s1"] = true
		s.mu.Unlock()

		if err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: "s1", Path: diskPath}); err != nil {
			t.Fatalf("Attach err = %v, want nil", err)
		}
		if got := s.connCmds(0); !slices.Equal(got, []string{"qmp_capabilities", "qom-list"}) {
			t.Fatalf("cmds = %v, want [qmp_capabilities qom-list]", got)
		}
	})

	t.Run("device_add reply arrives as ctx cancels returns ErrAttached", func(t *testing.T) {
		s, b, diskPath := newFakeQMPServer(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.setHandler(func(connIdx int, conn *net.UnixConn, cmd qmpCmd, s *fakeQMPServer) bool {
			if cmd.Execute == "device_add" {
				id := cmd.Arguments["id"].(string)
				s.mu.Lock()
				s.peripherals[id] = true
				s.mu.Unlock()
				// Cancel after the device is attached, before the client can
				// finish successfully on another CPU.
				cancel()
				writeQMP(conn, `{"return":{}}`)
				return true
			}
			return false
		})
		err := b.Attach(ctx, "vm1", vm.Disk{Serial: "s1", Path: diskPath})
		if !errors.Is(err, context.Canceled) || !errors.Is(err, vm.ErrAttached) {
			t.Fatalf("Attach err = %v, want context.Canceled + vm.ErrAttached", err)
		}
		if p, n, f := s.state(); p != 1 || n != 1 || f != 1 {
			t.Fatalf("state = periphs:%d nodes:%d fdsets:%d, want 1,1,1", p, n, f)
		}
		// Depending on goroutine scheduling, either device_add's reply was read
		// before deadline took effect (no reconcile needed) or reconcile ran
		// qom-list and confirmed attachment without deleting node/fdset.
		if got := s.connCmds(1); len(got) != 0 && !slices.Equal(got, []string{"qmp_capabilities", "qom-list"}) {
			t.Fatalf("unexpected reconcile cmds: %v", got)
		}
	})

	t.Run("transport drop during device_add confirmed attached with live ctx succeeds", func(t *testing.T) {
		s, b, diskPath := newFakeQMPServer(t)
		s.setHandler(func(connIdx int, conn *net.UnixConn, cmd qmpCmd, s *fakeQMPServer) bool {
			if connIdx == 0 && cmd.Execute == "device_add" {
				id := cmd.Arguments["id"].(string)
				s.mu.Lock()
				s.peripherals[id] = true
				s.mu.Unlock()
				// Drop connection before sending the reply; reconcile confirms it attached.
				_ = conn.Close()
				return true
			}
			return false
		})
		if err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: "s1", Path: diskPath}); err != nil {
			t.Fatalf("Attach err = %v, want nil", err)
		}
		if p, n, f := s.state(); p != 1 || n != 1 || f != 1 {
			t.Fatalf("state = periphs:%d nodes:%d fdsets:%d, want 1,1,1", p, n, f)
		}
		if got := s.connCmds(1); !slices.Equal(got, []string{"qmp_capabilities", "qom-list"}) {
			t.Fatalf("reconcile cmds = %v, want [qmp_capabilities qom-list]", got)
		}
	})
}

func TestQMPHelpers(t *testing.T) {
	if !containsFDSet("/dev/fdset/1", 1) || containsFDSet("/dev/fdset/10", 1) || !containsFDSet("/dev/fdset/10", 10) {
		t.Fatal("containsFDSet boundary check failed")
	}
	if !isOrphanNodeForSerial("port0-rh123", "rh123") || isOrphanNodeForSerial("#block1-rh123", "rh123") || isOrphanNodeForSerial("disk-rh123", "rh123") {
		t.Fatal("isOrphanNodeForSerial check failed")
	}
	qErr := &qmpError{command: "blockdev-del", desc: "Cannot find device=port0-s1 nor node-name=port0-s1"}
	if !isNodeNotFound(qErr) || isNodeNotFound(errors.New("not found")) {
		t.Fatal("isNodeNotFound must match qmpError only")
	}
	if !isFDSetNotFound(&qmpError{command: "remove-fd", desc: "File descriptor named 'fdset-id=7' has not been found"}) || isFDSetNotFound(errors.New("not found")) {
		t.Fatal("isFDSetNotFound must match qmpError only")
	}
	if !isDuplicateNode(&qmpError{command: "blockdev-add", desc: "Duplicate nodes with node-name 'port0-s1'"}) || isDuplicateNode(errors.New("already exists")) {
		t.Fatal("isDuplicateNode must match qmpError only")
	}
}

func TestQMPAddFDRequiresSetID(t *testing.T) {
	s, b, path := newFakeQMPServer(t)
	s.setHandler(func(_ int, conn *net.UnixConn, cmd qmpCmd, _ *fakeQMPServer) bool {
		if cmd.Execute != "add-fd" {
			return false
		}
		writeQMP(conn, `{"return":{}}`)
		return true
	})
	if err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: "s1", Path: path}); err == nil {
		t.Fatal("attached a disk without an fdset ID")
	}
	for _, cmd := range s.connCmds(0) {
		if cmd == "blockdev-add" || cmd == "device_add" {
			t.Fatal("used an unknown fdset")
		}
	}
}

func TestQMPSerialValidation(t *testing.T) {
	s, b, path := newFakeQMPServer(t)
	badSerials := []string{"", "a:b", "a-b", "a/b", "../a", "s 1", "123456789012345678901"}
	for _, serial := range badSerials {
		if err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: serial, Path: path}); err == nil {
			t.Errorf("Attach accepted invalid serial %q", serial)
		}
	}
	if len(s.connCmds(0)) != 0 {
		t.Fatalf("invalid serial should fail before connecting to QMP, cmds=%v", s.connCmds(0))
	}
	m, err := connect(t.Context(), s.sock, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	if err := m.greet(); err != nil {
		t.Fatal(err)
	}
	for _, serial := range badSerials {
		if err := m.attach(vm.Disk{Serial: serial, Path: path}); err == nil {
			t.Errorf("monitor.attach accepted invalid serial %q", serial)
		}
	}
	m.close()
	// Boundary valid serials (1 char and 20 chars) succeed.
	for _, serial := range []string{"A", "AbCd0123456789012345"} {
		if err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: serial, Path: path}); err != nil {
			t.Errorf("Attach rejected valid serial %q: %v", serial, err)
		}
	}
}

func TestQMPAlreadyAttachedCleansOrphansAndPreservesUncertainOnFailure(t *testing.T) {
	t.Run("uncertain retry when already attached cleans orphan node and fdset while keeping live device", func(t *testing.T) {
		s, b, path := newFakeQMPServer(t)
		s.mu.Lock()
		s.fdsets[1] = fakeFD{ID: 1, Opaque: "runherd:s1:live"}
		s.fdsets[2] = fakeFD{ID: 2, Opaque: "runherd:s1:orphan"}
		s.nodes["port0-s1"] = fakeBlockNode{NodeName: "port0-s1", File: "/dev/fdset/1"}
		s.nodes["port1-s1"] = fakeBlockNode{NodeName: "port1-s1", File: "/dev/fdset/2"}
		s.peripherals["port0-s1"] = true
		s.mu.Unlock()
		b.setAttachUncertain(b.guests["vm1"], "s1", true)

		if err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: "s1", Path: path}); err != nil {
			t.Fatalf("Attach err = %v, want nil", err)
		}
		if b.isAttachUncertain(b.guests["vm1"], "s1") {
			t.Fatal("expected uncertain cleared after orphan cleanup succeeded")
		}
		if p, n, f := s.state(); p != 1 || n != 1 || f != 1 {
			t.Fatalf("state = periphs:%d nodes:%d fdsets:%d, want 1,1,1", p, n, f)
		}
	})

	t.Run("uncertain retry when already attached keeps uncertain if orphan cleanup fails", func(t *testing.T) {
		s, b, path := newFakeQMPServer(t)
		s.mu.Lock()
		s.fdsets[1] = fakeFD{ID: 1, Opaque: "runherd:s1:live"}
		s.fdsets[2] = fakeFD{ID: 2, Opaque: "runherd:s1:orphan"}
		s.nodes["port0-s1"] = fakeBlockNode{NodeName: "port0-s1", File: "/dev/fdset/1"}
		s.nodes["port1-s1"] = fakeBlockNode{NodeName: "port1-s1", File: "/dev/fdset/2"}
		s.peripherals["port0-s1"] = true
		s.mu.Unlock()
		b.setAttachUncertain(b.guests["vm1"], "s1", true)

		s.setHandler(func(_ int, conn *net.UnixConn, cmd qmpCmd, _ *fakeQMPServer) bool {
			if cmd.Execute == "blockdev-del" && cmd.Arguments["node-name"] == "port1-s1" {
				writeQMP(conn, `{"error":{"class":"GenericError","desc":"Node 'port1-s1' is busy"}}`)
				return true
			}
			return false
		})
		err := b.Attach(t.Context(), "vm1", vm.Disk{Serial: "s1", Path: path})
		if !errors.Is(err, vm.ErrAttached) || !errors.Is(err, vm.ErrAttachUncertain) {
			t.Fatalf("Attach err = %v, want ErrAttached + ErrAttachUncertain", err)
		}
		if !b.isAttachUncertain(b.guests["vm1"], "s1") {
			t.Fatal("expected uncertain preserved when orphan cleanup failed")
		}
	})

	t.Run("reconcile already attached keeps uncertain when orphan deleteNode or removeFDSet fails", func(t *testing.T) {
		for _, failCmd := range []string{"blockdev-del", "remove-fd"} {
			t.Run(failCmd, func(t *testing.T) {
				s, b, _ := newFakeQMPServer(t)
				s.mu.Lock()
				s.peripherals["port0-s1"] = true
				s.nodes["port0-s1"] = fakeBlockNode{NodeName: "port0-s1", File: "/dev/fdset/1"}
				s.nodes["port1-s1"] = fakeBlockNode{NodeName: "port1-s1", File: "/dev/fdset/2"}
				s.fdsets[1] = fakeFD{ID: 1, Opaque: "runherd:s1:live"}
				s.fdsets[2] = fakeFD{ID: 2, Opaque: "runherd:s1:orphan"}
				s.mu.Unlock()
				s.setHandler(func(_ int, conn *net.UnixConn, cmd qmpCmd, _ *fakeQMPServer) bool {
					if cmd.Execute == failCmd {
						writeQMP(conn, `{"error":{"class":"GenericError","desc":"busy"}}`)
						return true
					}
					return false
				})
				rm, err := connect(t.Context(), s.sock, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer rm.close()
				if err := rm.greet(); err != nil {
					t.Fatal(err)
				}
				attempt := &attachAttempt{
					opaque:   "runherd:s1:orphan",
					nodeName: "port1-s1",
					nodeSent: true,
					fdSent:   true,
					fdKnown:  true,
					fdsetID:  2,
				}
				err = reconcileWithMonitor(rm, vm.Disk{Serial: "s1"}, attempt, errors.New("transport drop"))
				if !errors.Is(err, vm.ErrAttached) || !errors.Is(err, vm.ErrAttachUncertain) {
					t.Fatalf("reconcile err = %v, want ErrAttached + ErrAttachUncertain", err)
				}
				_ = b
			})
		}
	})
}
