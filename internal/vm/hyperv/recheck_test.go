package hyperv

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func waitCh(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func waitServers(t *testing.T, d *dnsForwarder) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		d.serveWG.Wait()
		close(done)
	}()
	waitCh(t, done, "DNS server goroutines to finish")
}

func TestDNSForwarderUnexpectedExitTriggersReopen(t *testing.T) {
	for _, tc := range []struct {
		name      string
		returnErr error
	}{
		{name: "error_exit", returnErr: errors.New("socket broken")},
		{name: "nil_exit", returnErr: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := testBackend(t)
			port := freePort(t, b.host)
			d := newDNSForwarder(t.Context(), b, port)
			defer d.close()

			crashUDP := make(chan struct{})
			exited := make(chan struct{})
			var exitedOnce sync.Once
			var calls atomic.Int32
			d.activateFn = func(s *dns.Server) error {
				n := calls.Add(1)
				if n == 1 {
					s.NotifyStartedFunc()
					<-crashUDP
					_ = s.PacketConn.Close()
					return tc.returnErr
				}
				return s.ActivateAndServe()
			}
			if err := d.reopen(); err != nil {
				t.Fatal(err)
			}
			b.mu.Lock()
			b.dns = d
			b.reopenDNS = false
			b.mu.Unlock()

			origOnExit := d.onExit
			d.mu.Lock()
			d.onExit = func() {
				origOnExit()
				exitedOnce.Do(func() { close(exited) })
			}
			d.mu.Unlock()

			close(crashUDP)
			waitCh(t, exited, "unexpected DNS exit notification")

			b.mu.Lock()
			reopenFlag := b.reopenDNS
			b.mu.Unlock()
			if !reopenFlag || !d.needsReopen() {
				t.Fatalf("expected reopenDNS=true and needsReopen=true, got %v / %v", reopenFlag, d.needsReopen())
			}

			// Next reopenPending must recover DNS and clear both flags.
			if err := b.reopenPending(); err != nil {
				t.Fatalf("reopenPending failed: %v", err)
			}
			b.mu.Lock()
			reopenFlag = b.reopenDNS
			b.mu.Unlock()
			if reopenFlag || d.needsReopen() {
				t.Fatalf("expected flags cleared after reopenPending, got %v / %v", reopenFlag, d.needsReopen())
			}
		})
	}
}

func TestDNSForwarderOldGenAndIntendedShutdownSafe(t *testing.T) {
	b, _ := testBackend(t)
	port := freePort(t, b.host)
	d := newDNSForwarder(t.Context(), b, port)
	defer d.close()

	var notifyCount atomic.Int32
	oldHandled := make(chan struct{})
	var oldOnce sync.Once
	d.mu.Lock()
	d.onExit = func() { notifyCount.Add(1) }
	d.onDone = func(gen uint64) {
		if gen == 1 {
			oldOnce.Do(func() { close(oldHandled) })
		}
	}
	d.mu.Unlock()

	releaseOld := make(chan struct{})
	var oldPC net.PacketConn
	var calls atomic.Int32
	d.activateFn = func(s *dns.Server) error {
		n := calls.Add(1)
		if n == 1 {
			oldPC = s.PacketConn
			s.NotifyStartedFunc()
			<-releaseOld
			return errors.New("old generation exit")
		}
		return s.ActivateAndServe()
	}
	if err := d.reopen(); err != nil {
		t.Fatal(err)
	}
	// Release the port from gen 1 while keeping gen 1's goroutine blocked so we
	// verify its delayed exit after gen 2 starts does not trigger reopen.
	_ = oldPC.Close()
	d.activateFn = nil
	if err := d.reopen(); err != nil {
		t.Fatal(err)
	}
	close(releaseOld)
	waitCh(t, oldHandled, "old generation DNS exit handling")
	if notifyCount.Load() != 0 || d.needsReopen() {
		t.Fatalf("old generation exit triggered reopen: count=%d needsReopen=%v", notifyCount.Load(), d.needsReopen())
	}

	// Intended close must also not trigger reopen.
	if err := d.close(); err != nil {
		t.Fatal(err)
	}
	waitServers(t, d)
	if notifyCount.Load() != 0 || d.needsReopen() {
		t.Fatalf("intended close triggered reopen: count=%d needsReopen=%v", notifyCount.Load(), d.needsReopen())
	}
}

func TestDNSForwarderStartupRollbackDoesNotNotify(t *testing.T) {
	b, _ := testBackend(t)
	port := freePort(t, b.host)
	d := newDNSForwarder(t.Context(), b, port)
	defer d.close()

	var notifyCount atomic.Int32
	d.mu.Lock()
	d.onExit = func() { notifyCount.Add(1) }
	d.mu.Unlock()

	var calls atomic.Int32
	d.activateFn = func(s *dns.Server) error {
		if calls.Add(1) == 1 {
			return s.ActivateAndServe()
		}
		return errors.New("tcp failed before start")
	}
	if err := d.reopen(); err == nil {
		t.Fatal("expected reopen failure when TCP fails to start")
	}
	waitServers(t, d)
	if notifyCount.Load() != 0 {
		t.Fatalf("startup rollback triggered spurious onExit: count=%d", notifyCount.Load())
	}
}

func TestReopenPendingPreservesConcurrentDNSExit(t *testing.T) {
	b, _ := testBackend(t)
	port := freePort(t, b.host)
	d := newDNSForwarder(t.Context(), b, port)
	defer d.close()

	var calls atomic.Int32
	exitHandled := make(chan struct{})
	var exitOnce sync.Once
	d.mu.Lock()
	d.onDone = func(gen uint64) {
		if gen == 1 {
			exitOnce.Do(func() { close(exitHandled) })
		}
	}
	d.mu.Unlock()
	d.activateFn = func(s *dns.Server) error {
		if calls.Add(1) == 1 {
			s.NotifyStartedFunc()
			_ = s.PacketConn.Close()
			return errors.New("immediate crash after start")
		}
		return s.ActivateAndServe()
	}
	b.mu.Lock()
	b.dns = d
	b.reopenDNS = true
	b.mu.Unlock()

	_ = b.reopenPending()
	waitCh(t, exitHandled, "concurrent DNS exit handling")
	b.mu.Lock()
	flag := b.reopenDNS
	b.mu.Unlock()
	if !flag && !d.needsReopen() {
		t.Fatal("concurrent DNS exit right after reopen was lost")
	}
}

type racePacketConn struct {
	net.PacketConn
	closes atomic.Int32
	mu     sync.Mutex
	closed bool
}

func (c *racePacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, errors.New("closed")
}

func (c *racePacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }
func (c *racePacketConn) Close() error {
	c.closes.Add(1)
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}
func (c *racePacketConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *racePacketConn) SetDeadline(time.Time) error      { return nil }
func (c *racePacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *racePacketConn) SetWriteDeadline(time.Time) error { return nil }

func TestServeDHCPAlwaysClosesConn(t *testing.T) {
	for range 200 {
		ctx, cancel := context.WithCancel(t.Context())
		pc := &racePacketConn{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			serveDHCP(ctx, pc, testLease)
		}()
		cancel()
		<-done
		if got := pc.closes.Load(); got != 1 {
			t.Fatalf("conn.Close called %d times, want exactly 1", got)
		}
	}
}
