package cache

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func parseSingleRange(hdr string, total int64) (start, end int64, ok bool) {
	s, ok := strings.CutPrefix(hdr, "bytes=")
	if !ok {
		return 0, 0, false
	}
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, false
	}
	st, err1 := strconv.ParseInt(a, 10, 64)
	en, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil || st < 0 || en < st || en >= total {
		return 0, 0, false
	}
	return st, en, true
}

func writeRangeHeaders(w http.ResponseWriter, start, end, total int64) {
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(http.StatusPartialContent)
}

func TestFetchParallelSurvivesPastStartTimeout(t *testing.T) {
	oldTimeout := rangeBlockTimeout
	rangeBlockTimeout = 150 * time.Millisecond
	t.Cleanup(func() { rangeBlockTimeout = oldTimeout })

	const size = 6 << 20 // 6 x 1 MiB blocks -> 2 waves with maxTransferWorkers=4
	data := deterministicBytes(101, size)
	digest := digestOf(data)

	conf := newAgents(t)
	s := newServer()

	peerConf := conf()
	peerID := peerAgentID(t, peerConf)
	var firstWaveStart atomic.Int64
	var lastBlockStartedAfter atomic.Bool

	peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.PeerBlobPath+digest {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		st, en, ok := parseSingleRange(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if firstWaveStart.Load() == 0 {
			firstWaveStart.CompareAndSwap(0, time.Now().UnixNano())
		}
		if st >= 4<<20 && time.Since(time.Unix(0, firstWaveStart.Load())) > rangeBlockTimeout {
			lastBlockStartedAfter.Store(true)
		}
		writeRangeHeaders(w, st, en, int64(len(data)))
		fl, _ := w.(http.Flusher)
		chunk := data[st : en+1]
		// Pace the first wave past rangeBlockTimeout while staying well under stallTimeout.
		steps := 1
		stepDelay := time.Duration(0)
		if st < 4<<20 {
			steps = 4
			stepDelay = 60 * time.Millisecond
		}
		part := len(chunk) / steps
		for i := range steps {
			lo := i * part
			hi := lo + part
			if i == steps-1 {
				hi = len(chunk)
			}
			if _, err := w.Write(chunk[lo:hi]); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			if stepDelay > 0 && i < steps-1 {
				time.Sleep(stepDelay)
			}
		}
	})

	cli := newMachine(t, s, conf())
	sources := []api.BlobSource{{Agent: peerID, URL: peerURL + digest, Tier: "ssd", Mode: "dedicated"}}
	if err := cli.Bring(t.Context(), digest, int64(len(data)), sources); err != nil {
		t.Fatalf("Bring past per-block startTimeout failed: %v", err)
	}
	if !lastBlockStartedAfter.Load() {
		t.Fatal("test did not hold wave 1 past rangeBlockTimeout before starting later blocks")
	}
	f, err := cli.blobs.Open(digest)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "parallel range payload", got, data)
}

func TestFetchParallelProgressResetsBlockTimeout(t *testing.T) {
	oldTimeout := rangeBlockTimeout
	rangeBlockTimeout = 150 * time.Millisecond
	t.Cleanup(func() { rangeBlockTimeout = oldTimeout })

	const size = 2 << 20 // 2 x 1 MiB blocks
	data := deterministicBytes(102, size)
	digest := digestOf(data)

	conf := newAgents(t)
	s := newServer()

	peerConf := conf()
	peerID := peerAgentID(t, peerConf)
	var blk1Hits atomic.Int32

	peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.PeerBlobPath+digest {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		st, en, ok := parseSingleRange(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		writeRangeHeaders(w, st, en, int64(len(data)))
		fl, _ := w.(http.Flusher)
		chunk := data[st : en+1]
		if st >= 1<<20 && blk1Hits.Add(1) <= 2 {
			// Wait slightly less than rangeBlockTimeout, send partial progress, then drop.
			time.Sleep(100 * time.Millisecond)
			_, _ = w.Write(chunk[:min(len(chunk), 128<<10)])
			if fl != nil {
				fl.Flush()
			}
			// Returning before Content-Length bytes triggers io.ErrUnexpectedEOF on client.
			return
		}
		_, _ = w.Write(chunk)
	})

	cli := newMachine(t, s, conf())
	sources := []api.BlobSource{{Agent: peerID, URL: peerURL + digest, Tier: "ssd", Mode: "dedicated"}}
	if err := cli.Bring(t.Context(), digest, int64(len(data)), sources); err != nil {
		t.Fatalf("Bring with progressing block failed: %v", err)
	}
	f, err := cli.blobs.Open(digest)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "progressing block payload", got, data)
}

func TestFetchParallelCallerCancelAndConcurrentJoin(t *testing.T) {
	t.Run("caller_cancel_after_open", func(t *testing.T) {
		t.Parallel()
		const size = 4 << 20
		data := deterministicBytes(201, size)
		digest := digestOf(data)

		conf := newAgents(t)
		s := newServer()

		peerConf := conf()
		peerID := peerAgentID(t, peerConf)
		releaseBlock0 := make(chan struct{})
		block0HeaderSent := make(chan struct{})
		var block0Canceled atomic.Bool
		var once sync.Once

		peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != api.PeerBlobPath+digest {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			st, en, ok := parseSingleRange(r.Header.Get("Range"), int64(len(data)))
			if !ok {
				http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			writeRangeHeaders(w, st, en, int64(len(data)))
			fl, _ := w.(http.Flusher)
			chunk := data[st : en+1]
			if st == 0 {
				if _, err := w.Write(chunk[:4096]); err != nil {
					block0Canceled.Store(true)
					return
				}
				if fl != nil {
					fl.Flush()
				}
				once.Do(func() { close(block0HeaderSent) })
				select {
				case <-releaseBlock0:
					if _, err := w.Write(chunk[4096:]); err != nil {
						block0Canceled.Store(true)
					}
				case <-r.Context().Done():
					block0Canceled.Store(true)
				}
				return
			}
			_, _ = w.Write(chunk)
		})

		cli := newMachine(t, s, conf())
		sources := []api.BlobSource{{Agent: peerID, URL: peerURL + digest, Tier: "ssd", Mode: "dedicated"}}
		reqCtx, reqCancel := context.WithCancel(t.Context())
		defer reqCancel()

		f, _, err := cli.open(reqCtx, digest, int64(len(data)), sources)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer f.Close()
		<-block0HeaderSent

		// Cancel caller's request context right after open returns (mirroring HTTP lookup return).
		reqCancel()
		time.Sleep(100 * time.Millisecond)
		close(releaseBlock0)

		got, err := io.ReadAll(f)
		if err != nil {
			t.Fatalf("ReadAll after caller cancel: %v", err)
		}
		equal(t, "payload after caller cancel", got, data)
		if block0Canceled.Load() {
			t.Error("block 0 probe stream was aborted when caller ctx cancelled after open")
		}
		if cli.stats.inCooldown(peerID, time.Now()) {
			t.Error("healthy peer was placed into cooldown after caller ctx cancelled")
		}
	})

	t.Run("transfer_cancel_cancels_probe_promptly", func(t *testing.T) {
		t.Parallel()
		const size = 4 << 20
		data := deterministicBytes(202, size)
		digest := digestOf(data)

		conf := newAgents(t)
		s := newServer()

		peerConf := conf()
		peerID := peerAgentID(t, peerConf)
		block0Canceled := make(chan struct{})
		var once sync.Once

		peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != api.PeerBlobPath+digest {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			st, en, ok := parseSingleRange(r.Header.Get("Range"), int64(len(data)))
			if !ok {
				http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			writeRangeHeaders(w, st, en, int64(len(data)))
			fl, _ := w.(http.Flusher)
			if st == 0 {
				if fl != nil {
					fl.Flush()
				}
				<-r.Context().Done()
				once.Do(func() { close(block0Canceled) })
				return
			}
			<-r.Context().Done()
		})

		cli := newMachine(t, s, conf())
		sources := []api.BlobSource{{Agent: peerID, URL: peerURL + digest, Tier: "ssd", Mode: "dedicated"}}
		f, _, err := cli.open(t.Context(), digest, int64(len(data)), sources)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		start := time.Now()
		f.Close() // sole follower leaves -> cancels shared pctx

		select {
		case <-block0Canceled:
			if elapsed := time.Since(start); elapsed >= stallTimeout {
				t.Errorf("probe took %v to cancel (expected well below stallTimeout %v)", elapsed, stallTimeout)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("probe stream was not cancelled promptly when shared transfer ctx cancelled")
		}
	})

	t.Run("concurrent_join_no_probe_leak", func(t *testing.T) {
		t.Parallel()
		const size = 4 << 20
		data := deterministicBytes(203, size)
		digest := digestOf(data)

		conf := newAgents(t)
		s := newServer()

		peerConf := conf()
		peerID := peerAgentID(t, peerConf)
		var activeBlock0 atomic.Int32
		var totalBlock0 atomic.Int32
		var activeAll atomic.Int32
		firstBlock0Open := make(chan struct{})
		releaseBlock0 := make(chan struct{})
		var firstOnce sync.Once

		peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != api.PeerBlobPath+digest {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			st, en, ok := parseSingleRange(r.Header.Get("Range"), int64(len(data)))
			if !ok {
				http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			activeAll.Add(1)
			defer activeAll.Add(-1)
			writeRangeHeaders(w, st, en, int64(len(data)))
			fl, _ := w.(http.Flusher)
			chunk := data[st : en+1]
			if st == 0 {
				activeBlock0.Add(1)
				defer activeBlock0.Add(-1)
				n := totalBlock0.Add(1)
				if fl != nil {
					fl.Flush()
				}
				if n == 1 {
					firstOnce.Do(func() { close(firstBlock0Open) })
				}
				select {
				case <-releaseBlock0:
					_, _ = w.Write(chunk)
				case <-r.Context().Done():
				}
				return
			}
			_, _ = w.Write(chunk)
		})

		cli := newMachine(t, s, conf())
		sources := []api.BlobSource{{Agent: peerID, URL: peerURL + digest, Tier: "ssd", Mode: "dedicated"}}

		// Call 1 starts the transfer and holds block 0 open.
		f1, err := cli.fetchParallel(t.Context(), digest, int64(len(data)), sources)
		if err != nil {
			t.Fatalf("first fetchParallel: %v", err)
		}
		defer f1.Close()
		<-firstBlock0Open

		// Call 2 probes block 0 and joins call 1's in-flight transfer.
		f2, err := cli.fetchParallel(t.Context(), digest, int64(len(data)), sources)
		if err != nil {
			t.Fatalf("second fetchParallel: %v", err)
		}
		defer f2.Close()

		// Even while call 1 is still paused on block 0, call 2's probe stream must close immediately.
		deadline := time.Now().Add(1 * time.Second)
		for time.Now().Before(deadline) {
			if activeBlock0.Load() == 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got := activeBlock0.Load(); got != 1 {
			t.Errorf("expected 1 active block-0 stream while first transfer is open, got %d (total=%d)", got, totalBlock0.Load())
		}
		if got := totalBlock0.Load(); got != 2 {
			t.Errorf("expected 2 total block-0 probes (primary + joining caller), got %d", got)
		}

		close(releaseBlock0)
		got1, err := io.ReadAll(f1)
		if err != nil {
			t.Fatalf("read f1: %v", err)
		}
		got2, err := io.ReadAll(f2)
		if err != nil {
			t.Fatalf("read f2: %v", err)
		}
		equal(t, "f1 payload", got1, data)
		equal(t, "f2 payload", got2, data)

		deadline = time.Now().Add(1 * time.Second)
		for time.Now().Before(deadline) {
			if activeAll.Load() == 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got := activeAll.Load(); got != 0 {
			t.Errorf("expected 0 active streams after completion, got %d", got)
		}
	})
}

func TestFetchParallelOwnerCancelBeforeStartRace(t *testing.T) {
	t.Parallel()
	const size = 2 << 20
	data := deterministicBytes(401, size)

	conf := newAgents(t)
	s := newServer()

	peerConf := conf()
	peerID := peerAgentID(t, peerConf)
	var active atomic.Int32
	peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer active.Add(-1)
		st, en, ok := parseSingleRange(r.Header.Get("Range"), int64(len(data)))
		if !ok {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		writeRangeHeaders(w, st, en, int64(len(data)))
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		select {
		case <-time.After(15 * time.Millisecond):
			_, _ = w.Write(data[st : en+1])
		case <-r.Context().Done():
		}
	})

	cli := newMachine(t, s, conf())
	for i := range 20 {
		d := digestOf(deterministicBytes(uint64(500+i), size))
		sources := []api.BlobSource{{Agent: peerID, URL: peerURL + d, Tier: "ssd", Mode: "dedicated"}}
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				f, err := cli.fetchParallel(ctx, d, int64(len(data)), sources)
				if err == nil && f != nil {
					f.Close()
				}
			})
		}
		time.Sleep(time.Duration(i%5) * time.Millisecond)
		cancel()
		wg.Wait()
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if active.Load() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := active.Load(); got != 0 {
		t.Errorf("expected 0 active streams after cancel stress, got %d", got)
	}
}

func TestFetchParallel200FallbackPreserved(t *testing.T) {
	t.Parallel()
	const size = 4 << 20
	data := deterministicBytes(301, size)
	digest := digestOf(data)

	conf := newAgents(t)
	s := newServer()

	peerConf := conf()
	peerID := peerAgentID(t, peerConf)
	var rangeReqs atomic.Int32
	peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.PeerBlobPath+digest {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Header.Get("Range") != "" {
			rangeReqs.Add(1)
		}
		// Ignore Range header and answer 200 OK full body.
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, bytes.NewReader(data))
	})

	cli := newMachine(t, s, conf())
	sources := []api.BlobSource{{Agent: peerID, URL: peerURL + digest, Tier: "ssd", Mode: "dedicated"}}
	if err := cli.Bring(t.Context(), digest, int64(len(data)), sources); err != nil {
		t.Fatalf("Bring with 200 OK fallback failed: %v", err)
	}
	f, err := cli.blobs.Open(digest)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "200 fallback payload", got, data)
	if rangeReqs.Load() == 0 {
		t.Error("expected probe Range request before sequential 200 fallback")
	}
}
