package cache

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/httpjson"
)

var _ agent.Cache = (*Cache)(nil)

type reservation struct {
	api.CacheReserveRequest
	meta map[string]string
}

// fakeServer decides like the real one, but everybody may do everything.
type fakeServer struct {
	mu        sync.Mutex
	entries   []*api.CacheEntry
	uploads   map[string]reservation
	aborted   []string
	sources   []api.BlobSource // of every entry; URL ends before the digest
	reports   []api.InventoryRequest
	unused    []string
	max       int64
	err       error // what every call answers
	made      int
	lastSeen  api.ObjectRequest
	silent    bool // no call is ever answered
	peerCheck func(ctx context.Context, req api.PeerCheckRequest) (api.PeerCheckResponse, error)
}

func (s *fakeServer) Do(ctx context.Context, method, path string, in, out any) (bool, error) {
	if path == api.PeerCheckPath {
		s.mu.Lock()
		silent, err, fn := s.silent, s.err, s.peerCheck
		s.mu.Unlock()
		if silent {
			<-ctx.Done()
			return false, ctx.Err()
		}
		if err != nil {
			return false, err
		}
		req, ok := in.(api.PeerCheckRequest)
		if !ok {
			return false, fmt.Errorf("unexpected peer check request %T", in)
		}
		resp := api.PeerCheckResponse{Allowed: true}
		if fn != nil {
			resp, err = fn(ctx, req)
			if err != nil {
				return false, err
			}
		}
		if out == nil {
			return true, nil
		}
		b, err := json.Marshal(resp)
		if err != nil {
			return false, err
		}
		return true, json.Unmarshal(b, out)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.silent {
		<-ctx.Done()
		return false, ctx.Err()
	}
	if s.err != nil {
		return false, s.err
	}
	answer, err := s.handle(strings.TrimPrefix(path, "/agent/v1/cache/"), in)
	if err != nil || answer == nil || out == nil {
		return false, err
	}
	b, err := json.Marshal(answer)
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(b, out)
}

func (s *fakeServer) handle(call string, in any) (any, error) {
	switch in := in.(type) {
	case api.CacheLookupRequest:
		if in.VerifyOnly {
			return api.CacheLookupResponse{Verified: true}, nil
		}
		e := s.find(in.Kind, in.Version, in.Keys)
		return api.CacheLookupResponse{Entry: e, Sources: s.where(e)}, nil
	case api.CacheReserveRequest:
		if s.find(in.Kind, in.Version, []string{in.Key + "\x00"}) != nil {
			return nil, httpjson.Errorf(api.CodeConflict, "this key exists already")
		}
		return s.reserve(in, nil), nil
	case api.CacheCommitRequest:
		r, ok := s.uploads[in.Upload]
		if !ok || r.Instance != in.Instance {
			return nil, httpjson.Errorf(api.CodeNotFound, "no such upload")
		}
		delete(s.uploads, in.Upload)
		s.made++
		s.entries = append(s.entries, &api.CacheEntry{ID: int64(s.made), Kind: r.Kind, Key: r.Key, Version: r.Version,
			Digest: in.Digest, Size: in.Size, CreatedAt: time.Now(), Meta: r.meta})
		return api.CacheCommitResponse{EntryID: int64(s.made)}, nil
	case api.CacheAbortRequest:
		delete(s.uploads, in.Upload)
		s.aborted = append(s.aborted, in.Upload)
		return nil, nil
	case api.ObjectRequest:
		s.lastSeen = in
		if in.Method == http.MethodPut {
			meta := map[string]string{}
			for name, value := range in.Header {
				if name, ok := strings.CutPrefix(name, "x-amz-meta-"); ok {
					meta[name] = value
				}
			}
			r := s.reserve(api.CacheReserveRequest{Kind: api.CacheObject, Key: in.Path}, meta)
			return api.ObjectResponse{Upload: r.Upload, MaxBytes: r.MaxBytes}, nil
		}
		e := s.find(api.CacheObject, "", []string{in.Path + "\x00"})
		return api.ObjectResponse{Entry: e, Sources: s.where(e)}, nil
	case api.InventoryRequest:
		s.reports = append(s.reports, in)
		return api.InventoryResponse{Delete: s.unused}, nil
	}
	return nil, fmt.Errorf("unknown call %s", call)
}

// find matches keys like GitHub: exactly, or as the beginning, the newest first. A
// key with a zero byte only matches exactly.
func (s *fakeServer) find(kind api.CacheKind, version string, keys []string) *api.CacheEntry {
	for _, key := range keys {
		key, exact := strings.CutSuffix(key, "\x00")
		for _, whole := range []bool{true, false} {
			for _, e := range slices.Backward(s.entries) {
				if e.Kind == kind && e.Version == version && (e.Key == key || !whole && !exact && strings.HasPrefix(e.Key, key)) {
					return e
				}
			}
		}
	}
	return nil
}

func (s *fakeServer) reserve(in api.CacheReserveRequest, meta map[string]string) api.CacheReserveResponse {
	s.made++
	upload := fmt.Sprintf("upl-%d", s.made)
	s.uploads[upload] = reservation{in, meta}
	return api.CacheReserveResponse{Upload: upload, MaxBytes: s.max}
}

func (s *fakeServer) where(e *api.CacheEntry) (sources []api.BlobSource) {
	if e != nil {
		for _, source := range s.sources {
			source.URL += e.Digest
			sources = append(sources, source)
		}
	}
	return sources
}

func (s *fakeServer) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

// machine is a cache with an HTTP server for its guests.
type machine struct {
	*Cache
	t      testing.TB
	server *fakeServer
	blobs  *blob.Store
	url    string
	client *http.Client
}

const guestVM = "vm-1"

func newMachine(t testing.TB, s *fakeServer, peer *tls.Config) *machine {
	t.Helper()
	return newMachineWith(t, s, peer, config.Tier{Kind: "ssd"})
}

// newMachineWith has other disks. They need no path.
func newMachineWith(t testing.TB, s *fakeServer, peer *tls.Config, tiers ...config.Tier) *machine {
	t.Helper()
	for i := range tiers {
		tiers[i].Path = t.TempDir()
	}
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	blobs, err := blob.Open(t.Context(), blob.Options{
		Tiers: tiers, Log: log,
		Space: func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := blobs.Run(ctx); err != nil {
			t.Error(err)
		}
	}()
	m := &machine{Cache: New(Options{Blobs: blobs, Server: s, Peer: peer, Log: log}), t: t, server: s, blobs: blobs}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The guest's forwarder puts the kind in front.
		if strings.HasPrefix(r.URL.Path, "/twirp/") || strings.HasPrefix(r.URL.Path, "/_apis/") {
			r.URL.Path = "/guest/v1/cache/actions" + r.URL.Path
		}
		if strings.HasPrefix(r.URL.Path, "/guest/v1/cache/") {
			m.ServeGuest(w, r, cmp.Or(r.Header.Get("X-VM"), guestVM))
			return
		}
		m.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		m.Ended(guestVM)
		m.Ended("") // of GitLab
		h.Close()
		stop()
		<-stopped
		<-blobs.Done()
	})
	m.url = h.URL
	// Closing another httptest server in a parallel test closes idle
	// connections on the default transport, even during guest uploads.
	m.client = h.Client()
	return m
}

func newServer() *fakeServer { return &fakeServer{uploads: map[string]reservation{}} }

// do sends a request and returns the answer with its body read.
func (m *machine) do(method, url string, body io.Reader, header ...string) (*http.Response, []byte) {
	m.t.Helper()
	req, err := http.NewRequestWithContext(m.t.Context(), method, url, body)
	if err != nil {
		m.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer job-token")
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := m.client.Do(req)
	if err != nil {
		m.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		m.t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp, b
}

// call makes a Twirp call the way the toolkit does.
func (m *machine) call(method, body string, header ...string) (status int, out answer, raw string) {
	m.t.Helper()
	resp, b := m.do(http.MethodPost, m.url+"/twirp/github.actions.results.api.v1.CacheService/"+method,
		strings.NewReader(body), append([]string{"Content-Type", "application/json"}, header...)...)
	if err := json.Unmarshal(b, &out); err != nil {
		m.t.Fatalf("%s answered %s: %s", method, resp.Status, b)
	}
	return resp.StatusCode, out, string(b)
}

// create reserves a key and returns where to upload it.
func (m *machine) create(key string, header ...string) string {
	m.t.Helper()
	status, a, raw := m.call("CreateCacheEntry", fmt.Sprintf(`{"key":%q,"version":"v"}`, key), header...)
	if status != http.StatusOK || !a.OK || a.UploadURL == "" {
		m.t.Fatalf("CreateCacheEntry: %d %s", status, raw)
	}
	return a.UploadURL
}

func (m *machine) finalize(key string, size int, header ...string) answer {
	m.t.Helper()
	status, a, raw := m.call("FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":%q,"version":"v","size_bytes":"%d"}`, key, size), header...)
	if status != http.StatusOK {
		m.t.Fatalf("FinalizeCacheEntryUpload: %d %s", status, raw)
	}
	return a
}

// save stores content under a key in one piece.
func (m *machine) save(key string, content []byte) {
	m.t.Helper()
	if resp, b := m.do(http.MethodPut, m.create(key), bytes.NewReader(content)); resp.StatusCode != http.StatusCreated {
		m.t.Fatalf("PUT: %s %s", resp.Status, b)
	}
	if a := m.finalize(key, len(content)); !a.OK {
		m.t.Fatalf("not saved: %s", a.Message)
	}
}

func (m *machine) lookup2(keys ...string) answer {
	m.t.Helper()
	b, _ := json.Marshal(map[string]any{"key": keys[0], "restore_keys": keys[1:], "version": "v"})
	status, a, raw := m.call("GetCacheEntryDownloadURL", string(b))
	if status != http.StatusOK {
		m.t.Fatalf("GetCacheEntryDownloadURL: %d %s", status, raw)
	}
	return a
}

// restore returns what a job gets for a key, or nil on a miss.
func (m *machine) restore(keys ...string) []byte {
	m.t.Helper()
	a := m.lookup2(keys...)
	if !a.OK {
		return nil
	}
	resp, b := m.do(http.MethodGet, a.DownloadURL, nil)
	if resp.StatusCode != http.StatusOK {
		m.t.Fatalf("GET: %s %s", resp.Status, b)
	}
	return b
}

// lines returns the job's log once it has n lines. A download is noted a moment
// after the client received its last byte.
func (m *machine) lines(n int) []string {
	m.t.Helper()
	eventually(m.t, "the last line of the log", func() bool { return len(m.Lines(guestVM)) >= n })
	return m.Lines(guestVM)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	r := rand.NewChaCha8([32]byte{byte(n), byte(n >> 8), byte(n >> 16)})
	_, _ = r.Read(b)
	return b
}

func digestOf(b []byte) string {
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

func equal(t *testing.T, what string, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Errorf("%s: got %d bytes, want %d, or their content differs", what, len(got), len(want))
	}
}

// eventually waits for something that happens in the background.
func eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s did not happen", what)
		}
	}
}

func TestLines(t *testing.T) {
	m := newMachine(t, newServer(), nil)
	if lines := m.Lines(guestVM); len(lines) != 0 {
		t.Errorf("a job without a cache got %q", lines)
	}
	v := m.vm(guestVM)
	v.tell(entry{key: "npm-1", size: 412 << 20, took: 1234 * time.Millisecond, from: "this machine's SSD"})
	v.tell(entry{key: "go\n::error::x", size: 3 << 29, took: time.Millisecond})
	v.tell(entry{key: strings.Repeat("ä", 500), lost: "the Runherd server did not answer in time"})
	want := []string{
		`Runherd: restored "npm-1" (412 MiB) from this machine's SSD in 1.2 s.`,
		`Runherd: saved "go\n::error::x" (1.5 GiB) in 0.1 s.`,
		`Runherd: "` + strings.Repeat("ä", 79) + `…" was not saved: the Runherd server did not answer in time.`,
	}
	if got := m.Lines(guestVM); !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
	for range 40 {
		v.tell(entry{key: "small", size: 1 << 20})
	}
	got := m.Lines(guestVM)
	if last := "Runherd: and 34 more cache entries, 34 MiB together."; len(got) != maxLines || got[len(got)-1] != last {
		t.Errorf("got %d lines, the last being %q", len(got), got[len(got)-1])
	}
}

func TestTrouble(t *testing.T) {
	var log bytes.Buffer
	c := New(Options{Log: slog.New(slog.NewTextHandler(&log, nil))})
	for range 1000 {
		c.trouble(c.vm(guestVM), "one", errors.New("connection refused"))
		c.trouble(c.vm(guestVM), "two", httpjson.Errorf(api.CodeForbidden, "not for you"))
	}
	c.trouble(c.vm("another"), "one", errors.New("connection refused"))
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "level=WARN msg=one instance="+guestVM) || !strings.Contains(lines[1], "level=INFO msg=two") {
		t.Errorf("the log says\n%s", log.String())
	}
}

func TestVolume(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	content := randomBytes(3 << 20)
	req := api.AttachRequest{RuntimeToken: "job-token", Key: "vol-1", RestoreKeys: []string{"vol-"}, Version: "v"}
	if resp, path, err := m.Volume(t.Context(), guestVM, req); resp.Hit || path != "" || err != nil {
		t.Fatalf("a miss answered %+v, %q, %v", resp, path, err)
	}
	m.save("vol-0", content) // of the wrong kind
	if resp, _, _ := m.Volume(t.Context(), guestVM, req); resp.Hit {
		t.Fatal("a volume was made of something else")
	}
	m.server.set(func() { m.server.entries[0].Kind = api.CacheVolume })
	resp, path, err := m.Volume(t.Context(), guestVM, req)
	want := api.AttachResponse{Hit: true, MatchedKey: "vol-0", Serial: "rh" + digestOf(content)[7:25], Size: int64(len(content))}
	if err != nil || resp != want || path == "" || len(resp.Serial) != 20 {
		t.Fatalf("got %+v, %q, %v", resp, path, err)
	}
	if len(m.vm(guestVM).pins) != 1 {
		t.Error("the volume is not pinned")
	}

	// Pinned volumes take room that others need, so there are not many of them.
	for i := range maxVolumes {
		m.save(fmt.Sprint("more-", i), content[i+1:])
	}
	m.server.set(func() {
		for _, e := range m.server.entries {
			e.Kind = api.CacheVolume
		}
	})
	for i := range 2 * maxVolumes {
		resp, _, err := m.Volume(t.Context(), guestVM, api.AttachRequest{Key: fmt.Sprint("more-", i%maxVolumes), Version: "v"})
		if last := i%maxVolumes == maxVolumes-1; last && !httpjson.IsCode(err, api.CodeUnsupported) || !last && (err != nil || !resp.Hit) {
			t.Errorf("volume %d: %+v, %v", i, resp, err)
		}
	}
	if n := len(m.vm(guestVM).pins); n != maxVolumes {
		t.Errorf("%d volumes are pinned", n)
	}

	m.server.set(func() { m.server.err = errors.New("connection refused") })
	if resp, path, err := m.Volume(t.Context(), guestVM, req); resp.Hit || path != "" || err != nil {
		t.Errorf("without a server: %+v, %q, %v", resp, path, err)
	}
	m.Ended(guestVM)
	if resp, _, err := m.Volume(t.Context(), guestVM, req); resp.Hit || err != nil {
		t.Errorf("after the VM ended: %+v, %v", resp, err)
	}
}

// slowServer counts how many calls it gets at the same time.
type slowServer struct {
	mu        sync.Mutex
	now, most int
}

func (s *slowServer) Do(context.Context, string, string, any, any) (bool, error) {
	count := func(n int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.now += n
		s.most = max(s.most, s.now)
	}
	count(1)
	defer count(-1)
	time.Sleep(10 * time.Millisecond)
	return false, nil
}

func TestLookupsTakeTurns(t *testing.T) {
	t.Parallel()
	s := &slowServer{}
	c := New(Options{Server: s, Log: slog.New(slog.DiscardHandler)})
	var wg sync.WaitGroup
	for range 10 * maxLookups {
		wg.Go(func() { c.find(t.Context(), c.vm(guestVM), api.CacheLookupRequest{}) })
	}
	wg.Wait()
	if s.most != maxLookups {
		t.Errorf("the server got %d lookups of one VM at the same time", s.most)
	}
}

func TestEnded(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	content := randomBytes(100_000)
	m.save("k", content)
	hit := m.lookup2("k")
	upload := m.create("unfinished")
	m.do(http.MethodPut, upload+"&comp=block&blockid="+jsBlockID(0), bytes.NewReader(content))
	m.create("not begun")
	if len(m.server.uploads) != 2 {
		t.Fatalf("%d reservations", len(m.server.uploads))
	}

	// One upload is in the middle of a block when the VM is switched off.
	conn := m.begin(upload, jsBlockID(1), content, 1<<20)
	defer conn.Close()
	eventually(t, "the upload", func() bool {
		u := client{vm: m.vm(guestVM), kind: api.CacheActions}.find("unfinished", "v")
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.busy == 1
	})
	m.Ended(guestVM)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, conn); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the connection of a VM that is gone still hangs")
	}
	if len(m.server.uploads) != 0 || len(m.server.aborted) != 2 {
		t.Errorf("reservations left: %v, given back: %v", m.server.uploads, m.server.aborted)
	}
	for _, url := range []string{hit.DownloadURL, upload} {
		if resp, _ := m.do(http.MethodGet, url, nil); resp.StatusCode != http.StatusForbidden {
			t.Errorf("an address outlived its VM: %s", resp.Status)
		}
	}
	if h := m.lookup(t.Context(), client{vm: m.vm(guestVM), kind: api.CacheActions}, []string{"k"}, "v"); h != nil {
		t.Error("something is held for a VM that is gone")
	}
}

func TestInventory(t *testing.T) {
	t.Parallel()
	one, _ := json.Marshal(api.BlobState{Digest: digestOf(nil), Size: math.MaxInt64, Tier: "ssd"})
	if n := (len(one) + 1) * maxReport; n > httpjson.MaxBody {
		t.Errorf("%d blobs are %d bytes, too much for one message", maxReport, n)
	}
	s := newServer()
	m := newMachine(t, s, nil)
	m.save("k", randomBytes(1000))
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	eventually(t, "the first report", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.reports) == 1 && s.reports[0].Full && len(s.reports[0].Blobs) == 1
	})
	s.set(func() { s.unused = []string{s.reports[0].Blobs[0].Digest} })
	other := randomBytes(2000)
	m.save("other", other)
	eventually(t, "the report of a change", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.reports) > 1
	})
	eventually(t, "the deletion", func() bool {
		_, err := m.blobs.Open(digestOf(randomBytes(1000)))
		return errors.Is(err, blob.ErrNotFound)
	})
	if f, err := m.blobs.Open(digestOf(other)); err != nil {
		t.Error("the wrong blob was deleted")
	} else {
		f.Close()
	}
	stop()
	if err := <-done; err != nil {
		t.Error(err)
	}

	// Long reports come in parts, each of which replaces what is known about the
	// digests from its beginning to its end.
	s.set(func() { s.reports = nil })
	blobs := make([]api.BlobState, 2*maxReport+1)
	for i := range blobs {
		blobs[i].Digest = fmt.Sprintf("sha256:%064x", len(blobs)-i)
	}
	if err := m.report(t.Context(), api.InventoryRequest{Full: true, Blobs: blobs}); err != nil {
		t.Fatal(err)
	}
	var sizes []int
	from := ""
	for i, r := range s.reports {
		sizes = append(sizes, len(r.Blobs))
		outside := func(b api.BlobState) bool { return b.Digest < r.From || r.To != "" && b.Digest >= r.To }
		if !r.Full || r.From != from || (r.To == "") != (i == 2) || slices.ContainsFunc(r.Blobs, outside) {
			t.Errorf("part %d has full = %v and goes from %q to %q", i, r.Full, r.From, r.To)
		}
		from = r.To
	}
	if !slices.Equal(sizes, []int{maxReport, maxReport, 1}) {
		t.Errorf("parts of %v", sizes)
	}
}
