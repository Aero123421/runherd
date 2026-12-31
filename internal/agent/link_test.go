package agent

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm/vmtest"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(r *http.Request, code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Status:     http.StatusText(code),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}
}

func TestParseServerURL(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		wantAddr string
		wantErr  bool
	}{
		{"https://server.example", "server.example:443", false},
		{"https://server.example/", "server.example:443", false},
		{"https://server.example/prefix/", "server.example:443", false},
		{"HTTP://server.example", "server.example:80", false},
		{"https://server.example:7443/prefix", "server.example:7443", false},
		{"https://[2001:db8::1]", "[2001:db8::1]:443", false},
		{"https://[::1]/runherd/", "[::1]:443", false},
		{"https://[2001:db8::1]:7443/", "[2001:db8::1]:7443", false},
		{"https://", "", true},
		{"ftp://server.example", "", true},
		{"/relative", "", true},
		{"", "", true},
	} {
		_, addr, err := parseServerURL(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseServerURL(%q): err=%v, wantErr=%v", tc.raw, err, tc.wantErr)
			continue
		}
		if addr != tc.wantAddr {
			t.Errorf("parseServerURL(%q): addr=%q, want %q", tc.raw, addr, tc.wantAddr)
		}
	}
}

func TestLinkLocalAddr(t *testing.T) {
	for _, tc := range []struct {
		name    string
		servers []string
		want    netip.Addr
		wantErr bool
	}{
		{"ipv4 default https port", []string{"https://127.0.0.1"}, netip.MustParseAddr("127.0.0.1"), false},
		{"ipv4 default http port with path", []string{"http://127.0.0.1/runherd/"}, netip.MustParseAddr("127.0.0.1"), false},
		{"ipv4 explicit port", []string{"https://127.0.0.1:7443/"}, netip.MustParseAddr("127.0.0.1"), false},
		{"ipv4-mapped ipv6 unmapped", []string{"https://[::ffff:127.0.0.1]"}, netip.MustParseAddr("127.0.0.1"), false},
		{"fallback past invalid URL", []string{"ftp://no-port", "https://", "https://127.0.0.1/sub/"}, netip.MustParseAddr("127.0.0.1"), false},
		{"fallback past undialable port", []string{"https://127.0.0.1:99999", "https://127.0.0.1/sub/"}, netip.MustParseAddr("127.0.0.1"), false},
		{"empty servers", nil, netip.Addr{}, true},
		{"all invalid", []string{"ftp://no-port", "https://"}, netip.Addr{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &Link{id: &Identity{Servers: tc.servers}}
			got, err := l.LocalAddr()
			if (err != nil) != tc.wantErr {
				t.Fatalf("LocalAddr(%v): err=%v, wantErr=%v", tc.servers, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("LocalAddr(%v): got %v, want %v", tc.servers, got, tc.want)
			}
		})
	}

	// IPv6 loopback may be disabled in some environments; assert cleanly either way.
	l := &Link{id: &Identity{Servers: []string{"https://[::1]/prefix/"}}}
	if got, err := l.LocalAddr(); err == nil && got != netip.MustParseAddr("::1") {
		t.Fatalf("IPv6 loopback LocalAddr: got %v, want ::1", got)
	}
}

func TestTunnelURL(t *testing.T) {
	for _, tc := range []struct {
		base string
		id   string
		want string
	}{
		{"https://server.example", "tun-1", "https://server.example/agent/v1/tunnels/tun-1"},
		{"https://server.example/", "tun-1", "https://server.example/agent/v1/tunnels/tun-1"},
		{"https://server.example///", "tun-1", "https://server.example/agent/v1/tunnels/tun-1"},
		{"https://server.example/runherd", "tun-1", "https://server.example/runherd/agent/v1/tunnels/tun-1"},
		{"https://server.example/runherd/", "tun-1", "https://server.example/runherd/agent/v1/tunnels/tun-1"},
		{"https://server.example/runherd/?a=1#frag", "tun-1", "https://server.example/runherd/agent/v1/tunnels/tun-1"},
		{"https://[2001:db8::1]:7443/prefix/", "tun-1", "https://[2001:db8::1]:7443/prefix/agent/v1/tunnels/tun-1"},
		{"https://server.example/a%2Fb/", "x/y", "https://server.example/a%2Fb/agent/v1/tunnels/x%2Fy"},
		{"https://server.example/", "tun 1%2", "https://server.example/agent/v1/tunnels/tun%201%252"},
	} {
		u, err := url.Parse(tc.base)
		if err != nil {
			t.Fatal(err)
		}
		if got := tunnelURL(u, tc.id); got != tc.want {
			t.Errorf("tunnelURL(%q, %q): got %q, want %q", tc.base, tc.id, got, tc.want)
		}
	}
}

func TestDialTunnelPathAndFallback(t *testing.T) {
	var gotPath atomic.Value
	l := join(t)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{*l.cert},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{
				Certificates: []tls.Certificate{*l.cert},
				NextProtos:   []string{"http/1.1"},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return
		}
		gotPath.Store(req.URL.RequestURI())
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+api.TunnelProtocol+"\r\n\r\nhello")
	}()

	fake := &Link{
		tls: &tls.Config{InsecureSkipVerify: true},
		id:  &Identity{Servers: []string{"http://" + ln.Addr().String(), "https://" + ln.Addr().String() + "/prefix/"}},
	}
	conn, err := fake.dialTunnel(t.Context(), "t/1")
	if err != nil {
		t.Fatalf("dialTunnel failed: %v", err)
	}
	defer conn.Close()
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("tunnel payload: %q, %v", buf, err)
	}
	if got := gotPath.Load(); got != "/prefix/agent/v1/tunnels/t%2F1" {
		t.Fatalf("tunnel request URI: got %v, want /prefix/agent/v1/tunnels/t%%2F1", got)
	}

	// Trailing slash on root URL must not produce "//agent/v1/tunnels/...".
	ln2, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{*l.cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	var rootURI atomic.Value
	go func() {
		conn, err := ln2.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return
		}
		rootURI.Store(req.URL.RequestURI())
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+api.TunnelProtocol+"\r\n\r\n")
	}()
	fake.id = &Identity{Servers: []string{"https://" + ln2.Addr().String() + "/"}}
	conn2, err := fake.dialTunnel(t.Context(), "tun-2")
	if err != nil {
		t.Fatalf("dialTunnel root trailing slash: %v", err)
	}
	conn2.Close()
	if got := rootURI.Load(); got != "/agent/v1/tunnels/tun-2" {
		t.Fatalf("root tunnel URI: got %v, want /agent/v1/tunnels/tun-2", got)
	}
}

func TestSyncHangingFirstServerFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			s1 = "https://one.example:7443"
			s2 = "https://two.example:7443"
		)
		var mu sync.Mutex
		var hits []string
		var waits []int
		l := &Link{
			id: &Identity{Servers: []string{s1, s2}},
			http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var req api.SyncRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				host := r.URL.Scheme + "://" + r.URL.Host
				mu.Lock()
				hits = append(hits, host)
				waits = append(waits, req.WaitSeconds)
				mu.Unlock()
				if host == s1 {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return jsonResp(r, http.StatusOK, `{"revision":"rev-2"}`), nil
			})},
		}

		// Standard Agent.poll budget (MaxPoll + 20s = 45s) with WaitSeconds = 25s:
		// s1 times out at 30s and s2 answers inside the very same Sync call with clamped wait,
		// without mutating a caller-owned SyncRequest pointer.
		ctx, cancel := context.WithTimeout(t.Context(), api.MaxPoll+20*time.Second)
		defer cancel()
		req := &api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: int(api.MaxPoll / time.Second)}
		var resp api.SyncResponse
		start := time.Now()
		_, err := l.Do(ctx, http.MethodPost, "/agent/v1/sync", req, &resp)
		if err != nil {
			t.Fatalf("Sync failed: %v", err)
		}
		if req.WaitSeconds != int(api.MaxPoll/time.Second) {
			t.Fatalf("caller SyncRequest mutated: WaitSeconds=%d", req.WaitSeconds)
		}
		if resp.Revision != "rev-2" {
			t.Fatalf("unexpected revision %q", resp.Revision)
		}
		if took := time.Since(start); took != 30*time.Second {
			t.Fatalf("Sync failover took %s, want 30s", took)
		}
		mu.Lock()
		gotHits, gotWaits := append([]string(nil), hits...), append([]int(nil), waits...)
		mu.Unlock()
		if len(gotHits) != 2 || gotHits[0] != s1 || gotHits[1] != s2 || gotWaits[0] != 25 || gotWaits[1] != 10 {
			t.Fatalf("hits=%v waits=%v", gotHits, gotWaits)
		}
		// Next Sync goes straight to s2.
		if got := l.servers()[0]; got != s2 {
			t.Fatalf("preferred server=%q, want %q", got, s2)
		}
	})
}

func TestSyncExhaustedDeadlineRotatesToNextServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			s1 = "https://one.example:7443"
			s2 = "https://two.example:7443"
		)
		l := &Link{
			id: &Identity{Servers: []string{s1, s2}},
			http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "one.example:7443" {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return jsonResp(r, http.StatusOK, `{"revision":"ok"}`), nil
			})},
		}

		// Deadline shorter than WaitSeconds: s1 exhausts the full request deadline.
		// Link.Do must rotate past s1 without issuing a request on the expired context,
		// so the next Sync reaches s2 immediately.
		ctx1, cancel1 := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel1()
		var resp api.SyncResponse
		_, err := l.Do(ctx1, http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: 25}, &resp)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first Sync: got %v, want DeadlineExceeded", err)
		}
		if got := l.servers()[0]; got != s2 {
			t.Fatalf("after exhausted deadline, next server=%q, want %q", got, s2)
		}
		ctx2, cancel2 := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel2()
		_, err = l.Do(ctx2, http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 2, WaitSeconds: 25}, &resp)
		if err != nil || resp.Revision != "ok" {
			t.Fatalf("second Sync: resp=%+v err=%v", resp, err)
		}
	})
}

func TestSyncPreservesLongPollAndDoesNotRotateOnPokeOrCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			s1 = "https://one.example:7443"
			s2 = "https://two.example:7443"
		)
		var s2Hits atomic.Int32
		var mode atomic.Int32 // 0=longpoll 25s, 1=hang
		l := &Link{
			id: &Identity{Servers: []string{s1, s2}},
			http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "two.example:7443" {
					s2Hits.Add(1)
					return jsonResp(r, http.StatusOK, `{"revision":"s2"}`), nil
				}
				if mode.Load() == 0 {
					select {
					case <-time.After(25 * time.Second):
						return jsonResp(r, http.StatusOK, `{"revision":"s1"}`), nil
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			})},
		}

		// Full 25s long poll on healthy s1 must succeed without hitting s2.
		ctx, cancel := context.WithTimeout(t.Context(), api.MaxPoll+20*time.Second)
		var resp api.SyncResponse
		if _, err := l.Do(ctx, http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: 25}, &resp); err != nil || resp.Revision != "s1" {
			t.Fatalf("long poll: resp=%+v err=%v", resp, err)
		}
		cancel()
		if s2Hits.Load() != 0 || l.servers()[0] != s1 {
			t.Fatalf("long poll rotated: s2Hits=%d first=%s", s2Hits.Load(), l.servers()[0])
		}

		// Local poke (cancel with errPoked) must not rotate or fail over to s2.
		a := &Agent{
			Options: Options{
				Link: l, Backend: &vmtest.Backend{}, Log: slog.New(slog.DiscardHandler),
				Facts: func(context.Context) (api.Facts, error) { return api.Facts{}, nil },
				State: func() api.AgentState { return api.AgentState{} },
			},
			wake: make(chan struct{}, 1), instances: map[string]*instance{},
		}
		mode.Store(1)
		errCh := make(chan error, 1)
		go func() {
			_, err := a.poll(t.Context(), api.SyncRequest{Session: "ses", Seq: 2, WaitSeconds: 25})
			errCh <- err
		}()
		time.Sleep(10 * time.Second)
		a.poke()
		if err := <-errCh; !errors.Is(err, errPoked) {
			t.Fatalf("poked poll: got %v, want errPoked", err)
		}
		if s2Hits.Load() != 0 || l.servers()[0] != s1 {
			t.Fatalf("local poke rotated: s2Hits=%d first=%s", s2Hits.Load(), l.servers()[0])
		}

		// Plain context cancellation must not rotate or fail over to s2.
		cctx, ccancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := l.Do(cctx, http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 3, WaitSeconds: 25}, &resp)
			done <- err
		}()
		time.Sleep(2 * time.Second)
		ccancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Sync: got %v, want Canceled", err)
		}
		if s2Hits.Load() != 0 || l.servers()[0] != s1 {
			t.Fatalf("cancel rotated: s2Hits=%d first=%s", s2Hits.Load(), l.servers()[0])
		}
	})
}

func TestNonIdempotentPostNotReplayedOrRotatedOnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			s1 = "https://one.example:7443"
			s2 = "https://two.example:7443"
		)
		var s1Hits, s2Hits atomic.Int32
		l := &Link{
			id: &Identity{Servers: []string{s1, s2}},
			http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "one.example:7443" {
					s1Hits.Add(1)
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				s2Hits.Add(1)
				return jsonResp(r, http.StatusOK, `{}`), nil
			})},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := l.Do(ctx, http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: "csr"}, &api.RenewResponse{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("renew: got %v, want DeadlineExceeded", err)
		}
		if s1Hits.Load() != 1 || s2Hits.Load() != 0 || l.servers()[0] != s1 {
			t.Fatalf("renew replayed or rotated: s1=%d s2=%d first=%s", s1Hits.Load(), s2Hits.Load(), l.servers()[0])
		}
	})
}

func TestSyncZeroWaitSplitsDeadlineAndConcurrentAdvanceDoesNotDoubleRotate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			s1 = "https://one.example:7443"
			s2 = "https://two.example:7443"
			s3 = "https://three.example:7443"
		)
		l := &Link{
			id: &Identity{Servers: []string{s1, s2, s3}},
			http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "one.example:7443" {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return jsonResp(r, http.StatusOK, `{"revision":"fast"}`), nil
			})},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 900*time.Millisecond)
		defer cancel()
		var resp api.SyncResponse
		start := time.Now()
		if _, err := l.Do(ctx, http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: 0}, &resp); err != nil || resp.Revision != "fast" {
			t.Fatalf("zero-wait Sync: resp=%+v err=%v", resp, err)
		}
		if took := time.Since(start); took != 300*time.Millisecond {
			t.Fatalf("zero-wait failover took %s, want 300ms", took)
		}
		if got := l.servers()[0]; got != s2 {
			t.Fatalf("first=%q, want %q", got, s2)
		}

		// Two concurrent calls timing out on s1 must only advance once.
		l2 := &Link{id: &Identity{Servers: []string{s1, s2, s3}}}
		l2.advance(s1)
		l2.advance(s1)
		if got := l2.servers()[0]; got != s2 {
			t.Fatalf("double advance: first=%q, want %q", got, s2)
		}
	})
}

func TestSyncThreeServerFailover(t *testing.T) {
	const (
		s1 = "https://one.example:7443"
		s2 = "https://two.example:7443"
		s3 = "https://three.example:7443"
		s4 = "https://four.example:7443"
	)

	t.Run("three servers s1 and s2 hang s3 completes clamped poll", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var mu sync.Mutex
			var hits []string
			var waits []int
			l := &Link{
				id: &Identity{Servers: []string{s1, s2, s3}},
				http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					var req api.SyncRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					host := r.URL.Scheme + "://" + r.URL.Host
					mu.Lock()
					hits = append(hits, host)
					waits = append(waits, req.WaitSeconds)
					mu.Unlock()
					if host == s1 || host == s2 {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					select {
					case <-time.After(time.Duration(req.WaitSeconds) * time.Second):
						return jsonResp(r, http.StatusOK, `{"revision":"rev-3"}`), nil
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				})},
			}
			ctx, cancel := context.WithTimeout(t.Context(), api.MaxPoll+20*time.Second)
			defer cancel()
			req := &api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: int(api.MaxPoll / time.Second)}
			var resp api.SyncResponse
			start := time.Now()
			if _, err := l.Do(ctx, http.MethodPost, "/agent/v1/sync", req, &resp); err != nil {
				t.Fatalf("Sync failed: %v", err)
			}
			if req.WaitSeconds != int(api.MaxPoll/time.Second) {
				t.Fatalf("caller SyncRequest mutated: WaitSeconds=%d", req.WaitSeconds)
			}
			if resp.Revision != "rev-3" {
				t.Fatalf("unexpected revision %q", resp.Revision)
			}
			if took := time.Since(start); took != 39500*time.Millisecond {
				t.Fatalf("took %s, want 39.5s", took)
			}
			mu.Lock()
			gotHits, gotWaits := append([]string(nil), hits...), append([]int(nil), waits...)
			mu.Unlock()
			if len(gotHits) != 3 || gotHits[0] != s1 || gotHits[1] != s2 || gotHits[2] != s3 {
				t.Fatalf("hits=%v, want [%s %s %s]", gotHits, s1, s2, s3)
			}
			if len(gotWaits) != 3 || gotWaits[0] != 25 || gotWaits[1] != 2 || gotWaits[2] != 2 {
				t.Fatalf("waits=%v, want [25 2 2]", gotWaits)
			}
			if got := l.servers()[0]; got != s3 {
				t.Fatalf("preferred=%q, want %q", got, s3)
			}
		})
	})

	t.Run("three servers healthy primary completes full long poll", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var otherHits atomic.Int32
			l := &Link{
				id: &Identity{Servers: []string{s1, s2, s3}},
				http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Host != "one.example:7443" {
						otherHits.Add(1)
						return jsonResp(r, http.StatusOK, `{"revision":"other"}`), nil
					}
					select {
					case <-time.After(25 * time.Second):
						return jsonResp(r, http.StatusOK, `{"revision":"s1"}`), nil
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				})},
			}
			ctx, cancel := context.WithTimeout(t.Context(), api.MaxPoll+20*time.Second)
			defer cancel()
			var resp api.SyncResponse
			if _, err := l.Do(ctx, http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: 25}, &resp); err != nil || resp.Revision != "s1" {
				t.Fatalf("resp=%+v err=%v", resp, err)
			}
			if otherHits.Load() != 0 || l.servers()[0] != s1 {
				t.Fatalf("primary rotated: otherHits=%d first=%s", otherHits.Load(), l.servers()[0])
			}
		})
	})

	t.Run("three servers intermediate divides tight remaining budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var mu sync.Mutex
			var waits []int
			l := &Link{
				id: &Identity{Servers: []string{s1, s2, s3}},
				http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					var req api.SyncRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					mu.Lock()
					waits = append(waits, req.WaitSeconds)
					mu.Unlock()
					switch r.URL.Host {
					case "one.example:7443":
						time.Sleep(13 * time.Second)
						return nil, errors.New("refused")
					case "two.example:7443":
						<-r.Context().Done()
						return nil, r.Context().Err()
					default:
						return jsonResp(r, http.StatusOK, `{"revision":"rev-3"}`), nil
					}
				})},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			var resp api.SyncResponse
			start := time.Now()
			if _, err := l.Do(ctx, http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: 25}, &resp); err != nil || resp.Revision != "rev-3" {
				t.Fatalf("resp=%+v err=%v", resp, err)
			}
			if took := time.Since(start); took != 29*time.Second {
				t.Fatalf("took %s, want 29s", took)
			}
			mu.Lock()
			gotWaits := append([]int(nil), waits...)
			mu.Unlock()
			if len(gotWaits) != 3 || gotWaits[0] != 25 || gotWaits[1] != 11 || gotWaits[2] != 11 {
				t.Fatalf("waits=%v, want [25 11 11]", gotWaits)
			}
		})
	})

	t.Run("four servers tries all before deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var mu sync.Mutex
			var hits []string
			var waits []int
			l := &Link{
				id: &Identity{Servers: []string{s1, s2, s3, s4}},
				http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					var req api.SyncRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					host := r.URL.Scheme + "://" + r.URL.Host
					mu.Lock()
					hits = append(hits, host)
					waits = append(waits, req.WaitSeconds)
					mu.Unlock()
					if host != s4 {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					return jsonResp(r, http.StatusOK, `{"revision":"rev-4"}`), nil
				})},
			}
			ctx, cancel := context.WithTimeout(t.Context(), api.MaxPoll+20*time.Second)
			defer cancel()
			var resp api.SyncResponse
			start := time.Now()
			if _, err := l.Do(ctx, http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: 25}, &resp); err != nil || resp.Revision != "rev-4" {
				t.Fatalf("resp=%+v err=%v", resp, err)
			}
			if took := time.Since(start); took != 40*time.Second {
				t.Fatalf("took %s, want 40s", took)
			}
			mu.Lock()
			gotHits, gotWaits := append([]string(nil), hits...), append([]int(nil), waits...)
			mu.Unlock()
			if len(gotHits) != 4 || gotHits[0] != s1 || gotHits[1] != s2 || gotHits[2] != s3 || gotHits[3] != s4 {
				t.Fatalf("hits=%v", gotHits)
			}
			if len(gotWaits) != 4 || gotWaits[0] != 25 || gotWaits[1] != 0 || gotWaits[2] != 0 || gotWaits[3] != 0 {
				t.Fatalf("waits=%v, want [25 0 0 0]", gotWaits)
			}
		})
	})
}

func TestPeerCheckSharesDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const live = "https://three.example:7443"
		l := &Link{
			id: &Identity{Servers: []string{"https://one.example:7443", "https://two.example:7443", live}},
			http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "three.example:7443" {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				return jsonResp(r, http.StatusOK, `{"allowed":true}`), nil
			})},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		start := time.Now()
		var resp api.PeerCheckResponse
		_, err := l.Do(ctx, http.MethodPost, api.PeerCheckPath, api.PeerCheckRequest{AgentID: "agt", CertSerial: "1"}, &resp)
		if err != nil || !resp.Allowed || l.servers()[0] != live || time.Since(start) != 2*time.Second {
			t.Fatalf("peer check after %s: allowed=%v preferred=%v err=%v", time.Since(start), resp.Allowed, l.servers()[0], err)
		}
	})
}
