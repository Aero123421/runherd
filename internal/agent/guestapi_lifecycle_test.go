package agent

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/vm"
)

type blockingProbeBackend struct {
	vm.Backend
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
	mu      sync.Mutex
	facts   api.BackendFacts
	err     error
}

func (b *blockingProbeBackend) Probe(ctx context.Context) (api.BackendFacts, error) {
	b.calls.Add(1)
	if b.started != nil {
		select {
		case <-b.started:
		default:
			close(b.started)
		}
	}
	if b.release != nil {
		select {
		case <-b.release:
		case <-ctx.Done():
			return api.BackendFacts{}, ctx.Err()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.facts, b.err
}

func TestAttachCapSingleflightBackoffAndCancel(t *testing.T) {
	nowVal := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowVal
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		nowVal = nowVal.Add(d)
		clockMu.Unlock()
	}

	b := &blockingProbeBackend{
		started: make(chan struct{}),
		release: make(chan struct{}),
		err:     errors.New("temporary hypervisor stall"),
	}
	cap := &attachCap{backend: b, now: now}

	// Start caller 1 (triggers probe) and caller 2 (cancels while waiting) and caller 3 (shares probe).
	res1 := make(chan bool, 1)
	res2 := make(chan bool, 1)
	res3 := make(chan bool, 1)
	wait2, cancel2 := context.WithCancel(t.Context())
	go func() { res1 <- cap.supports(t.Context(), t.Context()) }()
	<-b.started
	go func() { res2 <- cap.supports(t.Context(), wait2) }()
	go func() { res3 <- cap.supports(t.Context(), t.Context()) }()

	// Caller 2 must stop waiting promptly without aborting the shared probe.
	cancel2()
	select {
	case ok := <-res2:
		if ok {
			t.Fatal("cancelled waiter returned true")
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled waiter did not unblock promptly")
	}

	// Wait briefly to confirm caller 3 joined the in-flight probe (still 1 Probe call).
	time.Sleep(20 * time.Millisecond)
	if got := b.calls.Load(); got != 1 {
		t.Fatalf("probe calls while in flight = %d, want 1", got)
	}

	// Release probe with error: both remaining callers get false.
	// A single fast transient error stays retryable immediately; a second
	// consecutive failure triggers backoff.
	close(b.release)
	if <-res1 || <-res3 {
		t.Fatal("expected false on failed probe")
	}
	if got := cap.supports(t.Context(), t.Context()); got {
		t.Fatal("expected false on second failed probe")
	}
	if got := b.calls.Load(); got != 2 {
		t.Fatalf("probe calls after first retry = %d, want 2", got)
	}
	if got := cap.supports(t.Context(), t.Context()); got {
		t.Fatal("expected false during backoff")
	}
	if got := b.calls.Load(); got != 2 {
		t.Fatalf("probe calls during backoff = %d, want 2", got)
	}

	// Advance past backoff and let Probe succeed: result is cached.
	b.mu.Lock()
	b.err = nil
	b.facts = api.BackendFacts{AttachDisk: true}
	b.mu.Unlock()
	advance(guestProbeBackoff)
	if !cap.supports(t.Context(), t.Context()) {
		t.Fatal("expected true after backoff and successful probe")
	}
	if !cap.supports(t.Context(), t.Context()) {
		t.Fatal("expected cached true")
	}
	if got := b.calls.Load(); got != 3 {
		t.Fatalf("probe calls after cache = %d, want 3", got)
	}

	// A timeout error triggers backoff on the first failure.
	tb := &blockingProbeBackend{err: context.DeadlineExceeded}
	tcap := &attachCap{backend: tb, now: now}
	if tcap.supports(t.Context(), t.Context()) {
		t.Fatal("expected false on probe timeout")
	}
	if tcap.supports(t.Context(), t.Context()) {
		t.Fatal("expected false during timeout backoff")
	}
	if got := tb.calls.Load(); got != 1 {
		t.Fatalf("timeout probe calls during backoff = %d, want 1", got)
	}
}

func TestCacheRejectsEndingVM(t *testing.T) {
	b := &stubBackend{facts: api.BackendFacts{Name: "stub", AttachDisk: true}}
	cache := &stubCache{}
	a := &Agent{
		Options:   Options{Backend: b, Cache: cache, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}

	addVM := func(id, tok string, mutate func(*instance)) *instance {
		vm := a.newInstance(record{
			Spec:      api.InstanceSpec{ID: id},
			TokenHash: secrets.Hash(tok),
			CreatedAt: time.Now(),
			Status:    api.InstanceStatus{ID: id, Phase: api.PhaseReady},
		})
		if mutate != nil {
			mutate(vm)
		}
		a.instances[id] = vm
		return vm
	}

	addVM("ins-ok", "tok-ok", nil)
	addVM("ins-done", "tok-done", func(i *instance) { i.cancel() })
	addVM("ins-unwanted", "tok-unwanted", func(i *instance) { i.Unwanted = true })
	addVM("ins-exited", "tok-exited", func(i *instance) { i.Status.Phase = api.PhaseExited })
	addVM("ins-destroy", "tok-destroy", func(i *instance) { i.destroyPending = true })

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

	do := func(tok string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+l.Addr().String()+"/guest/v1/cache/actions/test", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Runherd-Token", tok)
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}

	// Positive control: active ready VM reaches ServeGuest.
	if resp := do("tok-ok"); resp.StatusCode != http.StatusOK {
		t.Fatalf("active VM cache status = %d, want 200", resp.StatusCode)
	}
	if got := cache.guestHits.Load(); got != 1 {
		t.Fatalf("ServeGuest hits after active VM = %d, want 1", got)
	}

	// Ending VMs must be rejected with 409 Conflict and Connection: close without reaching ServeGuest.
	for _, tok := range []string{"tok-done", "tok-unwanted", "tok-exited", "tok-destroy"} {
		resp := do(tok)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("%s cache status = %d, want 409", tok, resp.StatusCode)
		}
		if !resp.Close {
			t.Fatalf("%s cache response did not close connection", tok)
		}
	}
	if got := cache.guestHits.Load(); got != 1 {
		t.Fatalf("ServeGuest hits after ending VMs = %d, want 1", got)
	}
}

type ignoringCtxProbeBackend struct {
	vm.Backend
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (b *ignoringCtxProbeBackend) Probe(context.Context) (api.BackendFacts, error) {
	b.calls.Add(1)
	if b.started != nil {
		select {
		case <-b.started:
		default:
			close(b.started)
		}
	}
	<-b.release
	return api.BackendFacts{AttachDisk: true}, nil
}

func TestAttachCapWaitTimeoutAndNegativeTTL(t *testing.T) {
	t.Run("wait timeout bounds hung probe", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		b := &ignoringCtxProbeBackend{started: make(chan struct{}), release: release}
		cap := &attachCap{backend: b, waitTimeout: 50 * time.Millisecond}

		done := make(chan bool, 1)
		go func() { done <- cap.supports(t.Context(), t.Context()) }()
		<-b.started
		select {
		case ok := <-done:
			if ok {
				t.Fatal("hung probe returned true")
			}
		case <-time.After(time.Second):
			t.Fatal("supports() did not time out waiting for hung probe")
		}
		// Positive control: fast backend within waitTimeout returns true.
		fast := &blockingProbeBackend{facts: api.BackendFacts{AttachDisk: true}}
		fcap := &attachCap{backend: fast, waitTimeout: 50 * time.Millisecond}
		if !fcap.supports(t.Context(), t.Context()) {
			t.Fatal("fast probe returned false")
		}
	})

	t.Run("negative result expires after TTL", func(t *testing.T) {
		nowVal := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		now := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return nowVal
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			nowVal = nowVal.Add(d)
			clockMu.Unlock()
		}

		b := &blockingProbeBackend{facts: api.BackendFacts{AttachDisk: false}}
		cap := &attachCap{backend: b, now: now}
		if cap.supports(t.Context(), t.Context()) {
			t.Fatal("expected false for unsupported backend")
		}
		// Cached before TTL expires.
		advance(guestProbeTTL / 2)
		if cap.supports(t.Context(), t.Context()) {
			t.Fatal("expected cached false before TTL")
		}
		if got := b.calls.Load(); got != 1 {
			t.Fatalf("probe calls before TTL = %d, want 1", got)
		}

		// After TTL expires, re-probe picks up repaired AttachDisk=true.
		b.mu.Lock()
		b.facts = api.BackendFacts{AttachDisk: true}
		b.mu.Unlock()
		advance(guestProbeTTL)
		if !cap.supports(t.Context(), t.Context()) {
			t.Fatal("expected true after negative TTL expired and backend recovered")
		}
		if got := b.calls.Load(); got != 2 {
			t.Fatalf("probe calls after recovery = %d, want 2", got)
		}

		// Positive control: supported=true stays cached past TTL.
		advance(2 * guestProbeTTL)
		if !cap.supports(t.Context(), t.Context()) {
			t.Fatal("expected cached true")
		}
		if got := b.calls.Load(); got != 2 {
			t.Fatalf("probe calls after positive cache = %d, want 2", got)
		}
	})
}
