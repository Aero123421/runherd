package fleet

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
)

func offerTunnel(t *testing.T, p *pool) (tunnelID string, cancel context.CancelFunc, dialErr <-chan error) {
	t.Helper()
	p.add("a", 8, 16)
	p.rawSync("a", "ses-t", 1, "")
	id := p.launch("small", "ss-1")
	p.rawSync("a", "ses-t", 2, "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})
	dialCtx, cancel := context.WithCancel(t.Context())
	ch := make(chan error, 1)
	go func() {
		conn, err := p.Dial(dialCtx, id, 22)
		if err == nil {
			_ = conn.Close()
		}
		ch <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for seq := uint64(3); time.Now().Before(deadline); seq++ {
		resp := p.rawSync("a", "ses-t", seq, "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})
		if len(resp.Tunnels) == 1 {
			return resp.Tunnels[0].ID, cancel, ch
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	t.Fatal("timed out waiting for tunnel offer")
	return "", nil, nil
}

func TestReserveTunnelAcceptReleaseAndConflicts(t *testing.T) {
	p := newPool(t, Config{})
	tid, cancel, dialErr := offerTunnel(t, p)
	defer cancel()

	// Wrong tunnel ID or wrong agent fails with ErrNotFound.
	if _, err := p.ReserveTunnel("a", "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing tunnel: got %v, want ErrNotFound", err)
	}
	if _, err := p.ReserveTunnel("other", tid); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("wrong agent: got %v, want ErrNotFound", err)
	}

	// Reserve succeeds; duplicate reserve and direct Accept fail while reserved.
	res, err := p.ReserveTunnel("a", tid)
	if err != nil {
		t.Fatalf("ReserveTunnel failed: %v", err)
	}
	if _, err := p.ReserveTunnel("a", tid); !errors.Is(err, ErrTunnelReserved) {
		t.Fatalf("duplicate ReserveTunnel: got %v, want ErrTunnelReserved", err)
	}
	c1, c2 := net.Pipe()
	if err := p.Accept("a", tid, c2); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("direct Accept while reserved: got %v, want ErrNotFound", err)
	}
	c1.Close()
	c2.Close()

	// Release returns the offer to unreserved state so a retry succeeds.
	res.Release()
	res.Release() // idempotent
	if err := res.Accept(nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Accept after Release: got %v, want ErrNotFound", err)
	}

	res2, err := p.ReserveTunnel("a", tid)
	if err != nil {
		t.Fatalf("ReserveTunnel after Release failed: %v", err)
	}
	c3, c4 := net.Pipe()
	defer c3.Close()
	if err := res2.Accept(c4); err != nil {
		t.Fatalf("res2.Accept failed: %v", err)
	}
	res2.Release() // no-op after Accept
	if err := <-dialErr; err != nil && err != io.EOF {
		t.Fatalf("Dial failed: %v", err)
	}
	if _, err := p.ReserveTunnel("a", tid); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ReserveTunnel after Accept: got %v, want ErrNotFound", err)
	}
}

func TestReserveTunnelDialCanceledWhileReservedDoesNotDeadlock(t *testing.T) {
	p := newPool(t, Config{})
	tid, cancel, dialErr := offerTunnel(t, p)

	res, err := p.ReserveTunnel("a", tid)
	if err != nil {
		t.Fatalf("ReserveTunnel failed: %v", err)
	}
	// Cancel Dial while reservation is still held; Dial must return promptly
	// instead of blocking on <-t.conn.
	cancel()
	select {
	case err := <-dialErr:
		if err == nil {
			t.Fatal("expected Dial error after cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Dial deadlocked while tunnel was reserved")
	}

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	if err := res.Accept(c2); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Accept after Dial canceled: got %v, want ErrNotFound", err)
	}
}

func TestReserveTunnelConcurrentSingleWinner(t *testing.T) {
	p := newPool(t, Config{})
	tid, cancel, dialErr := offerTunnel(t, p)
	defer cancel()

	const n = 16
	var wg sync.WaitGroup
	var wins atomic.Int32
	var busy atomic.Int32
	var winner *TunnelReservation
	var winMu sync.Mutex

	start := make(chan struct{})
	for range n {
		wg.Go(func() {
			<-start
			res, err := p.ReserveTunnel("a", tid)
			switch {
			case err == nil:
				wins.Add(1)
				winMu.Lock()
				winner = res
				winMu.Unlock()
			case errors.Is(err, ErrTunnelReserved):
				busy.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 || busy.Load() != n-1 {
		t.Fatalf("wins=%d busy=%d, want 1 and %d", wins.Load(), busy.Load(), n-1)
	}
	c1, c2 := net.Pipe()
	defer c1.Close()
	if err := winner.Accept(c2); err != nil {
		t.Fatalf("winner.Accept failed: %v", err)
	}
	if err := <-dialErr; err != nil && err != io.EOF {
		t.Fatalf("Dial failed: %v", err)
	}
}

func TestBeginUpgradeRechecksDial(t *testing.T) {
	p := newPool(t, Config{})
	tid, cancel, dialErr := offerTunnel(t, p)
	defer cancel()
	r, err := p.ReserveTunnel("a", tid)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Release()
	cancel() // The caller left while the HTTP handler was checking leadership.
	if err := r.BeginUpgrade(); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("canceled upgrade: %v", err)
	}
	if err := <-dialErr; err == nil {
		t.Fatal("canceled Dial succeeded")
	}
}

func TestFailedUpgradeReoffersTunnel(t *testing.T) {
	p := newPool(t, Config{})
	tid, cancel, dialErr := offerTunnel(t, p)
	defer cancel()
	r, err := p.ReserveTunnel("a", tid)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.BeginUpgrade(); err != nil {
		t.Fatal(err)
	}
	if x, _, err := p.desired("a"); err != nil || len(x.Tunnels) != 0 {
		t.Fatalf("tunnels while opening: %v, %v", x.Tunnels, err)
	}
	r.Release()
	if x, _, err := p.desired("a"); err != nil || len(x.Tunnels) != 1 || x.Tunnels[0].ID != tid {
		t.Fatalf("tunnels after failed upgrade: %v, %v", x.Tunnels, err)
	}
	cancel()
	<-dialErr
}

func TestDialCanceledReturnsContextError(t *testing.T) {
	p := newPool(t, Config{})
	p.add("a", 8, 16)
	p.rawSync("a", "ses-t", 1, "")
	id := p.launch("small", "ss-1")
	p.rawSync("a", "ses-t", 2, "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})

	preCanceled, preCancel := context.WithCancel(t.Context())
	preCancel()
	if _, err := p.Dial(preCanceled, id, 22); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled Dial: got %v, want context.Canceled", err)
	}
	if x, _, err := p.desired("a"); err != nil || len(x.Tunnels) != 0 {
		t.Fatalf("pre-canceled Dial offered tunnel: %v, %v", x.Tunnels, err)
	}

	dialCtx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		conn, err := p.Dial(dialCtx, id, 22)
		if conn != nil {
			conn.Close()
		}
		errCh <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for seq := uint64(3); time.Now().Before(deadline); seq++ {
		resp := p.rawSync("a", "ses-t", seq, "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})
		if len(resp.Tunnels) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Dial: got %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled Dial did not return promptly")
	}
}

func TestTunnelFencedOnEntryAndCompletion(t *testing.T) {
	t.Run("entry_methods_and_reserved_completion_fail_closed", func(t *testing.T) {
		p := newPool(t, Config{})
		tid, cancel, dialErr := offerTunnel(t, p)
		defer cancel()

		res, err := p.ReserveTunnel("a", tid)
		if err != nil {
			t.Fatalf("ReserveTunnel before fence: %v", err)
		}
		p.mu.Lock()
		p.noteWriteError(store.ErrCommitUncertain)
		p.mu.Unlock()

		select {
		case err := <-dialErr:
			if !errors.Is(err, store.ErrCommitUncertain) {
				t.Fatalf("in-flight Dial after fence = %v, want ErrCommitUncertain", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight Dial did not wake promptly after fence")
		}

		if err := res.BeginUpgrade(); !errors.Is(err, store.ErrCommitUncertain) {
			t.Fatalf("BeginUpgrade after fence = %v, want ErrCommitUncertain", err)
		}
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		if err := res.Accept(c2); !errors.Is(err, store.ErrCommitUncertain) {
			t.Fatalf("res.Accept after fence = %v, want ErrCommitUncertain", err)
		}
		res.Release()

		if _, err := p.ReserveTunnel("a", tid); !errors.Is(err, store.ErrCommitUncertain) {
			t.Fatalf("ReserveTunnel after fence = %v, want ErrCommitUncertain", err)
		}
		if err := p.Accept("a", tid, c2); !errors.Is(err, store.ErrCommitUncertain) {
			t.Fatalf("Accept after fence = %v, want ErrCommitUncertain", err)
		}
		if _, err := p.Dial(t.Context(), "missing", 22); !errors.Is(err, store.ErrCommitUncertain) {
			t.Fatalf("Dial after fence = %v, want ErrCommitUncertain", err)
		}
		if len(p.tunnels) != 0 {
			t.Fatalf("expected fenced tunnel removed, got %d remaining", len(p.tunnels))
		}
	})

	t.Run("dial_completion_closes_conn_when_fenced", func(t *testing.T) {
		p := newPool(t, Config{})
		tid, cancel, dialErr := offerTunnel(t, p)
		defer cancel()

		c1, c2 := net.Pipe()
		defer c1.Close()
		// Simulate Accept completing immediately before the fence fires.
		p.mu.Lock()
		tun := p.tunnels[tid]
		if tun == nil {
			p.mu.Unlock()
			t.Fatal("missing tunnel offer")
		}
		tun.taken = true
		delete(p.tunnels, tid)
		tun.conn <- c2
		p.uncertain = store.ErrCommitUncertain
		p.mu.Unlock()

		select {
		case err := <-dialErr:
			if !errors.Is(err, store.ErrCommitUncertain) {
				t.Fatalf("Dial completion after fence = %v, want ErrCommitUncertain", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Dial did not return after completion under fence")
		}
		var buf [1]byte
		if _, err := c1.Read(buf[:]); err == nil {
			t.Fatal("expected peer connection closed when Dial failed due to fence")
		}
	})
}
