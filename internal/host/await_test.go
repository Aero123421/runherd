package host

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

type probeLink struct {
	*agent.Link
	report func(api.SyncRequest)
}

func (l probeLink) Do(_ context.Context, method, path string, in, _ any) (bool, error) {
	if method != http.MethodPost || path != "/agent/v1/sync" {
		return false, errors.New("unexpected probe request")
	}
	l.report(in.(api.SyncRequest))
	return true, nil
}

func TestAwaitSendsIncompleteInventory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var req api.SyncRequest
	link := probeLink{report: func(got api.SyncRequest) {
		req = got
		cancel()
	}}
	h := &hypervisor{missing: errors.New("temporary probe error")}
	m := newMachine(h, func() (hostinfo.Disk, error) {
		return hostinfo.Disk{Total: 500 << 30, Free: 400 << 30}, nil
	})
	m.link = link

	if err := m.await(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("await() = %v, want context.Canceled", err)
	}
	if !req.InventoryIncomplete {
		t.Errorf("InventoryIncomplete = false, want true")
	}
	if req.Revision != "" {
		t.Errorf("Revision = %q, want empty (for skew safety with older servers)", req.Revision)
	}
	if req.Session == "" || req.Seq != 1 {
		t.Errorf("Session=%q Seq=%d, want non-empty session and seq=1", req.Session, req.Seq)
	}
	if req.State.Accepting || !strings.HasPrefix(req.State.Reason, "it cannot run VMs:") {
		t.Errorf("State = %+v, want Accepting=false and probe failure reason", req.State)
	}
	if len(req.Facts.Backends) != 0 || len(req.Instances) != 0 {
		t.Errorf("Backends=%+v Instances=%+v, want both empty", req.Facts.Backends, req.Instances)
	}
}

func TestAwaitSkipsSyncWhenProbeSucceeds(t *testing.T) {
	link := probeLink{report: func(api.SyncRequest) {
		t.Fatal("await sent a sync request even though Probe succeeded")
	}}
	m := newMachine(&hypervisor{}, func() (hostinfo.Disk, error) {
		return hostinfo.Disk{Total: 500 << 30, Free: 400 << 30}, nil
	})
	m.link = link

	if err := m.await(t.Context()); err != nil {
		t.Fatalf("await() = %v, want nil", err)
	}
}

func TestAwaitDoesNotAdvertisePeerURL(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var req api.SyncRequest
	link := probeLink{report: func(got api.SyncRequest) {
		req = got
		cancel()
	}}
	h := &hypervisor{missing: errors.New("backend unavailable")}
	m := newMachine(h, func() (hostinfo.Disk, error) {
		return hostinfo.Disk{Total: 500 << 30, Free: 400 << 30}, nil
	})
	m.cfg.Peer.URL = "https://peer.example:7444/"
	m.link = link

	if err := m.await(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("await() = %v, want context.Canceled", err)
	}
	if req.Facts.PeerURL != "" {
		t.Fatalf("PeerURL advertised while backend not ready: %q", req.Facts.PeerURL)
	}
}

func TestServePeersAdvertisesAndRefreshesPeerURL(t *testing.T) {
	h := &hypervisor{}
	m := newMachine(h, func() (hostinfo.Disk, error) {
		return hostinfo.Disk{Total: 500 << 30, Free: 400 << 30}, nil
	})
	m.cfg.Peer.URL = "https://peer.example:7444/"

	// Even after backend probe succeeds, PeerURL stays empty before ServePeers starts.
	m.probe(t.Context())
	drain := func() bool {
		select {
		case <-m.wake:
			return true
		default:
			return false
		}
	}
	drain()
	if f, _ := m.currentFacts(t.Context()); len(f.Backends) != 1 || f.PeerURL != "" {
		t.Fatalf("before ServePeers: facts=%+v, want backend present and empty PeerURL", f)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	restored := make(chan struct{})
	serving := make(chan struct{})
	stopServe := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- m.servePeers(t.Context(), restored, l, func(context.Context, net.Listener) error {
			close(serving)
			<-stopServe
			return nil
		})
	}()

	// Before restored closes, PeerURL must remain empty.
	m.probe(t.Context())
	if f, _ := m.currentFacts(t.Context()); f.PeerURL != "" {
		t.Fatalf("before restore finished: PeerURL=%q, want empty", f.PeerURL)
	}

	close(restored)
	<-serving
	if f, _ := m.currentFacts(t.Context()); f.PeerURL != "https://peer.example:7444" {
		t.Fatalf("while ServePeers running: PeerURL=%q, want https://peer.example:7444", f.PeerURL)
	}
	if !drain() {
		t.Fatal("expected wake poke when ServePeers started")
	}

	// Legitimate peer-only / serving host keeps advertising PeerURL if backend later fails.
	h.missing = errors.New("hypervisor went away")
	m.probe(t.Context())
	if f, _ := m.currentFacts(t.Context()); len(f.Backends) != 0 || f.PeerURL != "https://peer.example:7444" {
		t.Fatalf("while serving peers with failed probe: facts=%+v", f)
	}

	// Stopping ServePeers clears PeerURL and pokes.
	drain()
	close(stopServe)
	if err := <-done; err != nil {
		t.Fatalf("servePeers() = %v, want nil", err)
	}
	if f, _ := m.currentFacts(t.Context()); f.PeerURL != "" {
		t.Fatalf("after ServePeers stopped: PeerURL=%q, want empty", f.PeerURL)
	}
	if !drain() {
		t.Fatal("expected wake poke when ServePeers stopped")
	}

	// Concurrent probe and setPeers must be race-free and never drop newly enabled PeerURL.
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			m.probe(t.Context())
		}()
		go func() {
			defer wg.Done()
			m.setPeers(true)
			m.setPeers(false)
		}()
	}
	wg.Wait()
}
