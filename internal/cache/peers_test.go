package cache

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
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

func peerAgentID(t *testing.T, conf *tls.Config) string {
	t.Helper()
	id, _ := peerCertInfo(t, conf)
	return id
}

func TestPeers(t *testing.T) {
	t.Parallel()
	const size = 5 << 20
	content := randomBytes(size)
	for _, test := range []struct {
		name string
		// before are the machines that are asked first.
		before func(t *testing.T, conf func() *tls.Config) []api.BlobSource
	}{
		{name: "all is well"},
		{name: "dead", before: func(t *testing.T, conf func() *tls.Config) []api.BlobSource {
			l, url := listen(t)
			l.Close()
			return []api.BlobSource{{Agent: "dead", URL: url, Tier: "ssd"}}
		}},
		{name: "has it not", before: func(t *testing.T, conf func() *tls.Config) []api.BlobSource {
			p := conf()
			return []api.BlobSource{{Agent: peerAgentID(t, p), URL: newMachine(t, newServer(), p).servePeers(), Tier: "ssd"}}
		}},
		{name: "not one of us", before: func(t *testing.T, conf func() *tls.Config) []api.BlobSource {
			stranger := newAgents(t)()
			return []api.BlobSource{{Agent: peerAgentID(t, stranger), URL: badPeer(t, stranger, func(w http.ResponseWriter, r *http.Request) { t.Error("a stranger was asked") }), Tier: "ssd"}}
		}},
		{name: "another size", before: func(t *testing.T, conf func() *tls.Config) []api.BlobSource {
			p := conf()
			return []api.BlobSource{{Agent: peerAgentID(t, p), URL: badPeer(t, p, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(content[1:]) }), Tier: "ssd"}}
		}},
		{name: "dies in the middle", before: func(t *testing.T, conf func() *tls.Config) []api.BlobSource {
			var asked atomic.Int32
			t.Cleanup(func() {
				if asked.Load() != 2 {
					t.Errorf("broken machines were asked %d times", asked.Load())
				}
			})
			p1, p2 := conf(), conf()
			return []api.BlobSource{
				{Agent: peerAgentID(t, p1), URL: brokenPeer(t, p1, content, &asked, hangUp), Tier: "ssd"},
				{Agent: peerAgentID(t, p2), URL: brokenPeer(t, p2, content, &asked, hangUp), Tier: "ssd"},
			}
		}},
		{name: "falls silent in the middle", before: func(t *testing.T, conf func() *tls.Config) []api.BlobSource {
			p := conf()
			return []api.BlobSource{{Agent: peerAgentID(t, p), URL: brokenPeer(t, p, content, new(atomic.Int32), fallSilent), Tier: "ssd"}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			conf := newAgents(t)
			s := newServer()
			firstConf := conf()
			first := newMachine(t, s, firstConf)
			first.save("k", content)
			good := first.servePeers()
			if test.before != nil {
				s.sources = append(s.sources, test.before(t, conf)...)
			}
			s.sources = append([]api.BlobSource{{Agent: peerAgentID(t, firstConf), URL: good, Tier: "hdd"}}, s.sources...)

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
	peerConf := conf()
	s.sources = []api.BlobSource{{Agent: peerAgentID(t, peerConf), Tier: "ssd", URL: badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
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
	resp, err := m.client.Get(a.DownloadURL)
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
	brokenConf := conf()
	brokenID := peerAgentID(t, brokenConf)
	s.sources = []api.BlobSource{{Agent: brokenID, URL: brokenPeer(t, brokenConf, content, new(atomic.Int32), hangUp)}}
	m = newMachine(t, s, conf())
	logged := make(chan string, 1)
	m.o.Log = slog.New(slog.NewTextHandler(writer(func(line []byte) { logged <- string(line) }), nil))
	resp, err = m.client.Get(m.lookup2("k").DownloadURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err == nil {
		t.Error("half a blob looks complete")
	}
	select {
	case line := <-logged:
		if !strings.Contains(line, "could only send a part of a cache entry") || !strings.Contains(line, brokenID+" stopped after") {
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
	emptyConf := conf()
	emptyID := peerAgentID(t, emptyConf)
	sources := []api.BlobSource{
		{Agent: "dead", URL: dead, Tier: "ssd"},
		{Agent: emptyID, URL: newMachine(t, newServer(), emptyConf).servePeers() + digestOf(content), Tier: "hdd"},
	}
	begun := time.Now()
	err := m.Bring(t.Context(), digestOf(content), int64(len(content)), sources)
	if err == nil || !strings.Contains(err.Error(), "dead: ") || !strings.Contains(err.Error(), emptyID+": answered 404") || time.Since(begun) > startTimeout {
		t.Errorf("after %v: %v", time.Since(begun), err)
	}
	var asked atomic.Int32
	busyConf := conf()
	sources = append(sources, api.BlobSource{Agent: peerAgentID(t, busyConf), Tier: "hdd", URL: badPeer(t, busyConf, func(w http.ResponseWriter, r *http.Request) {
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
	liarConf := conf()
	s.set(func() {
		s.sources = []api.BlobSource{{Agent: peerAgentID(t, liarConf), Tier: "ssd", URL: badPeer(t, liarConf, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(len(wrong)))
			_, _ = w.Write(wrong)
		})}}
	})
	if a := m.lookup2("k"); a.OK {
		resp, err := m.client.Get(a.DownloadURL)
		if err == nil {
			n, readErr := io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			// A failed digest can prevent opening the blob (403), fail
			// ServeContent's initial seek (500), or interrupt a 200 body.
			rejected := resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusInternalServerError
			if n >= int64(len(content)) || (!rejected && readErr == nil) {
				t.Errorf("wrong content was not rejected: HTTP %d, %d bytes, read error %v", resp.StatusCode, n, readErr)
			}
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
	firstConf := conf()
	firstID := peerAgentID(t, firstConf)
	first := newMachine(t, newServer(), firstConf)
	content := randomBytes(3 << 20)
	first.save("k", content)
	first.save("empty", nil)
	url := first.servePeers()
	m := newMachine(t, newServer(), conf())
	for _, content := range [][]byte{content, nil} {
		digest := digestOf(content)
		for range 2 {
			if err := m.Bring(t.Context(), digest, int64(len(content)), []api.BlobSource{{Agent: firstID, URL: url + digest}}); err != nil {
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
	brokenConf := conf()
	brokenID := peerAgentID(t, brokenConf)
	broken := brokenPeer(t, brokenConf, content, new(atomic.Int32), hangUp)
	err := m.Bring(t.Context(), digestOf(content), int64(len(content)), []api.BlobSource{{Agent: brokenID, URL: broken}})
	if err == nil || !strings.Contains(err.Error(), brokenID+" stopped after ") || !strings.Contains(err.Error(), "gave up after 30 attempts") {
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
	noServer := New(Options{Peer: conf(), Log: slog.New(slog.DiscardHandler)})
	if err := noServer.ServePeers(t.Context(), nil); err == nil {
		t.Error("blobs would be served without a server link")
	}
}

type stubServer func(ctx context.Context, method, path string, in, out any) (bool, error)

func (f stubServer) Do(ctx context.Context, method, path string, in, out any) (bool, error) {
	return f(ctx, method, path, in, out)
}

func peerCertInfo(t *testing.T, conf *tls.Config) (agentID, serial string) {
	t.Helper()
	cert, err := conf.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	leaf := cert.Leaf
	if leaf == nil {
		leaf, err = x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
	}
	return pki.PeerIdentity(&tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}})
}

func TestServePeersMembership(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	mConf := conf()
	mID := peerAgentID(t, mConf)
	m := newMachine(t, s, mConf)
	content := randomBytes(64 << 10)
	m.save("k", content)
	peerURL := m.servePeers()
	digest := digestOf(content)
	missing := digestOf(nil)

	peerA := conf()
	idA, serialA := peerCertInfo(t, peerA)
	peerB := conf()
	idB, serialB := peerCertInfo(t, peerB)

	var mu sync.Mutex
	allowed := map[string]string{idA: serialA}
	var seen []api.PeerCheckRequest
	s.set(func() {
		s.peerCheck = func(_ context.Context, req api.PeerCheckRequest) (api.PeerCheckResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, req)
			return api.PeerCheckResponse{Allowed: allowed[req.AgentID] == req.CertSerial && req.CertSerial != ""}, nil
		}
	})

	clientA := peerClient(peerA)
	defer clientA.CloseIdleConnections()
	getOn := func(client *http.Client, path string, hdr ...string) (resp *http.Response, body []byte, reused bool) {
		t.Helper()
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, peerURL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err = client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err = io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, body, reused
	}

	// Normal request passes exact peer identity to the server.
	resp, body, _ := getOn(clientA, digest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("allowed peer got %s: %q", resp.Status, body)
	}
	equal(t, "allowed peer body", body, content)
	mu.Lock()
	wantSeen := []api.PeerCheckRequest{{AgentID: idA, CertSerial: serialA}}
	if !slices.Equal(seen, wantSeen) {
		t.Fatalf("seen = %+v, want %+v", seen, wantSeen)
	}
	mu.Unlock()

	// Remove peer A while keeping its HTTP/1.1 connection open.
	mu.Lock()
	delete(allowed, idA)
	mu.Unlock()
	for _, tc := range []struct {
		name string
		path string
		hdr  []string
	}{
		{name: "reused full", path: digest},
		{name: "reused range", path: digest, hdr: []string{"Range", "bytes=1-"}},
		{name: "reused missing", path: missing},
	} {
		resp, body, reused := getOn(clientA, tc.path, tc.hdr...)
		if !reused {
			t.Errorf("%s: expected reused keep-alive connection", tc.name)
		}
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: removed peer got %s (%q), want 403", tc.name, resp.Status, body)
		}
	}

	// Same agent ID with a replaced serial is rejected; rejoined peer B is allowed.
	mu.Lock()
	allowed[idA] = "deadbeef"
	allowed[idB] = serialB
	mu.Unlock()
	if resp, _, _ := getOn(clientA, digest); resp.StatusCode != http.StatusForbidden {
		t.Errorf("replaced serial got %s, want 403", resp.Status)
	}
	clientB := peerClient(peerB)
	defer clientB.CloseIdleConnections()
	resp, body, _ = getOn(clientB, digest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rejoined peer got %s: %q", resp.Status, body)
	}
	equal(t, "rejoined peer body", body, content)

	// Server errors fail closed with appropriate status codes.
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{name: "network outage", err: errors.New("connection refused"), want: http.StatusServiceUnavailable},
		{name: "not leader", err: &api.Error{Code: api.CodeNotLeader, Message: "standby"}, want: http.StatusServiceUnavailable},
		{name: "unavailable", err: &api.Error{Code: api.CodeUnavailable, Message: "down"}, want: http.StatusServiceUnavailable},
		{name: "older server 404", err: &api.Error{Code: api.CodeInternal, Message: "the server gave an unexpected answer: 404 Not Found"}, want: http.StatusNotImplemented},
		{name: "older server 404 unavailable", err: &api.Error{Code: api.CodeUnavailable, Message: "the server gave an unexpected answer: 404 Not Found"}, want: http.StatusNotImplemented},
		{name: "older server 405", err: &api.Error{Code: api.CodeInternal, Message: "the server gave an unexpected answer: 405 Method Not Allowed"}, want: http.StatusNotImplemented},
		{name: "older server 405 unavailable", err: &api.Error{Code: api.CodeUnavailable, Message: "the server gave an unexpected answer: 405 Method Not Allowed"}, want: http.StatusNotImplemented},
		{name: "older server 501", err: &api.Error{Code: api.CodeInternal, Message: "the server gave an unexpected answer: 501 Not Implemented"}, want: http.StatusNotImplemented},
		{name: "older server 501 unavailable", err: &api.Error{Code: api.CodeUnavailable, Message: "the server gave an unexpected answer: 501 Not Implemented"}, want: http.StatusNotImplemented},
		{name: "not found code", err: &api.Error{Code: api.CodeNotFound, Message: "missing"}, want: http.StatusNotImplemented},
		{name: "unsupported code", err: &api.Error{Code: api.CodeUnsupported, Message: "unsupported"}, want: http.StatusNotImplemented},
		{name: "removed caller", err: &api.Error{Code: api.CodeRemoved, Message: "removed"}, want: http.StatusForbidden},
		{name: "unauthorized caller", err: &api.Error{Code: api.CodeUnauthorized, Message: "bad cert"}, want: http.StatusForbidden},
		{name: "forbidden caller", err: &api.Error{Code: api.CodeForbidden, Message: "denied"}, want: http.StatusForbidden},
		{name: "internal 500", err: &api.Error{Code: api.CodeInternal, Message: "something went wrong, see the server's log"}, want: http.StatusServiceUnavailable},
	} {
		s.set(func() {
			s.peerCheck = func(context.Context, api.PeerCheckRequest) (api.PeerCheckResponse, error) {
				return api.PeerCheckResponse{}, tc.err
			}
		})
		if resp, body, _ := getOn(clientB, digest); resp.StatusCode != tc.want {
			t.Errorf("%s: got %s (%q), want %d", tc.name, resp.Status, body, tc.want)
		}
		if tc.want == http.StatusNotImplemented {
			begun := time.Now()
			if err := newMachine(t, newServer(), peerB).Bring(t.Context(), digest, int64(len(content)), []api.BlobSource{{Agent: mID, URL: peerURL + digest}}); err == nil || time.Since(begun) > 2*time.Second {
				t.Errorf("%s: Bring returned %v after %v", tc.name, err, time.Since(begun))
			}
		}
	}

	// Hanging server is bounded by peerCheckTimeout (< ResponseHeaderTimeout).
	s.set(func() { s.silent = true })
	begun := time.Now()
	if resp, _, _ := getOn(clientB, digest); resp.StatusCode != http.StatusServiceUnavailable || time.Since(begun) > 4500*time.Millisecond {
		t.Errorf("silent server: got %s after %v", resp.Status, time.Since(begun))
	}
	s.set(func() { s.silent = false })

	// Concurrency of membership checks is capped at maxPeerChecks and recovers cleanly.
	var inFlight, peak atomic.Int32
	gate := make(chan struct{})
	s.set(func() {
		s.peerCheck = func(ctx context.Context, _ api.PeerCheckRequest) (api.PeerCheckResponse, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			select {
			case <-gate:
				return api.PeerCheckResponse{Allowed: true}, nil
			case <-ctx.Done():
				return api.PeerCheckResponse{}, ctx.Err()
			}
		}
	})
	const burst = maxPeerChecks + 4
	statuses := make(chan int, burst)
	var wg sync.WaitGroup
	for range burst {
		wg.Go(func() {
			c := peerClient(peerB)
			defer c.CloseIdleConnections()
			resp, err := c.Get(peerURL + digest)
			if err != nil {
				statuses <- 0
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			statuses <- resp.StatusCode
		})
	}
	eventually(t, "maxPeerChecks in flight", func() bool { return inFlight.Load() == maxPeerChecks })
	time.Sleep(50 * time.Millisecond)
	if peak.Load() > maxPeerChecks {
		t.Errorf("peak concurrent peer checks = %d, want <= %d", peak.Load(), maxPeerChecks)
	}
	close(gate)
	wg.Wait()
	close(statuses)
	for st := range statuses {
		if st != http.StatusOK {
			t.Errorf("burst request got status %d, want 200", st)
		}
	}

	// Direct allowPeer unit checks for invalid/expired identities, empty 204, and nil server.
	called := atomic.Bool{}
	stub := New(Options{
		Peer: conf(),
		Server: stubServer(func(context.Context, string, string, any, any) (bool, error) {
			called.Store(true)
			return false, nil
		}),
		Log: slog.New(slog.DiscardHandler),
	})
	checks := make(chan struct{}, maxPeerChecks)
	for _, tc := range []struct {
		name  string
		state *tls.ConnectionState
	}{
		{name: "nil state", state: nil},
		{name: "empty certs", state: &tls.ConnectionState{}},
		{name: "empty opaque", state: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{
			SerialNumber: big.NewInt(1),
			NotAfter:     time.Now().Add(time.Hour),
			URIs:         []*url.URL{{Scheme: "runherd-agent", Opaque: ""}},
		}}}},
		{name: "duplicate agent URI", state: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{
			SerialNumber: big.NewInt(1),
			NotAfter:     time.Now().Add(time.Hour),
			URIs: []*url.URL{
				{Scheme: "runherd-agent", Opaque: "agt-1"},
				{Scheme: "runherd-agent", Opaque: "agt-2"},
			},
		}}}},
		{name: "zero serial", state: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{
			SerialNumber: big.NewInt(0),
			NotAfter:     time.Now().Add(time.Hour),
			URIs:         []*url.URL{{Scheme: "runherd-agent", Opaque: "agt-1"}},
		}}}},
		{name: "expired cert", state: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{
			SerialNumber: big.NewInt(1),
			NotAfter:     time.Now().Add(-time.Second),
			URIs:         []*url.URL{{Scheme: "runherd-agent", Opaque: "agt-1"}},
		}}}},
	} {
		if st, _ := stub.allowPeer(t.Context(), tc.state, checks); st != http.StatusForbidden {
			t.Errorf("%s: allowPeer got %d, want 403", tc.name, st)
		}
	}
	if called.Load() {
		t.Error("invalid or expired peer identity reached server")
	}
	validState := &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{
		SerialNumber: big.NewInt(42),
		NotAfter:     time.Now().Add(time.Hour),
		URIs:         []*url.URL{{Scheme: "runherd-agent", Opaque: "agt-42"}},
	}}}
	if st, _ := stub.allowPeer(t.Context(), validState, checks); st != http.StatusForbidden {
		t.Errorf("empty 204 answer: allowPeer got %d, want 403", st)
	}
	if !called.Load() {
		t.Error("valid peer identity did not reach server")
	}
	noSrv := New(Options{Peer: conf(), Log: slog.New(slog.DiscardHandler)})
	if st, _ := noSrv.allowPeer(t.Context(), validState, checks); st != http.StatusServiceUnavailable {
		t.Errorf("nil server: allowPeer got %d, want 503", st)
	}
}

// TestPeerCertRotationRecovery verifies that pooled keep-alive connections
// presenting a retired certificate trigger at most one transport reset and fresh
// handshake, while permanent denials stay bounded and every request is still
// authorized.
func TestPeerCertRotationRecovery(t *testing.T) {
	t.Parallel()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Open(t.Context(), storetest.Open(t), box)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(agentID, last string) *tls.Certificate {
		t.Helper()
		key, csr, err := pki.NewKey()
		if err != nil {
			t.Fatal(err)
		}
		var cert string
		if last == "" {
			cert, _, err = ca.IssueAgent(csr, agentID)
		} else {
			cert, _, err = ca.RenewAgent(csr, agentID, last)
		}
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
		if err != nil {
			t.Fatal(err)
		}
		pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		return &pair
	}
	serverPair := issue("srv-agent", "")
	serverTLS, err := pki.PeerTLS(ca.PEM(), func() (*tls.Certificate, error) { return serverPair, nil })
	if err != nil {
		t.Fatal(err)
	}
	cert1 := issue("cli-agent", "")
	serial1 := cert1.Leaf.SerialNumber.Text(16)
	cert2 := issue("cli-agent", serial1)
	serial2 := cert2.Leaf.SerialNumber.Text(16)

	var curCert atomic.Pointer[tls.Certificate]
	curCert.Store(cert1)
	clientTLS, err := pki.PeerTLS(ca.PEM(), func() (*tls.Certificate, error) { return curCert.Load(), nil })
	if err != nil {
		t.Fatal(err)
	}

	s := newServer()
	host := newMachine(t, s, serverTLS)
	blob1, blob2, blob3 := randomBytes(4096), randomBytes(4096), randomBytes(4096)
	host.save("b1", blob1)
	host.save("b2", blob2)
	host.save("b3", blob3)
	peerURL := host.servePeers()

	var mu sync.Mutex
	allowedSerial := serial1
	var checks []string
	s.set(func() {
		s.peerCheck = func(_ context.Context, req api.PeerCheckRequest) (api.PeerCheckResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			checks = append(checks, req.CertSerial)
			return api.PeerCheckResponse{Allowed: allowedSerial != "" && req.CertSerial == allowedSerial}, nil
		}
	})
	drainChecks := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := slices.Clone(checks)
		checks = nil
		return out
	}

	cli := newMachine(t, newServer(), clientTLS)
	fetchTrace := func(data []byte) ([]bool, error) {
		t.Helper()
		var reused []bool
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = append(reused, info.Reused) },
		})
		digest := digestOf(data)
		rc, err := cli.fetch(ctx, int64(len(data)), []api.BlobSource{{Agent: "srv-agent", URL: peerURL + digest}})
		if err != nil {
			return reused, err
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return reused, err
		}
		equal(t, "fetched", got, data)
		return reused, nil
	}

	// 1. Warm up a keep-alive connection using cert1.
	reused, err := fetchTrace(blob1)
	if err != nil {
		t.Fatalf("initial fetch: %v", err)
	}
	if !slices.Equal(reused, []bool{false}) {
		t.Fatalf("initial GotConn reused = %v, want [false]", reused)
	}
	if got := drainChecks(); !slices.Equal(got, []string{serial1}) {
		t.Fatalf("initial checks = %v, want [%s]", got, serial1)
	}

	// 2. Rotate cert1 -> cert2 and retire serial1; fetch recovers in one retry
	//    and subsequent fetch reuses the new pooled connection.
	curCert.Store(cert2)
	mu.Lock()
	allowedSerial = serial2
	mu.Unlock()
	reused, err = fetchTrace(blob2)
	if err != nil {
		t.Fatalf("fetch after rotation: %v", err)
	}
	if !slices.Equal(reused, []bool{true, false}) {
		t.Fatalf("post-rotation GotConn reused = %v, want [true false]", reused)
	}
	if got := drainChecks(); !slices.Equal(got, []string{serial1, serial2}) {
		t.Fatalf("post-rotation checks = %v, want [%s %s]", got, serial1, serial2)
	}
	reused, err = fetchTrace(blob3)
	if err != nil {
		t.Fatalf("follow-up fetch: %v", err)
	}
	if !slices.Equal(reused, []bool{true}) {
		t.Fatalf("follow-up GotConn reused = %v, want [true]", reused)
	}
	if got := drainChecks(); !slices.Equal(got, []string{serial2}) {
		t.Fatalf("follow-up checks = %v, want [%s]", got, serial2)
	}

	// 3. Permanent denial on a reused connection retries at most once (2 checks total),
	//    and a subsequent attempt on an empty pool makes only 1 request (no retry).
	mu.Lock()
	allowedSerial = ""
	mu.Unlock()
	reused, err = fetchTrace(blob1)
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("permanent denial (reused) = %v, want 403 error", err)
	}
	if !slices.Equal(reused, []bool{true, false}) {
		t.Fatalf("permanent denial (reused) GotConn reused = %v, want [true false]", reused)
	}
	if got := drainChecks(); !slices.Equal(got, []string{serial2, serial2}) {
		t.Fatalf("permanent denial (reused) checks = %v, want [%s %s]", got, serial2, serial2)
	}
	reused, err = fetchTrace(blob1)
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("permanent denial (fresh) = %v, want 403 error", err)
	}
	if !slices.Equal(reused, []bool{false}) {
		t.Fatalf("permanent denial (fresh) GotConn reused = %v, want [false]", reused)
	}
	if got := drainChecks(); !slices.Equal(got, []string{serial2}) {
		t.Fatalf("permanent denial (fresh) checks = %v, want [%s]", got, serial2)
	}

	// 4. An in-flight pre-retirement 200 OK finishing on the old transport after
	//    reset must not poison the fresh transport with a stale connection.
	slowPayload := randomBytes(1024)
	releaseSlow := make(chan struct{})
	slowStarted := make(chan struct{})
	var oldPeerReqs atomic.Int32
	slowURL := badPeer(t, serverTLS, func(w http.ResponseWriter, r *http.Request) {
		oldPeerReqs.Add(1)
		switch r.URL.Path {
		case api.PeerBlobPath + "warm":
			w.Header().Set("Content-Length", fmt.Sprint(len(slowPayload)))
			_, _ = w.Write(slowPayload)
		case api.PeerBlobPath + "slow":
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			close(slowStarted)
			<-releaseSlow
			_, _ = w.Write([]byte("x"))
		default:
			peerSerial := r.TLS.PeerCertificates[0].SerialNumber.Text(16)
			if peerSerial != serial2 {
				http.Error(w, "peer not allowed", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(slowPayload)))
			_, _ = w.Write(slowPayload)
		}
	})
	curCert.Store(cert1)
	raceCli := newMachine(t, newServer(), clientTLS)

	// Start a slow 200 OK on the old transport (conn1) that will return its stale conn when released.
	slowDone := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, slowURL+"slow", nil)
		if err != nil {
			slowDone <- err
			return
		}
		racePeer, err := raceCli.peerFor("srv-agent")
		if err != nil {
			slowDone <- err
			return
		}
		resp, err := racePeer.Do(req)
		if err != nil {
			slowDone <- err
			return
		}
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		slowDone <- err
	}()
	select {
	case <-slowStarted:
	case err := <-slowDone:
		t.Fatalf("slow pre-rotation request failed before starting: %v", err)
	}

	// Open a second connection (conn2) while conn1 is busy so conn2 sits idle in the old pool.
	warmReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, slowURL+"warm", nil)
	if err != nil {
		close(releaseSlow)
		<-slowDone
		t.Fatal(err)
	}
	racePeer, err := raceCli.peerFor("srv-agent")
	if err != nil {
		close(releaseSlow)
		<-slowDone
		t.Fatal(err)
	}
	warmResp, err := racePeer.Do(warmReq)
	if err != nil {
		close(releaseSlow)
		<-slowDone
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, warmResp.Body)
	warmResp.Body.Close()

	curCert.Store(cert2)
	// First fetch hits the reused cert1 conn2 from "warm", swaps to a fresh transport,
	// and succeeds with cert2.
	digestSlow := digestOf(slowPayload)
	var raceReused []bool
	raceCtx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { raceReused = append(raceReused, info.Reused) },
	})
	rc, err := raceCli.fetch(raceCtx, int64(len(slowPayload)), []api.BlobSource{{Agent: "srv-agent", URL: slowURL + digestSlow}})
	if err != nil {
		close(releaseSlow)
		<-slowDone
		t.Fatalf("race fetch: %v", err)
	}
	_, err = io.Copy(io.Discard, rc)
	rc.Close()
	if err != nil {
		close(releaseSlow)
		<-slowDone
		t.Fatalf("race read: %v", err)
	}
	if !slices.Equal(raceReused, []bool{true, false}) {
		close(releaseSlow)
		<-slowDone
		t.Fatalf("race GotConn reused = %v, want [true false]", raceReused)
	}
	close(releaseSlow)
	if err := <-slowDone; err != nil {
		t.Fatalf("slow pre-rotation request: %v", err)
	}
	// Follow-up fetch must reuse the fresh cert2 transport, not the stale conn returned above.
	var afterReused []bool
	afterCtx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { afterReused = append(afterReused, info.Reused) },
	})
	rc, err = raceCli.fetch(afterCtx, int64(len(slowPayload)), []api.BlobSource{{Agent: "srv-agent", URL: slowURL + digestSlow}})
	if err != nil {
		t.Fatalf("after-race fetch: %v", err)
	}
	_, err = io.Copy(io.Discard, rc)
	rc.Close()
	if err != nil {
		t.Fatalf("after-race read: %v", err)
	}
	if !slices.Equal(afterReused, []bool{true}) {
		t.Fatalf("after-race GotConn reused = %v, want [true]", afterReused)
	}
}

type emptyMultiError struct{}

func (emptyMultiError) Error() string   { return "empty" }
func (emptyMultiError) Unwrap() []error { return nil }

func TestPeerCheckErrorJoined(t *testing.T) {
	t.Parallel()
	err404 := &api.Error{Code: api.CodeUnavailable, Message: "the server gave an unexpected answer: 404 Not Found"}
	err405 := &api.Error{Code: api.CodeInternal, Message: "the server gave an unexpected answer: 405 Method Not Allowed"}
	err501 := &api.Error{Code: api.CodeUnavailable, Message: "the server gave an unexpected answer: 501 Not Implemented"}
	errNotFound := &api.Error{Code: api.CodeNotFound, Message: "missing"}
	errUnsupported := &api.Error{Code: api.CodeUnsupported, Message: "unsupported"}
	err503 := &api.Error{Code: api.CodeUnavailable, Message: "the server gave an unexpected answer: 503 Service Unavailable"}
	errNotLeader := &api.Error{Code: api.CodeNotLeader, Message: "standby"}
	errInternal := &api.Error{Code: api.CodeInternal, Message: "boom"}
	errForbidden := &api.Error{Code: api.CodeForbidden, Message: "denied"}
	errTransport := errors.New("connection refused")
	var nilAPI *api.Error

	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{name: "404+503", err: errors.Join(err404, err503), want: http.StatusServiceUnavailable},
		{name: "503+404", err: errors.Join(err503, err404), want: http.StatusServiceUnavailable},
		{name: "404+not_leader", err: errors.Join(err404, errNotLeader), want: http.StatusServiceUnavailable},
		{name: "404+transport", err: errors.Join(err404, errTransport), want: http.StatusServiceUnavailable},
		{name: "transport+404", err: errors.Join(errTransport, err404), want: http.StatusServiceUnavailable},
		{name: "404+deadline", err: errors.Join(err404, context.DeadlineExceeded), want: http.StatusServiceUnavailable},
		{name: "404+internal", err: errors.Join(err404, errInternal), want: http.StatusServiceUnavailable},
		{name: "wrapped_404+wrapped_transport", err: errors.Join(fmt.Errorf("s1: %w", err404), fmt.Errorf("s2: %w", errTransport)), want: http.StatusServiceUnavailable},
		{name: "wrapped_404+wrapped_503", err: errors.Join(fmt.Errorf("s1: %w", err404), fmt.Errorf("s2: %w", err503)), want: http.StatusServiceUnavailable},
		{name: "nested_join_with_transport", err: errors.Join(err404, errors.Join(err405, errTransport)), want: http.StatusServiceUnavailable},
		{name: "wrapped_join_404+503", err: fmt.Errorf("check: %w", errors.Join(err404, err503)), want: http.StatusServiceUnavailable},
		{name: "multi_fmt_404+transport", err: fmt.Errorf("%w; %w", err404, errTransport), want: http.StatusServiceUnavailable},
		{name: "all_unsupported_404+405", err: errors.Join(err404, err405), want: http.StatusNotImplemented},
		{name: "nested_all_unsupported", err: errors.Join(err404, errors.Join(err501, errUnsupported)), want: http.StatusNotImplemented},
		{name: "all_unsupported_codes", err: errors.Join(errNotFound, err404), want: http.StatusNotImplemented},
		{name: "404+forbidden", err: errors.Join(err404, errForbidden), want: http.StatusForbidden},
		{name: "forbidden+503", err: errors.Join(errForbidden, err503), want: http.StatusServiceUnavailable},
		{name: "empty_multi", err: emptyMultiError{}, want: http.StatusServiceUnavailable},
		{name: "typed_nil_api_error", err: nilAPI, want: http.StatusServiceUnavailable},
		{name: "nil", err: nil, want: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, _ := peerCheckError(tc.err); got != tc.want {
				t.Errorf("peerCheckError(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}

	// Verify ServePeers returns retryable 503 when Link.Do joins 404 with a transport error.
	conf := newAgents(t)
	s := newServer()
	s.set(func() {
		s.peerCheck = func(context.Context, api.PeerCheckRequest) (api.PeerCheckResponse, error) {
			return api.PeerCheckResponse{}, errors.Join(fmt.Errorf("s1: %w", err404), fmt.Errorf("s2: %w", errTransport))
		}
	})
	m := newMachine(t, s, conf())
	content := randomBytes(128)
	m.save("k", content)
	peerURL := m.servePeers()
	client := peerClient(conf())
	defer client.CloseIdleConnections()
	resp, err := client.Get(peerURL + digestOf(content))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("ServePeers status = %d, want 503", resp.StatusCode)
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
	peerConf := conf()
	s.sources = []api.BlobSource{{Agent: peerAgentID(t, peerConf), Tier: "ssd", URL: badPeer(t, peerConf, func(w http.ResponseWriter, r *http.Request) {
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

func TestServePeersHDDDoesNotPromote(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	fast, slow := t.TempDir(), t.TempDir()
	content := randomBytes(2 << 20)
	digest := digestOf(content)
	hexDigest := strings.TrimPrefix(digest, "sha256:")
	p := filepath.Join(slow, "blobs", hexDigest[:2], hexDigest)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	b, err := blob.Open(t.Context(), blob.Options{
		Tiers: []config.Tier{
			{Path: fast, Kind: "ssd", Max: 100 << 20},
			{Path: slow, Kind: "hdd", Max: 100 << 20},
		},
		Log:   log,
		Space: func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { <-b.Done() })
	m := &machine{
		Cache:  New(Options{Blobs: b, Server: s, Peer: conf(), Log: log}),
		t:      t,
		server: s,
		blobs:  b,
	}
	peerURL := m.servePeers()
	client := peerClient(conf())
	defer client.CloseIdleConnections()
	resp, err := client.Get(peerURL + digest)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ServePeers HDD status = %s, want 200", resp.Status)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "hdd peer body", got, content)

	// Give any unintended background promotion a chance to materialize on SSD.
	time.Sleep(100 * time.Millisecond)
	if entries, err := os.ReadDir(filepath.Join(fast, "blobs")); err != nil || len(entries) != 0 {
		t.Errorf("ServePeers promoted HDD blob onto SSD: entries=%v err=%v", entries, err)
	}
	_, states, _, _ := b.Changes(0)
	if len(states) != 1 || states[0].Digest != digest || states[0].Tier != "hdd" {
		t.Errorf("blob states after peer HDD read = %+v, want single hdd copy", states)
	}
}
