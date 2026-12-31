package cache

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

// newAgents returns a function that makes TLS settings for one more agent.
func newAgents(t *testing.T) func() *tls.Config {
	t.Helper()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Open(t.Context(), storetest.Open(t), box)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	return func() *tls.Config {
		t.Helper()
		n++
		key, csr, err := pki.NewKey()
		if err != nil {
			t.Fatal(err)
		}
		cert, _, err := ca.IssueAgent(csr, fmt.Sprint("agent-", n))
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
		if err != nil {
			t.Fatal(err)
		}
		conf, err := pki.PeerTLS(ca.PEM(), func() (*tls.Certificate, error) { return &pair, nil })
		if err != nil {
			t.Fatal(err)
		}
		return conf
	}
}

func listen(t testing.TB) (l net.Listener, url string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, "https://" + l.Addr().String() + api.PeerBlobPath
}

// servePeers starts the real thing.
func (m *machine) servePeers() (url string) {
	m.t.Helper()
	l, url := listen(m.t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.ServePeers(ctx, l) }()
	m.t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			m.t.Error(err)
		}
	})
	return url
}

// badPeer is a machine that does something else than it should.
func badPeer(t *testing.T, conf *tls.Config, handle http.HandlerFunc) (url string) {
	t.Helper()
	l, url := listen(t)
	s := &http.Server{Handler: handle, TLSConfig: conf}
	go func() { _ = s.ServeTLS(l, "", "") }()
	t.Cleanup(func() { s.Close() })
	return url
}

// brokenPeer sends the first half of what was asked for and then calls fail.
func brokenPeer(t *testing.T, conf *tls.Config, content []byte, asked *atomic.Int32, fail func(r *http.Request)) (url string) {
	return badPeer(t, conf, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		rest := content
		var from int
		if n, _ := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); n == 1 {
			rest = content[from:]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(content)-1, len(content)))
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(rest)))
		if from > 0 {
			w.WriteHeader(http.StatusPartialContent)
		}
		_, _ = w.Write(rest[:len(rest)/2])
		_ = http.NewResponseController(w).Flush()
		fail(r)
	})
}

func hangUp(*http.Request)       { panic(http.ErrAbortHandler) }
func fallSilent(r *http.Request) { <-r.Context().Done() }

func TestPeers(t *testing.T) {
	t.Parallel()
	const size = 5 << 20
	content := randomBytes(size)
	for _, test := range []struct {
		name string
		// before are the machines that are asked first.
		before func(t *testing.T, conf func() *tls.Config) []string
	}{
		{name: "all is well"},
		{name: "dead", before: func(t *testing.T, conf func() *tls.Config) []string {
			l, url := listen(t)
			l.Close()
			return []string{url}
		}},
		{name: "has it not", before: func(t *testing.T, conf func() *tls.Config) []string {
			return []string{newMachine(t, newServer(), conf()).servePeers()}
		}},
		{name: "not one of us", before: func(t *testing.T, conf func() *tls.Config) []string {
			return []string{badPeer(t, newAgents(t)(), func(w http.ResponseWriter, r *http.Request) { t.Error("a stranger was asked") })}
		}},
		{name: "another size", before: func(t *testing.T, conf func() *tls.Config) []string {
			return []string{badPeer(t, conf(), func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(content[1:]) })}
		}},
		{name: "dies in the middle", before: func(t *testing.T, conf func() *tls.Config) []string {
			var asked atomic.Int32
			t.Cleanup(func() {
				if asked.Load() != 2 {
					t.Errorf("broken machines were asked %d times", asked.Load())
				}
			})
			return []string{brokenPeer(t, conf(), content, &asked, hangUp), brokenPeer(t, conf(), content, &asked, hangUp)}
		}},
		{name: "falls silent in the middle", before: func(t *testing.T, conf func() *tls.Config) []string {
			return []string{brokenPeer(t, conf(), content, new(atomic.Int32), fallSilent)}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			conf := newAgents(t)
			s := newServer()
			first := newMachine(t, s, conf())
			first.save("k", content)
			good := first.servePeers()
			if test.before != nil {
				for i, url := range test.before(t, conf) {
					s.sources = append(s.sources, api.BlobSource{Agent: fmt.Sprint("bad-", i), URL: url, Tier: "ssd"})
				}
			}
			s.sources = append([]api.BlobSource{{Agent: "good", URL: good, Tier: "hdd"}}, s.sources...)

			second := newMachine(t, s, conf())
			equal(t, "restored", second.restore("k"), content)
			lines := second.lines(1)
			if len(lines) != 1 || !strings.Contains(lines[0], `restored "k" (5 MiB) from another machine in`) {
				t.Errorf("the job's log says %q", lines)
			}
			s.set(func() { s.sources = nil })
			equal(t, "restored again", second.restore("k"), content)
		})
	}
}

// TestReadWhileArriving downloads a blob of which another machine has sent only
// half so far.
func TestReadWhileArriving(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	content := randomBytes(4 << 20)
	half := len(content) / 2
	newMachine(t, s, conf()).save("k", content)
	more, gone := make(chan struct{}, 1), make(chan struct{}, 1)
	s.sources = []api.BlobSource{{Tier: "ssd", URL: badPeer(t, conf(), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content[:half])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-more:
			_, _ = w.Write(content[half:])
		case <-r.Context().Done():
			gone <- struct{}{}
		}
	})}}
	m := newMachine(t, s, conf())
	found := make(chan answer, 1)
	go func() { found <- m.lookup2("k") }()
	var a answer
	select {
	case a = <-found:
	case <-time.After(2 * time.Second):
		more <- struct{}{}
		<-found
		t.Skip("this store copies a blob before it hands it out")
	}
	resp, err := http.Get(a.DownloadURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := make([]byte, len(content))
	early := half - 64<<10 // the last piece is not passed on before it is complete
	if _, err := io.ReadFull(resp.Body, got[:early]); err != nil {
		t.Fatal(err)
	}
	more <- struct{}{}
	if _, err := io.ReadFull(resp.Body, got[early:]); err != nil {
		t.Fatal(err)
	}
	equal(t, "restored", got, content)

	m = newMachine(t, s, conf())
	if !m.lookup2("k").OK {
		t.Fatal("a miss")
	}
	m.Ended(guestVM)
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Error("the transfer goes on for a VM that is gone")
	}

	// Nobody can send the second half.
	s.sources = []api.BlobSource{{Agent: "mini-3", URL: brokenPeer(t, conf(), content, new(atomic.Int32), hangUp)}}
	m = newMachine(t, s, conf())
	logged := make(chan string, 1)
	m.o.Log = slog.New(slog.NewTextHandler(writer(func(line []byte) { logged <- string(line) }), nil))
	resp, err = http.Get(m.lookup2("k").DownloadURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err == nil {
		t.Error("half a blob looks complete")
	}
	select {
	case line := <-logged:
		if !strings.Contains(line, "could only send a part of a cache entry") || !strings.Contains(line, "mini-3 stopped after") {
			t.Errorf("the log says %s", line)
		}
	case <-time.After(10 * time.Second):
		t.Error("the log does not say why a download broke off")
	}
}

type writer func([]byte)

func (w writer) Write(b []byte) (int, error) { w(b); return len(b), nil }

func TestNoPeerHasIt(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	content := randomBytes(1 << 20)
	first := newMachine(t, s, conf())
	first.save("k", content)
	m := newMachine(t, s, conf())
	if m.lookup2("k").OK {
		t.Error("a hit without any source")
	}
	l, dead := listen(t)
	l.Close()
	sources := []api.BlobSource{
		{Agent: "dead", URL: dead, Tier: "ssd"},
		{Agent: "empty", URL: newMachine(t, newServer(), conf()).servePeers() + digestOf(content), Tier: "hdd"},
	}
	begun := time.Now()
	err := m.Bring(t.Context(), digestOf(content), int64(len(content)), sources)
	if err == nil || !strings.Contains(err.Error(), "dead: ") || !strings.Contains(err.Error(), "empty: answered 404") || time.Since(begun) > startTimeout {
		t.Errorf("after %v: %v", time.Since(begun), err)
	}
	var asked atomic.Int32
	sources = append(sources, api.BlobSource{Agent: "busy", Tier: "hdd", URL: badPeer(t, conf(), func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	})})
	if err := m.Bring(t.Context(), digestOf(content), int64(len(content)), sources); err != nil || asked.Load() != 2 {
		t.Errorf("%v after a busy machine was asked %d times", err, asked.Load())
	}
	m.blobs.Delete(digestOf(content))

	// A lie must neither reach a job nor stay here.
	wrong := slices.Clone(content)
	wrong[1000] ^= 1
	s.set(func() {
		s.sources = []api.BlobSource{{Agent: "liar", Tier: "ssd", URL: badPeer(t, conf(), func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(len(wrong)))
			_, _ = w.Write(wrong)
		})}}
	})
	if a := m.lookup2("k"); a.OK {
		resp, err := http.Get(a.DownloadURL)
		if err == nil {
			_, err = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		if err == nil {
			t.Error("a job got wrong content")
		}
	}
	if err := m.Bring(t.Context(), digestOf(content), int64(len(content)), s.sources); err == nil {
		t.Error("wrong content was accepted")
	}
	if _, blobs, _, _ := m.blobs.Changes(0); len(blobs) != 0 {
		t.Errorf("wrong content is still here: %v", blobs)
	}
}

func TestBring(t *testing.T) {
	conf := newAgents(t)
	first := newMachine(t, newServer(), conf())
	content := randomBytes(3 << 20)
	first.save("k", content)
	first.save("empty", nil)
	url := first.servePeers()
	m := newMachine(t, newServer(), conf())
	for _, content := range [][]byte{content, nil} {
		digest := digestOf(content)
		for range 2 {
			if err := m.Bring(t.Context(), digest, int64(len(content)), []api.BlobSource{{URL: url + digest}}); err != nil {
				t.Fatal(err)
			}
		}
		f, err := m.blobs.Open(digest)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(f)
		if err != nil {
			t.Error(err)
		}
		f.Close()
		equal(t, "brought", b, content)
	}

	content = content[1:]
	broken := brokenPeer(t, conf(), content, new(atomic.Int32), hangUp)
	err := m.Bring(t.Context(), digestOf(content), int64(len(content)), []api.BlobSource{{Agent: "mini-3", URL: broken}})
	if err == nil || !strings.Contains(err.Error(), "mini-3 stopped after ") || !strings.Contains(err.Error(), "gave up after 30 attempts") {
		t.Errorf("a broken transfer ended with %v", err)
	}
}

// TestServePeers checks the limits of what a machine does for others.
func TestServePeers(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	m := newMachine(t, newServer(), conf())
	content := randomBytes(24 << 20) // more than fits into the buffers of a connection
	m.save("k", content)
	url := m.servePeers()
	digest := digestOf(content)

	stranger := conf()
	stranger.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return new(tls.Certificate), nil }
	if resp, err := peerClient(stranger).Get(url + digest); err == nil {
		t.Errorf("somebody without a certificate got %s", resp.Status)
	}
	client := peerClient(conf())
	defer client.CloseIdleConnections()
	get := func(path string) *http.Response {
		t.Helper()
		resp, err := client.Get(url + path)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, path := range []string{digestOf(nil), "../../etc/passwd", "sha256:..%2F..%2Fetc%2Fpasswd", ""} {
		resp := get(path)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("%q: %s", path, resp.Status)
		}
	}
	var open []*http.Response
	for range maxPeerStreams {
		resp := get(digest)
		if resp.StatusCode != http.StatusOK {
			t.Fatal(resp.Status)
		}
		open = append(open, resp)
	}
	begun := time.Now()
	resp := get(digest)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || time.Since(begun) > 5*time.Second {
		t.Errorf("one too many got %s after %v", resp.Status, time.Since(begun))
	}
	b, err := io.ReadAll(open[0].Body)
	if err != nil {
		t.Error(err)
	}
	equal(t, "a slow transfer", b, content)
	for _, resp := range open {
		resp.Body.Close()
	}
	eventually(t, "the end of the transfers", func() bool {
		resp := get(digest)
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	if err := newMachine(t, newServer(), nil).ServePeers(t.Context(), nil); err == nil {
		t.Error("blobs would be served without a certificate")
	}
}

// TestTransferStops makes sure that nobody waits for a machine after the VM ended.
func TestTransferStops(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	content := randomBytes(1 << 20)
	first := newMachine(t, s, conf())
	first.save("k", content)
	gone := make(chan struct{})
	s.sources = []api.BlobSource{{Tier: "ssd", URL: badPeer(t, conf(), func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(gone)
	})}}
	m := newMachine(t, s, conf())
	time.AfterFunc(200*time.Millisecond, func() { m.Ended(guestVM) })
	begun := time.Now()
	j := client{vm: m.vm(guestVM), kind: api.CacheActions}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	defer context.AfterFunc(j.vm.ctx, cancel)()
	if h := m.lookup(ctx, j, []string{"k"}, "v"); h != nil || time.Since(begun) > 4*time.Second {
		t.Errorf("%v after %v", h, time.Since(begun))
	}
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Error("the transfer goes on")
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Error("the VM did not end")
	}
}
