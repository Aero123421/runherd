package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

func TestVersion2(t *testing.T) {
	m := newMachine(t, newServer(), nil)
	content := randomBytes(300_000)
	if m.restore("linux-1", "linux-") != nil {
		t.Fatal("found something in an empty cache")
	}

	// Both spellings of names, and numbers as numbers.
	status, a, _ := m.call("CreateCacheEntry", `{"key":"linux-1","version":"v","metadata":{}}`)
	if status != http.StatusOK || !a.OK {
		t.Fatalf("%d %+v", status, a)
	}
	resp, b := m.do(http.MethodPut, a.UploadURL, bytes.NewReader(content), "X-Ms-Blob-Type", "BlockBlob")
	if resp.StatusCode != http.StatusCreated || len(b) != 0 {
		t.Fatalf("PUT: %s %s", resp.Status, b)
	}
	for _, name := range []string{"ETag", "Last-Modified", "Date", "X-Ms-Request-Id", "X-Ms-Version"} {
		if resp.Header.Get(name) == "" {
			t.Errorf("the answer to a PUT has no %s", name)
		}
	}
	status, a, raw := m.call("FinalizeCacheEntryUpload", fmt.Sprintf(`{"key":"linux-1","version":"v","sizeBytes":%d}`, len(content)))
	if status != http.StatusOK || !a.OK || !strings.Contains(raw, `"entry_id":"`) {
		t.Fatalf("%d %s", status, raw)
	}
	status, _, raw = m.call("CreateCacheEntry", `{"key":"linux-1","version":"v"}`)
	if status != http.StatusConflict || !strings.Contains(raw, `"code":"already_exists"`) {
		t.Errorf("an existing key: %d %s", status, raw)
	}

	if _, a, _ = m.call("GetCacheEntryDownloadURL", `{"key":"linux-1","version":"w"}`); a.OK {
		t.Errorf("another version: %+v", a)
	}
	_, a, _ = m.call("GetCacheEntryDownloadURL", `{"key":"linux-2","restoreKeys":["linux-"],"version":"v"}`)
	if !a.OK || a.MatchedKey != "linux-1" {
		t.Fatalf("%+v", a)
	}
	if u, err := url.Parse(a.DownloadURL); err != nil || strings.Count(u.Path, "/") < 3 || u.RawQuery == "" {
		t.Errorf("OpenDAL and the Azure SDK cannot use %s", a.DownloadURL)
	}
	resp, b = m.do(http.MethodGet, a.DownloadURL, nil)
	etag := resp.Header.Get("ETag")
	if resp.StatusCode != http.StatusOK || etag != `"`+digestOf(content)[7:]+`"` {
		t.Errorf("GET: %s, ETag %s", resp.Status, etag)
	}
	equal(t, "restored", b, content)
	resp, b = m.do(http.MethodHead, a.DownloadURL, nil)
	if resp.ContentLength != int64(len(content)) || len(b) != 0 {
		t.Errorf("HEAD: %s, %d bytes", resp.Status, resp.ContentLength)
	}
	for _, name := range []string{"Range", "X-Ms-Range"} {
		resp, b = m.do(http.MethodGet, a.DownloadURL, nil, name, "bytes=1000-1999")
		if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 1000-1999/%d", len(content)) {
			t.Errorf("%s: %s, %s", name, resp.Status, resp.Header.Get("Content-Range"))
		}
		equal(t, name, b, content[1000:2000])
	}

	lines := m.lines(2)
	if len(lines) != 2 || !strings.HasPrefix(lines[0], `Runherd: saved "linux-1" (293 KiB) in `) || !strings.HasPrefix(lines[1], `Runherd: restored "linux-1" (293 KiB) from this machine`) {
		t.Errorf("the job's log says %q", lines)
	}

	for method, want := range map[string]int{"CreateCacheEntry": http.StatusBadRequest, "Nothing": http.StatusNotFound} {
		body := "{"
		if want == http.StatusNotFound {
			body = "{}"
		}
		if status, _, raw := m.call(method, body); status != want {
			t.Errorf("%s: %d %s", method, status, raw)
		}
	}
	if resp, _ := m.do(http.MethodGet, m.url+"/guest/v1/cache/object/twirp/x", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a kind that guests have no business with: %s", resp.Status)
	}
}

func TestParallelRanges(t *testing.T) {
	m := newMachine(t, newServer(), nil)
	content := randomBytes(8 << 20)
	m.save("k", content)
	a := m.lookup2("k")
	got := make([]byte, len(content))
	var wg sync.WaitGroup
	for off := 0; off < len(content); off += 1 << 20 {
		wg.Go(func() {
			resp, b := m.do(http.MethodGet, a.DownloadURL, nil, "Range", fmt.Sprintf("bytes=%d-%d", off, off+1<<20-1))
			if resp.StatusCode != http.StatusPartialContent {
				t.Errorf("%d: %s", off, resp.Status)
			}
			copy(got[off:], b)
		})
	}
	wg.Wait()
	equal(t, "restored", got, content)
	if lines := m.lines(2); len(lines) != 2 {
		t.Errorf("the job's log says %q", lines)
	}
	if h := m.vm(guestVM).held[digestOf(content)]; h == nil || h.file != nil {
		t.Error("a blob that was delivered is still held")
	}
}

// TestProtobuf speaks like OpenDAL, which sccache uses.
func TestProtobuf(t *testing.T) {
	m := newMachine(t, newServer(), nil)
	text := func(b []byte, field protowire.Number, s string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, field, protowire.BytesType), s)
	}
	call := func(method string, body []byte) map[protowire.Number]string {
		t.Helper()
		resp, b := m.do(http.MethodPost, m.url+"/twirp/github.actions.results.api.v1.CacheService/"+method, bytes.NewReader(body), "Content-Type", protobuf)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != protobuf {
			t.Fatalf("%s: %s %s", method, resp.Status, b)
		}
		fields := map[protowire.Number]string{}
		for len(b) > 0 {
			field, kind, n := protowire.ConsumeTag(b)
			b = b[n:]
			if kind == protowire.VarintType {
				var v uint64
				v, n = protowire.ConsumeVarint(b)
				fields[field] = fmt.Sprint(v)
			} else {
				fields[field], n = protowire.ConsumeString(b)
			}
			b = b[n:]
		}
		return fields
	}
	metadata := text(nil, 1, "\x08\x01") // a message that only GitHub needs

	lookup := text(text(text(metadata, 2, ".sccache_check"), 3, ".sccache"), 4, "v")
	if a := call("GetCacheEntryDownloadURL", lookup); a[1] != "0" {
		t.Fatalf("a miss: %q", a)
	}
	a := call("CreateCacheEntry", text(text(metadata, 2, ".sccache_check"), 3, "v"))
	if a[1] != "1" {
		t.Fatalf("%q", a)
	}
	if resp, b := m.do(http.MethodPut, a[2], strings.NewReader("Hello, World!")); resp.StatusCode != http.StatusCreated {
		t.Fatalf("%s %s", resp.Status, b)
	}
	size := protowire.AppendVarint(protowire.AppendTag(text(metadata, 2, ".sccache_check"), 3, protowire.VarintType), 13)
	if a = call("FinalizeCacheEntryUpload", text(size, 4, "v")); a[1] != "1" || a[2] != "2" {
		t.Fatalf("%q", a)
	}
	if a = call("GetCacheEntryDownloadURL", text(text(nil, 2, ".sccache_check"), 4, "w")); a[1] != "0" {
		t.Errorf("another version: %q", a)
	}
	a = call("GetCacheEntryDownloadURL", lookup)
	if a[1] != "1" || a[3] != ".sccache_check" {
		t.Fatalf("%q", a)
	}
	if _, b := m.do(http.MethodGet, a[2], nil); string(b) != "Hello, World!" {
		t.Errorf("got %q", b)
	}
	resp, b := m.do(http.MethodPost, m.url+"/twirp/github.actions.results.api.v1.CacheService/CreateCacheEntry",
		bytes.NewReader([]byte{0x12, 0xff}), "Content-Type", protobuf)
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("a cut message: %s %s", resp.Status, b)
	}
}

func TestVersion1(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	content := randomBytes(5<<20 + 17)
	base := m.url + "/_apis/artifactcache/"
	reserve := func(key string) (int, map[string]any) {
		t.Helper()
		resp, b := m.do(http.MethodPost, base+"caches", strings.NewReader(fmt.Sprintf(`{"key":%q,"version":"v","cacheSize":%d}`, key, len(content))))
		var out map[string]any
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		if err := d.Decode(&out); err != nil {
			t.Fatalf("%s %s", resp.Status, b)
		}
		return resp.StatusCode, out
	}
	patch := func(id any, from, to int) int {
		t.Helper()
		body := struct{ *bytes.Reader }{bytes.NewReader(content[from:to])} // hides the length, as the toolkit does
		resp, _ := m.do(http.MethodPatch, fmt.Sprintf("%scaches/%v", base, id), body, "Content-Range", fmt.Sprintf("bytes %d-%d/*", from, to-1))
		return resp.StatusCode
	}
	commit := func(id any, size int) (int, string) {
		t.Helper()
		resp, b := m.do(http.MethodPost, fmt.Sprintf("%scaches/%v", base, id), strings.NewReader(fmt.Sprintf(`{"size":%d}`, size)))
		return resp.StatusCode, string(b)
	}

	if resp, _ := m.do(http.MethodGet, base+"cache?keys=a,b&version=v", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("a miss: %s", resp.Status)
	}
	status, out := reserve("linux-1")
	id := out["cacheId"]
	if status != http.StatusCreated || id == nil || id == json.Number("0") {
		t.Fatalf("%d %v", status, out)
	}
	var wg sync.WaitGroup
	for off := range slices.Values([]int{4 << 20, 0, 2 << 20}) {
		wg.Go(func() {
			if status := patch(id, off, min(off+2<<20, len(content))); status != http.StatusNoContent {
				t.Errorf("chunk at %d: %d", off, status)
			}
		})
	}
	wg.Wait()
	if status, b := commit(id, len(content)); status != http.StatusNoContent {
		t.Fatalf("%d %s", status, b)
	}
	if status, out := reserve("linux-1"); status != http.StatusConflict || !strings.Contains(fmt.Sprint(out["typeKey"]), "AlreadyExists") {
		t.Errorf("an existing key: %d %v", status, out)
	}
	if resp, b := m.do(http.MethodGet, base+"cache?keys=linux-1&version=w", nil); resp.StatusCode != http.StatusNoContent {
		t.Errorf("another version: %s %s", resp.Status, b)
	}
	resp, b := m.do(http.MethodGet, base+"cache?keys="+url.QueryEscape("linux-2,linux-")+"&version=v", nil)
	var hit map[string]string
	if err := json.Unmarshal(b, &hit); err != nil || resp.StatusCode != http.StatusOK || hit["cacheKey"] != "linux-1" {
		t.Fatalf("%s %s", resp.Status, b)
	}
	_, b = m.do(http.MethodGet, hit["archiveLocation"], nil)
	equal(t, "restored", b, content)
	if resp, b := m.do(http.MethodGet, base+"caches?key=linux", nil); resp.StatusCode != http.StatusOK || !json.Valid(b) {
		t.Errorf("the list: %s %s", resp.Status, b)
	}

	// Chunks that are missing or overlap must not become an entry.
	for name, chunks := range map[string][][2]int{"gap": {{0, 100}, {200, 300}}, "overlap": {{0, 150}, {100, 250}}} {
		_, out := reserve(name)
		for _, c := range chunks {
			patch(out["cacheId"], c[0], c[1])
		}
		if status, b := commit(out["cacheId"], 200); status != http.StatusBadRequest || !strings.Contains(b, `"message":"it was not`) {
			t.Errorf("%s: %d %s", name, status, b)
		}
	}
	m.server.max = 100
	if status, out := reserve("too large"); status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["message"]), "larger than 100 B") || len(m.server.uploads) != 0 {
		t.Errorf("something too large: %d %v", status, out)
	}
	if status := patch(99, 0, 10); status != http.StatusBadRequest {
		t.Errorf("a chunk for nothing: %d", status)
	}
}

func TestServerTrouble(t *testing.T) {
	t.Parallel()
	const buildkit = "buildkit/v0.26"
	for _, test := range []struct {
		name string
		err  error
		said string
	}{
		{"unreachable", &url.Error{Op: "Post", URL: "https://runherd", Err: errors.New("connection refused")}, "the Runherd server cannot be reached"},
		{"broken", errors.New("unexpected EOF"), "the log of the Runherd agent has the reason"},
		{"read-only", httpjson.Errorf(api.CodeForbidden, "pull requests from forks may only read"), "pull requests from forks may only read"},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newMachine(t, newServer(), nil)
			content := randomBytes(3 << 20)
			m.server.err = test.err
			if a := m.lookup2("k"); a.OK {
				t.Error("found something without a server")
			}
			status, a, raw := m.call("CreateCacheEntry", `{"key":"k","version":"v"}`)
			if status != http.StatusOK || a.OK || !strings.HasSuffix(a.Message, test.said) {
				t.Errorf("the toolkit is told %d %s", status, raw)
			}
			if denied := strings.HasPrefix(a.Message, "cache write denied: "); denied != (test.name == "read-only") {
				t.Errorf("the toolkit is told %q", a.Message)
			}
			if lines := m.Lines(guestVM); len(lines) != 0 {
				t.Errorf("the job's log says %q", lines)
			}

			// BuildKit must be able to go on.
			address := m.create("k", "User-Agent", buildkit)
			for n := range 3 {
				if status := m.putBlock(address, goBlockID(n), content[n<<20:(n+1)<<20]); status != http.StatusCreated {
					t.Errorf("block %d: %d", n, status)
				}
			}
			if status, b := m.putList(address, goBlockID(0), goBlockID(1), goBlockID(2)); status != http.StatusCreated {
				t.Errorf("%d %s", status, b)
			}
			if a := m.finalize("k", len(content), "User-Agent", buildkit); !a.OK {
				t.Errorf("BuildKit is told %q", a.Message)
			}
			want := []string{`Runherd: "k" was not saved: ` + test.said + `.`}
			if lines := m.Lines(guestVM); !slices.Equal(lines, want) {
				t.Errorf("the job's log says %q", lines)
			}
			for n := range maxUploads + 10 { // images can have many layers
				key := fmt.Sprint("layer ", n)
				m.do(http.MethodPut, m.create(key, "User-Agent", buildkit), strings.NewReader("x"))
				if a := m.finalize(key, 1, "User-Agent", buildkit); !a.OK {
					t.Fatalf("layer %d: %s", n, a.Message)
				}
			}
			if _, blobs, _, _ := m.blobs.Changes(0); len(blobs) != 0 {
				t.Errorf("%d blobs were kept", len(blobs))
			}
		})
	}
}

// TestServerLostLater loses the server, or the agent's memory, between the
// reservation and the end.
func TestServerLostLater(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	m.commitFor = 0
	content := randomBytes(1 << 20)
	for _, agent := range []string{"actions/cache-6.3.0", "buildkit/v0.26"} {
		strict := agent != "actions/cache-6.3.0"
		address := m.create(agent, "User-Agent", agent)
		m.do(http.MethodPut, address, bytes.NewReader(content))
		m.server.set(func() { m.server.err = errors.New("connection reset") })
		for range 2 {
			if a := m.finalize(agent, len(content), "User-Agent", agent); a.OK != strict {
				t.Errorf("%s is told %+v", agent, a)
			}
		}
		m.server.set(func() { m.server.err = nil })
		if m.restore(agent) != nil {
			t.Errorf("%s: something was saved", agent)
		}
		if a := m.finalize("forgotten by "+agent, 1, "User-Agent", agent); a.OK != strict {
			t.Errorf("%s asks for something unknown and is told %+v", agent, a)
		}
	}
	if lines := m.Lines(guestVM); len(lines) != 2 || !strings.Contains(lines[0], `"buildkit/v0.26" was not saved`) {
		t.Errorf("the job's log says %q", lines)
	}
}

// TestServerRestarts has no server at the moment when an upload is complete.
func TestServerRestarts(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	content := randomBytes(1 << 20)
	m.do(http.MethodPut, m.create("k"), bytes.NewReader(content))
	m.server.set(func() { m.server.err = errors.New("connection refused") })
	time.AfterFunc(700*time.Millisecond, func() { m.server.set(func() { m.server.err = nil }) })
	if a := m.finalize("k", len(content)); !a.OK {
		t.Errorf("the job is told %q", a.Message)
	}
	if !bytes.Equal(m.restore("k"), content) {
		t.Error("the upload is lost")
	}
}

// TestRestart restarts the agent in the middle of uploads.
func TestRestart(t *testing.T) {
	t.Parallel()
	sharedKey := randomBytes(32)
	before := newMachine(t, newServer(), nil)
	copy(before.key, sharedKey)
	m := newMachine(t, before.server, nil)
	copy(m.key, sharedKey)
	otherKey := newMachine(t, before.server, nil)
	reserve := func(m *machine, key, agent string) (address string) {
		resp, b := m.do(http.MethodPost, m.url+"/_apis/artifactcache/caches",
			strings.NewReader(fmt.Sprintf(`{"key":%q,"version":"v1"}`, key)), "User-Agent", agent)
		var number int
		if _, err := fmt.Sscanf(string(b), `{"cacheId":%d}`, &number); err != nil {
			t.Fatalf("%s %s", resp.Status, b)
		}
		return fmt.Sprintf("/_apis/artifactcache/caches/%d", number)
	}
	for agent, saves := range map[string]bool{"actions/cache-6.3.0": false, "buildkit/v0.26": true} {
		old, other := reserve(before, agent, agent), reserve(m, "after "+agent, agent)
		if old == other {
			t.Error("a number from before the restart means another upload")
		}
		address := before.create(agent, "User-Agent", agent)
		resp, b := m.do(http.MethodPut, strings.Replace(address, before.url, m.url, 1), strings.NewReader("content"))
		if ok := resp.StatusCode == http.StatusCreated && resp.Header.Get("X-Ms-Request-Id") != ""; ok != saves {
			t.Errorf("the upload of %s: %s %s", agent, resp.Status, b)
		}
		// Without the signing key, Strict in an unverified token must never be trusted.
		resp, b = otherKey.do(http.MethodPut, strings.Replace(address, before.url, otherKey.url, 1), strings.NewReader("content"))
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("unverified upload of %s with different key: %s %s", agent, resp.Status, b)
		}
		if a := m.finalize(agent, 7, "User-Agent", agent); a.OK != saves || a.EntryID != 0 {
			t.Errorf("%s is told %+v", agent, a)
		}

		for range 2 {
			resp, b = m.do(http.MethodPatch, m.url+old, strings.NewReader("content"), "User-Agent", agent, "Content-Range", "bytes 0-6/*")
			if (resp.StatusCode == http.StatusNoContent) != saves {
				t.Errorf("a chunk of %s: %s %s", agent, resp.Status, b)
			}
		}
		resp, b = m.do(http.MethodPost, m.url+old, strings.NewReader(`{"size":7}`), "User-Agent", agent)
		if (resp.StatusCode == http.StatusNoContent) != saves {
			t.Errorf("the end of %s: %s %s", agent, resp.Status, b)
		}
	}
	if len(m.server.entries) != 0 {
		t.Errorf("%d entries were saved", len(m.server.entries))
	}
	if lines := m.Lines(guestVM); len(lines) != 3 ||
		!slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, `"buildkit/v0.26" was not saved`) }) ||
		slices.ContainsFunc(lines, func(l string) bool { return !strings.Contains(l, "was not saved") }) {
		t.Errorf("the job's log says %q", lines)
	}
}

// TestStop loses the rest of an upload, as when the agent stops. BuildKit sends it again
// when the connection breaks off, but fails the job when it gets an answer.
func TestStop(t *testing.T) {
	m := newMachine(t, newServer(), nil)
	r := httptest.NewRequest(http.MethodPut, m.create("k", "User-Agent", "buildkit/v0.26"), iotest.ErrReader(context.Canceled))
	r.ContentLength = 1
	w := httptest.NewRecorder()
	defer func() {
		if err := recover(); err != http.ErrAbortHandler {
			t.Errorf("got %v, and the answer %d %s", err, w.Code, w.Body)
		}
	}()
	m.ServeHTTP(w, r)
}

// TestSilentServer has a server that never answers.
func TestSilentServer(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	m.server.silent = true
	begun := time.Now()
	if m.lookup2("k").OK {
		t.Error("found something")
	}
	if d := time.Since(begun); d < serverTimeout || d > serverTimeout+5*time.Second {
		t.Errorf("a job waited %v", d)
	}
	m.server.set(func() { m.server.silent = false })
}

// BenchmarkRestore is a guest that downloads an entry from this machine's disk.
func BenchmarkRestore(b *testing.B) {
	m := newMachine(b, newServer(), nil)
	content := randomBytes(512 << 20)
	m.save("k", content)
	address := m.lookup2("k").DownloadURL
	b.SetBytes(int64(len(content)))
	for b.Loop() {
		resp, err := m.client.Get(address)
		if err != nil {
			b.Fatal(err)
		}
		if n, err := io.Copy(io.Discard, resp.Body); n != int64(len(content)) || err != nil {
			b.Fatal(n, err)
		}
		resp.Body.Close()
	}
}

func TestAddress(t *testing.T) {
	m := newMachine(t, newServer(), nil)
	m.save("k", []byte("content"))
	good := m.lookup2("k").DownloadURL
	upload := m.create("other")
	token, sig, _ := strings.Cut(strings.TrimPrefix(good, m.url+addressPath), "?sig=")
	_, otherSig, _ := strings.Cut(upload, "?sig=")
	flipped := []byte(token)
	flipped[10] ^= 1
	for name, url := range map[string]string{
		"no signature":        m.url + addressPath + token,
		"another's signature": m.url + addressPath + token + "?sig=" + otherSig,
		"another token":       m.url + addressPath + string(flipped) + "?sig=" + sig,
		"nothing":             m.url + addressPath,
	} {
		if resp, b := m.do(http.MethodGet, url, nil); resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "<Code>AuthenticationFailed</Code>") {
			t.Errorf("%s: %s %s", name, resp.Status, b)
		}
	}
	if resp, _ := m.do(http.MethodPut, good, strings.NewReader("x")); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("a PUT to a download: %s", resp.Status)
	}
	if resp, _ := m.do(http.MethodGet, upload, nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("a GET of an upload: %s", resp.Status)
	}
	m.start = m.start.Add(-addressLife - time.Second)
	if resp, _ := m.do(http.MethodGet, good, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("an old address: %s", resp.Status)
	}
	// Another agent process has another key.
	other := newMachine(t, m.server, nil)
	other.vm(guestVM)
	if resp, _ := other.do(http.MethodGet, strings.Replace(good, m.url, other.url, 1), nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("an address of another process: %s", resp.Status)
	}
}

func TestUnreadable(t *testing.T) {
	m := newMachine(t, newServer(), nil)
	content := []byte("content")
	m.save("k", content)
	f, err := m.blobs.Open(digestOf(content))
	if err != nil {
		t.Fatal(err)
	}
	source := &reading{File: f}
	if b, err := io.ReadAll(source); string(b) != "content" || err != nil || source.err != nil {
		t.Errorf("read %q, %v, %v", b, err, source.err)
	}
	f.Close()
	if _, err := source.Read(make([]byte, 1)); err == nil || source.err != err {
		t.Errorf("reading a closed file gave %v, %v", err, source.err)
	}
	source.err = nil
	if _, err := source.Seek(0, io.SeekStart); err == nil || source.err != err {
		t.Errorf("seeking in a closed file gave %v, %v", err, source.err)
	}
}

func TestHeld(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	for n := range maxHeld + 3 {
		m.save(fmt.Sprint(n), []byte(fmt.Sprint("content ", n)))
		if !m.lookup2(fmt.Sprint(n)).OK {
			t.Fatal("a miss")
		}
	}
	v := m.vm(guestVM)
	if len(v.held) != maxHeld || v.held[digestOf([]byte("content 0"))] != nil || v.held[digestOf([]byte("content 3"))] == nil {
		t.Errorf("%d blobs are held, or the wrong ones", len(v.held))
	}
	last := digestOf([]byte("content 3"))
	if _, ok := v.holding(last); !ok {
		t.Error("let go too early")
	}
	v.held[last].idle.Reset(0)
	eventually(t, "letting go of what nobody fetched", func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.held[last].file == nil
	})
	// What is not held any more can still be here.
	a := m.address(strings.TrimPrefix(m.url, "http://"), grant{VM: guestVM, Digest: digestOf([]byte("content 0"))})
	if resp, b := m.do(http.MethodGet, a, nil); resp.StatusCode != http.StatusOK || string(b) != "content 0" {
		t.Errorf("%s %s", resp.Status, b)
	}
	m.blobs.Delete(digestOf([]byte("content 0")))
	if resp, _ := m.do(http.MethodGet, a, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a blob that is gone: %s", resp.Status)
	}
}

type verifyStubServer struct {
	mu       sync.Mutex
	requests []api.CacheLookupRequest
	fn       func(ctx context.Context, req api.CacheLookupRequest) (api.CacheLookupResponse, error)
}

func (s *verifyStubServer) Do(ctx context.Context, method, path string, in, out any) (bool, error) {
	if path != "/agent/v1/cache/lookup" {
		return false, fmt.Errorf("unexpected server call %s %s", method, path)
	}
	req, ok := in.(api.CacheLookupRequest)
	if !ok {
		return false, fmt.Errorf("unexpected request type %T", in)
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	fn := s.fn
	s.mu.Unlock()
	resp, err := fn(ctx, req)
	if err != nil {
		return false, err
	}
	if out != nil {
		b, err := json.Marshal(resp)
		if err != nil {
			return false, err
		}
		if err := json.Unmarshal(b, out); err != nil {
			return false, err
		}
	}
	return true, nil
}

func TestCheckVolumeAccess(t *testing.T) {
	t.Parallel()
	const volPath = "/guest/v1/cache/volume/twirp/github.actions.results.api.v1.CacheService/CheckVolumeAccess"
	const actPath = "/guest/v1/cache/actions/twirp/github.actions.results.api.v1.CacheService/CheckVolumeAccess"

	stub := &verifyStubServer{fn: func(context.Context, api.CacheLookupRequest) (api.CacheLookupResponse, error) {
		return api.CacheLookupResponse{Verified: true}, nil
	}}
	m := newMachine(t, newServer(), nil)
	m.o.Server = stub

	// Actions cache rejects CheckVolumeAccess without calling the server.
	if resp, _ := m.do(http.MethodPost, m.url+actPath, strings.NewReader(`{}`), "Authorization", "Bearer tok"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("actions CheckVolumeAccess: %s", resp.Status)
	}
	stub.mu.Lock()
	n := len(stub.requests)
	stub.mu.Unlock()
	if n != 0 {
		t.Fatalf("actions CheckVolumeAccess made %d server calls, want 0", n)
	}

	// Valid volume CheckVolumeAccess sends VerifyOnly without keys/version and has no side effects.
	resp, b := m.do(http.MethodPost, m.url+volPath, strings.NewReader(`{}`), "Authorization", "Bearer job-tok")
	var a answer
	if err := json.Unmarshal(b, &a); err != nil || resp.StatusCode != http.StatusOK || !a.OK {
		t.Fatalf("valid CheckVolumeAccess: %s %s", resp.Status, b)
	}
	stub.mu.Lock()
	if len(stub.requests) != 1 {
		stub.mu.Unlock()
		t.Fatalf("got %d server requests, want 1", len(stub.requests))
	}
	gotReq := stub.requests[0]
	stub.mu.Unlock()
	if !gotReq.VerifyOnly || gotReq.Kind != api.CacheVolume || gotReq.Instance != guestVM || gotReq.RuntimeToken != "job-tok" || len(gotReq.Keys) != 0 || gotReq.Version != "" {
		t.Fatalf("unexpected VerifyOnly request: %+v", gotReq)
	}
	v := m.vm(guestVM)
	v.mu.Lock()
	if len(v.held) != 0 || len(v.uploads) != 0 || len(v.pins) != 0 || len(v.entries) != 0 {
		v.mu.Unlock()
		t.Fatalf("CheckVolumeAccess left side effects: held=%d uploads=%d pins=%d entries=%d", len(v.held), len(v.uploads), len(v.pins), len(v.entries))
	}
	v.mu.Unlock()

	// Protobuf response encodes ok=true cleanly.
	resp, b = m.do(http.MethodPost, m.url+volPath, nil, "Content-Type", protobuf, "Authorization", "Bearer job-tok")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != protobuf {
		t.Fatalf("protobuf CheckVolumeAccess: %s %s", resp.Status, resp.Header.Get("Content-Type"))
	}
	field, kind, size := protowire.ConsumeTag(b)
	if field != 1 || kind != protowire.VarintType || size < 0 {
		t.Fatalf("protobuf tag: field=%d kind=%d size=%d", field, kind, size)
	}
	val, _ := protowire.ConsumeVarint(b[size:])
	if val != 1 {
		t.Fatalf("protobuf ok=%d, want 1", val)
	}

	// Error mapping from server to Twirp response.
	for _, tc := range []struct {
		name       string
		resp       api.CacheLookupResponse
		err        error
		wantStatus int
		wantOK     bool
		wantSub    string
	}{
		{"forbidden", api.CacheLookupResponse{}, httpjson.Errorf(api.CodeForbidden, "bad token"), http.StatusForbidden, false, "bad token"},
		{"older server bad_request", api.CacheLookupResponse{}, httpjson.Errorf(api.CodeBadRequest, "a cache is looked up by 1 to 10 keys"), http.StatusNotFound, false, "unimplemented"},
		{"older server missing verified", api.CacheLookupResponse{Verified: false}, nil, http.StatusNotFound, false, "unimplemented"},
		{"unavailable stays below 500", api.CacheLookupResponse{}, httpjson.Errorf(api.CodeUnavailable, "jwks down"), http.StatusOK, false, "jwks down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub.mu.Lock()
			stub.fn = func(context.Context, api.CacheLookupRequest) (api.CacheLookupResponse, error) {
				return tc.resp, tc.err
			}
			stub.mu.Unlock()
			resp, b := m.do(http.MethodPost, m.url+volPath, strings.NewReader(`{}`), "Authorization", "Bearer job-tok")
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status=%s body=%s, want %d", resp.Status, b, tc.wantStatus)
			}
			if !strings.Contains(string(b), tc.wantSub) {
				t.Fatalf("body=%s, want substring %q", b, tc.wantSub)
			}
			if tc.wantStatus == http.StatusOK {
				var out answer
				if err := json.Unmarshal(b, &out); err != nil || out.OK != tc.wantOK {
					t.Fatalf("answer=%+v err=%v", out, err)
				}
			}
		})
	}

	// VerifyOnly shares the per-VM lookup concurrency bound (maxLookups).
	entered := make(chan struct{}, maxLookups)
	release := make(chan struct{})
	stub.mu.Lock()
	stub.fn = func(ctx context.Context, _ api.CacheLookupRequest) (api.CacheLookupResponse, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return api.CacheLookupResponse{Verified: true}, nil
		case <-ctx.Done():
			return api.CacheLookupResponse{}, ctx.Err()
		}
	}
	stub.mu.Unlock()

	var wg sync.WaitGroup
	for range maxLookups {
		wg.Go(func() {
			resp, _ := m.do(http.MethodPost, m.url+volPath, strings.NewReader(`{}`), "Authorization", "Bearer job-tok")
			if resp.StatusCode != http.StatusOK {
				t.Errorf("in-flight CheckVolumeAccess: %s", resp.Status)
			}
		})
	}
	for range maxLookups {
		<-entered
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := m.verifyVolume(ctx, client{vm: v, kind: api.CacheVolume, token: "job-tok"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("3rd concurrent verifyVolume got %v, want DeadlineExceeded", err)
	}
	close(release)
	wg.Wait()
}
