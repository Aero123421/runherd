package cache

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
)

func TestServePeersBackgroundAdmissionCap(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	host := newMachine(t, s, conf())
	content := randomBytes(16 << 20)
	host.save("k", content)
	url := host.servePeers()
	digest := digestOf(content)

	good := conf()
	deleted := conf()
	goodID, goodSerial := peerCertInfo(t, good)
	delID, _ := peerCertInfo(t, deleted)
	s.set(func() {
		s.peerCheck = func(_ context.Context, req api.PeerCheckRequest) (api.PeerCheckResponse, error) {
			if req.AgentID == goodID && req.CertSerial == goodSerial {
				return api.PeerCheckResponse{Allowed: true}, nil
			}
			if req.AgentID == delID {
				return api.PeerCheckResponse{Allowed: false}, nil
			}
			return api.PeerCheckResponse{Allowed: false}, nil
		}
	})

	goodClient := peerClient(good)
	defer goodClient.CloseIdleConnections()
	delClient := peerClient(deleted)
	defer delClient.CloseIdleConnections()

	open := make([]*http.Response, 0, maxPeerStreams)
	defer func() {
		for _, resp := range open {
			resp.Body.Close()
		}
	}()

	getWith := func(cl *http.Client, priority string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+digest, nil)
		if err != nil {
			t.Fatal(err)
		}
		if priority != "" {
			req.Header.Set(api.HeaderPeerPriority, priority)
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Fill up to maxBackgroundPeerStreams (8) with background requests.
	for i := range maxBackgroundPeerStreams {
		resp := getWith(goodClient, api.PeerPriorityBackground)
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("background stream %d got %s, want 200", i, resp.Status)
		}
		open = append(open, resp)
	}

	// Deleted peer still gets 403 before slot check.
	if resp := getWith(delClient, api.PeerPriorityBackground); resp.StatusCode != http.StatusForbidden {
		resp.Body.Close()
		t.Fatalf("deleted background peer got %s, want 403", resp.Status)
	} else {
		resp.Body.Close()
	}

	// 9th background request gets 503.
	if resp := getWith(goodClient, api.PeerPriorityBackground); resp.StatusCode != http.StatusServiceUnavailable {
		resp.Body.Close()
		t.Fatalf("9th background stream got %s, want 503", resp.Status)
	} else {
		resp.Body.Close()
	}

	// Remaining 24 slots stay available for foreground requests (and legacy peers without header).
	for i := maxBackgroundPeerStreams; i < maxPeerStreams; i++ {
		resp := getWith(goodClient, "")
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("foreground stream %d got %s, want 200", i, resp.Status)
		}
		open = append(open, resp)
	}

	// Past maxPeerStreams (32), foreground gets 503 too.
	if resp := getWith(goodClient, ""); resp.StatusCode != http.StatusServiceUnavailable {
		resp.Body.Close()
		t.Fatalf("33rd foreground stream got %s, want 503", resp.Status)
	} else {
		resp.Body.Close()
	}
}

func TestReplicaPullSendsPriorityHeaderAndIsSingleFlight(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	peerConf := conf()
	peerID, _ := peerCertInfo(t, peerConf)
	dst := newMachine(t, s, conf())

	data1 := randomBytes(64 << 10)
	data2 := randomBytes((64 << 10) + 1)
	d1, d2 := digestOf(data1), digestOf(data2)
	blobs := map[string][]byte{d1: data1, d2: data2}

	var cur, maxSeen, gotBGHeader atomic.Int32
	gate := make(chan struct{})
	firstEntered := make(chan struct{})
	var once sync.Once
	url := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(api.HeaderPeerPriority) == api.PeerPriorityBackground {
			gotBGHeader.Add(1)
		}
		n := cur.Add(1)
		for {
			old := maxSeen.Load()
			if n <= old || maxSeen.CompareAndSwap(old, n) {
				break
			}
		}
		defer cur.Add(-1)
		d := r.URL.Path[len(api.PeerBlobPath):]
		if d == d1 {
			once.Do(func() { close(firstEntered) })
			<-gate
		}
		data := blobs[d]
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = w.Write(data)
	})

	dst.replicaPoll = 20 * time.Millisecond
	dst.replicaBackoffMin = 30 * time.Millisecond
	dst.replicaLocalWait = 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dst.runReplicas(ctx)
	}()

	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: d1, Size: int64(len(data1)), Sources: []api.BlobSource{{Agent: peerID, URL: url + d1, Tier: "ssd"}}},
		{Digest: d2, Size: int64(len(data2)), Sources: []api.BlobSource{{Agent: peerID, URL: url + d2, Tier: "ssd"}}},
	})

	select {
	case <-firstEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("first replica did not start")
	}
	time.Sleep(60 * time.Millisecond)
	if maxSeen.Load() != 1 {
		t.Fatalf("max concurrent background pulls = %d, want 1", maxSeen.Load())
	}
	close(gate)

	waitForBlob(t, dst.blobs, d1, data1)
	waitForBlob(t, dst.blobs, d2, data2)
	if gotBGHeader.Load() < 2 {
		t.Fatalf("expected %s=%s header on both pulls, got %d", api.HeaderPeerPriority, api.PeerPriorityBackground, gotBGHeader.Load())
	}
	// Replicated blobs are unpinned so VMs/caches can evict them.
	if idle := dst.blobs.Idle(dst.blobs.Tiers()[0].Path); idle != int64(len(data1)+len(data2)) {
		t.Fatalf("Idle() = %d, want %d (unpinned)", idle, len(data1)+len(data2))
	}
	cancel()
	<-done
}

func TestReplicaBackoffTracksFailedSources(t *testing.T) {
	t.Parallel()
	dst := newMachine(t, newServer(), newAgents(t)())
	now := time.Now()
	digest := digestOf([]byte("test"))
	failed := []api.BlobSource{{Agent: "a"}, {Agent: "b"}}
	backoff := map[string]replicaBackoff{
		digest: {sources: failed, attempts: 3, next: now.Add(time.Minute)},
	}
	spec := api.ReplicaSpec{Digest: digest, Size: 4, Sources: []api.BlobSource{{Agent: "b", LoadPct: 40}, {Agent: "a"}}}
	dst.SetReplicas([]api.ReplicaSpec{spec})
	if _, ok := dst.pickReplica(backoff, nil, now); ok || backoff[digest].attempts != 3 {
		t.Fatal("a reorder or load change must preserve retry backoff")
	}
	spec.Sources[0].Agent = "c"
	dst.SetReplicas([]api.ReplicaSpec{spec})
	if got, ok := dst.pickReplica(backoff, nil, now); !ok || got.Digest != digest || len(backoff) != 0 {
		t.Fatal("a new source must clear the delay and attempt count immediately")
	}
}

func TestReplicaHandlesSourceChangeRemovalAndBackoff(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	deadConf := conf()
	goodConf := conf()
	deadID, _ := peerCertInfo(t, deadConf)
	goodID, _ := peerCertInfo(t, goodConf)
	dst := newMachine(t, s, conf())

	data := randomBytes(32 << 10)
	digest := digestOf(data)

	var deadHits atomic.Int32
	deadURL := badPeer(t, deadConf, func(w http.ResponseWriter, r *http.Request) {
		deadHits.Add(1)
		http.Error(w, "gone", http.StatusNotFound)
	})
	var goodHits atomic.Int32
	goodURL := badPeer(t, goodConf, func(w http.ResponseWriter, r *http.Request) {
		goodHits.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = w.Write(data)
	})

	dst.replicaPoll = 20 * time.Millisecond
	dst.replicaBackoffMin = time.Minute // longer than the whole waitForBlob deadline
	dst.replicaBackoffMax = 2 * time.Minute
	dst.replicaLocalWait = 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dst.runReplicas(ctx)
	}()

	// Initial source always fails -> enters backoff.
	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: digest, Size: int64(len(data)), Sources: []api.BlobSource{{Agent: deadID, URL: deadURL + digest, Tier: "ssd"}}},
	})
	waitUntil(t, 5*time.Second, "dead peer hit", func() bool { return deadHits.Load() >= 1 })
	time.Sleep(100 * time.Millisecond)
	if deadHits.Load() != 1 {
		t.Fatalf("expected exponential backoff after failure; deadHits = %d, want 1", deadHits.Load())
	}

	// Updating Sources clears backoff immediately and pulls from the healthy peer.
	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: digest, Size: int64(len(data)), Sources: []api.BlobSource{{Agent: goodID, URL: goodURL + digest, Tier: "ssd"}}},
	})
	waitForBlob(t, dst.blobs, digest, data)
	if goodHits.Load() != 1 {
		t.Fatalf("goodHits = %d, want 1", goodHits.Load())
	}

	// Test canceling an in-flight replica when removed from desired state.
	data2 := randomBytes(128 << 10)
	digest2 := digestOf(data2)
	started := make(chan struct{})
	aborted := make(chan struct{})
	slowURL := badPeer(t, goodConf, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		w.Header().Set("Content-Length", fmt.Sprint(len(data2)))
		_, _ = w.Write(data2[:1024])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
			close(aborted)
		case <-time.After(5 * time.Second):
		}
	})
	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: digest2, Size: int64(len(data2)), Sources: []api.BlobSource{{Agent: goodID, URL: slowURL + digest2, Tier: "ssd"}}},
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow replica did not start")
	}
	dst.SetReplicas(nil)
	select {
	case <-aborted:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight replica was not canceled on removal")
	}
	if _, err := dst.blobs.Open(digest2); err == nil {
		t.Fatal("canceled replica unexpectedly published")
	}
	cancel()
	<-done
}

func TestReplicaDefersBelowHeadroomAndSkipsLocalWithoutPromoting(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	peerConf := conf()
	peerID, _ := peerCertInfo(t, peerConf)

	// 1) Low headroom: 10 MiB SSD with 8 MiB used -> 20% free; adding 64 KiB drops below 20%.
	dst := newMachineWith(t, s, conf(), config.Tier{Kind: "ssd", Max: config.Bytes(10 << 20)})
	dst.replicaPoll = 25 * time.Millisecond
	dst.replicaBackoffMin = 40 * time.Millisecond
	dst.replicaBackoffMax = 160 * time.Millisecond
	dst.replicaLocalWait = 200 * time.Millisecond
	hot := randomBytes(8 << 20)
	hotDigest := digestOf(hot)
	writeBlob(t, dst.blobs, hot)

	var hits atomic.Int32
	small := randomBytes(64 << 10)
	smallDigest := digestOf(small)
	url := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(small)))
		_, _ = w.Write(small)
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dst.runReplicas(ctx)
	}()

	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: smallDigest, Size: int64(len(small)), Sources: []api.BlobSource{{Agent: peerID, URL: url + smallDigest, Tier: "ssd"}}},
	})
	time.Sleep(150 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatalf("replica fetched despite <20%% headroom; hits = %d", hits.Load())
	}
	// Hot blob must remain intact and un-evicted.
	if f, err := dst.blobs.Open(hotDigest); err != nil {
		t.Fatalf("hot blob evicted: %v", err)
	} else {
		f.Close()
	}

	// Already-local blob (on HDD of an SSD+HDD machine) must be skipped without promotion or fetch.
	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: hotDigest, Size: int64(len(hot)), Sources: []api.BlobSource{{Agent: peerID, URL: url + hotDigest, Tier: "ssd"}}},
	})
	time.Sleep(100 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatalf("already-local blob was fetched; hits = %d", hits.Load())
	}
	cancel()
	<-done
}

func TestReplicaForegroundPreemptsAndResumes(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	peerConf := conf()
	peerID, _ := peerCertInfo(t, peerConf)
	dst := newMachine(t, s, conf())

	bgData := randomBytes(128 << 10)
	fgData := randomBytes(64 << 10)
	bgDigest, fgDigest := digestOf(bgData), digestOf(fgData)

	bgStarted := make(chan struct{})
	bgCanceled := make(chan struct{})
	var bgAttempts atomic.Int32
	fgGate := make(chan struct{})

	url := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		d := r.URL.Path[len(api.PeerBlobPath):]
		if d == bgDigest {
			if bgAttempts.Add(1) == 1 {
				close(bgStarted)
				w.Header().Set("Content-Length", fmt.Sprint(len(bgData)))
				_, _ = w.Write(bgData[:1024])
				_ = http.NewResponseController(w).Flush()
				select {
				case <-r.Context().Done():
					close(bgCanceled)
				case <-time.After(5 * time.Second):
				}
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(bgData)))
			_, _ = w.Write(bgData)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(fgData)))
		_, _ = w.Write(fgData[:1024])
		_ = http.NewResponseController(w).Flush()
		<-fgGate
		_, _ = w.Write(fgData[1024:])
	})

	dst.replicaPoll = 25 * time.Millisecond
	dst.replicaBackoffMin = 5 * time.Second
	dst.replicaLocalWait = 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dst.runReplicas(ctx)
	}()

	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: bgDigest, Size: int64(len(bgData)), Sources: []api.BlobSource{{Agent: peerID, URL: url + bgDigest, Tier: "ssd"}}},
	})
	select {
	case <-bgStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("background replica did not start")
	}

	// Start a foreground Bring; background replica must yield immediately.
	fgDone := make(chan error, 1)
	go func() {
		fgDone <- dst.Bring(t.Context(), fgDigest, int64(len(fgData)), []api.BlobSource{{Agent: peerID, URL: url + fgDigest, Tier: "ssd"}})
	}()
	select {
	case <-bgCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("background replica was not preempted by foreground transfer")
	}
	time.Sleep(80 * time.Millisecond)
	if bgAttempts.Load() != 1 {
		t.Fatalf("background replica restarted while foreground active: attempts=%d", bgAttempts.Load())
	}

	close(fgGate)
	if err := <-fgDone; err != nil {
		t.Fatalf("foreground Bring failed: %v", err)
	}
	// Background replica resumes promptly without waiting for failure backoff.
	waitForBlob(t, dst.blobs, bgDigest, bgData)
	cancel()
	<-done
}

func TestReplicaLegacyPeerIgnoresPriorityHeader(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	legacyConf := conf()
	legacyID, _ := peerCertInfo(t, legacyConf)
	dst := newMachine(t, s, conf())

	data := randomBytes(48 << 10)
	digest := digestOf(data)
	url := badPeer(t, legacyConf, func(w http.ResponseWriter, r *http.Request) {
		// Legacy peer ignores unknown X-Runherd-Priority header completely.
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = w.Write(data)
	})

	dst.replicaPoll = 20 * time.Millisecond
	dst.replicaLocalWait = 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dst.runReplicas(ctx)
	}()

	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: digest, Size: int64(len(data)), Sources: []api.BlobSource{{Agent: legacyID, URL: url + digest, Tier: "ssd"}}},
	})
	waitForBlob(t, dst.blobs, digest, data)
	cancel()
	<-done
}

func TestReplicaNotCanceledOnSourceLoadPctChange(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	peerAConf := conf()
	peerBConf := conf()
	peerAID, _ := peerCertInfo(t, peerAConf)
	peerBID, _ := peerCertInfo(t, peerBConf)
	dst := newMachine(t, s, conf())

	data := randomBytes(128 << 10)
	digest := digestOf(data)

	started := make(chan struct{})
	release := make(chan struct{})
	var attempts atomic.Int32
	var canceled atomic.Bool
	var once sync.Once
	serve := func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			once.Do(func() { close(started) })
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			_, _ = w.Write(data[:1024])
			_ = http.NewResponseController(w).Flush()
			select {
			case <-release:
				_, _ = w.Write(data[1024:])
			case <-r.Context().Done():
				canceled.Store(true)
			}
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = w.Write(data)
	}
	urlA := badPeer(t, peerAConf, serve)
	urlB := badPeer(t, peerBConf, serve)

	dst.replicaPoll = 20 * time.Millisecond
	dst.replicaLocalWait = 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dst.runReplicas(ctx)
	}()

	srcA := api.BlobSource{Agent: peerAID, URL: urlA + digest, Tier: "ssd", Mode: "shared", LoadPct: 0}
	srcB := api.BlobSource{Agent: peerBID, URL: urlB + digest, Tier: "ssd", Mode: "shared", LoadPct: 10}
	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: digest, Size: int64(len(data)), Sources: []api.BlobSource{srcA, srcB}},
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("replica pull did not start")
	}

	// Update only LoadPct and source ordering; the healthy in-flight pull must continue.
	srcAChanged := srcA
	srcAChanged.LoadPct = 25
	srcBChanged := srcB
	srcBChanged.LoadPct = 90
	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: digest, Size: int64(len(data)), Sources: []api.BlobSource{srcBChanged, srcAChanged}},
	})
	time.Sleep(80 * time.Millisecond)
	if canceled.Load() {
		t.Fatal("in-flight replica was canceled when only LoadPct and source order changed")
	}
	close(release)
	waitForBlob(t, dst.blobs, digest, data)
	if got := attempts.Load(); got != 1 {
		t.Fatalf("replica attempts = %d, want 1", got)
	}

	// Real source changes (e.g. Tier) must still cancel an in-flight pull.
	data2 := randomBytes((128 << 10) + 1)
	digest2 := digestOf(data2)
	started2 := make(chan struct{})
	aborted2 := make(chan struct{})
	var firstPull atomic.Bool
	slowURL := badPeer(t, peerAConf, func(w http.ResponseWriter, r *http.Request) {
		if !firstPull.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		close(started2)
		w.Header().Set("Content-Length", fmt.Sprint(len(data2)))
		_, _ = w.Write(data2[:1024])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
			close(aborted2)
		case <-time.After(5 * time.Second):
		}
	})
	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: digest2, Size: int64(len(data2)), Sources: []api.BlobSource{{Agent: peerAID, URL: slowURL + digest2, Tier: "hdd"}}},
	})
	select {
	case <-started2:
	case <-time.After(5 * time.Second):
		t.Fatal("second replica pull did not start")
	}
	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: digest2, Size: int64(len(data2)), Sources: []api.BlobSource{{Agent: peerAID, URL: slowURL + digest2, Tier: "ssd"}}},
	})
	select {
	case <-aborted2:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight replica was not canceled on real Tier change")
	}
	cancel()
	<-done
}

func TestReplicaHeadroomTierFloorAndMixedTiers(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()

	// Single 10 MiB SSD with 7 MiB used -> 3 MiB free, 2 MiB floor -> 1 MiB headroom.
	dst := newMachineWith(t, s, conf(), config.Tier{Kind: "ssd", Max: config.Bytes(10 << 20)})
	writeBlob(t, dst.blobs, randomBytes(7<<20))
	if !dst.hasReplicaHeadroom(1 << 20) {
		t.Fatal("expected exact 1 MiB SSD headroom to be accepted")
	}
	if dst.hasReplicaHeadroom((1 << 20) + 1) {
		t.Fatal("expected 1 MiB + 1 byte to be rejected by 20% SSD floor")
	}

	// Mixed SSD (below floor) + huge empty HDD: must NOT fall back to HDD.
	mixedFull := newMachineWith(t, s, conf(),
		config.Tier{Kind: "ssd", Max: config.Bytes(10 << 20)},
		config.Tier{Kind: "hdd", Max: config.Bytes(100 << 20)},
	)
	writeBlob(t, mixedFull.blobs, randomBytes(8<<20))
	if mixedFull.hasReplicaHeadroom(1) {
		t.Fatal("mixed SSD at 20% floor + empty HDD must reject non-zero replica")
	}

	// Mixed SSD (1 MiB headroom) + huge empty HDD: capped at SSD headroom.
	mixedOK := newMachineWith(t, s, conf(),
		config.Tier{Kind: "ssd", Max: config.Bytes(10 << 20)},
		config.Tier{Kind: "hdd", Max: config.Bytes(100 << 20)},
	)
	writeBlob(t, mixedOK.blobs, randomBytes(7<<20))
	if !mixedOK.hasReplicaHeadroom(1 << 20) {
		t.Fatal("mixed SSD with 1 MiB headroom should accept 1 MiB")
	}
	if mixedOK.hasReplicaHeadroom((1 << 20) + 1) {
		t.Fatal("mixed SSD with 1 MiB headroom must reject >1 MiB despite empty HDD")
	}

	// HDD-only machine: uses HDD tier headroom with 20% floor.
	hddOnly := newMachineWith(t, s, conf(), config.Tier{Kind: "hdd", Max: config.Bytes(10 << 20)})
	writeBlob(t, hddOnly.blobs, randomBytes(7<<20))
	if !hddOnly.hasReplicaHeadroom(1 << 20) {
		t.Fatal("HDD-only with 1 MiB headroom should accept 1 MiB")
	}
	if hddOnly.hasReplicaHeadroom((1 << 20) + 1) {
		t.Fatal("HDD-only with 1 MiB headroom must reject >1 MiB")
	}

	// Foreground priority still suppresses pickReplica even when headroom is ample.
	hddOnly.fgTransfers.Add(1)
	defer hddOnly.fgTransfers.Add(-1)
	hddOnly.SetReplicas([]api.ReplicaSpec{
		{Digest: digestOf([]byte("fg-check")), Size: 16, Sources: []api.BlobSource{{Agent: "a", URL: "https://127.0.0.1:1/x", Tier: "ssd"}}},
	})
	if _, ok := hddOnly.pickReplica(map[string]replicaBackoff{}, map[string]time.Time{}, time.Now()); ok {
		t.Fatal("pickReplica must defer while foreground transfer is active")
	}
}

func waitForBlob(t *testing.T, s *blob.Store, digest string, want []byte) {
	t.Helper()
	waitUntil(t, 5*time.Second, "blob "+digest, func() bool {
		f, err := s.Open(digest)
		if err != nil {
			return false
		}
		defer f.Close()
		got, err := io.ReadAll(f)
		return err == nil && bytes.Equal(got, want)
	})
}

func writeBlob(t *testing.T, s *blob.Store, data []byte) {
	t.Helper()
	w, err := s.Create(int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(int64(len(data))); err != nil {
		t.Fatal(err)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestReplicaSelectionIncludesReservedSpace(t *testing.T) {
	dst := newMachineWith(t, newServer(), newAgents(t)(), config.Tier{Kind: "ssd", Max: 10 << 20})
	w, err := dst.blobs.Create(7 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Abort()
	src := []api.BlobSource{{Agent: "shared"}}
	small := digestOf([]byte("small"))
	dst.SetReplicas([]api.ReplicaSpec{
		{Digest: digestOf([]byte("large")), Size: 2 << 20, Sources: src},
		{Digest: small, Size: 1 << 20, Sources: src},
	})
	if got, ok := dst.pickReplica(nil, nil, time.Now()); !ok || got.Digest != small {
		t.Fatalf("got %+v, want smaller replica while writer holds 7 MiB", got)
	}
}

func TestReplicaBringKeepsLocalHDDCopy(t *testing.T) {
	dst := newMachineWith(t, newServer(), newAgents(t)(), config.Tier{Kind: "ssd", Max: 1 << 20}, config.Tier{Kind: "hdd", Max: 10 << 20})
	// Pin the full SSD so that a small write goes to HDD, then unpin it.
	hot := randomBytes(1 << 20)
	writeBlob(t, dst.blobs, hot)
	release := dst.blobs.Hold(digestOf(hot))
	if release == nil {
		t.Fatal("missing hot blob")
	}
	data := randomBytes(1 << 18)
	writeBlob(t, dst.blobs, data)
	release()
	from, err := dst.bring(withBackgroundPriority(t.Context()), digestOf(data), int64(len(data)), nil)
	if err != nil || from != "this machine's hard disk" {
		t.Fatalf("background read from %q, err=%v", from, err)
	}
}
