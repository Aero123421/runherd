package cache

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func setSlowParams(t *testing.T, window time.Duration, minRate int64) {
	t.Helper()
	oldWindow, oldRate := slowWindow, slowMinRate
	slowWindow, slowMinRate = window, minRate
	t.Cleanup(func() {
		slowWindow, slowMinRate = oldWindow, oldRate
	})
}

func tricklePeer(t *testing.T, conf func() *tls.Config, content []byte, step time.Duration, burst int, reqs *atomic.Int32) (agentID, url string) {
	t.Helper()
	peerConf := conf()
	agentID = peerAgentID(t, peerConf)
	url = badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		var from int
		_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from)
		if from >= len(content) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		rest := content[from:]
		if from > 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(content)-1, len(content)))
			w.Header().Set("Content-Length", fmt.Sprint(len(rest)))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(len(rest)))
		}
		fl := http.NewResponseController(w)
		if burst > 0 && from == 0 {
			n := min(burst, len(rest))
			if _, err := w.Write(rest[:n]); err != nil {
				return
			}
			_ = fl.Flush()
			rest = rest[n:]
		}
		for len(rest) > 0 {
			timer := time.NewTimer(step)
			select {
			case <-r.Context().Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if _, err := w.Write(rest[:1]); err != nil {
				return
			}
			_ = fl.Flush()
			rest = rest[1:]
		}
	})
	return agentID, url
}

func TestTransferSlowPeerFailover(t *testing.T) {
	const (
		window  = 120 * time.Millisecond
		minRate = int64(64 << 10)
		step    = 35 * time.Millisecond
	)
	setSlowParams(t, window, minRate)

	t.Run("fails over from trickling peer to healthy peer", func(t *testing.T) {
		conf := newAgents(t)
		content := randomBytes(64 << 10)
		digest := digestOf(content)

		var slowReqs, fastReqs atomic.Int32
		slowID, slowURL := tricklePeer(t, conf, content, step, 0, &slowReqs)
		fastConf := conf()
		fastID := peerAgentID(t, fastConf)
		fastURL := badPeer(t, fastConf, func(w http.ResponseWriter, r *http.Request) {
			fastReqs.Add(1)
			var from int
			_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from)
			rest := content[from:]
			if from > 0 {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(content)-1, len(content)))
				w.Header().Set("Content-Length", fmt.Sprint(len(rest)))
				w.WriteHeader(http.StatusPartialContent)
			} else {
				w.Header().Set("Content-Length", fmt.Sprint(len(rest)))
			}
			_, _ = w.Write(rest)
		})

		// SSD is ordered before HDD by fetch, so slowPeer is always tried first.
		sources := []api.BlobSource{
			{Agent: slowID, Tier: "ssd", URL: slowURL + digest},
			{Agent: fastID, Tier: "hdd", URL: fastURL + digest},
		}
		cli := newMachine(t, newServer(), conf())
		start := time.Now()
		rc, err := cli.fetch(t.Context(), int64(len(content)), sources)
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		equal(t, "fetched payload", got, content)
		if slowReqs.Load() != 1 {
			t.Errorf("slow peer requests = %d, want 1", slowReqs.Load())
		}
		if fastReqs.Load() != 1 {
			t.Errorf("fast peer requests = %d, want 1", fastReqs.Load())
		}
		if elapsed > 2*time.Second {
			t.Errorf("failover took %v, expected bounded failover well under stallTimeout", elapsed)
		}
	})

	t.Run("single trickling peer fails boundedly", func(t *testing.T) {
		conf := newAgents(t)
		content := randomBytes(64 << 10)
		digest := digestOf(content)

		var slowReqs atomic.Int32
		slowID, slowURL := tricklePeer(t, conf, content, step, 0, &slowReqs)
		cli := newMachine(t, newServer(), conf())
		start := time.Now()
		rc, err := cli.fetch(t.Context(), int64(len(content)), []api.BlobSource{
			{Agent: slowID, Tier: "ssd", URL: slowURL + digest},
		})
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		_, err = io.ReadAll(rc)
		rc.Close()
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected single trickling peer to fail")
		}
		if !strings.Contains(err.Error(), "too slow") {
			t.Errorf("err = %v, want error mentioning too slow", err)
		}
		if slowReqs.Load() != maxSlowFails {
			t.Errorf("slow peer requests = %d, want %d", slowReqs.Load(), maxSlowFails)
		}
		if elapsed > 2*time.Second {
			t.Errorf("single slow peer failed after %v, expected bounded exit", elapsed)
		}
	})

	t.Run("initial burst does not allow unbounded trickle", func(t *testing.T) {
		conf := newAgents(t)
		content := randomBytes(64 << 10)
		digest := digestOf(content)

		var slowReqs, fastReqs atomic.Int32
		slowID, slowURL := tricklePeer(t, conf, content, step, 32<<10, &slowReqs)
		fastConf := conf()
		fastID := peerAgentID(t, fastConf)
		fastURL := badPeer(t, fastConf, func(w http.ResponseWriter, r *http.Request) {
			fastReqs.Add(1)
			var from int
			_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from)
			rest := content[from:]
			if from > 0 {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(content)-1, len(content)))
				w.Header().Set("Content-Length", fmt.Sprint(len(rest)))
				w.WriteHeader(http.StatusPartialContent)
			} else {
				w.Header().Set("Content-Length", fmt.Sprint(len(rest)))
			}
			_, _ = w.Write(rest)
		})

		sources := []api.BlobSource{
			{Agent: slowID, Tier: "ssd", URL: slowURL + digest},
			{Agent: fastID, Tier: "hdd", URL: fastURL + digest},
		}
		cli := newMachine(t, newServer(), conf())
		start := time.Now()
		rc, err := cli.fetch(t.Context(), int64(len(content)), sources)
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		equal(t, "fetched payload", got, content)
		if slowReqs.Load() != 1 || fastReqs.Load() != 1 {
			t.Errorf("requests slow=%d fast=%d, want 1 and 1", slowReqs.Load(), fastReqs.Load())
		}
		if elapsed > 2*time.Second {
			t.Errorf("failover after burst took %v, expected bounded failover", elapsed)
		}
	})

	t.Run("paused consumer is not treated as stalled peer", func(t *testing.T) {
		conf := newAgents(t)
		content := randomBytes(256 << 10)
		digest := digestOf(content)

		var reqs atomic.Int32
		peerConf := conf()
		peerID := peerAgentID(t, peerConf)
		peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
			reqs.Add(1)
			w.Header().Set("Content-Length", fmt.Sprint(len(content)))
			_, _ = w.Write(content)
		})

		cli := newMachine(t, newServer(), conf())
		rc, err := cli.fetch(t.Context(), int64(len(content)), []api.BlobSource{
			{Agent: peerID, Tier: "ssd", URL: peerURL + digest},
		})
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		defer rc.Close()

		var got []byte
		buf := make([]byte, 4096)
		pauses := 0
		for {
			n, err := rc.Read(buf)
			if n > 0 {
				got = append(got, buf[:n]...)
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("Read after %d pauses (%d bytes): %v", pauses, len(got), err)
			}
			if pauses < 3 && len(got) >= (pauses+1)*(16<<10) {
				pauses++
				// Pause far longer than slowWindow without calling Read.
				time.Sleep(2*window + 30*time.Millisecond)
			}
		}
		equal(t, "paused consumer payload", got, content)
		if reqs.Load() != 1 {
			t.Errorf("healthy peer was re-requested %d times despite consumer pause, want 1", reqs.Load())
		}
	})

	t.Run("fetchParallel fails over from trickling range peer", func(t *testing.T) {
		conf := newAgents(t)
		content := randomBytes(2 << 20)
		digest := digestOf(content)

		var slowReqs, fastReqs atomic.Int32
		slowConf := conf()
		slowID := peerAgentID(t, slowConf)
		slowURL := badPeer(t, slowConf, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != api.PeerBlobPath+digest {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			st, en, ok := parseSingleRange(r.Header.Get("Range"), int64(len(content)))
			if !ok {
				http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			slowReqs.Add(1)
			writeRangeHeaders(w, st, en, int64(len(content)))
			fl := http.NewResponseController(w)
			for i := st; i <= en; i++ {
				timer := time.NewTimer(step)
				select {
				case <-r.Context().Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				if _, err := w.Write(content[i : i+1]); err != nil {
					return
				}
				_ = fl.Flush()
			}
		})
		fastConf := conf()
		fastID := peerAgentID(t, fastConf)
		fastURL := badPeer(t, fastConf, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != api.PeerBlobPath+digest {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			st, en, ok := parseSingleRange(r.Header.Get("Range"), int64(len(content)))
			if !ok {
				http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			fastReqs.Add(1)
			writeRangeHeaders(w, st, en, int64(len(content)))
			_, _ = w.Write(content[st : en+1])
		})

		cli := newMachine(t, newServer(), conf())
		sources := []api.BlobSource{
			{Agent: slowID, Tier: "ssd", Mode: "dedicated", URL: slowURL + digest},
			{Agent: fastID, Tier: "hdd", Mode: "dedicated", URL: fastURL + digest},
		}
		start := time.Now()
		f, err := cli.fetchParallel(t.Context(), digest, int64(len(content)), sources)
		if err != nil {
			t.Fatalf("fetchParallel: %v", err)
		}
		got, err := io.ReadAll(f)
		f.Close()
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		equal(t, "parallel range payload", got, content)
		if fastReqs.Load() == 0 {
			t.Errorf("expected healthy peer to serve remaining bytes")
		}
		if elapsed > 3*time.Second {
			t.Errorf("fetchParallel failover took %v, expected bounded failover", elapsed)
		}

		// With no healthy fallback, receiving a few bytes on each retry
		// must not keep resetting the retry budget.
		before := slowReqs.Load()
		onlySlow := newMachine(t, newServer(), conf())
		f, err = onlySlow.fetchParallel(t.Context(), digest, int64(len(content)), sources[:1])
		if err == nil {
			_, err = io.Copy(io.Discard, f)
			f.Close()
		}
		if err == nil {
			t.Fatal("unexpected success with only a trickling peer")
		}
		// Two blocks may already be in flight when the last slow window ends.
		if n := slowReqs.Load() - before; n < maxSlowFails || n > maxSlowFails+1 {
			t.Fatalf("single slow peer got %d requests, want %d or %d", n, maxSlowFails, maxSlowFails+1)
		}
	})
}
