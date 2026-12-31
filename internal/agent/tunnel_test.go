package agent

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm/vmtest"
)

type dialCaptureBackend struct {
	*vmtest.Backend
	dialFn func(ctx context.Context, id string, port int) (net.Conn, error)
}

func (b *dialCaptureBackend) Dial(ctx context.Context, id string, port int) (net.Conn, error) {
	return b.dialFn(ctx, id, port)
}

func tcpLoopbackPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan *net.TCPConn, 1)
	go func() {
		c, err := ln.AcceptTCP()
		if err == nil {
			accepted <- c
		}
	}()
	c, err := net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	s := <-accepted
	t.Cleanup(func() { c.Close(); s.Close() })
	return c, s
}

func TestBufferedConnCloseWrite(t *testing.T) {
	t.Parallel()
	c, s := tcpLoopbackPair(t)
	bc := &bufferedConn{Conn: c, r: bufio.NewReader(c)}
	if _, err := io.WriteString(bc, "hi"); err != nil {
		t.Fatal(err)
	}
	if err := bc.CloseWrite(); err != nil {
		t.Fatalf("bufferedConn(TCP).CloseWrite() = %v", err)
	}
	_ = s.SetDeadline(time.Now().Add(2 * time.Second))
	got, err := io.ReadAll(s)
	if err != nil || string(got) != "hi" {
		t.Fatalf("peer got (%q, %v), want (\"hi\", nil)", got, err)
	}
	if _, err := io.WriteString(s, "bye"); err != nil {
		t.Fatalf("reverse write failed: %v", err)
	}
	if err := s.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(bc)
	if err != nil || string(got) != "bye" {
		t.Fatalf("bufferedConn got (%q, %v), want (\"bye\", nil)", got, err)
	}

	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	bp := &bufferedConn{Conn: p1, r: bufio.NewReader(p1)}
	if err := bp.CloseWrite(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("bufferedConn(pipe).CloseWrite() = %v, want ErrUnsupported", err)
	}
}

func TestOpenTunnelSkipsMissingOrEndingInstance(t *testing.T) {
	t.Parallel()
	var dialed atomic.Int32
	b := &dialCaptureBackend{
		Backend: &vmtest.Backend{},
		dialFn: func(ctx context.Context, id string, port int) (net.Conn, error) {
			dialed.Add(1)
			return nil, errors.New("should not dial")
		},
	}
	a := &Agent{
		Options:   Options{Log: slog.New(slog.DiscardHandler), Backend: b},
		instances: map[string]*instance{},
		tunnels:   map[string]bool{},
	}
	a.tunnels["t-missing"] = true
	a.openTunnel(t.Context(), api.TunnelOffer{ID: "t-missing", Instance: "missing", Port: 22})

	ending := &instance{
		record: record{Spec: api.InstanceSpec{ID: "ending"}, Unwanted: true},
		done:   make(chan struct{}),
	}
	close(ending.done)
	a.instances["ending"] = ending
	a.tunnels["t-ending"] = true
	a.openTunnel(t.Context(), api.TunnelOffer{ID: "t-ending", Instance: "ending", Port: 22})

	if got := dialed.Load(); got != 0 {
		t.Fatalf("dialed %d times for missing/ending instances, want 0", got)
	}
	if len(a.tunnels) != 0 {
		t.Fatalf("tunnels map not cleaned up: %v", a.tunnels)
	}
}

func TestOpenTunnelBoundsGuestDialAndCancelsOnInstanceDone(t *testing.T) {
	t.Parallel()
	l := join(t)
	guestClient, guestServer := tcpLoopbackPair(t)
	defer guestServer.Close()

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{*l.cert},
		NextProtos:   []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	serverReady := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+api.TunnelProtocol+"\r\n\r\n")
		close(serverReady)
		<-release
	}()

	var gotGuestBudget time.Duration
	b := &dialCaptureBackend{
		Backend: &vmtest.Backend{},
		dialFn: func(ctx context.Context, id string, port int) (net.Conn, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Error("Backend.Dial called without a deadline")
			} else {
				gotGuestBudget = time.Until(dl)
			}
			return guestClient, nil
		},
	}
	link := &Link{
		tls: &tls.Config{InsecureSkipVerify: true},
		id:  &Identity{Servers: []string{"https://" + ln.Addr().String()}},
	}
	a := &Agent{
		Options:   Options{Log: slog.New(slog.DiscardHandler), Link: link, Backend: b},
		instances: map[string]*instance{},
		tunnels:   map[string]bool{},
	}
	inst := &instance{
		record: record{Spec: api.InstanceSpec{ID: "ins-1"}},
		done:   make(chan struct{}),
	}
	a.instances["ins-1"] = inst
	a.tunnels["tun-1"] = true

	exited := make(chan struct{})
	go func() {
		defer close(exited)
		a.openTunnel(t.Context(), api.TunnelOffer{ID: "tun-1", Instance: "ins-1", Port: 22})
	}()

	select {
	case <-serverReady:
	case <-time.After(3 * time.Second):
		t.Fatal("tunnel did not connect to server")
	}
	if gotGuestBudget <= 0 || gotGuestBudget > tunnelGuestDialMax+time.Second {
		t.Fatalf("guest dial budget = %s, want (0, %s]", gotGuestBudget, tunnelGuestDialMax)
	}

	// Closing inst.done must tear down the established splice promptly.
	inst.cancel()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("openTunnel did not exit when instance done closed")
	}
	_ = guestServer.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := guestServer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("guest connection stayed open after instance done: %v", err)
	}
	a.mu.Lock()
	remaining := len(a.tunnels)
	a.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("tunnels map not cleaned up: %d remaining", remaining)
	}
}

func TestSplicePreservesHalfClose(t *testing.T) {
	t.Parallel()
	xClient, xServer := tcpLoopbackPair(t)
	yClient, yServer := tcpLoopbackPair(t)

	done := make(chan struct{})
	go func() {
		defer close(done)
		splice(t.Context(), xServer, yClient)
	}()

	if _, err := io.WriteString(xClient, "hello"); err != nil {
		t.Fatal(err)
	}
	if err := xClient.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = yServer.SetDeadline(time.Now().Add(3 * time.Second))
	got, err := io.ReadAll(yServer)
	if err != nil || string(got) != "hello" {
		t.Fatalf("yServer got (%q, %v), want (\"hello\", nil)", got, err)
	}
	time.Sleep(30 * time.Millisecond)
	if _, err := io.WriteString(yServer, "world"); err != nil {
		t.Fatalf("reverse write failed after half-close: %v", err)
	}
	if err := yServer.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = xClient.SetDeadline(time.Now().Add(3 * time.Second))
	got, err = io.ReadAll(xClient)
	if err != nil || string(got) != "world" {
		t.Fatalf("xClient got (%q, %v), want (\"world\", nil)", got, err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("splice did not wait/exit after both sides closed")
	}
}
