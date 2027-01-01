package cache

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/pki"
)

const (
	// startTimeout is how long a job waits for any machine to send a blob.
	startTimeout = 15 * time.Second
	// stallTimeout is how long a machine may be silent in the middle of a blob.
	// GitHub's client gives a silent download up after five seconds.
	stallTimeout = 3 * time.Second
	// maxTries is how often one transfer may begin or go on.
	maxTries = 30
	// maxSlowFails is how many consecutive slow windows a source may trigger
	// before a transfer drops it.
	maxSlowFails = 2

	// maxPeerStreams keeps some of this machine's disks and network for itself.
	maxPeerStreams = 32
	// maxBackgroundPeerStreams caps total active inbound peer streams at which
	// low-priority background replication requests are admitted, reserving the
	// remaining slots for foreground jobs and image rollouts.
	maxBackgroundPeerStreams = 8
	// maxPeerChecks caps concurrent membership checks sent to the server per agent.
	maxPeerChecks = 8
	// peerCheckTimeout bounds each membership check so it completes before a
	// requesting peer's ResponseHeaderTimeout.
	peerCheckTimeout = 3 * time.Second
	// patience is how long another agent may take to accept some more bytes.
	patience = 30 * time.Second
	// maxPeerTransports bounds cached per-agent HTTP transports so churned or
	// unexpected agent IDs cannot grow memory and idle sockets without bound.
	maxPeerTransports = 64
	// peerTransportTTL bounds how long an unused per-agent transport stays cached
	// before being pruned and having its idle connections closed.
	peerTransportTTL = 2 * time.Minute
)

var (
	errSlowPeer = errors.New("too slow")

	// slowWindow is how much active Read time a peer stream may spend before
	// checking that it delivered at least slowMinRate bytes/s. Counting only
	// time spent inside Read avoids treating a paused consumer as a stalled peer.
	slowWindow = 5 * time.Second
	// slowMinRate is the minimum average delivery rate during active Read calls.
	slowMinRate = int64(64 << 10)
)

type slowGuard struct {
	readTime  time.Duration
	readBytes int64
}

func (g *slowGuard) reset() {
	g.readTime = 0
	g.readBytes = 0
}

// record adds one active Read duration and byte count. When done is true, the
// transfer has received all expected bytes so slowness is ignored. healthy is
// true when a full window met slowMinRate and reset cleanly.
func (g *slowGuard) record(elapsed time.Duration, n int, done bool) (healthy bool, err error) {
	if done || slowWindow <= 0 || slowMinRate <= 0 {
		return false, nil
	}
	if elapsed > 0 {
		g.readTime += elapsed
	}
	g.readBytes += int64(n)
	if g.readTime < slowWindow {
		return false, nil
	}
	need := int64(float64(slowMinRate) * g.readTime.Seconds())
	if g.readBytes >= need {
		g.reset()
		return true, nil
	}
	err = fmt.Errorf("%w (%d bytes in %v)", errSlowPeer, g.readBytes, g.readTime.Round(time.Millisecond))
	g.reset()
	return false, err
}

type peerEntry struct {
	tr       *peerTransport
	lastUsed time.Time
}

type peerTransport struct {
	mu sync.Mutex
	tr *http.Transport
}

func newPeerTransport(t *tls.Config) *peerTransport {
	return &peerTransport{
		tr: &http.Transport{
			TLSClientConfig:       t.Clone(),
			DialContext:           (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   2 * time.Second,
			ResponseHeaderTimeout: 5 * time.Second,
			IdleConnTimeout:       time.Minute,
			MaxIdleConns:          4,
			MaxIdleConnsPerHost:   4,
			DisableCompression:    true,
		},
	}
}

func (p *peerTransport) current() *http.Transport {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tr
}

func (p *peerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return p.current().RoundTrip(req)
}

func (p *peerTransport) CloseIdleConnections() {
	p.current().CloseIdleConnections()
}

// reset swaps in a fresh transport if old is still current, closing old's idle
// connections so stale pre-rotation connections cannot be reused by a retry or
// concurrent requests.
func (p *peerTransport) reset(old *http.Transport) *http.Transport {
	p.mu.Lock()
	cur := p.tr
	if cur != old {
		p.mu.Unlock()
		old.CloseIdleConnections()
		return cur
	}
	next := old.Clone()
	p.tr = next
	p.mu.Unlock()
	old.CloseIdleConnections()
	return next
}

func peerClient(t *tls.Config) *http.Client {
	return &http.Client{
		Transport:     newPeerTransport(pki.PinPeerTLS(t, "", "")),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (c *Cache) peerFor(agentID string) (*http.Client, error) {
	if c.peerTLS == nil {
		return nil, errors.New("no other machine has it")
	}
	if agentID == "" || strings.TrimSpace(agentID) != agentID {
		return nil, errors.New("peer agent ID is missing")
	}
	now := time.Now()
	c.mu.Lock()
	var evicted []*peerTransport
	for id, e := range c.peerPool {
		if id != agentID && now.Sub(e.lastUsed) >= peerTransportTTL {
			evicted = append(evicted, e.tr)
			delete(c.peerPool, id)
		}
	}
	e := c.peerPool[agentID]
	if e == nil {
		if len(c.peerPool) >= maxPeerTransports {
			var oldestID string
			var oldest time.Time
			for id, cand := range c.peerPool {
				if oldestID == "" || cand.lastUsed.Before(oldest) {
					oldestID, oldest = id, cand.lastUsed
				}
			}
			if oldestID != "" {
				evicted = append(evicted, c.peerPool[oldestID].tr)
				delete(c.peerPool, oldestID)
			}
		}
		e = &peerEntry{tr: newPeerTransport(pki.PinPeerTLS(c.peerTLS, agentID, ""))}
		c.peerPool[agentID] = e
	}
	e.lastUsed = now
	tr := e.tr
	c.mu.Unlock()
	for _, old := range evicted {
		old.CloseIdleConnections()
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func (c *Cache) prunePeerTransports(now time.Time) {
	c.mu.Lock()
	var evicted []*peerTransport
	for id, e := range c.peerPool {
		if now.Sub(e.lastUsed) >= peerTransportTTL {
			evicted = append(evicted, e.tr)
			delete(c.peerPool, id)
		}
	}
	c.mu.Unlock()
	for _, old := range evicted {
		old.CloseIdleConnections()
	}
}

// transfer reads a blob from one machine after the other: when one fails, the next
// goes on where it stopped.
type transfer struct {
	ctx     context.Context
	stop    context.CancelFunc // cancels ctx on Close so in-flight open/askOnce abort
	peerFor func(agentID string) (*http.Client, error)
	sources []api.BlobSource // whose turn it is comes first
	size    int64
	off     int64 // read so far
	tries   int
	bg      bool
	fgDone  func()

	agent     string // who sends
	activeKey string // sourceKey of the active source
	slow      slowGuard
	slowFails map[string]int
	lastErr   error

	mu     sync.Mutex
	closed bool
	body   io.ReadCloser
	cancel context.CancelFunc
}

// fetch opens a blob on another machine, on an SSD if possible. It returns once a
// machine has agreed to send it.
func (c *Cache) fetch(ctx context.Context, size int64, sources []api.BlobSource) (io.ReadCloser, error) {
	if c.peerTLS == nil || len(sources) == 0 {
		return nil, errors.New("no other machine has it")
	}
	bg := isBackgroundPriority(ctx)
	var fgDone func()
	if !bg {
		c.fgTransfers.Add(1)
		c.cancelReplicaIfRunning()
		fgDone = sync.OnceFunc(func() {
			if c.fgTransfers.Add(-1) == 0 {
				c.wakeReplicas()
			}
		})
	}
	tctx, stop := context.WithCancel(ctx)
	t := &transfer{ctx: tctx, stop: stop, peerFor: c.peerFor, sources: slices.Clone(sources), size: size, bg: bg, fgDone: fgDone}
	rand.Shuffle(len(t.sources), func(i, j int) { t.sources[i], t.sources[j] = t.sources[j], t.sources[i] })
	slices.SortStableFunc(t.sources, func(a, b api.BlobSource) int {
		return -cmp.Compare(a.Tier, b.Tier) // ssd before hdd
	})
	if err := t.open(); err != nil {
		stop()
		if fgDone != nil {
			fgDone()
		}
		return nil, err
	}
	return t, nil
}

var errBusy = errors.New("the machine serves too many others")

// open asks every machine for the rest of the blob, and again if some are only
// busy. Machines that give a non-busy error are dropped so they are not retried.
func (t *transfer) open() error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if len(t.sources) == 0 {
		return errors.New("no other machine has it")
	}
	var permanent, lastFailed []error
	for end := time.Now().Add(startTimeout); ; {
		var failed []error
		var next []api.BlobSource
		n := len(t.sources)
		for range n {
			if err := t.ctx.Err(); err != nil {
				return err
			}
			if t.tries++; t.tries > maxTries || time.Now().After(end) {
				if len(failed) == 0 {
					failed = lastFailed
				}
				return errors.Join(append(append(permanent, failed...), fmt.Errorf("gave up after %d attempts", t.tries-1))...)
			}
			source := t.sources[0]
			t.sources = t.sources[1:]
			err := t.ask(source)
			if err == nil {
				t.agent = source.Agent
				t.activeKey = sourceKey(source)
				t.slow.reset()
				t.sources = append(append(next, t.sources...), source)
				return nil
			}
			if cerr := t.ctx.Err(); cerr != nil {
				return cerr
			}
			werr := fmt.Errorf("%s: %w", source.Agent, err)
			if errors.Is(err, errBusy) {
				next = append(next, source)
				failed = append(failed, werr)
			} else {
				permanent = append(permanent, werr)
			}
		}
		t.sources = next
		if len(t.sources) == 0 {
			return errors.Join(append(permanent, failed...)...)
		}
		lastFailed = failed
		select {
		case <-time.After(time.Second):
		case <-t.ctx.Done():
			return t.ctx.Err()
		}
	}
}

func (t *transfer) ask(source api.BlobSource) error {
	base, err := t.peerFor(source.Agent)
	if err != nil {
		return err
	}
	client := base
	var pt *peerTransport
	var used *http.Transport
	if p, ok := client.Transport.(*peerTransport); ok {
		pt = p
		used = p.current()
		client = &http.Client{
			Transport:     used,
			CheckRedirect: base.CheckRedirect,
			Timeout:       base.Timeout,
		}
	}
	reused, status, err := t.askOnce(client, source.URL)
	// After a control certificate rotates, a pooled keep-alive connection may
	// still present the retired certificate and be refused with 403. Reset the
	// idle pool and retry at most once with a fresh handshake.
	if err != nil && reused && status == http.StatusForbidden && t.ctx.Err() == nil {
		if pt != nil {
			used = pt.reset(used)
			client = &http.Client{
				Transport:     used,
				CheckRedirect: base.CheckRedirect,
				Timeout:       base.Timeout,
			}
		} else {
			client.CloseIdleConnections()
		}
		_, status, err = t.askOnce(client, source.URL)
	}
	// Retire a denied connection even when its handshake was fresh. Closing
	// the body alone can put a short denial response back into the pool.
	if status == http.StatusForbidden {
		if pt != nil {
			pt.reset(used)
		} else {
			client.CloseIdleConnections()
		}
	}
	return err
}

func (t *transfer) askOnce(client *http.Client, url string) (reused bool, status int, err error) {
	ctx, cancel := context.WithCancel(t.ctx)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return false, 0, err
	}
	if req.URL.Scheme != "https" {
		cancel()
		return false, 0, errors.New("peer URL must use https")
	}
	if t.bg {
		req.Header.Set(api.HeaderPeerPriority, api.PeerPriorityBackground)
	}
	want := http.StatusOK
	if t.off > 0 {
		want = http.StatusPartialContent
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", t.off))
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		return reused, 0, err
	}
	if resp.StatusCode == want && resp.ContentLength == t.size-t.off {
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			cancel()
			_ = resp.Body.Close()
			if err := t.ctx.Err(); err != nil {
				return reused, resp.StatusCode, err
			}
			return reused, resp.StatusCode, errors.New("transfer closed")
		}
		oldBody, oldCancel := t.body, t.cancel
		t.body, t.cancel = resp.Body, cancel
		t.mu.Unlock()
		if oldCancel != nil {
			oldCancel()
		}
		if oldBody != nil {
			_ = oldBody.Close()
		}
		return reused, resp.StatusCode, nil
	}
	status = resp.StatusCode
	contentLen := resp.ContentLength
	cancel()
	_ = resp.Body.Close()
	if status == http.StatusServiceUnavailable {
		return reused, status, errBusy
	}
	return reused, status, fmt.Errorf("answered %s with %d bytes", resp.Status, contentLen)
}

func (t *transfer) Read(p []byte) (int, error) {
	for t.off < t.size && len(p) > 0 {
		t.mu.Lock()
		closed, body, cancel := t.closed, t.body, t.cancel
		t.mu.Unlock()
		if closed {
			if err := t.ctx.Err(); err != nil {
				return 0, err
			}
			return 0, net.ErrClosed
		}
		if body == nil {
			if again := t.open(); again != nil {
				if t.lastErr != nil {
					return 0, fmt.Errorf("%s stopped after %d of %d bytes: %w\n%w", t.agent, t.off, t.size, t.lastErr, again)
				}
				return 0, fmt.Errorf("%s stopped after %d of %d bytes: %w", t.agent, t.off, t.size, again)
			}
			continue
		}
		readStart := time.Now()
		var stalled *time.Timer
		if cancel != nil {
			stalled = time.AfterFunc(stallTimeout, cancel)
		}
		n, err := body.Read(p)
		readElapsed := time.Since(readStart)
		if stalled != nil && !stalled.Stop() {
			err = fmt.Errorf("nothing came for %v", stallTimeout)
		}
		t.off += int64(n)
		var slowErr error
		if t.ctx.Err() == nil && err == nil {
			var healthy bool
			healthy, slowErr = t.slow.record(readElapsed, n, t.off >= t.size)
			if healthy && t.activeKey != "" {
				delete(t.slowFails, t.activeKey)
				t.lastErr = nil
			}
		}
		if slowErr != nil {
			t.failSlow(slowErr)
			_ = t.closeStream()
			if n > 0 {
				return n, nil
			}
			err = slowErr
		} else if n > 0 {
			return n, nil
		} else if err == nil {
			continue
		}
		if slowErr == nil {
			t.lastErr = err
			_ = t.closeStream()
		}
		t.mu.Lock()
		closed = t.closed
		t.mu.Unlock()
		if closed {
			if cerr := t.ctx.Err(); cerr != nil {
				return 0, cerr
			}
			return 0, err
		}
		if again := t.open(); again != nil {
			return 0, fmt.Errorf("%s stopped after %d of %d bytes: %w\n%w", t.agent, t.off, t.size, err, again)
		}
	}
	if len(p) == 0 {
		return 0, nil
	}
	return 0, io.EOF
}

func (t *transfer) failSlow(err error) {
	t.lastErr = err
	if t.activeKey == "" {
		return
	}
	if t.slowFails == nil {
		t.slowFails = map[string]int{}
	}
	t.slowFails[t.activeKey]++
	if t.slowFails[t.activeKey] >= maxSlowFails {
		t.sources = slices.DeleteFunc(t.sources, func(s api.BlobSource) bool {
			return sourceKey(s) == t.activeKey
		})
	}
}

func (t *transfer) closeStream() error {
	t.slow.reset()
	t.activeKey = ""
	t.mu.Lock()
	body, cancel := t.body, t.cancel
	t.body, t.cancel = nil, nil
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if body != nil {
		return body.Close()
	}
	return nil
}

func (t *transfer) Close() error {
	t.mu.Lock()
	t.closed = true
	body, cancel := t.body, t.cancel
	t.body, t.cancel = nil, nil
	t.mu.Unlock()
	t.stop()
	if t.fgDone != nil {
		t.fgDone()
	}
	if cancel != nil {
		cancel()
	}
	if body != nil {
		return body.Close()
	}
	return nil
}

// ServePeers hands blobs, recipes, have bitfields, and chunk batches to other
// agents until ctx ends.
func (c *Cache) ServePeers(ctx context.Context, l net.Listener) error {
	if c.o.Peer == nil {
		return errors.New("other agents can only be served with a certificate")
	}
	if c.o.Server == nil {
		return errors.New("other agents can only be served with a server link")
	}
	checks := make(chan struct{}, maxPeerChecks)
	var active atomic.Int32
	setLoad := func(w http.ResponseWriter) {
		w.Header().Set(api.HeaderPeerLoad, strconv.Itoa(int(active.Load()))+"/"+strconv.Itoa(maxPeerStreams))
	}
	claimStream := func(w http.ResponseWriter, r *http.Request) func() {
		bg := isBackgroundRequest(r)
		limit := int32(maxPeerStreams)
		if bg {
			limit = maxBackgroundPeerStreams
		}
		for {
			n := active.Load()
			if n >= limit {
				setLoad(w)
				http.Error(w, "too many transfers", http.StatusServiceUnavailable)
				return nil
			}
			if active.CompareAndSwap(n, n+1) {
				break
			}
		}
		setLoad(w)
		if !bg {
			c.fgInbound.Add(1)
			c.cancelReplicaIfRunning()
		}
		return func() {
			active.Add(-1)
			if !bg && c.fgInbound.Add(-1) == 0 {
				c.wakeReplicas()
			}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+api.PeerBlobPath+"{digest}", func(w http.ResponseWriter, r *http.Request) {
		// Verify admission before claiming a stream slot so deleted or
		// unauthorized peers cannot occupy transfer capacity while their check
		// waits on the server.
		if status, msg := c.allowPeer(r.Context(), r.TLS, checks); status != 0 {
			http.Error(w, msg, status)
			return
		}
		release := claimStream(w, r)
		if release == nil {
			return
		}
		defer release()
		digest := r.PathValue("digest")
		f, err := c.o.Blobs.OpenDirect(digest)
		if err != nil {
			if !errors.Is(err, blob.ErrNotFound) {
				c.o.Log.Error("could not open a blob for another agent", "digest", digest, "error", err)
			}
			http.Error(w, "no such blob", http.StatusNotFound)
			return
		}
		defer f.Close()
		if _, err := serve(steady{w, http.NewResponseController(w)}, r, digest, time.Time{}, f); err != nil {
			c.o.Log.Warn("could only send a part of a blob to another agent", "digest", digest, "error", err)
		}
	})
	mux.HandleFunc("GET "+api.PeerBlobPath+"{digest}"+api.PeerRecipeSuffix, func(w http.ResponseWriter, r *http.Request) {
		if status, msg := c.allowPeer(r.Context(), r.TLS, checks); status != 0 {
			http.Error(w, msg, status)
			return
		}
		setLoad(w)
		digest := r.PathValue("digest")
		raw, err := c.o.Blobs.Recipe(r.Context(), digest)
		if err != nil {
			http.Error(w, "no recipe", http.StatusNotFound)
			return
		}
		conn := http.NewResponseController(w)
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		defer func() { _ = conn.SetWriteDeadline(time.Time{}) }()
		w.Header().Set("Content-Type", api.PeerRecipeContentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("GET "+api.PeerBlobPath+"{digest}"+api.PeerHaveSuffix, func(w http.ResponseWriter, r *http.Request) {
		if status, msg := c.allowPeer(r.Context(), r.TLS, checks); status != 0 {
			http.Error(w, msg, status)
			return
		}
		setLoad(w)
		digest := r.PathValue("digest")
		bits, _, complete, ok := c.o.Blobs.HaveChunks(digest)
		if !ok {
			http.Error(w, "no such blob", http.StatusNotFound)
			return
		}
		if complete {
			w.Header().Set(api.HeaderPeerHave, "all")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		conn := http.NewResponseController(w)
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		defer func() { _ = conn.SetWriteDeadline(time.Time{}) }()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(bits)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bits)
	})
	mux.HandleFunc("POST "+api.PeerChunksPath, func(w http.ResponseWriter, r *http.Request) {
		if status, msg := c.allowPeer(r.Context(), r.TLS, checks); status != 0 {
			http.Error(w, msg, status)
			return
		}
		release := claimStream(w, r)
		if release == nil {
			return
		}
		defer release()
		var req api.PeerChunksRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, maxMessage))
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if len(req.Chunks) == 0 || len(req.Chunks) > api.MaxPeerChunkBatch {
			http.Error(w, "invalid chunk batch size", http.StatusBadRequest)
			return
		}
		want := make([][32]byte, len(req.Chunks))
		for i, s := range req.Chunks {
			d, ok := blob.ParseChunkDigest(s)
			if !ok {
				http.Error(w, "invalid chunk digest", http.StatusBadRequest)
				return
			}
			want[i] = d
		}
		w.Header().Set("Content-Type", api.PeerChunksContentType)
		w.WriteHeader(http.StatusOK)
		sw := steady{w, http.NewResponseController(w)}
		buf := chunkWireBuffers.Get().(*[]byte)
		defer chunkWireBuffers.Put(buf)
		var hdr [1 + 32 + 4]byte
		for _, cd := range want {
			rc, sz, err := c.o.Blobs.OpenChunk(cd, req.Blob)
			if err != nil || sz <= 0 || sz > int64(blob.RecipeMaxChunkSize) {
				if rc != nil {
					_ = rc.Close()
				}
				hdr[0] = api.PeerChunkMissing
				copy(hdr[1:33], cd[:])
				binary.BigEndian.PutUint32(hdr[33:37], 0)
				if _, werr := sw.Write(hdr[:]); werr != nil {
					return
				}
				_ = sw.conn.Flush()
				continue
			}
			hdr[0] = api.PeerChunkOK
			copy(hdr[1:33], cd[:])
			binary.BigEndian.PutUint32(hdr[33:37], uint32(sz))
			if _, werr := sw.Write(hdr[:]); werr != nil {
				_ = rc.Close()
				return
			}
			n, cerr := io.CopyBuffer(sw, io.LimitReader(rc, sz), *buf)
			_ = rc.Close()
			if cerr != nil || n != sz {
				// Abort the response so the receiver cannot treat a partial
				// frame as a completed chunk stream.
				panic(http.ErrAbortHandler)
			}
			_ = sw.conn.Flush()
		}
	})
	only1 := new(http.Protocols)
	only1.SetHTTP1(true) // one connection for each stream
	s := &http.Server{
		Handler:           mux,
		TLSConfig:         c.o.Peer.Clone(),
		Protocols:         only1,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ErrorLog:          slog.NewLogLogger(c.o.Log.Handler(), slog.LevelDebug),
	}
	defer context.AfterFunc(ctx, func() { _ = s.Close() })()
	if err := s.ServeTLS(l, "", ""); ctx.Err() == nil {
		return err
	}
	return nil
}

// allowPeer checks on every incoming request (including reused connections)
// that the requesting peer's TLS identity is still currently enrolled on the
// leading server. Any missing identity, denial, outage, timeout, or unsupported
// older server fails closed.
func (c *Cache) allowPeer(ctx context.Context, state *tls.ConnectionState, checks chan struct{}) (status int, msg string) {
	agentID, serial := pki.PeerIdentity(state)
	if agentID == "" || serial == "" {
		return http.StatusForbidden, "peer identity required"
	}
	now := time.Now()
	if c.o.Peer != nil && c.o.Peer.Time != nil {
		now = c.o.Peer.Time()
	}
	if now.After(state.PeerCertificates[0].NotAfter) {
		return http.StatusForbidden, "peer certificate expired"
	}
	if c.o.Server == nil {
		return http.StatusServiceUnavailable, "peer verification unavailable"
	}
	ctx, cancel := context.WithTimeout(ctx, peerCheckTimeout)
	defer cancel()
	select {
	case checks <- struct{}{}:
		defer func() { <-checks }()
	case <-ctx.Done():
		return http.StatusServiceUnavailable, "peer verification busy"
	}
	var out api.PeerCheckResponse
	got, err := c.o.Server.Do(ctx, http.MethodPost, api.PeerCheckPath, api.PeerCheckRequest{
		AgentID:    agentID,
		CertSerial: serial,
	}, &out)
	if err != nil {
		status, msg = peerCheckError(err)
		c.o.Log.Debug("could not verify peer for blob transfer", "peer", agentID, "status", status, "error", err)
		return status, msg
	}
	if !got || !out.Allowed {
		c.o.Log.Debug("refused blob transfer for peer", "peer", agentID)
		return http.StatusForbidden, "peer not allowed"
	}
	return 0, ""
}

func peerCheckError(err error) (int, string) {
	switch classifyPeerCheckError(err) {
	case http.StatusNotImplemented:
		return http.StatusNotImplemented, "peer verification unsupported"
	case http.StatusForbidden:
		return http.StatusForbidden, "peer verification refused"
	default:
		return http.StatusServiceUnavailable, "peer verification unavailable"
	}
}

func classifyPeerCheckError(err error) int {
	if err == nil {
		return http.StatusServiceUnavailable
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		status := 0
		for _, child := range j.Unwrap() {
			if child == nil {
				continue
			}
			st := classifyPeerCheckError(child)
			if st == http.StatusServiceUnavailable {
				return http.StatusServiceUnavailable
			}
			if st == http.StatusForbidden {
				status = http.StatusForbidden
			} else if status == 0 {
				status = st
			}
		}
		if status == 0 {
			return http.StatusServiceUnavailable
		}
		return status
	}
	if e, ok := err.(*api.Error); ok {
		return classifyAPIError(e)
	}
	if inner := errors.Unwrap(err); inner != nil {
		return classifyPeerCheckError(inner)
	}
	return http.StatusServiceUnavailable
}

func classifyAPIError(e *api.Error) int {
	if e == nil {
		return http.StatusServiceUnavailable
	}
	switch e.Code {
	case api.CodeNotFound, api.CodeUnsupported:
		return http.StatusNotImplemented
	case api.CodeBadRequest, api.CodeUnauthorized, api.CodeRemoved, api.CodeForbidden:
		return http.StatusForbidden
	case api.CodeInternal, api.CodeUnavailable:
		// httpjson turns non-JSON 404/405/501 from older servers into CodeInternal or CodeUnavailable.
		const prefix = "the server gave an unexpected answer: "
		for _, code := range []string{"404", "405", "501"} {
			if e.Message == prefix+code || strings.HasPrefix(e.Message, prefix+code+" ") {
				return http.StatusNotImplemented
			}
		}
	}
	return http.StatusServiceUnavailable
}

// steady gives up on receivers that stop to receive. Laptops go to sleep in the
// middle of a transfer.
type steady struct {
	http.ResponseWriter
	conn *http.ResponseController
}

func (s steady) Write(p []byte) (int, error) {
	_ = s.conn.SetWriteDeadline(time.Now().Add(patience))
	return s.ResponseWriter.Write(p)
}

func (s steady) Unwrap() http.ResponseWriter { return s.ResponseWriter }
