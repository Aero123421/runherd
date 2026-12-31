package cache

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

func TestPrepareVolumeCapBeforeDownload(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	m := newMachine(t, s, conf())
	content := randomBytes(64 << 10)
	for i := range maxVolumes {
		m.save(fmt.Sprintf("v-%d", i), content[i:])
	}
	// 13th distinct volume exists only on a peer.
	extra := randomBytes(16 << 10)
	extraDigest := digestOf(extra)
	var peerHits atomic.Int32
	peerConf := conf()
	peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		peerHits.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(extra)))
		_, _ = w.Write(extra)
	})
	s.set(func() {
		for _, e := range s.entries {
			e.Kind = api.CacheVolume
		}
		s.entries = append(s.entries, &api.CacheEntry{
			ID: 999, Kind: api.CacheVolume, Key: "v-13", Version: "v", Digest: extraDigest, Size: int64(len(extra)),
		})
		s.sources = []api.BlobSource{{Agent: peerAgentID(t, peerConf), Tier: "ssd", URL: peerURL}}
	})

	for i := range maxVolumes {
		r, _, fin, err := m.PrepareVolume(t.Context(), guestVM, api.AttachRequest{Key: fmt.Sprintf("v-%d", i), Version: "v"})
		if err != nil || !r.Hit {
			t.Fatalf("v-%d: (%+v, %v)", i, r, err)
		}
		fin(true)
	}
	_, _, _, err := m.PrepareVolume(t.Context(), guestVM, api.AttachRequest{Key: "v-13", Version: "v"})
	if !httpjson.IsCode(err, api.CodeUnsupported) {
		t.Fatalf("13th volume err = %v, want unsupported", err)
	}
	if peerHits.Load() != 0 {
		t.Fatalf("13th volume triggered %d peer requests, want 0", peerHits.Load())
	}
}

func TestPrepareVolumeSameDigestDifferentKey(t *testing.T) {
	t.Parallel()
	s := newServer()
	m := newMachine(t, s, nil)
	content := randomBytes(32 << 10)
	for i := range maxVolumes {
		m.save(fmt.Sprintf("v-%d", i), content[i:])
	}
	s.set(func() {
		for _, e := range s.entries {
			e.Kind = api.CacheVolume
		}
		// Add a different key sharing the same digest as v-0.
		orig := s.entries[0]
		s.entries = append(s.entries, &api.CacheEntry{
			ID: 500, Kind: api.CacheVolume, Key: "v-0-alias", Version: "v", Digest: orig.Digest, Size: orig.Size,
		})
	})

	for i := range maxVolumes {
		r, _, fin, err := m.PrepareVolume(t.Context(), guestVM, api.AttachRequest{Key: fmt.Sprintf("v-%d", i), Version: "v"})
		if err != nil || !r.Hit {
			t.Fatalf("v-%d: (%+v, %v)", i, r, err)
		}
		if r.MatchedKey != fmt.Sprintf("v-%d", i) {
			t.Fatalf("MatchedKey = %q, want v-%d", r.MatchedKey, i)
		}
		fin(true)
	}
	// Requesting the alias at maxVolumes must succeed and return the alias key.
	r, path, fin, err := m.PrepareVolume(t.Context(), guestVM, api.AttachRequest{Key: "v-0-alias", Version: "v"})
	if err != nil || !r.Hit || path == "" {
		t.Fatalf("alias: (%+v, %q, %v)", r, path, err)
	}
	if r.MatchedKey != "v-0-alias" {
		t.Fatalf("alias MatchedKey = %q, want v-0-alias", r.MatchedKey)
	}
	fin(true)
	if len(m.vm(guestVM).pins) != maxVolumes {
		t.Fatalf("pins = %d, want %d", len(m.vm(guestVM).pins), maxVolumes)
	}
}

func TestPrepareVolumeConcurrentCap(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	m := newMachine(t, s, conf())
	content := randomBytes(16 << 10)
	for i := range maxVolumes - 1 {
		m.save(fmt.Sprintf("v-%d", i), content[i:])
	}
	const contenders = 6
	payload := randomBytes(8 << 10)
	var peerHits atomic.Int32
	started := make(chan struct{}, contenders)
	release := make(chan struct{})
	byDigest := map[string][]byte{}
	var mu sync.Mutex

	peerConf := conf()
	peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		peerHits.Add(1)
		started <- struct{}{}
		<-release
		digest := strings.TrimPrefix(r.URL.Path, api.PeerBlobPath)
		mu.Lock()
		b := byDigest[digest]
		mu.Unlock()
		if b == nil {
			http.Error(w, "missing", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		_, _ = w.Write(b)
	})
	s.set(func() {
		for _, e := range s.entries {
			e.Kind = api.CacheVolume
		}
		for i := range contenders {
			b := payload[i : len(payload)-contenders+i]
			d := digestOf(b)
			byDigest[d] = b
			s.entries = append(s.entries, &api.CacheEntry{
				ID: int64(1000 + i), Kind: api.CacheVolume, Key: fmt.Sprintf("race-%d", i), Version: "v", Digest: d, Size: int64(len(b)),
			})
		}
		s.sources = []api.BlobSource{{Agent: peerAgentID(t, peerConf), Tier: "ssd", URL: peerURL}}
	})

	for i := range maxVolumes - 1 {
		r, _, fin, err := m.PrepareVolume(t.Context(), guestVM, api.AttachRequest{Key: fmt.Sprintf("v-%d", i), Version: "v"})
		if err != nil || !r.Hit {
			t.Fatalf("v-%d: (%+v, %v)", i, r, err)
		}
		fin(true)
	}

	var hits, unsupported atomic.Int32
	var wg sync.WaitGroup
	for i := range contenders {
		wg.Go(func() {
			r, _, fin, err := m.PrepareVolume(t.Context(), guestVM, api.AttachRequest{Key: fmt.Sprintf("race-%d", i), Version: "v"})
			switch {
			case httpjson.IsCode(err, api.CodeUnsupported):
				unsupported.Add(1)
			case err == nil && r.Hit:
				hits.Add(1)
				fin(true)
			default:
				t.Errorf("race-%d: (%+v, %v)", i, r, err)
			}
		})
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("winner never started downloading")
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if peerHits.Load() != 1 {
		t.Fatalf("peer hits = %d, want 1", peerHits.Load())
	}
	if hits.Load() != 1 || unsupported.Load() != contenders-1 {
		t.Fatalf("hits=%d unsupported=%d, want 1 and %d", hits.Load(), unsupported.Load(), contenders-1)
	}
	if len(m.vm(guestVM).pins) != maxVolumes {
		t.Fatalf("pins = %d, want %d", len(m.vm(guestVM).pins), maxVolumes)
	}
}

func TestPrepareVolumeCtxCancelled(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	m := newMachine(t, s, conf())
	content := randomBytes(16 << 10)
	digest := digestOf(content)

	// 1. Pre-cancelled context must not download or pin.
	var hits atomic.Int32
	started := make(chan struct{})
	peerConf := conf()
	peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
		}
		<-r.Context().Done()
	})
	s.set(func() {
		s.entries = append(s.entries, &api.CacheEntry{
			ID: 1, Kind: api.CacheVolume, Key: "vol", Version: "v", Digest: digest, Size: int64(len(content)),
		})
		s.sources = []api.BlobSource{{Agent: peerAgentID(t, peerConf), Tier: "ssd", URL: peerURL}}
	})
	pre, cancelPre := context.WithCancel(t.Context())
	cancelPre()
	if r, path, fin, err := m.PrepareVolume(pre, guestVM, api.AttachRequest{Key: "vol", Version: "v"}); err != nil || r.Hit || path != "" || fin != nil {
		t.Fatalf("pre-cancelled PrepareVolume = (%+v, %q, %v, %v)", r, path, fin != nil, err)
	}
	if hits.Load() != 0 || len(m.vm(guestVM).pins) != 0 {
		t.Fatalf("pre-cancelled leaked hits=%d pins=%d", hits.Load(), len(m.vm(guestVM).pins))
	}

	// 2. Context cancelled mid-download releases the reserved slot and hands out a miss.
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r, path, fin, err := m.PrepareVolume(ctx, guestVM, api.AttachRequest{Key: "vol", Version: "v"})
		if err != nil || r.Hit || path != "" || fin != nil {
			t.Errorf("cancelled PrepareVolume = (%+v, %q, %v, %v)", r, path, fin != nil, err)
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("download did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("PrepareVolume did not unblock after ctx cancel")
	}
	if len(m.vm(guestVM).pins) != 0 {
		t.Fatalf("cancelled PrepareVolume left %d pins", len(m.vm(guestVM).pins))
	}
}
