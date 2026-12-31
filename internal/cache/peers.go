package cache

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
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

	// maxPeerStreams keeps some of this machine's disks and network for itself.
	maxPeerStreams = 32
	// maxPeerChecks caps concurrent membership checks sent to the server per agent.
	maxPeerChecks = 8
	// peerCheckTimeout bounds each membership check so it completes before a
	// requesting peer's ResponseHeaderTimeout.
	peerCheckTimeout = 3 * time.Second
	// patience is how long another agent may take to accept some more bytes.
	patience = 30 * time.Second
)

type peerTransport struct {
	mu sync.Mutex
	tr *http.Transport
}

func newPeerTransport(t *tls.Config) *peerTransport {
	return &peerTransport{
		tr: &http.Transport{
			TLSClientConfig:       t.Clone(),
			DialContext:           (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
			TLSHandshakeTimeout:   2 * time.Second,
			ResponseHeaderTimeout: 5 * time.Second,
			IdleConnTimeout:       time.Minute,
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
		Transport:     newPeerTransport(t),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// transfer reads a blob from one machine after the other: when one fails, the next
// goes on where it stopped.
type transfer struct {
	ctx     context.Context
	stop    context.CancelFunc // cancels ctx on Close so in-flight open/askOnce abort
	http    *http.Client
	sources []api.BlobSource // whose turn it is comes first
	size    int64
	off     int64 // read so far
	tries   int

	agent string // who sends

	mu     sync.Mutex
	closed bool
	body   io.ReadCloser
	cancel context.CancelFunc
}

// fetch opens a blob on another machine, on an SSD if possible. It returns once a
// machine has agreed to send it.
func (c *Cache) fetch(ctx context.Context, size int64, sources []api.BlobSource) (io.ReadCloser, error) {
	if c.peers == nil || len(sources) == 0 {
		return nil, errors.New("no other machine has it")
	}
	tctx, stop := context.WithCancel(ctx)
	t := &transfer{ctx: tctx, stop: stop, http: c.peers, sources: slices.Clone(sources), size: size}
	rand.Shuffle(len(t.sources), func(i, j int) { t.sources[i], t.sources[j] = t.sources[j], t.sources[i] })
	slices.SortStableFunc(t.sources, func(a, b api.BlobSource) int {
		return -cmp.Compare(a.Tier, b.Tier) // ssd before hdd
	})
	if err := t.open(); err != nil {
		stop()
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
			err := t.ask(source.URL)
			if err == nil {
				t.agent = source.Agent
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

func (t *transfer) ask(url string) error {
	client := t.http
	var pt *peerTransport
	var used *http.Transport
	if p, ok := client.Transport.(*peerTransport); ok {
		pt = p
		used = p.current()
		client = &http.Client{
			Transport:     used,
			CheckRedirect: t.http.CheckRedirect,
			Timeout:       t.http.Timeout,
		}
	}
	reused, status, err := t.askOnce(client, url)
	// After a control certificate rotates, a pooled keep-alive connection may
	// still present the retired certificate and be refused with 403. Reset the
	// idle pool and retry at most once with a fresh handshake.
	if err != nil && reused && status == http.StatusForbidden && t.ctx.Err() == nil {
		if pt != nil {
			next := pt.reset(used)
			client = &http.Client{
				Transport:     next,
				CheckRedirect: t.http.CheckRedirect,
				Timeout:       t.http.Timeout,
			}
		} else {
			client.CloseIdleConnections()
		}
		_, _, err = t.askOnce(client, url)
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
				return 0, fmt.Errorf("%s stopped after %d of %d bytes: %w", t.agent, t.off, t.size, again)
			}
			continue
		}
		var stalled *time.Timer
		if cancel != nil {
			stalled = time.AfterFunc(stallTimeout, cancel)
		}
		n, err := body.Read(p)
		if stalled != nil && !stalled.Stop() {
			err = fmt.Errorf("nothing came for %v", stallTimeout)
		}
		t.off += int64(n)
		if n > 0 {
			return n, nil
		}
		if err == nil {
			continue
		}
		_ = t.closeStream()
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

func (t *transfer) closeStream() error {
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
	if cancel != nil {
		cancel()
	}
	if body != nil {
		return body.Close()
	}
	return nil
}

// ServePeers hands blobs to other agents until ctx ends.
func (c *Cache) ServePeers(ctx context.Context, l net.Listener) error {
	if c.o.Peer == nil {
		return errors.New("other agents can only be served with a certificate")
	}
	if c.o.Server == nil {
		return errors.New("other agents can only be served with a server link")
	}
	streams := make(chan struct{}, maxPeerStreams)
	checks := make(chan struct{}, maxPeerChecks)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+api.PeerBlobPath+"{digest}", func(w http.ResponseWriter, r *http.Request) {
		// Verify admission before claiming a stream slot so deleted or
		// unauthorized peers cannot occupy transfer capacity while their check
		// waits on the server.
		if status, msg := c.allowPeer(r.Context(), r.TLS, checks); status != 0 {
			http.Error(w, msg, status)
			return
		}
		select {
		case streams <- struct{}{}:
			defer func() { <-streams }()
		default:
			http.Error(w, "too many transfers", http.StatusServiceUnavailable)
			return
		}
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
