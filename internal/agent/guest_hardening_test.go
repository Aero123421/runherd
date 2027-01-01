package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/vm"
)

func TestReadyStalledHelper(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &herd{written: map[string]int64{
			"stalled":  0,
			"assigned": 0,
			"polling":  0,
		}}
		a, _ := alone(t, h)
		now := time.Now()
		a.mu.Lock()
		for _, id := range []string{"stalled", "assigned", "polling"} {
			i := a.instances[id]
			i.HandedAt = time.Time{}
			i.CreatedAt = now
			i.lastPoll = now
			i.Status.Phase = api.PhaseReady
		}
		a.instances["assigned"].assign(&api.Assignment{ID: "asg-1", GitHub: &api.GitHubAssignment{}})
		a.mu.Unlock()

		// Simulate a healthy helper polling /guest/v1/assignment in the background.
		pollCtx, stopPoll := context.WithCancel(t.Context())
		defer stopPoll()
		pollDone := make(chan struct{})
		go func() {
			defer close(pollDone)
			for pollCtx.Err() == nil {
				req := httptest.NewRequest(http.MethodGet, "/guest/v1/assignment", nil).WithContext(pollCtx)
				_, _ = a.handOut(req, a.instances["polling"])
			}
		}()

		// Wait past readyPollTimeout (plus sweep/destroy time): stalled and assigned
		// must fail and be destroyed while polling stays alive.
		time.Sleep(readyPollTimeout + 10*time.Second)
		destroyed := strings.Join(h.take(), " ")
		if destroyed != "assigned stalled" {
			t.Fatalf("destroyed = %q, want %q", destroyed, "assigned stalled")
		}
		a.mu.Lock()
		if a.instances["polling"].Status.Phase != api.PhaseReady {
			t.Fatalf("polling VM phase = %s, want Ready", a.instances["polling"].Status.Phase)
		}
		for _, id := range []string{"stalled", "assigned"} {
			if got := a.instances[id].Status.Phase; got != api.PhaseFailed {
				t.Fatalf("%s phase = %s, want Failed", id, got)
			}
		}
		a.mu.Unlock()

		// Once polling stops, the VM is also cleaned up after readyPollTimeout.
		stopPoll()
		<-pollDone
		time.Sleep(readyPollTimeout + 10*time.Second)
		if destroyed := strings.Join(h.take(), " "); destroyed != "polling" {
			t.Fatalf("destroyed after poll stop = %q, want %q", destroyed, "polling")
		}
	})
}

func TestReadyAdoptRestartGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &herd{written: map[string]int64{"adopted-dead": 0, "adopted-live": 0}}
		a, _ := alone(t, h)
		now := time.Now()
		a.mu.Lock()
		for _, id := range []string{"adopted-dead", "adopted-live"} {
			i := a.instances[id]
			i.HandedAt = time.Time{}
			i.CreatedAt = now // adopt() resets CreatedAt to restart time
			i.lastPoll = time.Time{}
			i.Status.Phase = api.PhaseReady
		}
		a.mu.Unlock()

		// Within the grace window, neither adopted Ready VM is destroyed.
		time.Sleep(readyPollTimeout - 5*time.Second)
		if got := h.take(); len(got) != 0 {
			t.Fatalf("VMs destroyed during restart grace: %v", got)
		}

		// adopted-live reconnects and starts polling before grace expires.
		pollCtx, stopPoll := context.WithCancel(t.Context())
		defer stopPoll()
		pollDone := make(chan struct{})
		go func() {
			defer close(pollDone)
			for pollCtx.Err() == nil {
				req := httptest.NewRequest(http.MethodGet, "/guest/v1/assignment", nil).WithContext(pollCtx)
				_, _ = a.handOut(req, a.instances["adopted-live"])
			}
		}()

		time.Sleep(20 * time.Second)
		if got := strings.Join(h.take(), " "); got != "adopted-dead" {
			t.Fatalf("destroyed after grace = %q, want %q", got, "adopted-dead")
		}
		stopPoll()
		<-pollDone
	})
}

func TestCallerGuestIPBinding(t *testing.T) {
	vmDir := t.TempDir()
	b := &stubBackend{facts: api.BackendFacts{Name: "stub", AttachDisk: true}}
	a := &Agent{
		Options:   Options{Backend: b, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	i := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-ip"},
		TokenHash: secrets.Hash("tok-ip"),
		CreatedAt: time.Now(),
		Status:    api.InstanceStatus{ID: "ins-ip", Phase: api.PhaseBooting},
	})
	if err := i.store(); err != nil {
		t.Fatal(err)
	}
	i.savedSeq = i.seq
	a.instances[i.Spec.ID] = i

	// First /hello from an IPv4-mapped IPv6 address binds the canonical IPv4 address.
	req := httptest.NewRequest(http.MethodPost, "/guest/v1/hello", strings.NewReader(`{"runner_version":"2.0"}`))
	req.Header.Set("X-Runherd-Token", "tok-ip")
	req.RemoteAddr = "[::ffff:10.213.0.2]:49152"
	if _, err := a.hello(req, i); err != nil {
		t.Fatalf("hello failed: %v", err)
	}
	if i.GuestIP != "10.213.0.2" {
		t.Fatalf("GuestIP = %q, want %q", i.GuestIP, "10.213.0.2")
	}

	// Same token from bound IP (or mapped form) succeeds.
	for _, addr := range []string{"10.213.0.2:50000", "[::ffff:10.213.0.2]:50001"} {
		r := httptest.NewRequest(http.MethodGet, "/guest/v1/assignment", nil)
		r.Header.Set("X-Runherd-Token", "tok-ip")
		r.RemoteAddr = addr
		if got, err := a.caller(r); err != nil || got != i {
			t.Fatalf("caller(%s) = %v, %v; want %s, nil", addr, got, err, i.Spec.ID)
		}
	}

	// Same token from another VM's IP or missing RemoteAddr is rejected.
	for _, addr := range []string{"10.213.0.3:50000", ""} {
		r := httptest.NewRequest(http.MethodGet, "/guest/v1/assignment", nil)
		r.Header.Set("X-Runherd-Token", "tok-ip")
		r.RemoteAddr = addr
		if _, err := a.caller(r); !httpjson.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("caller(%q) err = %v, want CodeUnauthorized", addr, err)
		}
	}

	// Bound GuestIP survives restart via adopt().
	b.list = []vm.State{{ID: "ins-ip", Running: true}}
	restarted, err := New(t.Context(), Options{Backend: b, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	good := httptest.NewRequest(http.MethodGet, "/guest/v1/assignment", nil)
	good.Header.Set("X-Runherd-Token", "tok-ip")
	good.RemoteAddr = "10.213.0.2:55555"
	if _, err := restarted.caller(good); err != nil {
		t.Fatalf("restarted caller from bound IP failed: %v", err)
	}
	bad := httptest.NewRequest(http.MethodGet, "/guest/v1/assignment", nil)
	bad.Header.Set("X-Runherd-Token", "tok-ip")
	bad.RemoteAddr = "10.213.0.9:55555"
	if _, err := restarted.caller(bad); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("restarted caller from wrong IP err = %v, want CodeUnauthorized", err)
	}

	// Corrupt non-empty guest_ip in a persisted record fails closed.
	corruptRec := record{
		Spec:      api.InstanceSpec{ID: "ins-badip"},
		TokenHash: secrets.Hash("tok-badip"),
		GuestIP:   "not-an-ip",
		Status:    api.InstanceStatus{ID: "ins-badip", Phase: api.PhaseRunning},
	}
	raw, _ := json.Marshal(corruptRec)
	if err := os.WriteFile(filepath.Join(vmDir, "ins-badip.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	b.list = append(b.list, vm.State{ID: "ins-badip", Running: true})
	restarted2, err := New(t.Context(), Options{Backend: b, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	cr := httptest.NewRequest(http.MethodGet, "/guest/v1/assignment", nil)
	cr.Header.Set("X-Runherd-Token", "tok-badip")
	cr.RemoteAddr = "10.213.0.5:55555"
	if _, err := restarted2.caller(cr); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("corrupt guest_ip caller err = %v, want CodeUnauthorized", err)
	}
}

func TestHelloPersistFailureDoesNotBindIP(t *testing.T) {
	a := &Agent{
		Options:   Options{VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	i := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-fail"},
		TokenHash: secrets.Hash("tok-fail"),
		CreatedAt: time.Now(),
		Status:    api.InstanceStatus{ID: "ins-fail", Phase: api.PhaseBooting},
	})
	i.save = func(record) error { return errors.New("disk full") }
	a.instances[i.Spec.ID] = i

	req := httptest.NewRequest(http.MethodPost, "/guest/v1/hello", strings.NewReader(`{"runner_version":"2.0"}`))
	req.RemoteAddr = "10.213.0.7:12345"
	if _, err := a.hello(req, i); !httpjson.IsCode(err, api.CodeUnavailable) {
		t.Fatalf("hello err = %v, want CodeUnavailable", err)
	}
	if i.GuestIP != "" || i.Status.Phase != api.PhaseBooting {
		t.Fatalf("state mutated on save failure: guest_ip=%q phase=%s", i.GuestIP, i.Status.Phase)
	}
}

func TestServeGuestsLoopbackIsolation(t *testing.T) {
	b := &stubBackend{facts: api.BackendFacts{Name: "stub", AttachDisk: true}}
	a := &Agent{
		Options:   Options{Backend: b, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	for _, pair := range [][2]string{{"ins-a", "tok-a"}, {"ins-b", "tok-b"}} {
		i := a.newInstance(record{
			Spec:      api.InstanceSpec{ID: pair[0]},
			TokenHash: secrets.Hash(pair[1]),
			CreatedAt: time.Now(),
			Status:    api.InstanceStatus{ID: pair[0], Phase: api.PhaseBooting},
		})
		a.instances[pair[0]] = i
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		_ = a.serveGuests(ctx, l)
		close(done)
	}()
	defer func() { cancel(); <-done }()

	client := &http.Client{Timeout: 5 * time.Second}
	postHello := func(tok string) int {
		req, _ := http.NewRequest(http.MethodPost, "http://"+l.Addr().String()+"/guest/v1/hello", strings.NewReader(`{}`))
		req.Header.Set("X-Runherd-Token", tok)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := postHello("tok-a"); code != http.StatusNoContent {
		t.Fatalf("vm A hello status = %d, want 204", code)
	}
	if code := postHello("tok-b"); code != http.StatusNoContent {
		t.Fatalf("vm B hello status = %d, want 204", code)
	}
	if code := postHello("wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token hello status = %d, want 401", code)
	}
}

func TestGuestConnsCloseOnVMEnd(t *testing.T) {
	b := &stubBackend{facts: api.BackendFacts{Name: "stub", AttachDisk: true}}
	a := &Agent{
		Options:   Options{Backend: b, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	vmA := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-a"},
		TokenHash: secrets.Hash("tok-a"),
		CreatedAt: time.Now(),
		Status:    api.InstanceStatus{ID: "ins-a", Phase: api.PhaseReady},
	})
	vmB := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-b"},
		TokenHash: secrets.Hash("tok-b"),
		CreatedAt: time.Now(),
		Status:    api.InstanceStatus{ID: "ins-b", Phase: api.PhaseReady},
	})
	a.instances["ins-a"] = vmA
	a.instances["ins-b"] = vmB

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		_ = a.serveGuests(ctx, l)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
		// /exited queues a background save that can outlive the HTTP server.
		// Flush it before TempDir removes the VM records.
		if err := a.persist(vmB, false); err != nil {
			t.Errorf("save VM B exit: %v", err)
		}
	}()

	// Open a long-poll request for VM A.
	pollErr := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, "http://"+l.Addr().String()+"/guest/v1/assignment", nil)
		req.Header.Set("X-Runherd-Token", "tok-a")
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: false}}).Do(req)
		if err == nil {
			resp.Body.Close()
		}
		pollErr <- err
	}()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		a.mu.Lock()
		n := vmA.pollsInFlight
		a.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("VM A poll never started")
		}
	}

	// End VM A: its in-flight connection must be closed promptly.
	a.mu.Lock()
	vmA.cancel()
	a.mu.Unlock()
	select {
	case err := <-pollErr:
		if err == nil {
			t.Fatal("expected VM A poll connection to be closed on cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("VM A poll connection stayed open after cancel")
	}

	// VM B stays unaffected and can cleanly report /guest/v1/exited with 204.
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	req, _ := http.NewRequest(http.MethodPost, "http://"+l.Addr().String()+"/guest/v1/exited", strings.NewReader(`{"exit_code":0}`))
	req.Header.Set("X-Runherd-Token", "tok-b")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("VM B exited failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("VM B exited status = %d, want 204", resp.StatusCode)
	}
	if !resp.Close {
		t.Fatalf("expected Connection: close on /guest/v1/exited response")
	}
}

func TestStreamIdleDeadlineAndFlusher(t *testing.T) {
	var flushed atomic.Bool
	h := withStreamIdle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.EnableFullDuplex(); err != nil {
			t.Errorf("EnableFullDuplex failed: %v", err)
		}
		if err := rc.Flush(); err != nil {
			t.Errorf("Flush failed: %v", err)
		} else {
			flushed.Store(true)
		}
		if _, err := io.ReadAll(r.Body); err != nil {
			return
		}
		w.WriteHeader(http.StatusCreated)
	}), 200*time.Millisecond)
	s := httptest.NewServer(h)
	defer s.Close()

	// Stalled upload terminates when idle timeout elapses.
	conn, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, "PUT /upload HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(conn)
	if !flushed.Load() {
		t.Error("expected Flusher and EnableFullDuplex to work through deadlineResponseWriter")
	}
	if err != nil && !errors.Is(err, io.EOF) {
		t.Logf("stalled stream terminated with: %v", err)
	}

	// Active upload sending chunks every 40ms succeeds past the 200ms idle timeout.
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		for range 8 {
			time.Sleep(40 * time.Millisecond)
			if _, err := pw.Write([]byte("chunk-data")); err != nil {
				return
			}
		}
	}()
	req, _ := http.NewRequest(http.MethodPut, s.URL+"/active", pr)
	req.ContentLength = 80
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("active stream failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("active stream status = %d, want 200", resp.StatusCode)
	}
}

type stubBackend struct {
	vm.Backend
	mu        sync.Mutex
	facts     api.BackendFacts
	probeErr  error
	probeHits atomic.Int32
	list      []vm.State
	attached  atomic.Int32
}

func (b *stubBackend) Probe(context.Context) (api.BackendFacts, error) {
	b.probeHits.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.facts, b.probeErr
}

func (b *stubBackend) List(context.Context) ([]vm.State, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.list, nil
}

func (b *stubBackend) Attach(context.Context, string, vm.Disk) error {
	b.attached.Add(1)
	return nil
}

type stubCache struct {
	Cache
	guestHits   atomic.Int32
	prepareHits atomic.Int32
}

func (c *stubCache) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (c *stubCache) ServeGuest(w http.ResponseWriter, r *http.Request, _ string) {
	c.guestHits.Add(1)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"ok":true}`)
}

func (c *stubCache) PrepareVolume(context.Context, string, api.AttachRequest) (api.AttachResponse, string, func(bool), error) {
	c.prepareHits.Add(1)
	return api.AttachResponse{Hit: true, Serial: "vol1"}, "/tmp/vol1", func(bool) {}, nil
}

func TestVolumeCacheGatedByAttachDisk(t *testing.T) {
	run := func(t *testing.T, attachDisk bool) (*stubBackend, *stubCache, string) {
		t.Helper()
		b := &stubBackend{facts: api.BackendFacts{Name: "stub", AttachDisk: attachDisk}}
		c := &stubCache{}
		a := &Agent{
			Options:   Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
			wake:      make(chan struct{}, 1),
			instances: map[string]*instance{},
		}
		a.instances["ins-1"] = a.newInstance(record{
			Spec:      api.InstanceSpec{ID: "ins-1"},
			TokenHash: secrets.Hash("tok-1"),
			CreatedAt: time.Now(),
			Status:    api.InstanceStatus{ID: "ins-1", Phase: api.PhaseRunning},
		})
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			_ = a.serveGuests(ctx, l)
			close(done)
		}()
		t.Cleanup(func() { cancel(); <-done })
		return b, c, "http://" + l.Addr().String()
	}

	do := func(t *testing.T, method, url, body string) int {
		t.Helper()
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("X-Runherd-Token", "tok-1")
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	t.Run("unsupported_backend", func(t *testing.T) {
		b, c, base := run(t, false)
		// Regular actions cache works without probing backend.
		if code := do(t, http.MethodPost, base+"/guest/v1/cache/actions/twirp/github.actions.results.api.v1.CacheService/CreateCacheEntry", `{}`); code != http.StatusOK {
			t.Fatalf("actions cache status = %d, want 200", code)
		}
		if b.probeHits.Load() != 0 {
			t.Fatalf("actions cache unexpectedly probed backend (%d times)", b.probeHits.Load())
		}
		// Volume cache returns 404 without touching Cache.ServeGuest.
		if code := do(t, http.MethodPost, base+"/guest/v1/cache/volume/twirp/github.actions.results.api.v1.CacheService/CreateCacheEntry", `{}`); code != http.StatusNotFound {
			t.Fatalf("volume cache status = %d, want 404", code)
		}
		if c.guestHits.Load() != 1 {
			t.Fatalf("ServeGuest hits = %d, want 1 (actions only)", c.guestHits.Load())
		}
		// Attach returns 501 (CodeUnsupported) without preparing or attaching.
		if code := do(t, http.MethodPost, base+"/guest/v1/attach", `{"key":"k"}`); code != http.StatusNotImplemented {
			t.Fatalf("attach status = %d, want 501", code)
		}
		if c.prepareHits.Load() != 0 || b.attached.Load() != 0 {
			t.Fatalf("unexpected attach activity: prepare=%d attach=%d", c.prepareHits.Load(), b.attached.Load())
		}
		// Probe result is cached.
		if b.probeHits.Load() != 1 {
			t.Fatalf("probe hits = %d, want 1", b.probeHits.Load())
		}
	})

	t.Run("supported_backend", func(t *testing.T) {
		_, c, base := run(t, true)
		if code := do(t, http.MethodPost, base+"/guest/v1/cache/volume/twirp/github.actions.results.api.v1.CacheService/CreateCacheEntry", `{}`); code != http.StatusOK {
			t.Fatalf("volume cache status = %d, want 200", code)
		}
		if code := do(t, http.MethodPost, base+"/guest/v1/attach", `{"key":"k"}`); code != http.StatusOK {
			t.Fatalf("attach status = %d, want 200", code)
		}
		if c.guestHits.Load() != 1 || c.prepareHits.Load() != 1 {
			t.Fatalf("hits = guest:%d prepare:%d, want 1,1", c.guestHits.Load(), c.prepareHits.Load())
		}
	})

	t.Run("transient_probe_error_retried", func(t *testing.T) {
		b, c, base := run(t, true)
		b.mu.Lock()
		b.probeErr = errors.New("temporary")
		b.mu.Unlock()
		if code := do(t, http.MethodPost, base+"/guest/v1/cache/volume/twirp/github.actions.results.api.v1.CacheService/CreateCacheEntry", `{}`); code != http.StatusNotFound {
			t.Fatalf("volume cache on probe error = %d, want 404", code)
		}
		b.mu.Lock()
		b.probeErr = nil
		b.mu.Unlock()
		if code := do(t, http.MethodPost, base+"/guest/v1/cache/volume/twirp/github.actions.results.api.v1.CacheService/CreateCacheEntry", `{}`); code != http.StatusOK {
			t.Fatalf("volume cache after probe recovery = %d, want 200", code)
		}
		if b.probeHits.Load() != 2 || c.guestHits.Load() != 1 {
			t.Fatalf("probe=%d guest=%d, want 2,1", b.probeHits.Load(), c.guestHits.Load())
		}
	})
}
