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
	"slices"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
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
	// patience is how long another agent may take to accept some more bytes.
	patience = 30 * time.Second
)

func peerClient(t *tls.Config) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:       t.Clone(),
			DialContext:           (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
			TLSHandshakeTimeout:   2 * time.Second,
			ResponseHeaderTimeout: 5 * time.Second,
			IdleConnTimeout:       time.Minute,
			MaxIdleConnsPerHost:   4,
			DisableCompression:    true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// transfer reads a blob from one machine after the other: when one fails, the next
// goes on where it stopped.
type transfer struct {
	ctx     context.Context
	http    *http.Client
	sources []api.BlobSource // whose turn it is comes first
	size    int64
	off     int64 // read so far
	tries   int

	agent  string // who sends
	body   io.ReadCloser
	cancel context.CancelFunc
}

// fetch opens a blob on another machine, on an SSD if possible. It returns once a
// machine has agreed to send it.
func (c *Cache) fetch(ctx context.Context, size int64, sources []api.BlobSource) (io.ReadCloser, error) {
	if c.peers == nil || len(sources) == 0 {
		return nil, errors.New("no other machine has it")
	}
	t := &transfer{ctx: ctx, http: c.peers, sources: slices.Clone(sources), size: size}
	rand.Shuffle(len(t.sources), func(i, j int) { t.sources[i], t.sources[j] = t.sources[j], t.sources[i] })
	slices.SortStableFunc(t.sources, func(a, b api.BlobSource) int {
		return -cmp.Compare(a.Tier, b.Tier) // ssd before hdd
	})
	if err := t.open(); err != nil {
		return nil, err
	}
	return t, nil
}

var errBusy = errors.New("the machine serves too many others")

// open asks every machine for the rest of the blob, and again if some are only
// busy.
func (t *transfer) open() error {
	for end := time.Now().Add(startTimeout); ; {
		var failed []error
		for range t.sources {
			if t.tries++; t.tries > maxTries || time.Now().After(end) {
				return errors.Join(append(failed, fmt.Errorf("gave up after %d attempts", t.tries-1))...)
			}
			source := t.sources[0]
			t.sources = append(t.sources[1:], source)
			err := t.ask(source.URL)
			if err == nil {
				t.agent = source.Agent
				return nil
			}
			failed = append(failed, fmt.Errorf("%s: %w", source.Agent, err))
		}
		err := errors.Join(failed...)
		if !errors.Is(err, errBusy) {
			return err
		}
		select {
		case <-time.After(time.Second):
		case <-t.ctx.Done():
			return t.ctx.Err()
		}
	}
}

func (t *transfer) ask(url string) error {
	ctx, cancel := context.WithCancel(t.ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return err
	}
	want := http.StatusOK
	if t.off > 0 {
		want = http.StatusPartialContent
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", t.off))
	}
	resp, err := t.http.Do(req)
	if err != nil {
		cancel()
		return err
	}
	if resp.StatusCode == want && resp.ContentLength == t.size-t.off {
		t.body, t.cancel = resp.Body, cancel
		return nil
	}
	cancel()
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusServiceUnavailable {
		return errBusy
	}
	return fmt.Errorf("answered %s with %d bytes", resp.Status, resp.ContentLength)
}

func (t *transfer) Read(p []byte) (int, error) {
	for t.off < t.size && len(p) > 0 {
		stalled := time.AfterFunc(stallTimeout, t.cancel)
		n, err := t.body.Read(p)
		if !stalled.Stop() {
			err = fmt.Errorf("nothing came for %v", stallTimeout)
		}
		t.off += int64(n)
		if n > 0 {
			return n, nil
		}
		if err == nil {
			continue
		}
		_ = t.Close()
		if again := t.open(); again != nil {
			return 0, fmt.Errorf("%s stopped after %d of %d bytes: %w\n%w", t.agent, t.off, t.size, err, again)
		}
	}
	if len(p) == 0 {
		return 0, nil
	}
	return 0, io.EOF
}

func (t *transfer) Close() error {
	t.cancel()
	return t.body.Close()
}

// ServePeers hands blobs to other agents until ctx ends.
func (c *Cache) ServePeers(ctx context.Context, l net.Listener) error {
	if c.o.Peer == nil {
		return errors.New("other agents can only be served with a certificate")
	}
	streams := make(chan struct{}, maxPeerStreams)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+api.PeerBlobPath+"{digest}", func(w http.ResponseWriter, r *http.Request) {
		select {
		case streams <- struct{}{}:
			defer func() { <-streams }()
		default:
			http.Error(w, "too many transfers", http.StatusServiceUnavailable)
			return
		}
		digest := r.PathValue("digest")
		f, err := c.o.Blobs.Open(digest)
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
