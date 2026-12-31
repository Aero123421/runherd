package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func TestTransferReadCloseRaceAndResume(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	content := randomBytes(256 << 10)
	digest := digestOf(content)

	var served atomic.Int32
	peerConf := conf()
	peerID := peerAgentID(t, peerConf)
	peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		var from int
		if n, _ := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); n == 1 && from >= len(content) {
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
		// Send a small chunk and abort so Read repeatedly resumes with Range headers.
		cut := min(len(rest), 4096)
		_, _ = w.Write(rest[:cut])
		_ = http.NewResponseController(w).Flush()
		if cut < len(rest) {
			panic(http.ErrAbortHandler)
		}
	})

	cli := newMachine(t, newServer(), conf())
	for range 25 {
		rc, err := cli.fetch(t.Context(), int64(len(content)), []api.BlobSource{{Agent: peerID, URL: peerURL + digest}})
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			buf := make([]byte, 2048)
			for {
				if _, err := rc.Read(buf); err != nil {
					return
				}
			}
		}()
		time.Sleep(time.Millisecond)
		var wg sync.WaitGroup
		wg.Go(func() { _ = rc.Close() })
		wg.Go(func() { _ = rc.Close() })
		wg.Wait()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Read deadlocked after Close")
		}
	}
	if served.Load() == 0 {
		t.Fatal("expected peer to serve requests")
	}
}

func TestTransferStopsOnCloseDuringOpen(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	content := randomBytes(64 << 10)
	digest := digestOf(content)

	var reqs atomic.Int32
	inOpen := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	peerConf := conf()
	peerID := peerAgentID(t, peerConf)
	peerURL := badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
		n := reqs.Add(1)
		if n == 1 {
			// First request sends partial data then aborts so Read calls open().
			w.Header().Set("Content-Length", fmt.Sprint(len(content)))
			_, _ = w.Write(content[:1024])
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
		if n == 2 {
			close(inOpen)
			select {
			case <-r.Context().Done():
			case <-release:
			}
			// Even if the peer answers late with 200/206, Close must prevent adopting it.
			w.Header().Set("Content-Length", fmt.Sprint(len(content)-1024))
			_, _ = w.Write(content[1024:])
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	})

	cli := newMachine(t, newServer(), conf())
	rc, err := cli.fetch(t.Context(), int64(len(content)), []api.BlobSource{{Agent: peerID, URL: peerURL + digest}})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	readErr := make(chan error, 1)
	go func() {
		buf := make([]byte, len(content))
		for {
			_, err := rc.Read(buf)
			if err != nil {
				readErr <- err
				return
			}
		}
	}()
	select {
	case <-inOpen:
	case <-time.After(5 * time.Second):
		t.Fatal("transfer did not enter resume open()")
	}
	if err := rc.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	select {
	case err := <-readErr:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Read after Close returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Read did not unblock promptly after Close during open()")
	}
	if got := reqs.Load(); got != 2 {
		t.Errorf("peer received %d requests, want 2 (no extra retry after Close)", got)
	}
}

func TestTransferDropsPermanentPeerErrors(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	content := randomBytes(4096)
	digest := digestOf(content)

	t.Run("retries only busy peer", func(t *testing.T) {
		var asked404, asked403, askedBusy atomic.Int32
		conf404, conf403, confBusy := conf(), conf(), conf()
		url404 := badPeer(t, conf404, func(w http.ResponseWriter, r *http.Request) {
			asked404.Add(1)
			http.Error(w, "missing", http.StatusNotFound)
		})
		url403 := badPeer(t, conf403, func(w http.ResponseWriter, r *http.Request) {
			asked403.Add(1)
			http.Error(w, "denied", http.StatusForbidden)
		})
		urlBusy := badPeer(t, confBusy, func(w http.ResponseWriter, r *http.Request) {
			if askedBusy.Add(1) == 1 {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(content)))
			_, _ = w.Write(content)
		})
		sources := []api.BlobSource{
			{Agent: peerAgentID(t, conf404), Tier: "ssd", URL: url404 + digest},
			{Agent: peerAgentID(t, conf403), Tier: "ssd", URL: url403 + digest},
			{Agent: peerAgentID(t, confBusy), Tier: "hdd", URL: urlBusy + digest},
		}
		cli := newMachine(t, newServer(), conf())
		rc, err := cli.fetch(t.Context(), int64(len(content)), sources)
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		equal(t, "fetched", got, content)
		if asked404.Load() != 1 {
			t.Errorf("404 peer asked %d times, want 1", asked404.Load())
		}
		if asked403.Load() != 1 {
			t.Errorf("403 peer asked %d times, want 1", asked403.Load())
		}
		if askedBusy.Load() != 2 {
			t.Errorf("busy peer asked %d times, want 2", askedBusy.Load())
		}
	})

	t.Run("stops when busy peer turns permanent and reports all errors", func(t *testing.T) {
		var asked404, askedBusy atomic.Int32
		conf404, confBusy := conf(), conf()
		id404, idBusy := peerAgentID(t, conf404), peerAgentID(t, confBusy)
		url404 := badPeer(t, conf404, func(w http.ResponseWriter, r *http.Request) {
			asked404.Add(1)
			http.Error(w, "missing", http.StatusNotFound)
		})
		urlBusy := badPeer(t, confBusy, func(w http.ResponseWriter, r *http.Request) {
			if askedBusy.Add(1) == 1 {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "gone", http.StatusNotFound)
		})
		sources := []api.BlobSource{
			{Agent: id404, Tier: "ssd", URL: url404 + digest},
			{Agent: idBusy, Tier: "hdd", URL: urlBusy + digest},
		}
		cli := newMachine(t, newServer(), conf())
		_, err := cli.fetch(t.Context(), int64(len(content)), sources)
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), id404+": answered 404") || !strings.Contains(err.Error(), idBusy+": answered 404") {
			t.Errorf("error = %v, want both peer errors", err)
		}
		if asked404.Load() != 1 {
			t.Errorf("404 peer asked %d times, want 1", asked404.Load())
		}
		if askedBusy.Load() != 2 {
			t.Errorf("busy peer asked %d times, want 2", askedBusy.Load())
		}
	})
}
