package gitlab

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
)

func TestServerInitiatedEndingFreesFleetingCapacity(t *testing.T) {
	t.Parallel()

	t.Run("Update reports StateDeleting once and closes listener", func(t *testing.T) {
		f := newFake(t, 1)
		g := f.plugin(provider.Settings{})
		f.increases(g, 1, 1)
		info, err := g.ConnectInfo(t.Context(), "vm1")
		if err != nil {
			t.Fatal(err)
		}
		f.change(func() {
			f.vms["vm1"].State = api.InstanceEnding
			f.vms["vm1"].Usable = false
		})
		f.sees(g, "vm1 deleting")
		// Listener was closed when the VM moved to Ending.
		if c, err := net.Dial("tcp", info.InternalAddr); err == nil {
			c.Close()
			t.Fatal("listener remained open after VM transitioned to Ending")
		}
		// Subsequent Updates omit the Ending VM even while the server keeps listing it.
		f.sees(g)
	})

	t.Run("Fleeting replaces server-initiated Ending VM at max_instances=1", func(t *testing.T) {
		f := newFake(t, 1)
		const often = 10 * time.Millisecond
		g := &InstanceGroup{Access: f.access.String(), Group: "group", Size: "size"}
		p, err := fleeting.Init(t.Context(), hclog.NewNullLogger(), g,
			fleeting.WithMaxSize(1),
			fleeting.WithUpdateInterval(often),
			fleeting.WithUpdateIntervalWhenExpecting(often))
		if err != nil {
			t.Fatal(err)
		}
		defer p.Shutdown(context.Background())

		p.Request(1)
		deadline := time.Now().Add(5 * time.Second)
		for {
			insts := p.Instances()
			if len(insts) == 1 && insts[0].ID() == "vm1" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("vm1 did not appear in fleeting instances: %v", insts)
			}
			time.Sleep(often)
		}

		// Simulate server-initiated Ending (no Decrease call) where the VM stays
		// listed as Ending because its host is offline or slow to destroy it.
		f.change(func() {
			f.vms["vm1"].State = api.InstanceEnding
			f.vms["vm1"].Usable = false
		})
		p.Request(1)

		deadline = time.Now().Add(5 * time.Second)
		for {
			f.mu.Lock()
			made := f.made
			f.mu.Unlock()
			if made == 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("fleeting did not free capacity for server-initiated Ending VM; made=%d, instances=%v", made, p.Instances())
			}
			time.Sleep(often)
		}
	})
}

func TestTrailingSlashServerURL(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"https://runherd.example.com:7443", "https://runherd.example.com:7443"},
		{"https://runherd.example.com:7443/", "https://runherd.example.com:7443"},
		{"https://runherd.example.com:7443///", "https://runherd.example.com:7443"},
	} {
		if got := baseURL(tc.raw); got != tc.want {
			t.Errorf("baseURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	for _, suffix := range []string{"/", "///"} {
		t.Run("suffix_"+strings.ReplaceAll(suffix, "/", "slash"), func(t *testing.T) {
			f := newFake(t, 1)
			f.access.Servers[0] = strings.TrimRight(f.access.Servers[0], "/") + suffix
			g := f.plugin(provider.Settings{})
			f.increases(g, 1, 1)
			info, err := g.ConnectInfo(t.Context(), "vm1")
			if err != nil {
				t.Fatal(err)
			}
			c, err := net.Dial("tcp", info.InternalAddr)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			const payload = "hello-slash"
			if _, err := io.WriteString(c, payload); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len("vm1\n")+len(payload))
			if _, err := io.ReadFull(c, got); err != nil {
				t.Fatalf("SSH tunnel failed with trailing slash URL %q: %v", f.access.Servers[0], err)
			}
			if string(got) != "vm1\n"+payload {
				t.Fatalf("got %q, want %q", got, "vm1\n"+payload)
			}
		})
	}
}

func TestFailoverNoDuplicateUnderConcurrentBestChange(t *testing.T) {
	t.Parallel()
	s := newServer(pki.Access{Servers: []string{"https://s0", "https://s1", "https://s2"}})
	var visited []string
	var switched atomic.Bool
	err := s.find(t.Context(), func(_ context.Context, base string) error {
		visited = append(visited, base)
		if base == "https://s0" && switched.CompareAndSwap(false, true) {
			// Simulate another goroutine updating best while this attempt is in flight.
			s.best.Store(2)
		}
		return httpjson.Errorf(api.CodeNotLeader, "not leader")
	})
	if err == nil {
		t.Fatal("expected error when no server leads")
	}
	want := []string{"https://s0", "https://s1", "https://s2"}
	if !slices.Equal(visited, want) {
		t.Fatalf("visited %v, want %v (duplicate or skipped candidate)", visited, want)
	}
}

func TestFailoverRetriesCodeInternalAndKeepsBest(t *testing.T) {
	t.Parallel()

	t.Run("retries CodeInternal and updates best only on success", func(t *testing.T) {
		s := newServer(pki.Access{Servers: []string{"https://s0", "https://s1"}})
		var visited []string
		err := s.find(t.Context(), func(_ context.Context, base string) error {
			visited = append(visited, base)
			if base == "https://s0" {
				return httpjson.Errorf(api.CodeInternal, "boom")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("find failed to fail over past CodeInternal: %v", err)
		}
		if want := []string{"https://s0", "https://s1"}; !slices.Equal(visited, want) {
			t.Fatalf("visited %v, want %v", visited, want)
		}
		if got := s.best.Load(); got != 1 {
			t.Fatalf("best = %d, want 1", got)
		}

		// Subsequent call starts at healthy server 1.
		visited = nil
		err = s.find(t.Context(), func(_ context.Context, base string) error {
			visited = append(visited, base)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"https://s1"}; !slices.Equal(visited, want) {
			t.Fatalf("visited %v, want %v", visited, want)
		}

		// Authoritative error stops failover without pinning best to the failing server.
		s.best.Store(0)
		visited = nil
		err = s.find(t.Context(), func(_ context.Context, base string) error {
			visited = append(visited, base)
			if base == "https://s0" {
				return httpjson.Errorf(api.CodeNotLeader, "standby")
			}
			return httpjson.Errorf(api.CodeNotFound, "missing")
		})
		if !httpjson.IsCode(err, api.CodeNotFound) {
			t.Fatalf("err = %v, want CodeNotFound", err)
		}
		if got := s.best.Load(); got != 0 {
			t.Fatalf("best = %d after authoritative error, want 0", got)
		}

		// All servers returning CodeInternal leaves best unchanged and preserves code.
		s.best.Store(1)
		visited = nil
		err = s.find(t.Context(), func(_ context.Context, base string) error {
			visited = append(visited, base)
			return httpjson.Errorf(api.CodeInternal, "boom %s", base)
		})
		if !httpjson.IsCode(err, api.CodeInternal) {
			t.Fatalf("err = %v, want CodeInternal", err)
		}
		if want := []string{"https://s1", "https://s0"}; !slices.Equal(visited, want) {
			t.Fatalf("visited %v, want %v", visited, want)
		}
		if got := s.best.Load(); got != 1 {
			t.Fatalf("best = %d after all-internal errors, want 1", got)
		}
	})

	t.Run("dial fails over past unexpected 200 OK", func(t *testing.T) {
		baseFake := newFake(t, 1)
		baseTLS := baseFake.servers[0].TLS
		bad := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		bad.TLS = baseTLS.Clone()
		bad.Config.ErrorLog = hclog.NewNullLogger().StandardLogger(nil)
		bad.StartTLS()
		t.Cleanup(bad.Close)

		baseFake.change(func() {
			baseFake.vms["vm1"] = &api.GitLabInstance{ID: "vm1", State: api.InstanceRunning, Usable: true}
		})
		s := newServer(pki.Access{
			Servers:     []string{bad.URL, baseFake.servers[0].URL},
			Fingerprint: baseFake.access.Fingerprint,
			Token:       baseFake.access.Token,
		})
		c, err := s.dial(t.Context(), "vm1")
		if err != nil {
			t.Fatalf("dial failed to fail over past unexpected 200 OK: %v", err)
		}
		defer c.Close()
		if got := s.best.Load(); got != 1 {
			t.Fatalf("best = %d, want 1", got)
		}
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.WriteString(c, "ok"); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len("vm1\nok"))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatal(err)
		}
		if string(got) != "vm1\nok" {
			t.Fatalf("got %q, want %q", got, "vm1\nok")
		}
	})
}

func TestSSHDialFailoverFairDeadline(t *testing.T) {
	t.Parallel()
	// Reuse newFake's CA by spinning up one fake server to borrow its TLS config.
	baseFake := newFake(t, 1)
	baseTLS := baseFake.servers[0].TLS

	hangDone := make(chan struct{})
	defer close(hangDone)
	var hangHits atomic.Int32
	startHanging := func() *httptest.Server {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hangHits.Add(1)
			select {
			case <-r.Context().Done():
			case <-hangDone:
			}
			// Abort without writing an implicit 200 OK when canceled or torn down.
			panic(http.ErrAbortHandler)
		}))
		srv.TLS = baseTLS.Clone()
		srv.Config.ErrorLog = hclog.NewNullLogger().StandardLogger(nil)
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv
	}
	hang0 := startHanging()
	hang1 := startHanging()

	access := pki.Access{
		Servers:     []string{hang0.URL, hang1.URL, baseFake.servers[0].URL},
		Fingerprint: baseFake.access.Fingerprint,
		Token:       baseFake.access.Token,
	}
	baseFake.change(func() {
		baseFake.vms["vm1"] = &api.GitLabInstance{ID: "vm1", State: api.InstanceRunning, Usable: true}
	})
	srv := newServer(access)

	ctx, cancel := context.WithTimeout(t.Context(), 900*time.Millisecond)
	defer cancel()
	start := time.Now()
	c, err := srv.dial(ctx, "vm1")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("dial failed to fail over past hanging servers within fair deadline (%v): %v", elapsed, err)
	}
	defer c.Close()
	if hangHits.Load() < 2 {
		t.Fatalf("expected both hanging servers to be attempted, got %d", hangHits.Load())
	}

	// Returned connection must not retain the short handshake deadline.
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, "ok"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len("vm1\nok"))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read from dialed conn failed: %v", err)
	}
	if string(got) != "vm1\nok" {
		t.Fatalf("got %q, want %q", got, "vm1\nok")
	}
}

func TestSSHDialCancellationBeatsUnexpected200(t *testing.T) {
	t.Parallel()
	baseFake := newFake(t, 1)
	baseTLS := baseFake.servers[0].TLS

	t.Run("canceled returns context error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cancel()
			w.WriteHeader(http.StatusOK)
		}))
		srv.TLS = baseTLS.Clone()
		srv.Config.ErrorLog = hclog.NewNullLogger().StandardLogger(nil)
		srv.StartTLS()
		t.Cleanup(srv.Close)

		s := newServer(pki.Access{
			Servers:     []string{srv.URL},
			Fingerprint: baseFake.access.Fingerprint,
			Token:       baseFake.access.Token,
		})
		c, err := s.dialAt(ctx, srv.URL, "vm1")
		if c != nil {
			c.Close()
			t.Fatal("expected nil conn on canceled dial")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("dialAt err = %v, want context.Canceled", err)
		}
	})

	t.Run("uncanceled preserves unexpected answer error", func(t *testing.T) {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		srv.TLS = baseTLS.Clone()
		srv.Config.ErrorLog = hclog.NewNullLogger().StandardLogger(nil)
		srv.StartTLS()
		t.Cleanup(srv.Close)

		s := newServer(pki.Access{
			Servers:     []string{srv.URL},
			Fingerprint: baseFake.access.Fingerprint,
			Token:       baseFake.access.Token,
		})
		c, err := s.dialAt(t.Context(), srv.URL, "vm1")
		if c != nil {
			c.Close()
			t.Fatal("expected nil conn on unexpected 200")
		}
		if !httpjson.IsCode(err, api.CodeInternal) || !strings.Contains(err.Error(), "200 OK") {
			t.Fatalf("dialAt err = %v, want internal unexpected answer 200 OK", err)
		}
	})
}

func TestShutdownAttemptsAllVMsAfterDeleteFailure(t *testing.T) {
	t.Parallel()
	f := newFake(t, 1)

	var mu sync.Mutex
	var deletes []string
	fail := map[string]bool{"vm1": true, "vm3": true}

	// Wrap the fake handler to record DELETE calls and fail vm1 and vm3.
	orig := f.handler(0)
	mux := http.NewServeMux()
	const path = "/api/v1/gitlab/instances"
	mux.HandleFunc("GET "+path, orig.ServeHTTP)
	mux.HandleFunc("POST "+path, orig.ServeHTTP)
	mux.HandleFunc("DELETE "+path+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		mu.Lock()
		deletes = append(deletes, id)
		shouldFail := fail[id]
		mu.Unlock()
		if shouldFail {
			httpjson.WriteError(nil, w, r, httpjson.Errorf(api.CodeInternal, "boom %s", id))
			return
		}
		orig.ServeHTTP(w, r)
	})
	f.servers[0].Config.Handler = mux

	g := f.plugin(provider.Settings{})
	f.increases(g, 3, 3)

	err := g.Shutdown(t.Context())
	if err == nil {
		t.Fatal("expected Shutdown error when DELETE fails for vm1 and vm3")
	}
	if !strings.Contains(err.Error(), "vm1") || !strings.Contains(err.Error(), "vm3") {
		t.Fatalf("expected joined error mentioning vm1 and vm3, got: %v", err)
	}
	mu.Lock()
	gotDeletes := slices.Clone(deletes)
	mu.Unlock()
	wantDeletes := []string{"vm1", "vm2", "vm3"}
	if !slices.Equal(gotDeletes, wantDeletes) {
		t.Fatalf("Shutdown attempted DELETE %v, want %v", gotDeletes, wantDeletes)
	}
	f.change(func() {
		if f.vms["vm2"].State != api.InstanceEnding {
			t.Fatalf("vm2 state = %s, want %s", f.vms["vm2"].State, api.InstanceEnding)
		}
	})
}

func TestShutdownStopsOnCanceledContext(t *testing.T) {
	t.Parallel()
	f := newFake(t, 1)

	var mu sync.Mutex
	var deletes []string
	var cancelMid context.CancelFunc

	orig := f.handler(0)
	mux := http.NewServeMux()
	const path = "/api/v1/gitlab/instances"
	mux.HandleFunc("GET "+path, orig.ServeHTTP)
	mux.HandleFunc("POST "+path, orig.ServeHTTP)
	mux.HandleFunc("DELETE "+path+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		deletes = append(deletes, r.PathValue("id"))
		cancel := cancelMid
		mu.Unlock()
		orig.ServeHTTP(w, r)
		if cancel != nil {
			cancel()
		}
	})
	f.servers[0].Config.Handler = mux

	t.Run("pre-canceled skips all DELETEs", func(t *testing.T) {
		mu.Lock()
		deletes = nil
		cancelMid = nil
		mu.Unlock()

		g := f.plugin(provider.Settings{})
		f.increases(g, 3, 3)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := g.Shutdown(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown(canceled) = %v, want context.Canceled", err)
		}
		mu.Lock()
		got := slices.Clone(deletes)
		mu.Unlock()
		if len(got) != 0 {
			t.Fatalf("Shutdown(canceled) issued DELETEs %v, want none", got)
		}
	})

	t.Run("canceled after successful DELETE stops before next VM", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		mu.Lock()
		deletes = nil
		cancelMid = cancel
		mu.Unlock()

		g := f.plugin(provider.Settings{})
		f.increases(g, 3, 3)

		err := g.Shutdown(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown(mid-canceled) = %v, want context.Canceled", err)
		}
		mu.Lock()
		got := slices.Clone(deletes)
		mu.Unlock()
		if len(got) != 1 {
			t.Fatalf("Shutdown(mid-canceled) issued DELETEs %v, want only 1", got)
		}
	})
}

func TestEstablishedTunnelClosedWhenVMEndsOrDisappears(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(f *fake)
	}{
		{
			name: "ending",
			mutate: func(f *fake) {
				f.vms["vm1"].State = api.InstanceEnding
				f.vms["vm1"].Usable = false
			},
		},
		{
			name: "disappeared",
			mutate: func(f *fake) {
				delete(f.vms, "vm1")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, 1)
			release := make(chan struct{})
			defer close(release)
			serverJoined := make(chan struct{})

			orig := f.handler(0)
			mux := http.NewServeMux()
			const path = "/api/v1/gitlab/instances"
			mux.HandleFunc("GET "+path, orig.ServeHTTP)
			mux.HandleFunc("POST "+path, orig.ServeHTTP)
			mux.HandleFunc("DELETE "+path+"/{id}", orig.ServeHTTP)
			mux.HandleFunc("GET "+path+"/{id}/ssh", func(w http.ResponseWriter, r *http.Request) {
				c, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					return
				}
				_ = c.SetDeadline(time.Time{})
				defer c.Close()
				_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+api.TunnelProtocol+"\r\n\r\n")
				close(serverJoined)
				<-release
			})
			f.servers[0].Config.Handler = mux

			g := f.plugin(provider.Settings{})
			f.increases(g, 1, 1)
			info, err := g.ConnectInfo(t.Context(), "vm1")
			if err != nil {
				t.Fatal(err)
			}
			conn, err := net.Dial("tcp", info.InternalAddr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			select {
			case <-serverJoined:
			case <-time.After(3 * time.Second):
				t.Fatal("tunnel did not establish")
			}

			f.change(func() { tc.mutate(f) })
			f.sees(g, "vm1 deleting")

			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("established tunnel remained open after VM %s: %v", tc.name, err)
			}
		})
	}
}

func tcpPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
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

func TestJoinPreservesHalfClose(t *testing.T) {
	t.Parallel()

	t.Run("TCP", func(t *testing.T) {
		aClient, aServer := tcpPair(t)
		bClient, bServer := tcpPair(t)
		done := make(chan struct{})
		go func() {
			defer close(done)
			Join(t.Context(), aServer, bClient)
		}()

		if _, err := io.WriteString(aClient, "req"); err != nil {
			t.Fatal(err)
		}
		if err := aClient.CloseWrite(); err != nil {
			t.Fatal(err)
		}

		_ = bServer.SetDeadline(time.Now().Add(3 * time.Second))
		gotReq, err := io.ReadAll(bServer)
		if err != nil || string(gotReq) != "req" {
			t.Fatalf("server got (%q, %v), want (\"req\", nil)", gotReq, err)
		}
		time.Sleep(30 * time.Millisecond)
		if _, err := io.WriteString(bServer, "resp"); err != nil {
			t.Fatalf("reverse write failed after client half-close: %v", err)
		}
		if err := bServer.CloseWrite(); err != nil {
			t.Fatal(err)
		}

		_ = aClient.SetDeadline(time.Now().Add(3 * time.Second))
		gotResp, err := io.ReadAll(aClient)
		if err != nil || string(gotResp) != "resp" {
			t.Fatalf("client got (%q, %v), want (\"resp\", nil)", gotResp, err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("Join did not exit after both halves closed")
		}
	})

	t.Run("readAhead over TLS", func(t *testing.T) {
		f := newFake(t, 1)
		var serverSawEOF atomic.Bool
		orig := f.handler(0)
		mux := http.NewServeMux()
		const path = "/api/v1/gitlab/instances"
		mux.HandleFunc("GET "+path, orig.ServeHTTP)
		mux.HandleFunc("POST "+path, orig.ServeHTTP)
		mux.HandleFunc("DELETE "+path+"/{id}", orig.ServeHTTP)
		mux.HandleFunc("GET "+path+"/{id}/ssh", func(w http.ResponseWriter, r *http.Request) {
			c, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			_ = c.SetDeadline(time.Time{})
			defer c.Close()
			_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+api.TunnelProtocol+"\r\n\r\n")
			b, err := io.ReadAll(rw)
			if err != nil {
				return
			}
			serverSawEOF.Store(true)
			time.Sleep(30 * time.Millisecond)
			_, _ = io.WriteString(c, "echo:"+string(b))
		})
		f.servers[0].Config.Handler = mux

		g := f.plugin(provider.Settings{})
		f.increases(g, 1, 1)
		info, err := g.ConnectInfo(t.Context(), "vm1")
		if err != nil {
			t.Fatal(err)
		}
		c, err := net.Dial("tcp", info.InternalAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		tc := c.(*net.TCPConn)
		_ = tc.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.WriteString(tc, "ping"); err != nil {
			t.Fatal(err)
		}
		if err := tc.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(tc)
		if err != nil || string(got) != "echo:ping" {
			t.Fatalf("got (%q, %v), want (\"echo:ping\", nil)", got, err)
		}
		if !serverSawEOF.Load() {
			t.Fatal("server did not observe client EOF before writing response")
		}
	})

	t.Run("non-half-close pipe closes cleanly", func(t *testing.T) {
		a1, a2 := net.Pipe()
		b1, b2 := net.Pipe()
		defer a1.Close()
		defer b2.Close()

		done := make(chan struct{})
		go func() {
			defer close(done)
			Join(t.Context(), &readAhead{Conn: a2, r: bufio.NewReader(a2)}, &readAhead{Conn: b1, r: bufio.NewReader(b1)})
		}()

		// Confirm readAhead returns ErrUnsupported when underlying conn lacks CloseWrite.
		ra := &readAhead{Conn: a1, r: bufio.NewReader(a1)}
		if err := ra.CloseWrite(); !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("readAhead(pipe).CloseWrite() = %v, want ErrUnsupported", err)
		}
		if err := b2.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Join hung on non-half-close pipes")
		}
	})
}

// Increase racing with Update must keep the existing machine so its
// listener, context, and ConnectInfo address are never leaked or replaced.
func TestIncreaseUpdateRacePreservesMachine(t *testing.T) {
	t.Parallel()

	t.Run("preserves listener and address after ConnectInfo", func(t *testing.T) {
		f := newFake(t, 1)
		var hold atomic.Bool
		created := make(chan struct{})
		release := make(chan struct{})
		orig := f.handler(0)
		mux := http.NewServeMux()
		const path = "/api/v1/gitlab/instances"
		mux.HandleFunc("GET "+path, orig.ServeHTTP)
		mux.HandleFunc("DELETE "+path+"/{id}", orig.ServeHTTP)
		mux.HandleFunc("GET "+path+"/{id}/ssh", orig.ServeHTTP)
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			if !hold.Load() {
				orig.ServeHTTP(w, r)
				return
			}
			// Record response into a buffer after the VM is created on the server,
			// then hold the HTTP reply until Update and ConnectInfo have run.
			rec := &bufferedResponseWriter{header: make(http.Header)}
			orig.ServeHTTP(rec, r)
			close(created)
			<-release
			for k, vals := range rec.header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			if rec.status != 0 {
				w.WriteHeader(rec.status)
			}
			_, _ = w.Write(rec.body)
		})
		f.servers[0].Config.Handler = mux

		g := f.plugin(provider.Settings{})
		hold.Store(true)
		incDone := make(chan error, 1)
		go func() {
			n, err := g.Increase(t.Context(), 1)
			if err == nil && n != 1 {
				err = fmt.Errorf("Increase returned %d, want 1", n)
			}
			incDone <- err
		}()

		select {
		case <-created:
		case <-time.After(5 * time.Second):
			t.Fatal("POST did not reach server")
		}

		// Update #1 discovers vm1 (found=true); Update #2 reports it to fleeting (found=false).
		f.sees(g)
		f.sees(g, "vm1 creating")
		beforeInfo, err := g.ConnectInfo(t.Context(), "vm1")
		if err != nil {
			t.Fatal(err)
		}
		g.mu.Lock()
		beforeVM := g.vms["vm1"]
		g.mu.Unlock()
		if beforeVM == nil || beforeVM.listener == nil {
			t.Fatalf("expected existing machine with listener, got %+v", beforeVM)
		}

		close(release)
		if err := <-incDone; err != nil {
			t.Fatal(err)
		}

		g.mu.Lock()
		afterVM := g.vms["vm1"]
		g.mu.Unlock()
		if afterVM != beforeVM {
			t.Fatalf("Increase overwrote existing *machine (before=%p, after=%p)", beforeVM, afterVM)
		}
		if afterVM.found {
			t.Fatal("expected vm.found to remain false after Increase")
		}
		afterInfo, err := g.ConnectInfo(t.Context(), "vm1")
		if err != nil {
			t.Fatal(err)
		}
		if afterInfo.InternalAddr != beforeInfo.InternalAddr {
			t.Fatalf("ConnectInfo address changed from %s to %s", beforeInfo.InternalAddr, afterInfo.InternalAddr)
		}

		if err := g.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if c, err := net.DialTimeout("tcp", beforeInfo.InternalAddr, 200*time.Millisecond); err == nil {
			c.Close()
			t.Fatalf("original listener %s still accepting connections after Shutdown", beforeInfo.InternalAddr)
		}
	})

	t.Run("clears found flag when Update #1 ran before Increase returned", func(t *testing.T) {
		f := newFake(t, 1)
		var hold atomic.Bool
		created := make(chan struct{})
		release := make(chan struct{})
		orig := f.handler(0)
		mux := http.NewServeMux()
		const path = "/api/v1/gitlab/instances"
		mux.HandleFunc("GET "+path, orig.ServeHTTP)
		mux.HandleFunc("DELETE "+path+"/{id}", orig.ServeHTTP)
		mux.HandleFunc("GET "+path+"/{id}/ssh", orig.ServeHTTP)
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			if !hold.Load() {
				orig.ServeHTTP(w, r)
				return
			}
			rec := &bufferedResponseWriter{header: make(http.Header)}
			orig.ServeHTTP(rec, r)
			close(created)
			<-release
			for k, vals := range rec.header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			if rec.status != 0 {
				w.WriteHeader(rec.status)
			}
			_, _ = w.Write(rec.body)
		})
		f.servers[0].Config.Handler = mux

		g := f.plugin(provider.Settings{})
		hold.Store(true)
		incDone := make(chan error, 1)
		go func() {
			n, err := g.Increase(t.Context(), 1)
			if err == nil && n != 1 {
				err = fmt.Errorf("Increase returned %d, want 1", n)
			}
			incDone <- err
		}()
		select {
		case <-created:
		case <-time.After(5 * time.Second):
			t.Fatal("POST did not reach server")
		}
		// Only Update #1 runs, so vm.found is true when Increase merges.
		f.sees(g)
		g.mu.Lock()
		beforeVM := g.vms["vm1"]
		if beforeVM == nil || !beforeVM.found {
			g.mu.Unlock()
			t.Fatalf("expected discovered machine with found=true, got %+v", beforeVM)
		}
		g.mu.Unlock()

		close(release)
		if err := <-incDone; err != nil {
			t.Fatal(err)
		}
		g.mu.Lock()
		afterVM := g.vms["vm1"]
		found := afterVM != nil && afterVM.found
		g.mu.Unlock()
		if afterVM != beforeVM || found {
			t.Fatalf("got vm=%p (want %p), found=%t (want false)", afterVM, beforeVM, found)
		}
	})
}

type bufferedResponseWriter struct {
	header http.Header
	status int
	body   []byte
}

func (w *bufferedResponseWriter) Header() http.Header  { return w.header }
func (w *bufferedResponseWriter) WriteHeader(code int) { w.status = code }
func (w *bufferedResponseWriter) Write(p []byte) (int, error) {
	w.body = append(w.body, p...)
	return len(p), nil
}
